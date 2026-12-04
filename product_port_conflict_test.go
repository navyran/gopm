package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/navyran/gopm/internal/guardian"
)

const portConflictFixtureRoot = "GOPM_TEST_PORT_CONFLICT_ROOT"

func init() {
	root := os.Getenv(portConflictFixtureRoot)
	if root != "" && len(os.Args) == 2 && os.Args[1] == "--gopm-test-recovery-job" {
		os.Exit(0)
	}
	if root != "" && len(os.Args) >= 5 && os.Args[1] == "--conf" &&
		os.Args[2] == filepath.Join(root, "config.yml") && os.Args[3] == "start-server" && os.Args[4] == "-f" {
		// Run the actual worker CLI, with a lifetime bound in case fixture cleanup fails.
		defaultGopmDir = root
		time.AfterFunc(30*time.Second, func() { os.Exit(2) })
		main()
		os.Exit(0)
	}
}

func TestProductStartupKeepsManagementAvailable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ledger    string
		snapshot  string
		resume    bool
		wantLog   string
		wantChild bool
	}{
		{name: "dirty guardian", ledger: `{"dirty":true,"generation":5,"owners":[{"PID":987654,"JobHandle":284}]}`, snapshot: `{"version":1,"desired":{"healthy":true}}`, wantLog: "unclean previous exit"},
		{name: "stale runtime snapshot", snapshot: `{"version":1,"configHash":"stale","desired":{"healthy":true}}`, resume: true, wantLog: "runtime intent does not match current program configuration"},
		{name: "failed child", wantLog: `program "broken" could not start`, wantChild: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			config := filepath.Join(root, "config.yml")
			ledger := config + ".guardian.json"
			snapshot := filepath.Join(root, "runtime.json")
			marker := filepath.Join(root, "startup.marker")
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			conf := defaultConfiguration()
			conf.Server.Addr = listener.Addr().String()
			listener.Close()
			conf.Server.HttpAuth.Enabled = true
			conf.Server.HttpAuth.Compatibility = true
			conf.Server.HttpAuth.User, conf.Server.HttpAuth.Password = "fixture", "test-startup-fixture-password"
			if err := writeInstanceConfig(config, conf); err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			healthy := Program{Name: "healthy", Command: "echo running > startup.marker", Dir: root, StartAuto: true, StopTimeout: 1}
			if tc.ledger != "" {
				if runtime.GOOS == "windows" {
					healthy.Command += " && ping.exe -t 127.0.0.1 >nul"
				} else {
					healthy.Command += " && exec sleep 60"
				}
				healthy.Jobs = []JobSpec{{ID: "check", Enabled: true, Executable: exe, Args: []string{"--gopm-test-recovery-job"}}}
			}
			if err := (&Supervisor{ConfigDir: root}).savePrograms([]Program{
				{Name: "broken", Command: "echo unexpected", Dir: filepath.Join(root, "missing"), StartAuto: true},
				healthy,
			}); err != nil {
				t.Fatal(err)
			}
			for path, value := range map[string]string{ledger: tc.ledger, snapshot: tc.snapshot} {
				if value != "" {
					if err := os.WriteFile(path, []byte(value), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			logfile, err := os.Create(filepath.Join(root, "startup.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer logfile.Close()
			args := []string{"--conf", config, "start-server", "-f"}
			if tc.resume {
				args = append(args, "--resume")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, args...)
			cmd.Env = append(os.Environ(), portConflictFixtureRoot+"="+root)
			cmd.Stdout, cmd.Stderr = logfile, logfile
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var exitErr error
			go func() { exitErr = cmd.Wait(); close(done) }()
			defer func() {
				cancel()
				<-done
				if t.Failed() {
					log, _ := os.ReadFile(logfile.Name())
					t.Logf("startup log:\n%s", log)
				}
			}()
			client := &http.Client{Timeout: 3 * time.Second}
			defer client.CloseIdleConnections()
			call := func(method, path, input string) (int, string) {
				req, _ := http.NewRequestWithContext(ctx, method, "http://"+conf.Server.Addr+path, strings.NewReader(input))
				req.SetBasicAuth(conf.Server.HttpAuth.User, conf.Server.HttpAuth.Password)
				req.Header.Set("Content-Type", "application/json")
				res, err := client.Do(req)
				if err != nil {
					return 0, ""
				}
				defer res.Body.Close()
				body, _ := io.ReadAll(res.Body)
				return res.StatusCode, string(body)
			}
			waitFor := func(label string, check func() bool) {
				for !check() {
					select {
					case <-done:
						t.Fatalf("gopm exited while waiting for %s: %v", label, exitErr)
					case <-ctx.Done():
						t.Fatalf("timed out waiting for %s", label)
					case <-time.After(25 * time.Millisecond):
					}
				}
			}
			waitFor("management page and startup outcome", func() bool {
				status, _ := call("GET", "/manage", "")
				log, _ := os.ReadFile(logfile.Name())
				_, childErr := os.Stat(marker)
				return status == http.StatusOK && bytes.Contains(log, []byte(tc.wantLog)) && (!tc.wantChild || childErr == nil)
			})
			if !tc.wantChild {
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("an unsafe startup launched a program: %v", err)
				}
			}
			if tc.ledger != "" {
				if status, body := call("POST", "/api/programs/healthy/start", ""); status != http.StatusOK || !strings.Contains(body, `"status":0`) {
					t.Fatalf("manual start failed: HTTP %d %s", status, body)
				}
				waitFor("manually started program", func() bool {
					_, err := os.Stat(marker)
					return err == nil
				})
				status, body := call("POST", "/api/v1/apps/healthy/jobs", `{"presetId":"check"}`)
				var job appExecution
				if status != http.StatusAccepted || json.Unmarshal([]byte(body), &job) != nil || job.ID == "" {
					t.Fatalf("job submission failed: HTTP %d %s", status, body)
				}
				jobPath := "/api/v1/jobs/" + job.ID
				waitFor("registered job completion", func() bool {
					status, body := call("GET", jobPath, "")
					if status != http.StatusOK || json.Unmarshal([]byte(body), &job) != nil || job.FinishedAt == nil {
						return false
					}
					if job.Status != "succeeded" || job.ExitCode == nil || *job.ExitCode != 0 {
						t.Fatalf("job failed: %s", body)
					}
					return true
				})
				if status, body := call("POST", "/api/programs/healthy/stop", ""); status != http.StatusOK || !strings.Contains(body, `"status":0`) {
					t.Fatalf("manual stop failed: HTTP %d %s", status, body)
				}
			}
			if status, body := call("POST", "/api/shutdown", ""); status != http.StatusOK || !strings.Contains(body, `"status":0`) {
				t.Fatalf("shutdown failed: HTTP %d %s", status, body)
			}
			select {
			case <-done:
				if exitErr != nil {
					t.Fatal(exitErr)
				}
			case <-ctx.Done():
				t.Fatal("gopm did not shut down")
			}
			if tc.snapshot != "" {
				if data, err := os.ReadFile(snapshot); err != nil || string(data) != tc.snapshot {
					t.Errorf("original runtime snapshot changed: %v", err)
				}
			}
			if tc.ledger != "" {
				data, err := os.ReadFile(ledger)
				if err != nil {
					t.Fatal(err)
				}
				var state guardian.State
				if err := json.Unmarshal(data, &state); err != nil {
					t.Fatal(err)
				}
				if !state.Dirty || state.ActiveDirty || state.Generation != 6 || len(state.Owners) != 0 || len(state.Unverified) != 1 {
					t.Fatalf("unexpected guardian state after clean shutdown: %+v", state)
				}
				previous := state.Unverified[0]
				if previous.Generation != 5 || len(previous.Owners) != 1 || previous.Owners[0].PID != 987654 || previous.Owners[0].JobHandle != 284 {
					t.Errorf("previous ownership changed: %+v", previous)
				}
			}
		})
	}
}

func TestProductGuardianOccupiedPort(t *testing.T) {
	root := t.TempDir()
	t.Setenv(portConflictFixtureRoot, root)
	occupied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer occupied.Close()
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	hasStatus := func(path string, want int) bool {
		response, err := client.Get(occupied.URL + path)
		if err != nil {
			return false
		}
		defer response.Body.Close()
		return response.StatusCode == want
	}

	config := filepath.Join(root, "config.yml")
	conf := defaultConfiguration()
	conf.Server.Addr = occupied.Listener.Addr().String()
	if err := writeInstanceConfig(config, conf); err != nil {
		t.Fatal(err)
	}
	if err := (&Supervisor{ConfigDir: root}).savePrograms([]Program{{
		Name: "fixture", Command: "echo running > startup.marker", Dir: root, StartAuto: true,
	}}); err != nil {
		t.Fatal(err)
	}
	readLedger := func() guardian.State {
		t.Helper()
		data, err := os.ReadFile(config + ".guardian.json")
		if err != nil {
			t.Fatal(err)
		}
		var ledger guardian.State
		if err := json.Unmarshal(data, &ledger); err != nil {
			t.Fatal(err)
		}
		return ledger
	}

	policy := guardian.DefaultPolicy()
	policy.Backoff = 100 * time.Millisecond
	policy.MaxRestarts = 1
	policy.Window = 10 * time.Second
	blocked, stopBlocked := context.WithTimeout(t.Context(), 15*time.Second)
	defer stopBlocked()
	err := guardian.Run(blocked, config, policy)
	if err == nil || err.Error() != "guardian: restart budget exhausted" {
		t.Fatalf("occupied startup returned %v, want exhausted restart budget", err)
	}
	ledger := readLedger()
	if ledger.Generation != 2 || ledger.Dirty || len(ledger.Owners) != 0 || len(ledger.Restarts) != 1 {
		t.Fatalf("occupied startup did not finish with one clean retry: %+v", ledger)
	}
	err = guardian.Run(blocked, config, policy)
	stopBlocked()
	if err == nil || err.Error() != "guardian: persistent restart budget exhausted" {
		t.Fatalf("relaunch returned %v while the previous restart was still in budget", err)
	}
	for _, name := range []string{"startup.marker", "runtime.json"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("occupied port reached program autostart (%s: %v)", name, err)
		}
	}
	if !hasStatus("/", http.StatusNoContent) {
		t.Fatal("the listener that owns the port stopped responding")
	}
	// Allow the persisted budget to expire naturally before starting again.
	waitForBudget := time.NewTimer(time.Until(ledger.Restarts[0].Add(policy.Window)) + 10*time.Millisecond)
	defer waitForBudget.Stop()
	select {
	case <-waitForBudget.C:
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}
	occupied.Close()

	recovered, stopRecovered := context.WithTimeout(t.Context(), 15*time.Second)
	done := make(chan struct{})
	var recoveryErr error
	go func() {
		recoveryErr = guardian.Run(recovered, config, policy)
		close(done)
	}()
	t.Cleanup(func() {
		stopRecovered()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("guardian did not exit during fixture cleanup")
		}
	})
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(filepath.Join(root, "startup.marker"))
		if err == nil && strings.TrimSpace(string(data)) == "running" && hasStatus("/api/v1/auth/status", http.StatusOK) {
			break
		}
		select {
		case <-done:
			t.Fatalf("guardian exited before startup on the released port: %v", recoveryErr)
		case <-recovered.Done():
			t.Fatalf("port was released but management and autostart did not recover: %v", recovered.Err())
		case <-ticker.C:
		}
	}
	stopRecovered()
	select {
	case <-done:
		if recoveryErr != nil {
			t.Fatal(recoveryErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("guardian did not shut down after successful startup")
	}
	ledger = readLedger()
	if ledger.Generation != 3 || ledger.Dirty || len(ledger.Owners) != 0 {
		t.Fatalf("released port did not support one clean cold start: %+v", ledger)
	}
}
