//go:build windows

package managedcmd

import (
	"errors"
	"fmt"
	"os/exec"
	"os/user"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type platformState struct {
	job       windows.Handle
	assignJob func(job, process windows.Handle) error
}

func newCommand(s string, h OwnershipHooks) *Command {
	cmd := exec.Command("cmd.exe")
	// cmd.exe parses its own command line, not CommandLineToArgvW quoting.
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /S /C "` + s + `"`}
	return &Command{Cmd: cmd, Hooks: h}
}
func newArgvCommand(executable string, args []string, h OwnershipHooks) *Command {
	return &Command{Cmd: exec.Command(executable, args...), Hooks: h}
}

func (c *Command) start() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	c.platform.job = job
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return err
	}
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP
	if err = c.Cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return err
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME|windows.PROCESS_QUERY_INFORMATION, false, uint32(c.Process.Pid))
	if err != nil {
		c.Process.Kill()
		c.Cmd.Wait()
		windows.CloseHandle(job)
		return err
	}
	defer windows.CloseHandle(process)
	abort := func(e error) error {
		windows.TerminateProcess(process, 1)
		c.Cmd.Wait()
		if c.owner.PID != 0 {
			if empty, _ := c.empty(); empty {
				c.release()
			}
		}
		c.untrackOwner()
		c.closePlatform()
		c.owner = Ownership{}
		return e
	}
	assignJob := c.platform.assignJob
	if assignJob == nil {
		assignJob = windows.AssignProcessToJobObject
	}
	if err = assignJob(job, process); err != nil {
		return abort(err)
	}
	c.owner = Ownership{PID: c.Process.Pid, JobHandle: uintptr(job)}
	if err = c.registerOwner(); err != nil {
		return abort(err)
	}
	// exec.Cmd closes the primary thread handle. NtResumeProcess resumes the
	// still-suspended process only after Job assignment and guardian registration.
	status, _, _ := windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess").Call(uintptr(process))
	if status != 0 {
		return abort(fmt.Errorf("managedcmd: resume failed: NTSTATUS %#x", status))
	}
	return nil
}
func (c *Command) terminate(sig syscall.Signal) error {
	if c.platform.job == 0 {
		return nil
	}
	// Windows has no general SIGTERM equivalent; the grace interval gives an
	// application-specific stop path time to act, then Stop terminates the Job.
	if sig != syscall.SIGKILL {
		return nil
	}
	return windows.TerminateJobObject(c.platform.job, 1)
}
func (c *Command) empty() (bool, error) {
	if c.platform.job == 0 {
		return true, nil
	}
	var info struct {
		TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
		TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
	}
	err := windows.QueryInformationJobObject(c.platform.job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	return info.ActiveProcesses == 0, err
}

var isProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

func ownsPID(pid int, owners map[Ownership]int) (bool, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(process)
	for owner := range owners {
		var inJob uint32
		ok, _, err := isProcessInJob.Call(uintptr(process), owner.JobHandle, uintptr(unsafe.Pointer(&inJob)))
		if ok == 0 {
			return false, err
		}
		if inJob != 0 {
			return true, nil
		}
	}
	return false, nil
}

func (c *Command) closePlatform() {
	if c.platform.job != 0 {
		windows.CloseHandle(c.platform.job)
		c.platform.job = 0
	}
}

// SetUser 仅接受当前 Windows SID 对应的账号名；继承现有令牌，不切换身份，解析失败或其他账号返回错误。
func (c *Command) SetUser(name string) error {
	current, err := user.Current()
	if err != nil {
		return errors.New("managedcmd: cannot resolve current Windows account")
	}
	requested, err := user.Lookup(name)
	if err != nil {
		return errors.New("managedcmd: cannot resolve Windows execution account")
	}
	if requested.Uid != current.Uid {
		return errors.New("managedcmd: user switching is unsupported on Windows")
	}
	return nil
}
