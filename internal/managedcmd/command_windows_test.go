//go:build windows

package managedcmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsJobAssignmentFailureNeverRunsUserCode(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	c := CommandString(`echo ran>"` + marker + `"`)
	c.Hooks = OwnershipHooks{Register: func(Ownership) error {
		t.Error("registration ran after Job assignment failed")
		return errors.New("unexpected registration")
	}}
	var assignmentErr error
	c.platform.assignJob = func(job, process windows.Handle) error {
		// A query-only handle cannot assign processes. Keep the original Job
		// handle available to the real cleanup path.
		const jobObjectQuery = 0x0004
		current := windows.CurrentProcess()
		var queryHandle windows.Handle
		if err := windows.DuplicateHandle(current, job, current, &queryHandle, jobObjectQuery, false, 0); err != nil {
			return err
		}
		defer windows.CloseHandle(queryHandle)
		assignmentErr = windows.AssignProcessToJobObject(queryHandle, process)
		return assignmentErr
	}
	startErr := c.Start()
	t.Cleanup(func() {
		if startErr == nil {
			if err := c.Stop(0); err != nil {
				t.Errorf("clean up Job: %v", err)
			}
		} else if c.Process != nil && c.ProcessState == nil {
			// A failed assignment may leave no recorded owner for Stop to use.
			if err := c.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("clean up suspended fixture process: %v", err)
			}
			_ = c.Process.Release()
		}
	})
	if !errors.Is(assignmentErr, windows.ERROR_ACCESS_DENIED) || !errors.Is(startErr, assignmentErr) {
		t.Fatalf("expected Windows to deny Job assignment: assignment=%v start=%v", assignmentErr, startErr)
	}
	if err := c.Wait(); !errors.Is(err, assignmentErr) {
		t.Errorf("Wait returned %v, want assignment error %v", err, assignmentErr)
	}
	if c.ProcessState == nil || !c.ProcessState.Exited() || c.ProcessState.ExitCode() != 1 {
		t.Errorf("suspended process was not terminated and reaped: %v", c.ProcessState)
	}
	if c.platform.job != 0 || c.owner != (Ownership{}) || c.PID() != 0 {
		t.Error("failed assignment retained Job or process ownership")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("suspended user code executed: %v", err)
	}
}

func TestWindowsRegistrationFailureNeverRunsUserCode(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	c := CommandString(`echo ran>"` + marker + `"`)
	c.Hooks = OwnershipHooks{Register: func(o Ownership) error {
		if o.PID <= 0 || o.JobHandle == 0 {
			t.Errorf("missing Job ownership: %+v", o)
		}
		return errors.New("guardian rejected registration")
	}}
	if err := c.Start(); err == nil {
		t.Fatal("expected rejection")
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("suspended user code executed: %v", err)
	}
}
func TestWindowsJobContainsDescendantsAndClosesEmpty(t *testing.T) {
	c := CommandString(`start /b cmd.exe /c "ping -n 60 127.0.0.1 >nul" & ping -n 60 127.0.0.1 >nul`)
	var duplicate windows.Handle
	c.Hooks = OwnershipHooks{Register: func(o Ownership) error {
		proc := windows.CurrentProcess()
		return windows.DuplicateHandle(proc, windows.Handle(o.JobHandle), proc, &duplicate, 0, false, windows.DUPLICATE_SAME_ACCESS)
	}}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(duplicate)
	defer func() {
		if err := c.Stop(0); err != nil {
			t.Errorf("clean up Job: %v", err)
		}
	}()
	activeProcesses := func() uint32 {
		var info struct {
			Times                                                                          [4]int64
			TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses uint32
		}
		if err := windows.QueryInformationJobObject(duplicate, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
			t.Fatal(err)
		}
		return info.ActiveProcesses
	}
	deadline := time.Now().Add(5 * time.Second)
	// The shell starts a background command as well as a foreground ping.
	for count := activeProcesses(); count < 3; count = activeProcesses() {
		if time.Now().After(deadline) {
			t.Fatalf("Job contains %d processes before stop, want at least 3", count)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := c.Stop(20 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if count := activeProcesses(); count != 0 {
		t.Fatalf("Job still contains %d processes", count)
	}
	if err := c.Wait(); err == nil {
		t.Fatal("expected terminated shell exit status")
	}
}
