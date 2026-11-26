package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/navyran/gopm/internal/managedcmd"
	"gopkg.in/yaml.v2"
)

func awaitLifecycle(t *testing.T, p *Process, state FSMState) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if p.State() == state {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("wanted %s, got %s", state, p.State())
}
func posixLifecycle(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
}
func awaitLifecycleFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("file did not appear: %s", path)
}

func TestLifecycleApplicationStopCommand(t *testing.T) {
	posixLifecycle(t)
	dir := t.TempDir()
	p := NewProcess(Program{Name: "application-stop", Dir: dir, Environ: []string{"APP_STOP_TOKEN=correct"}, Command: "echo ready > ready; while test ! -f stopped; do sleep 0.02; done; echo graceful > outcome", StopCommand: `test "$APP_STOP_TOKEN" = correct && touch stopped`, StopTimeout: 2})
	defer p.Close()
	p.startCommand()
	awaitLifecycleFile(t, filepath.Join(dir, "ready"))
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	outcome, err := os.ReadFile(filepath.Join(dir, "outcome"))
	if err != nil || strings.TrimSpace(string(outcome)) != "graceful" {
		t.Fatalf("application was not stopped gracefully: %q %v", outcome, err)
	}
	if p.State() != Stopped || p.PID() != 0 {
		t.Fatal("main container remains")
	}
}

func TestLifecycleStopCommandDeadlineCleansBothContainers(t *testing.T) {
	posixLifecycle(t)
	var mu sync.Mutex
	registered, released := map[int]bool{}, map[int]bool{}
	managedcmd.SetOwnershipHooks(managedcmd.OwnershipHooks{Register: func(o managedcmd.Ownership) error { mu.Lock(); registered[o.PID] = true; mu.Unlock(); return nil }, Released: func(o managedcmd.Ownership) { mu.Lock(); released[o.PID] = true; mu.Unlock() }})
	defer managedcmd.SetOwnershipHooks(managedcmd.OwnershipHooks{})
	dir := t.TempDir()
	p := NewProcess(Program{Name: "stop-command-deadline", Dir: dir, Command: "trap '' TERM; echo ready > ready; while :; do sleep 1; done", StopCommand: "echo helper > helper; trap '' TERM; sleep 60", StopTimeout: 1})
	defer p.Close()
	p.startCommand()
	awaitLifecycleFile(t, filepath.Join(dir, "ready"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	if elapsed < 900*time.Millisecond || elapsed > 4500*time.Millisecond {
		t.Fatalf("stop did not share one grace deadline: %s", elapsed)
	}
	if _, err := os.Stat(filepath.Join(dir, "helper")); err != nil {
		t.Fatal("stop command never ran")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(registered) != 2 || len(released) != 2 {
		t.Fatalf("main and helper ownership not cleared: registered=%v released=%v", registered, released)
	}
}

func TestLifecycleFailedStopCommandStillCleansMain(t *testing.T) {
	posixLifecycle(t)
	dir := t.TempDir()
	p := NewProcess(Program{Name: "failed-stop-command", Dir: dir, Command: "trap '' TERM; echo ready > ready; while :; do sleep 1; done", StopCommand: "exit 9", StopTimeout: 2})
	defer p.Close()
	p.startCommand()
	awaitLifecycleFile(t, filepath.Join(dir, "ready"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if p.State() != Stopped || p.PID() != 0 {
		t.Fatal("failed application stop left main container")
	}
}

func TestLifecycleConfigurationBoundsAndStopCommandContract(t *testing.T) {
	var pg Program
	if err := yaml.Unmarshal([]byte("name: compatibility\ncommand: echo start\nstop_command: echo stop\n"), &pg); err != nil {
		t.Fatal(err)
	}
	if pg.StopCommand != "echo stop" {
		t.Fatal("stop_command YAML field lost")
	}
	data, err := json.Marshal(pg)
	if err != nil || !strings.Contains(string(data), `"stopCommand":"echo stop"`) {
		t.Fatalf("stopCommand JSON field lost: %s %v", data, err)
	}
	if err := pg.Check(); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []Program{
		{StartRetries: -1}, {StartRetries: maxProgramRetries + 1}, {StartSeconds: -1}, {StartSeconds: maxProgramSeconds + 1},
		{StopTimeout: -1}, {StopTimeout: int(^uint(0) >> 1)}, {WebHook: WebHook{Timeout: -1}}, {WebHook: WebHook{Timeout: maxProgramSeconds + 1}},
	} {
		invalid.Name = "invalid"
		invalid.Command = "echo start"
		if err := invalid.Check(); err == nil {
			t.Fatalf("invalid configuration accepted: %+v", invalid)
		}
	}
	p := NewProcess(Program{Name: "absolute-directory", Command: "echo start", Dir: "."})
	defer p.Close()
	cmd, err := p.buildCommand()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cmd.Dir) {
		t.Fatalf("directory is relative: %q", cmd.Dir)
	}
	p.closeOutput()
	unsafe := &Process{Program: Program{StopTimeout: int(^uint(0) >> 1)}}
	if unsafe.stopGrace() != maxProgramSeconds*time.Second {
		t.Fatal("duration conversion was not bounded")
	}
}

func TestLifecycleStopAfterLeaderExit(t *testing.T) {
	posixLifecycle(t)
	p := NewProcess(Program{Name: "exited-leader", Command: "(echo hello; sleep 60 &) ; exit 1", StopTimeout: 1})
	defer p.Close()
	p.startCommand()
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if p.PID() != 0 || p.State() != Stopped {
		t.Fatalf("stop incomplete: pid=%d state=%s", p.PID(), p.State())
	}
}

func TestLifecycleRetryCancellationAndSnapshots(t *testing.T) {
	posixLifecycle(t)
	p := NewProcess(Program{Name: "retry-cancel", Command: "exit 3", StartRetries: 5, StopTimeout: 1})
	defer p.Close()
	p.Operate(StartEvent)
	awaitLifecycle(t, p, RetryWait)
	if !p.Desired() {
		t.Fatal("retry lost desired state")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if _, err := json.Marshal(p); err != nil {
					t.Error(err)
				}
				_ = p.Desired()
				_ = p.State()
				_ = p.PID()
			}
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if time.Since(started) > time.Second {
		t.Fatal("retry stop did not cancel timer")
	}
	if p.Desired() || p.State() != Stopped {
		t.Fatal("stop did not clear intent")
	}
	time.Sleep(2100 * time.Millisecond)
	if p.PID() != 0 || p.State() != Stopped {
		t.Fatal("retry restarted after stop")
	}
}
func TestLifecycleRetryBudgetSurvivesSuccessfulStarts(t *testing.T) {
	posixLifecycle(t)
	marker := filepath.Join(t.TempDir(), "starts")
	p := NewProcess(Program{Name: "retry-budget", Command: "echo attempt >> '" + marker + "'; sleep 0.05; exit 2", StartRetries: 1, StopTimeout: 1})
	defer p.Close()
	p.Operate(StartEvent)
	awaitLifecycle(t, p, Fatal)
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), "attempt") != 2 {
		t.Fatalf("budget reset after successful start: %q", b)
	}
	if p.Desired() {
		t.Fatal("fatal retained running intent")
	}
}
func TestLifecycleStopIgnoresBlockedStateConsumer(t *testing.T) {
	posixLifecycle(t)
	p := NewProcess(Program{Name: "blocked-consumer", Command: "sleep 60", StopTimeout: 1})
	blocked := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	p.StateChange = func(_, _ FSMState) { once.Do(func() { close(entered) }); <-blocked }
	defer func() { close(blocked); p.Close() }()
	p.Operate(StartEvent)
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if p.State() != Stopped {
		t.Fatal("blocked callback prevented commit")
	}
}
func TestLifecyclePingChecksOwnerAndStopDeadline(t *testing.T) {
	posixLifecycle(t)
	entered, release := make(chan struct{}), make(chan struct{})
	managedcmd.SetOwnershipHooks(managedcmd.OwnershipHooks{BeforeStart: func() error { close(entered); <-release; return errors.New("test rejected") }})
	defer managedcmd.SetOwnershipHooks(managedcmd.OwnershipHooks{})
	p := NewProcess(Program{Name: "stalled-start", Command: "exit 0", StopTimeout: 1})
	p.Operate(StartEvent)
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	if err := p.Ping(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled owner accepted ping: %v", err)
	}
	cancel()
	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
	if err := p.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled start ignored stop deadline: %v", err)
	}
	cancel()
	close(release)
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
}
