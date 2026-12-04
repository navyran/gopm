package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/axgle/pinyin"
	"github.com/kennygrant/sanitize"
	dingtalk "github.com/lunny/dingtalk_webhook"
	"github.com/navyran/gopm/internal/log"
	"github.com/navyran/gopm/internal/managedcmd"
	"github.com/navyran/gopm/pushover"
)

type FSMState string
type FSMEvent string
type FSMHandler func()
type stateChange struct {
	old, next FSMState
	fn        func(FSMState, FSMState)
}
type FSM struct {
	mu          sync.Mutex
	operation   sync.Mutex
	state       FSMState
	handlers    map[FSMState]map[FSMEvent]FSMHandler
	StateChange func(oldState, newState FSMState)
	changes     chan stateChange
	notifyDone  chan struct{}
	notifyOnce  sync.Once
}

func (f *FSM) AddHandler(state FSMState, event FSMEvent, h FSMHandler) *FSM {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.handlers[state] == nil {
		f.handlers[state] = make(map[FSMEvent]FSMHandler)
	}
	if _, ok := f.handlers[state][event]; ok {
		panic("duplicate FSM handler")
	}
	f.handlers[state][event] = h
	return f
}
func (f *FSM) State() FSMState { f.mu.Lock(); defer f.mu.Unlock(); return f.state }
func (f *FSM) SetState(next FSMState) {
	f.mu.Lock()
	old := f.state
	f.state = next
	fn := f.StateChange
	f.mu.Unlock()
	if old != next && fn != nil {
		select {
		case f.changes <- stateChange{old, next, fn}:
		default:
		}
	}
}
func (f *FSM) Operate(event FSMEvent) FSMState {
	f.operation.Lock()
	defer f.operation.Unlock()
	f.mu.Lock()
	fn := f.handlers[f.state][event]
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
	return f.State()
}
func NewFSM(state FSMState) *FSM {
	f := &FSM{state: state, handlers: make(map[FSMState]map[FSMEvent]FSMHandler), changes: make(chan stateChange, 32), notifyDone: make(chan struct{})}
	go func() {
		for {
			select {
			case <-f.notifyDone:
				return
			case c := <-f.changes:
				c.fn(c.old, c.next)
			}
		}
	}()
	return f
}
func (f *FSM) closeNotifications() { f.notifyOnce.Do(func() { close(f.notifyDone) }) }

var (
	Running      = FSMState("running")
	Stopped      = FSMState("stopped")
	Fatal        = FSMState("fatal")
	RetryWait    = FSMState("retry wait")
	Stopping     = FSMState("stopping")
	StartEvent   = FSMEvent("start")
	StopEvent    = FSMEvent("stop")
	RestartEvent = FSMEvent("restart")
)

type Program struct {
	Name        string   `yaml:"name" json:"name"`
	Command     string   `yaml:"command" json:"command"`
	StopCommand string   `yaml:"stop_command,omitempty" json:"stopCommand,omitempty"`
	Environ     []string `yaml:"environ" json:"environ"`
	Dir         string   `yaml:"directory" json:"directory"`
	StartAuto   bool     `yaml:"start_auto" json:"startAuto"`
	// StartRetries is the number of additional attempts per explicit start;
	// successful starts and long runtimes do not reset the budget.
	StartRetries int `yaml:"start_retries" json:"startRetries"`
	// StartSeconds is retained for compatibility. Quick exits consume the same
	// retry budget, rather than becoming fatal before the first retry.
	StartSeconds     int `yaml:"start_seconds,omitempty" json:"startSeconds"`
	StopTimeout      int `yaml:"stop_timeout,omitempty" json:"stopTimeout"`
	retryCount       int
	User             string        `yaml:"user,omitempty" json:"user"`
	DisplayName      string        `yaml:"display_name,omitempty" json:"displayName,omitempty"`
	Log              LogPolicy     `yaml:"log,omitempty" json:"log,omitempty"`
	NotificationMode string        `yaml:"notification_mode,omitempty" json:"-"`
	Notifications    Notifications `yaml:"notifications,omitempty" json:"-"`
	WebHook          WebHook       `yaml:"webhook,omitempty" json:"-"`
	Jobs             []JobSpec     `yaml:"jobs,omitempty" json:"jobs,omitempty"`
}
type Notifications struct {
	Pushover struct {
		ApiKey string   `yaml:"api_key"`
		Users  []string `yaml:"users"`
	} `yaml:"pushover,omitempty"`
	Dingtalk struct {
		Groups []struct {
			Secret  string   `yaml:"secret"`
			Mobiles []string `yaml:"mobile"`
		} `yaml:"groups"`
	} `yaml:"dingtalk,omitempty"`
}
type WebHook struct {
	Github struct {
		Secret string `yaml:"secret"`
	} `yaml:"github"`
	Command string   `yaml:"command"`
	Timeout int      `yaml:"timeout"`
	Enabled *bool    `yaml:"enabled,omitempty"`
	Events  []string `yaml:"events,omitempty"`
	Key     string   `yaml:"key,omitempty"`
}

func (hook WebHook) isEnabled() bool {
	if hook.Enabled != nil {
		return *hook.Enabled
	}
	return hook.Command != "" && hook.Github.Secret != ""
}

func (hook WebHook) allowsEvent(event string) bool {
	if len(hook.Events) == 0 {
		return hook.Enabled == nil
	}
	for _, allowed := range hook.Events {
		if event == allowed {
			return true
		}
	}
	return false
}

// Timeouts are seconds, capped at 24 hours; retries are capped at 1000.
// These bounds also keep duration conversion safe on 32-bit platforms.
const maxProgramSeconds = 24 * 60 * 60
const maxProgramRetries = 1000

func (p *Program) Check() error {
	if p.Name == "" {
		return errors.New("Program name empty")
	}
	if p.Command == "" {
		return errors.New("Program command empty")
	}
	if p.StartRetries < 0 || p.StartRetries > maxProgramRetries {
		return errors.New("start_retries must be between 0 and 1000")
	}
	for name, seconds := range map[string]int{"start_seconds": p.StartSeconds, "stop_timeout": p.StopTimeout, "webhook.timeout": p.WebHook.Timeout} {
		if seconds < 0 || seconds > maxProgramSeconds {
			return fmt.Errorf("%s must be between 0 and 86400 seconds", name)
		}
	}
	if err := validateLogPolicy(p.Log); err != nil {
		return err
	}
	return checkJobSpecs(p.Jobs)
}
func (p *Program) RunNotification(state FSMState) { p.runNotification(state, runtimeConfigSnapshot()) }
func (p *Program) runNotification(state FSMState, config Configuration) {
	host := config.Server.Name
	if host == "" {
		host, _ = os.Hostname()
	}
	msg := fmt.Sprintf("[%s] %s: %q changed: %q", time.Now().Format("2006-01-02 15:04:05"), host, p.Name, state)
	if state == RetryWait {
		msg += " retryCount:" + strconv.Itoa(p.retryCount)
	}
	noti := config.Notifications
	switch p.NotificationMode {
	case "disabled":
		return
	case "override":
		noti = p.Notifications
	case "":
		if p.Notifications.Pushover.ApiKey != "" || len(p.Notifications.Pushover.Users) > 0 || len(p.Notifications.Dingtalk.Groups) > 0 {
			noti = p.Notifications
		}
	}
	for _, u := range noti.Pushover.Users {
		if noti.Pushover.ApiKey != "" {
			if err := pushover.Notify(pushover.Params{Token: noti.Pushover.ApiKey, User: u, Title: "gopm", Message: msg}); err != nil {
				log.Warn("pushover notification failed")
			}
		}
	}
	for _, group := range noti.Dingtalk.Groups {
		if err := dingtalk.NewWebhook(group.Secret).SendTextMsg(msg, false, group.Mobiles...); err != nil {
			log.Warn("dingtalk notification failed")
		}
	}
}
func IsRoot() bool { u, err := user.Current(); return err == nil && u.Username == "root" }

type processCompletion struct {
	done chan struct{}
	ping chan chan struct{}
	err  error // published by closing done
}

type Process struct {
	*FSM       `json:"-"`
	Program    `json:"program"`
	options    atomic.Pointer[Program]
	cmd        *managedcmd.Command
	stopAux    *managedcmd.Command       // retained on incomplete helper cleanup; blocks admission
	Stdout     *QuickLossBroadcastWriter `json:"-"`
	Stderr     *QuickLossBroadcastWriter `json:"-"`
	Output     *QuickLossBroadcastWriter `json:"-"`
	OutputFile io.WriteCloser            `json:"-"`
	Status     string                    `json:"status"`
	mu         sync.Mutex
	desired    bool
	closed     bool
	cancel     context.CancelFunc
	done       *processCompletion
	lastErr    error
	retryLeft  int
}

func (p *Process) transition(s FSMState) {
	p.mu.Lock()
	p.Status = string(s)
	p.mu.Unlock()
	p.FSM.SetState(s)
}
func (p *Process) MarshalJSON() ([]byte, error) {
	p.mu.Lock()
	status := p.Status
	p.mu.Unlock()
	pg := p.configuredProgram()
	pg.Environ = nil
	pg.Jobs = nil
	return json.Marshal(struct {
		Program Program `json:"program"`
		Status  string  `json:"status"`
	}{pg, status})
}

// configuredProgram contains the current metadata even when the command is unchanged.
func (p *Process) configuredProgram() Program {
	if configured := p.options.Load(); configured != nil {
		return *configured
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Program
}
func (p *Process) Desired() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.desired }
func (p *Process) PID() int {
	p.mu.Lock()
	cmd := p.cmd
	p.mu.Unlock()
	if cmd == nil {
		return 0
	}
	return cmd.PID()
}
func (p *Process) IsRunning() bool {
	s := p.State()
	return s == Running || s == RetryWait || s == Stopping
}
func (p *Process) buildCommand() (*managedcmd.Command, error) {
	if err := p.Program.Check(); err != nil {
		return nil, err
	}
	cmd := managedcmd.CommandString(p.Command)
	logDir := filepath.Join(defaultGopmDir, "log", sanitize.Name(pinyin.Convert(p.Name)))
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return nil, errors.New("create program log directory failed")
	}
	policy := runtimeConfigSnapshot().Log.withOverrides(p.configuredProgram().Log)
	out := newPolicyLog(filepath.Join(logDir, "output.log"), policy)
	p.mu.Lock()
	p.OutputFile = out
	p.mu.Unlock()
	cmd.Stdout = io.MultiWriter(p.Stdout, p.Output, out)
	cmd.Stderr = io.MultiWriter(p.Stderr, p.Output, out)
	cmd.Env = os.Environ()
	if p.User != "" {
		if err := cmd.SetUser(p.User); err != nil {
			return nil, errors.New("configure program user failed")
		}
		u, err := user.Lookup(p.User)
		if err != nil {
			return nil, errors.New("lookup program user failed")
		}
		cmd.Env = append(cmd.Env, "HOME="+u.HomeDir, "USER="+u.Username)
	}
	cmd.Env = append(cmd.Env, p.Environ...)
	env := map[string]string{}
	for _, s := range cmd.Env {
		if i := strings.IndexByte(s, '='); i >= 0 {
			env[s[:i]] = s[i+1:]
		}
	}
	cmd.Dir = os.Expand(p.Dir, func(k string) string { return env[k] })
	if strings.HasPrefix(cmd.Dir, "~") {
		cmd.Dir = env["HOME"] + cmd.Dir[1:]
	}
	absoluteDir, err := filepath.Abs(cmd.Dir)
	if err != nil {
		return nil, errors.New("resolve program directory failed")
	}
	cmd.Dir = absoluteDir
	return cmd, nil
}

// Clamp before conversion even for callers that bypass Program.Check.
func (p *Process) stopGrace() time.Duration {
	seconds := p.StopTimeout
	if seconds <= 0 {
		seconds = 3
	}
	if seconds > maxProgramSeconds {
		seconds = maxProgramSeconds
	}
	return time.Duration(seconds) * time.Second
}

type stopCommandResult struct{ runErr, cleanupErr error }

// stopOwned shares one grace deadline between the application stop command and
// the main process. Both containers are killed/verified concurrently at expiry.
func (p *Process) stopOwned(main *managedcmd.Command) error {
	grace := p.stopGrace()
	if p.StopCommand == "" {
		return main.Stop(grace)
	}
	deadline := time.Now().Add(grace)
	aux := managedcmd.CommandString(p.StopCommand)
	aux.Dir = main.Dir
	aux.Env = append([]string(nil), main.Env...)
	aux.Stdout = main.Stdout
	aux.Stderr = main.Stderr
	if p.User != "" {
		if err := aux.SetUser(p.User); err != nil {
			log.Warn("configure stop command user failed")
			return main.Stop(0)
		}
	}
	p.mu.Lock()
	p.stopAux = aux
	p.mu.Unlock()
	helperDone := make(chan stopCommandResult, 1)
	mainDone := make(chan error, 1)
	beginMain := make(chan time.Duration, 1)
	go func() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		var remaining time.Duration
		select {
		case remaining = <-beginMain:
		case <-timer.C:
		}
		if remaining > 0 {
			waited := make(chan error, 1)
			go func() { waited <- main.Wait() }()
			timer := time.NewTimer(remaining)
			select {
			case <-waited:
			case <-timer.C:
			}
			timer.Stop()
		}
		mainDone <- main.Stop(0)
	}()
	go func() {
		result := stopCommandResult{runErr: aux.Start()}
		if result.runErr == nil {
			waited := make(chan error, 1)
			go func() { waited <- aux.Wait() }()
			timer := time.NewTimer(time.Until(deadline))
			select {
			case result.runErr = <-waited:
			case <-timer.C:
				result.runErr = context.DeadlineExceeded
			}
			timer.Stop()
			result.cleanupErr = aux.Stop(0)
		}
		helperDone <- result
	}()
	// managedcmd has a separate three-second kill verification bound. Do not
	// report success if a start hook or either cleanup exceeds that bound.
	limit := time.NewTimer(time.Until(deadline) + 3250*time.Millisecond)
	defer limit.Stop()
	var mainErr, helperErr error
	for mainDone != nil || helperDone != nil {
		select {
		case result := <-helperDone:
			helperDone = nil
			helperErr = result.cleanupErr
			if result.runErr != nil {
				log.Warn("application stop command failed; forcing main container cleanup")
			}
			remaining := time.Until(deadline)
			if remaining < 0 || result.runErr != nil || helperErr != nil {
				remaining = 0
			}
			beginMain <- remaining
			if helperErr == nil {
				p.mu.Lock()
				p.stopAux = nil
				p.mu.Unlock()
			}
		case mainErr = <-mainDone:
			mainDone = nil
		case <-limit.C:
			return errors.New("process: stop command or container cleanup exceeded deadline")
		}
	}
	return errors.Join(mainErr, helperErr)
}

func (p *Process) closeOutput() {
	p.mu.Lock()
	out := p.OutputFile
	p.OutputFile = nil
	p.mu.Unlock()
	if out != nil {
		out.Close()
	}
}
func (p *Process) startCommand() {
	p.mu.Lock()
	if p.closed || p.done != nil || p.cmd != nil || p.stopAux != nil {
		p.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := &processCompletion{done: make(chan struct{}), ping: make(chan chan struct{})}
	p.cancel = cancel
	p.done = done
	p.desired = true
	p.retryLeft = p.StartRetries
	p.lastErr = nil
	p.Status = string(Running)
	p.FSM.SetState(Running)
	p.mu.Unlock()
	go p.run(ctx, done)
}
func (p *Process) run(ctx context.Context, done *processCompletion) {
	var finalErr error
	defer func() {
		p.closeOutput()
		p.mu.Lock()
		p.desired = false
		p.lastErr = finalErr
		p.cancel = nil
		p.done = nil
		// Close under the same lock as admission: a new run cannot overtake this completion.
		done.err = finalErr
		close(done.done)
		p.mu.Unlock()
	}()
	for {
		if ctx.Err() != nil {
			p.transition(Stopped)
			return
		}
		cmd, err := p.buildCommand()
		if err == nil {
			p.mu.Lock()
			p.cmd = cmd
			p.mu.Unlock()
			err = cmd.Start()
			if err != nil {
				// Process errors may include paths or command arguments from the configuration.
				var code syscall.Errno
				if errors.As(err, &code) {
					log.Warnf("program %q could not start (OS error %d)", p.Name, code)
				} else {
					log.Warnf("program %q could not start; command launch or ownership registration failed", p.Name)
				}
			}
		} else {
			log.Warnf("program %q could not start: %s", p.Name, err)
		}
		if err == nil {
			p.transition(Running)
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
		waitExit:
			for {
				select {
				case ack := <-done.ping:
					close(ack)
				case <-ctx.Done():
					p.transition(Stopping)
					finalErr = p.stopOwned(cmd)
					if finalErr != nil {
						p.transition(Fatal)
					} else {
						p.mu.Lock()
						p.cmd = nil
						p.mu.Unlock()
						p.transition(Stopped)
					}
					return
				case err := <-exited:
					var exit *exec.ExitError
					if errors.As(err, &exit) && ctx.Err() == nil {
						log.Warnf("program %q exited with code %d; see its output log", p.Name, exit.ExitCode())
					}
					// The shell may have exited while descendants still own the group.
					if cleanupErr := cmd.Stop(0); cleanupErr != nil {
						finalErr = cleanupErr
						p.transition(Fatal)
						return
					}
					break waitExit
				}
			}
		}
		p.mu.Lock()
		p.cmd = nil
		p.mu.Unlock()
		p.closeOutput()
		if ctx.Err() != nil {
			p.transition(Stopped)
			return
		}
		p.mu.Lock()
		retry := p.retryLeft > 0
		if retry {
			p.retryLeft--
			p.Program.retryCount++
		}
		p.mu.Unlock()
		if !retry {
			p.transition(Fatal)
			return
		}
		p.transition(RetryWait)
		timer := time.NewTimer(2 * time.Second)
	retryDelay:
		for {
			select {
			case ack := <-done.ping:
				close(ack)
			case <-ctx.Done():
				timer.Stop()
				p.transition(Stopped)
				return
			case <-timer.C:
				break retryDelay
			}
		}
	}
}
func (p *Process) Stop(ctx context.Context) error {
	p.mu.Lock()
	p.desired = false
	cancel, done := p.cancel, p.done
	prior := p.lastErr
	if done == nil {
		if prior == nil {
			p.Status = string(Stopped)
			p.FSM.SetState(Stopped)
		}
		p.mu.Unlock()
		return prior
	}
	p.mu.Unlock()
	cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done.done:
		return done.err
	}
}

// Ping checks that the lifecycle owner can service a control message. A stalled
// start hook, platform stop, or owner loop therefore fails the caller's deadline.
func (p *Process) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	run := p.done
	residual := p.cmd != nil || p.stopAux != nil
	p.mu.Unlock()
	if run == nil {
		if residual {
			return errors.New("process: uncleared owned container")
		}
		return nil
	}
	ack := make(chan struct{})
	select {
	case run.ping <- ack:
	case <-run.done:
		return run.err
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ack:
		return nil
	case <-run.done:
		return run.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Process) stopCommand() {
	ctx, cancel := context.WithTimeout(context.Background(), p.stopGrace()+4*time.Second)
	defer cancel()
	_ = p.Stop(ctx)
}
func (p *Process) Operate(event FSMEvent) FSMState {
	switch event {
	case StartEvent:
		p.startCommand()
	case StopEvent:
		p.stopCommand()
	case RestartEvent:
		ctx, cancel := context.WithTimeout(context.Background(), p.stopGrace()+4*time.Second)
		err := p.Stop(ctx)
		cancel()
		if err == nil {
			p.startCommand()
		}
	}
	return p.State()
}
func (p *Process) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), p.stopGrace()+4*time.Second)
	defer cancel()
	if err := p.Stop(ctx); err != nil {
		return err
	}
	p.closeNotifications()
	p.Stdout.Close()
	p.Stderr.Close()
	p.Output.Close()
	return nil
}
func NewProcess(pg Program) *Process {
	if pg.StartSeconds == 0 {
		pg.StartSeconds = 3
	}
	if pg.StopTimeout == 0 {
		pg.StopTimeout = 3
	}
	p := &Process{FSM: NewFSM(Stopped), Program: pg, Status: string(Stopped), Output: NewQuickLossBroadcastWriter(24 * 1024), Stdout: NewQuickLossBroadcastWriter(24 * 1024), Stderr: NewQuickLossBroadcastWriter(24 * 1024)}
	p.options.Store(&pg)
	p.StateChange = func(_, next FSMState) {
		snapshot := p.configuredProgram()
		p.mu.Lock()
		snapshot.retryCount = p.Program.retryCount
		p.mu.Unlock()
		snapshot.RunNotification(next)
	}
	return p
}
