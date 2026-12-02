package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/navyran/gopm/internal/guardian"
)

const portConflictFixtureRoot = "GOPM_TEST_PORT_CONFLICT_ROOT"

func init() {
	root := os.Getenv(portConflictFixtureRoot)
	if root != "" && guardian.Enabled() && len(os.Args) == 5 && os.Args[1] == "--conf" &&
		os.Args[2] == filepath.Join(root, "config.yml") && os.Args[3] == "start-server" && os.Args[4] == "-f" {
		// Run the actual worker CLI, with a lifetime bound in case fixture cleanup fails.
		defaultGopmDir = root
		time.AfterFunc(30*time.Second, func() { os.Exit(2) })
		main()
		os.Exit(2)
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
