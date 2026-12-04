// Package managedcmd executes shell commands inside an owned process container.
package managedcmd

import (
	"errors"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Ownership describes a gated process. JobHandle is valid in this process only;
// a guardian in another process must duplicate it before Register returns.
type Ownership struct {
	PID, GroupID int
	JobHandle    uintptr
}

// Hooks must return only after the guardian durably acknowledges ownership.
// BeforeStart reserves the generation before creation. Register is called while
// user code cannot execute. Failed registration aborts the gated process.
// Released is called only once the entire owned container is empty.
type OwnershipHooks struct {
	BeforeStart func() error
	Register    func(Ownership) error
	Released    func(Ownership)
}

var hookMu sync.RWMutex
var defaultHooks OwnershipHooks

var activeOwners = struct {
	sync.RWMutex
	entries map[Ownership]int
}{entries: make(map[Ownership]int)}

// OwnsPID checks active process groups or Jobs, including descendants whose
// original parent has already exited. A lookup error must not permit a stop.
func OwnsPID(pid int) (bool, error) {
	activeOwners.RLock()
	defer activeOwners.RUnlock()
	if len(activeOwners.entries) == 0 {
		return false, nil
	}
	return ownsPID(pid, activeOwners.entries)
}

func (c *Command) registerOwner() error {
	if c.Hooks.Register != nil {
		if err := c.Hooks.Register(c.owner); err != nil {
			return err
		}
	}
	activeOwners.Lock()
	activeOwners.entries[c.owner]++
	activeOwners.Unlock()
	c.tracked = true
	return nil
}

func (c *Command) untrackOwner() {
	if !c.tracked {
		return
	}
	c.tracked = false
	activeOwners.Lock()
	defer activeOwners.Unlock()
	if activeOwners.entries[c.owner] == 1 {
		delete(activeOwners.entries, c.owner)
	} else {
		activeOwners.entries[c.owner]--
	}
}

func SetOwnershipHooks(h OwnershipHooks) { hookMu.Lock(); defaultHooks = h; hookMu.Unlock() }

type Command struct {
	*exec.Cmd
	Hooks    OwnershipHooks
	mu       sync.Mutex
	started  bool
	done     chan struct{}
	waitErr  error
	pid      atomic.Int64
	owner    Ownership
	tracked  bool
	released bool
	platform platformState
}

func ownershipHooks() OwnershipHooks {
	hookMu.RLock()
	defer hookMu.RUnlock()
	return defaultHooks
}

func CommandString(s string) *Command {
	return newCommand(s, ownershipHooks())
}

// CommandArgv runs an executable with separate arguments and the same
// guardian registration and process ownership as CommandString.
func CommandArgv(executable string, args ...string) *Command {
	return newArgvCommand(executable, args, ownershipHooks())
}
func (c *Command) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		return errors.New("managedcmd: already started")
	}
	c.started = true
	// 受管程序继承业务环境，但不能继承 guardian 控制凭据或 worker 身份。
	env := c.Cmd.Environ()
	c.Env = make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		key := strings.ToUpper(name)
		if strings.HasPrefix(key, "GOPM_GUARDIAN_") || key == "GOPM_WORKER" || key == "GOPM_GENERATION" || key == "GOPM_OPERATION_ID" || key == "GOPM_RECOVERY" || key == "GOPM_API_KEY" {
			continue
		}
		c.Env = append(c.Env, entry)
	}
	c.done = make(chan struct{})
	if c.Hooks.BeforeStart != nil {
		if err := c.Hooks.BeforeStart(); err != nil {
			c.waitErr = err
			close(c.done)
			return err
		}
	}
	if err := c.start(); err != nil {
		c.waitErr = err
		close(c.done)
		return err
	}
	c.pid.Store(int64(c.owner.PID))
	go func() { c.waitErr = c.Cmd.Wait(); close(c.done) }()
	return nil
}
func (c *Command) Wait() error {
	c.mu.Lock()
	d := c.done
	c.mu.Unlock()
	if d == nil {
		return errors.New("managedcmd: not started")
	}
	<-d
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waitErr
}
func (c *Command) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	err := c.Wait()
	if cleanupErr := c.Stop(0); cleanupErr != nil {
		return cleanupErr
	}
	return err
}
func (c *Command) PID() int { return int(c.pid.Load()) }
func (c *Command) Terminate(sig syscall.Signal) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.released {
		return nil
	}
	return c.terminate(sig)
}

// Stop permits grace for TERM and then a bounded kill/verification interval.
// Success means Wait completed AND the owned group/Job is empty.
func (c *Command) Stop(grace time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owner.PID == 0 || c.released {
		return nil
	}
	if grace < 0 {
		grace = 0
	}
	if err := c.terminate(syscall.SIGTERM); err != nil {
		return err
	}
	deadline := time.Now().Add(grace)
	for {
		empty, err := c.empty()
		if err != nil {
			return err
		}
		if empty {
			select {
			case <-c.done:
				c.release()
				return nil
			default:
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := c.terminate(syscall.SIGKILL); err != nil {
		return err
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		empty, err := c.empty()
		if err != nil {
			return err
		}
		if empty {
			select {
			case <-c.done:
				c.release()
				return nil
			default:
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("managedcmd: owned container did not empty before kill deadline")
}
func (c *Command) release() {
	if !c.released {
		c.released = true
		c.pid.Store(0)
		c.untrackOwner()
		c.closePlatform()
		if c.Hooks.Released != nil {
			c.Hooks.Released(c.owner)
		}
	}
}
