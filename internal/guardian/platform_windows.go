//go:build windows

package guardian

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var kernel = syscall.NewLazyDLL("kernel32.dll")
var createJob = kernel.NewProc("CreateJobObjectW")
var setJob = kernel.NewProc("SetInformationJobObject")
var assignJob = kernel.NewProc("AssignProcessToJobObject")
var terminateJob = kernel.NewProc("TerminateJobObject")
var queryJob = kernel.NewProc("QueryInformationJobObject")
var duplicateHandle = kernel.NewProc("DuplicateHandle")
var ntdll = syscall.NewLazyDLL("ntdll.dll")
var resumeProcess = ntdll.NewProc("NtResumeProcess")
var querySystemInformation = ntdll.NewProc("NtQuerySystemInformation")

type jobLimits struct {
	Time1, Time2                             int64
	Flags                                    uint32
	Min, Max                                 uintptr
	Active                                   uint32
	Affinity                                 uintptr
	Priority, Scheduling                     uint32
	IO                                       [6]uint64
	ProcessMem, JobMem, PeakProcess, PeakJob uintptr
}
type jobAccounting struct {
	Times                             [4]int64
	Faults, Total, Active, Terminated uint32
}

func instanceLock(path string) (func(), error) {
	p, e := syscall.UTF16PtrFromString(path)
	if e != nil {
		return nil, e
	}
	h, e := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if e != nil {
		return nil, e
	}
	return func() { syscall.CloseHandle(h) }, nil
}
func openExecutableLock(path string, exclusive bool) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	mode := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		mode |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	// Lock a byte beyond the maximum executable size to keep actual reads unrestricted.
	if err := windows.LockFileEx(h, mode, 0, 1, 0, &windows.Overlapped{OffsetHigh: 1}); err != nil {
		windows.CloseHandle(h)
		return nil, errors.New("gopm executable is in use by a guardian or another upgrade")
	}
	return os.NewFile(uintptr(h), path), nil
}

func startWorker(c *exec.Cmd) (Ownership, error) {
	job, _, e := createJob.Call(0, 0)
	if job == 0 {
		return Ownership{}, e
	}
	limits := jobLimits{Flags: 0x2000}
	ok, _, e := setJob.Call(job, 9, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits))
	if ok == 0 {
		syscall.CloseHandle(syscall.Handle(job))
		return Ownership{}, e
	}
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 4}
	if e := c.Start(); e != nil {
		syscall.CloseHandle(syscall.Handle(job))
		return Ownership{}, e
	}
	h, e := syscall.OpenProcess(0x1fffff, false, uint32(c.Process.Pid))
	if e != nil {
		c.Process.Kill()
		c.Wait()
		syscall.CloseHandle(syscall.Handle(job))
		return Ownership{}, e
	}
	defer syscall.CloseHandle(h)
	ok, _, e = assignJob.Call(job, uintptr(h))
	if ok == 0 {
		c.Process.Kill()
		c.Wait()
		syscall.CloseHandle(syscall.Handle(job))
		return Ownership{}, e
	}
	return Ownership{PID: c.Process.Pid, JobHandle: job}, nil
}
func resumeWorker(c *exec.Cmd, _ Ownership) error {
	h, e := syscall.OpenProcess(0x0800, false, uint32(c.Process.Pid))
	if e != nil {
		return e
	}
	defer syscall.CloseHandle(h)
	status, _, _ := resumeProcess.Call(uintptr(h))
	if status != 0 {
		return errors.New("guardian: cannot resume contained worker")
	}
	return nil
}
func adopt(o Ownership, worker int) (Ownership, error) {
	if o.JobHandle == 0 || worker <= 0 {
		return o, errors.New("guardian: missing Job handle")
	}
	h, e := syscall.OpenProcess(0x40, false, uint32(worker))
	if e != nil {
		return o, e
	}
	defer syscall.CloseHandle(h)
	var duplicated syscall.Handle
	current := ^uintptr(0)
	ok, _, e := duplicateHandle.Call(uintptr(h), o.JobHandle, current, uintptr(unsafe.Pointer(&duplicated)), 0, 0, 2)
	if ok == 0 {
		return o, e
	}
	o.JobHandle = uintptr(duplicated)
	return o, nil
}
func killOwner(o Ownership) error {
	ok, _, e := terminateJob.Call(o.JobHandle, 1)
	if ok == 0 {
		return e
	}
	return nil
}
func emptyOwner(o Ownership) (bool, error) {
	var a jobAccounting
	ok, _, e := queryJob.Call(o.JobHandle, 1, uintptr(unsafe.Pointer(&a)), unsafe.Sizeof(a), 0)
	if ok == 0 {
		return false, e
	}
	return a.Active == 0, nil
}
func historicalOwnersGone(generation UnverifiedGeneration) bool {
	// Old Job handles belong to another process. A leader PID alone cannot
	// account for its descendants. A system reboot clears the entire Job.
	if generation.RecordedAt == nil {
		return false
	}
	bootTime, ok := systemBootTime()
	return ok && generation.RecordedAt.Before(bootTime)
}

func systemBootTime() (time.Time, bool) {
	// SystemTimeOfDayInformation returns the kernel's boot FILETIME as
	// its first field, without the rounding of a wall clock minus uptime.
	const systemTimeOfDayInformation = 3
	var info [6]uint64
	var size uint32
	status, _, _ := querySystemInformation.Call(systemTimeOfDayInformation, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), uintptr(unsafe.Pointer(&size)))
	if status != 0 || size < 8 || info[0] == 0 {
		return time.Time{}, false
	}
	bootTime := windows.Filetime{LowDateTime: uint32(info[0]), HighDateTime: uint32(info[0] >> 32)}
	return time.Unix(0, bootTime.Nanoseconds()), true
}

func closeOwner(o Ownership)       { syscall.CloseHandle(syscall.Handle(o.JobHandle)) }
func shutdownSignals() []os.Signal { return []os.Signal{os.Interrupt} }
