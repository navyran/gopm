//go:build windows

package guardian

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func init() {
	if Enabled() && os.Getenv("GOPM_TEST_MODE") == "cleanup-failure" {
		registerOwnedFixture = registerQueryOnlyFixture
	}
}

func registerQueryOnlyFixture(owner Ownership) error {
	// The guardian duplicates the registered handle with the same rights.
	// TerminateJobObject must fail on this handle, even though the Job is real.
	const jobObjectQuery = 0x0004
	current := windows.CurrentProcess()
	var restricted windows.Handle
	if err := windows.DuplicateHandle(current, windows.Handle(owner.JobHandle), current, &restricted, jobObjectQuery, false, 0); err != nil {
		return err
	}
	defer windows.CloseHandle(restricted)
	owner.JobHandle = uintptr(restricted)
	return Request("/register", owner, "")
}

func TestWindowsHistoricalOwnersBeforeBoot(t *testing.T) {
	boot, ok := systemBootTime()
	if !ok || boot.After(time.Now()) {
		t.Fatalf("could not determine the Windows boot time: %v", boot)
	}
	beforeBoot := boot.Add(-time.Second)
	afterBoot := boot.Add(time.Second)
	if !historicalOwnersGone(UnverifiedGeneration{RecordedAt: &beforeBoot}) {
		t.Fatal("a ledger written immediately before reboot still blocks autostart")
	}
	if historicalOwnersGone(UnverifiedGeneration{RecordedAt: &afterBoot}) || historicalOwnersGone(UnverifiedGeneration{}) {
		t.Fatal("a current or unknown boot was accepted as evidence that old Jobs are gone")
	}
}

func TestWindowsCleanupFailureBlocksReplacement(t *testing.T) {
	if root := os.Getenv("GOPM_TEST_CLEANUP_ROOT"); root != "" {
		t.Setenv("GOPM_TEST_MODE", "cleanup-failure")
		t.Setenv("GOPM_TEST_GENERATION_DIR", root)
		config := filepath.Join(root, "config.yml")
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if err := Run(ctx, config, testPolicy()); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("guardian returned %v, want Windows to deny Job termination", err)
		}
		return
	}

	// Isolate guardian, worker, and the owned process in a test Job. The
	// guardian's process exit closes its restricted handle. The parent keeps
	// an independent full-access Job for checking and cleaning up the tree.
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestWindowsCleanupFailureBlocksReplacement$")
	cmd.Env = append(os.Environ(), "GOPM_TEST_CLEANUP_ROOT="+root)
	cmd.WaitDelay = 2 * time.Second
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	fixture, err := startWorker(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer closeOwner(fixture)
		if empty, err := emptyOwner(fixture); err == nil && empty {
			return
		}
		if err := killOwner(fixture); err != nil {
			t.Errorf("terminate test Job: %v", err)
			return
		}
		if err := waitForTestJobExit(fixture); err != nil {
			t.Errorf("clean up test Job: %v", err)
		}
	})
	if err := resumeWorker(cmd, fixture); err != nil {
		_ = killOwner(fixture)
		_ = cmd.Wait()
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("guardian test process: %v\n%s", err, output.Bytes())
	}

	if err := waitForTestJobExit(fixture); err != nil {
		t.Fatalf("guardian did not clear its test process tree: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "config.yml.guardian.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ledger State
	if err := json.Unmarshal(data, &ledger); err != nil {
		t.Fatal(err)
	}
	if !ledger.Dirty || ledger.Generation != 1 || ledger.OperationID != "test-operation" || len(ledger.Restarts) != 0 || len(ledger.Owners) != 2 {
		t.Fatalf("cleanup failure did not preserve the first generation and its ownership records: %+v", ledger)
	}
	markers, err := filepath.Glob(filepath.Join(root, "worker-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(markers) != 1 || filepath.Base(markers[0]) != "worker-1" {
		t.Fatalf("worker starts = %v, want only generation 1", markers)
	}
}

func waitForTestJobExit(fixture Ownership) error {
	deadline := time.Now().Add(3 * time.Second)
	for {
		empty, err := emptyOwner(fixture)
		if err != nil || empty {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("test Job still has active processes")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
