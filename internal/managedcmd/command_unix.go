//go:build !windows

package managedcmd

import (
	"errors"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"
	"time"
)

type platformState struct{ gate *os.File }

func newCommand(s string, h OwnershipHooks) *Command {
	// fd 3 is private to the gate; close it before running the configured shell.
	return &Command{Cmd: exec.Command("/bin/sh", "-c", `read -r gate <&3 || exit 125; exec 3<&-; exec /bin/sh -c "$1"`, "gopm-gate", s), Hooks: h}
}
func newArgvCommand(executable string, args []string, h OwnershipHooks) *Command {
	argv := []string{"-c", `read -r gate <&3 || exit 125; exec 3<&-; exec "$@"`, "gopm-gate", executable}
	return &Command{Cmd: exec.Command("/bin/sh", append(argv, args...)...), Hooks: h}
}

func (c *Command) start() error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	defer w.Close()
	if len(c.ExtraFiles) != 0 {
		return errors.New("managedcmd: gate requires fd 3")
	}
	c.ExtraFiles = []*os.File{r}
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.Setpgid = true
	c.WaitDelay = 500 * time.Millisecond
	if err = c.Cmd.Start(); err != nil {
		return err
	}
	c.owner = Ownership{PID: c.Process.Pid, GroupID: c.Process.Pid}
	err = c.registerOwner()
	if err == nil {
		_, err = w.Write([]byte("run\n"))
	}
	if err != nil {
		syscall.Kill(-c.owner.GroupID, syscall.SIGKILL)
		c.Cmd.Wait()
		if empty, _ := c.empty(); empty {
			c.release()
		}
		c.untrackOwner()
		c.owner = Ownership{}
		return err
	}
	return nil
}
func (c *Command) terminate(sig syscall.Signal) error {
	if c.owner.GroupID == 0 {
		return nil
	}
	err := syscall.Kill(-c.owner.GroupID, sig)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}
func (c *Command) empty() (bool, error) {
	err := syscall.Kill(-c.owner.GroupID, 0)
	if err == syscall.ESRCH {
		return true, nil
	}
	// Darwin may briefly report EPERM while an exiting group contains zombies.
	// It still counts as occupied; only ESRCH confirms disappearance.
	if err == syscall.EPERM {
		return false, nil
	}
	return false, err
}
func ownsPID(pid int, owners map[Ownership]int) (bool, error) {
	group, err := syscall.Getpgid(pid)
	if err != nil {
		return false, err
	}
	_, ok := owners[Ownership{PID: group, GroupID: group}]
	return ok, nil
}

func (c *Command) closePlatform() {}
func (c *Command) SetUser(name string) error {
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return err
	}
	// 同账号运行继承现有身份和附加组，避免普通用户重复 setgroups 被 Linux 拒绝。
	if os.Geteuid() != 0 {
		if uint64(uid) == uint64(os.Geteuid()) && uint64(gid) == uint64(os.Getegid()) {
			return nil
		}
		return errors.New("managedcmd: changing execution user requires root")
	}
	groups, err := u.GroupIds()
	if err != nil {
		return err
	}
	ids := make([]uint32, 0, len(groups))
	for _, s := range groups {
		n, e := strconv.ParseUint(s, 10, 32)
		if e != nil {
			return e
		}
		ids = append(ids, uint32(n))
	}
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: ids}
	return nil
}
