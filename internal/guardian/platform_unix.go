//go:build !windows

package guardian

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func instanceLock(path string) (func(), error) {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		f.Close()
		return nil, errors.New("guardian: another instance holds the lock")
	}
	return func() { f.Close() }, nil
}
func openExecutableLock(path string, exclusive bool) (*os.File, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, errors.New("gopm executable is in use by a guardian or another upgrade")
	}
	return file, nil
}

func startWorker(c *exec.Cmd) (Ownership, error) {
	if len(c.ExtraFiles) != 0 {
		return Ownership{}, errors.New("guardian: worker gate requires fd 3")
	}
	r, w, e := os.Pipe()
	if e != nil {
		return Ownership{}, e
	}
	defer r.Close()
	args := append([]string(nil), c.Args...)
	c.Path = "/bin/sh"
	c.Args = append([]string{"sh", "-c", `read -r gate <&3 || exit 125; exec 3<&-; exec "$@"`, "gopm-worker-gate"}, args...)
	c.ExtraFiles = []*os.File{r}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	e = c.Start()
	if e != nil {
		w.Close()
		return Ownership{}, e
	}
	o := Ownership{PID: c.Process.Pid, GroupID: c.Process.Pid, gate: w}
	o.Identity, e = processIdentity(o.PID)
	if e != nil {
		syscall.Kill(-o.GroupID, syscall.SIGKILL)
		c.Wait()
		w.Close()
		return Ownership{}, e
	}
	return o, nil
}
func resumeWorker(_ *exec.Cmd, o Ownership) error {
	if o.gate == nil {
		return errors.New("guardian: missing worker gate")
	}
	defer o.gate.Close()
	_, e := o.gate.Write([]byte("run\n"))
	return e
}
func adopt(o Ownership, _ int) (Ownership, error) {
	if o.PID <= 0 || o.GroupID != o.PID {
		return o, errors.New("guardian: independent process group required")
	}
	var e error
	o.Identity, e = processIdentity(o.PID)
	return o, e
}
func killOwner(o Ownership) error {
	if o.GroupID <= 1 {
		return errors.New("guardian: unsafe group")
	}
	empty, e := emptyOwner(o)
	if e != nil {
		return e
	}
	if empty {
		return nil
	}
	identity, e := processIdentity(o.PID)
	if e != nil || o.Identity == "" || identity != o.Identity {
		return errors.New("guardian: owner identity is uncertain; refusing to signal group")
	}
	e = syscall.Kill(-o.GroupID, syscall.SIGKILL)
	if e == syscall.ESRCH {
		return nil
	}
	return e
}
func emptyOwner(o Ownership) (bool, error) {
	e := syscall.Kill(-o.GroupID, 0)
	if e == syscall.ESRCH {
		return true, nil
	}
	// Darwin may report EPERM while the last group member is exiting. It is
	// also possible for a live inaccessible group. Neither proves emptiness:
	// keep checking until ESRCH or the bounded cleanup deadline.
	if e == syscall.EPERM {
		return false, nil
	}
	return false, e
}
func historicalOwnersGone(generation UnverifiedGeneration) bool {
	if generation.RecordedAt == nil {
		return false
	}
	for _, owner := range generation.Owners {
		if owner.GroupID <= 1 || owner.GroupID != owner.PID {
			return false
		}
		if empty, err := emptyOwner(owner); err != nil || !empty {
			return false
		}
	}
	return true
}

func closeOwner(o Ownership) {
	if o.gate != nil {
		o.gate.Close()
	}
}
func shutdownSignals() []os.Signal { return []os.Signal{os.Interrupt, syscall.SIGTERM} }
