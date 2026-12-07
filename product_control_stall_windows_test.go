//go:build windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/navyran/gopm/internal/guardian"
	"github.com/navyran/gopm/internal/managedcmd"
	"golang.org/x/sys/windows"
)

const controlStallFixtureRoot = "GOPM_TEST_CONTROL_STALL_ROOT"

// The guardian launches its own executable with the production worker arguments.
// Intercept that invocation only in this test binary and its isolated fixture.
func init() {
	if root := os.Getenv(controlStallFixtureRoot); root != "" && guardian.Enabled() {
		fmt.Fprintln(os.Stderr, serveControlStallWorker(root))
		os.Exit(2)
	}
}

func serveControlStallWorker(root string) error {
	defaultGopmDir = root
	activeConfigPath = filepath.Join(root, "config.yml")
	suv, routes, err := newSupervisorHandler()
	if err != nil {
		return err
	}
	workerInstallGuardianHooks()
	stopProbe, err := workerStartGuardian(suv.controlProbe)
	if err != nil {
		return err
	}
	defer stopProbe()
	if err := suv.AutoStartPrograms(); err != nil {
		return err
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	handler := http.NewServeMux()
	if guardian.Generation() == 1 {
		var stall sync.Once
		handler.HandleFunc("POST /test/stall", func(w http.ResponseWriter, r *http.Request) {
			stall.Do(suv.opMu.Lock) // Only guardian termination releases this fixture's control path.
			w.WriteHeader(http.StatusNoContent)
		})
	}
	handler.Handle("/", routes)
	urlFile := filepath.Join(root, fmt.Sprintf("worker-%d.url", guardian.Generation()))
	if err := atomicSave(urlFile, []byte("http://"+listener.Addr().String())); err != nil {
		return err
	}
	return (&http.Server{Handler: handler, ReadHeaderTimeout: 2 * time.Second}).Serve(listener)
}

func TestWindowsGuardianRecoversStalledControlLock(t *testing.T) {
	if root := os.Getenv(controlStallFixtureRoot); root != "" {
		exerciseStalledControlLock(t, root)
		return
	}

	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The outer Job contains the guardian, both generations, and their workload.
	cmd := managedcmd.CommandArgv(exe, "-test.run=^TestWindowsGuardianRecoversStalledControlLock$")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), controlStallFixtureRoot+"="+root)
	var testJob windows.Handle
	cmd.Hooks.Register = func(owner managedcmd.Ownership) error {
		testJob = windows.Handle(owner.JobHandle)
		return nil
	}
	logFile, err := os.Create(filepath.Join(root, "fixture.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = logFile.Close()
		if t.Failed() {
			log, _ := os.ReadFile(logFile.Name())
			t.Logf("fixture log:\n%s", log)
		}
	})
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cmd.Stop(0); err != nil {
			t.Errorf("clean up outer Job: %v", err)
		}
	})
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("guardian fixture did not exit")
	}

	// Check the Job before the cleanup fallback can terminate any leftovers.
	var accounting struct {
		Times                             [4]int64
		Faults, Total, Active, Terminated uint32
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := windows.QueryInformationJobObject(testJob, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if accounting.Active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("outer Job has %d remaining fixture processes", accounting.Active)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func exerciseStalledControlLock(t *testing.T, root string) {
	config := filepath.Join(root, "config.yml")
	// StartAuto is false so the second generation needs the persisted intent.
	if err := (&Supervisor{ConfigDir: root}).savePrograms([]Program{{
		Name: "fixture", Command: "ping.exe -n 120 127.0.0.1 >nul", Dir: root,
	}}); err != nil {
		t.Fatal(err)
	}
	policy := guardian.DefaultPolicy()
	policy.StartupGrace = 5 * time.Second
	policy.Interval = time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- guardian.Run(ctx, config, policy) }()

	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	request := func(method, url string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, url, nil)
		if err != nil {
			return nil, err
		}
		return client.Do(req)
	}
	check := func(method, url string, status int) {
		t.Helper()
		resp, err := request(method, url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("%s %s: HTTP %d, want %d", method, url, resp.StatusCode, status)
		}
	}
	await := func(label string, ready func() bool) {
		t.Helper()
		ticker := time.NewTicker(30 * time.Millisecond)
		defer ticker.Stop()
		for !ready() {
			select {
			case err := <-done:
				t.Fatalf("guardian exited while waiting for %s: %v", label, err)
			case <-ctx.Done():
				t.Fatalf("waiting for %s: %v", label, ctx.Err())
			case <-ticker.C:
			}
		}
	}
	workerURL := func(generation int) string {
		var base string
		await(fmt.Sprintf("worker %d HTTP endpoint", generation), func() bool {
			data, err := os.ReadFile(filepath.Join(root, fmt.Sprintf("worker-%d.url", generation)))
			base = string(data)
			return err == nil && len(data) > 0
		})
		return base
	}
	waitForRunning := func(base string, generation uint64) (int, int) {
		var workerPID, programPID int
		await(fmt.Sprintf("worker %d and its workload", generation), func() bool {
			resp, err := request(http.MethodGet, base+"/api/diagnostics")
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			var details struct {
				Generation uint64
				WorkerPID  int
				Programs   []struct {
					Name    string
					PID     int
					Desired bool
				}
			}
			if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&details) != nil || details.Generation != generation || details.WorkerPID <= 0 {
				return false
			}
			for _, program := range details.Programs {
				if program.Name == "fixture" && program.PID > 0 && program.Desired {
					workerPID, programPID = details.WorkerPID, program.PID
					return true
				}
			}
			return false
		})
		return workerPID, programPID
	}

	first := workerURL(1)
	check(http.MethodPost, first+"/api/programs/fixture/start", http.StatusOK)
	workerPID, programPID := waitForRunning(first, 1)
	openProcess := func(pid int) windows.Handle {
		t.Helper()
		process, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = windows.CloseHandle(process) })
		state, err := windows.WaitForSingleObject(process, 0)
		if err != nil || state != uint32(windows.WAIT_TIMEOUT) {
			t.Fatalf("fixture PID %d is not active: state %d, error %v", pid, state, err)
		}
		return process
	}
	oldProcesses := []windows.Handle{openProcess(workerPID), openProcess(programPID)}

	check(http.MethodPost, first+"/test/stall", http.StatusNoContent)
	check(http.MethodGet, first+"/api/status", http.StatusOK)
	second := workerURL(2)
	newWorkerPID, _ := waitForRunning(second, 2)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(openProcess(newWorkerPID), &created, &exited, &kernel, &user); err != nil {
		t.Fatal(err)
	}
	newWorkerStart := created.Nanoseconds()
	for _, process := range oldProcesses {
		state, err := windows.WaitForSingleObject(process, 0)
		if err != nil || state != windows.WAIT_OBJECT_0 {
			t.Fatalf("previous generation still active after recovery: state %d, error %v", state, err)
		}
		if err := windows.GetProcessTimes(process, &created, &exited, &kernel, &user); err != nil {
			t.Fatal(err)
		}
		if exited.Nanoseconds() > newWorkerStart {
			t.Fatal("previous generation exited after the replacement worker started")
		}
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(oldProcesses[0], &exitCode); err != nil || exitCode != 1 {
		t.Fatalf("guardian did not terminate the stalled worker: exit code %d, error %v", exitCode, err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("guardian did not shut down after recovery")
	}
	data, err := os.ReadFile(config + ".guardian.json")
	if err != nil {
		t.Fatal(err)
	}
	var ledger guardian.State
	if err := json.Unmarshal(data, &ledger); err != nil {
		t.Fatal(err)
	}
	if ledger.Generation != 2 || ledger.Dirty || len(ledger.Owners) != 0 || len(ledger.Restarts) != 1 {
		t.Fatalf("unexpected final guardian ledger: %+v", ledger)
	}
}
