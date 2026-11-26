//go:build !windows

package managedcmd

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestRegistrationGatesUserCode(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	c := CommandString("touch '" + marker + "'")
	released := false
	c.Hooks = OwnershipHooks{Released: func(Ownership) { released = true }, Register: func(o Ownership) error {
		if o.PID <= 0 || o.PID != o.GroupID {
			t.Errorf("invalid ownership: %+v", o)
		}
		time.Sleep(50 * time.Millisecond)
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Error("user code ran before registration")
		}
		return errors.New("registration rejected")
	}}
	if err := c.Start(); err == nil {
		t.Fatal("expected registration rejection")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("rejected command ran")
	}
	if !released {
		t.Fatal("rejected gated owner was not released")
	}
}
func TestWaitHasSingleOwnerAndStopClearsTree(t *testing.T) {
	c := CommandString("sleep 60 & wait")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = c.Wait() }()
	}
	pid := c.PID()
	if pid == 0 {
		t.Fatal("no PID")
	}
	if err := c.Stop(50 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if err := syscall.Kill(-pid, 0); err != syscall.ESRCH {
		t.Fatalf("owned group remains: %v", err)
	}
	if err := c.Stop(0); err != nil {
		t.Fatal(err)
	}
}
func TestStopAfterLeaderExitCleansDescendants(t *testing.T) {
	c := CommandString("(sleep 60 &) ; exit 7")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	pid := c.PID()
	time.Sleep(100 * time.Millisecond)
	if err := c.Stop(50 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-pid, 0); err != syscall.ESRCH {
		t.Fatalf("descendant group remains: %v", err)
	}
	if err := c.Wait(); err == nil {
		t.Fatal("leader exit status lost")
	}
}

func TestKillEscalationIsBounded(t *testing.T) {
	c := CommandString("trap '' TERM; while :; do sleep 1; done")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	started := time.Now()
	if err := c.Stop(50 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 4*time.Second {
		t.Fatal("stop exceeded bounded deadline")
	}
}
func TestShellAndRunCompatibility(t *testing.T) {
	c := CommandString("test \"$GOPM_TEST\" = value && exit 7")
	c.Env = append(os.Environ(), "GOPM_TEST=value")
	if err := c.Run(); err == nil {
		t.Fatal("exit status lost")
	}
	if err := c.Wait(); err == nil {
		t.Fatal("repeat wait lost status")
	}
	if err := c.Stop(0); err != nil {
		t.Fatal(err)
	}
}
