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
