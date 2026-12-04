package main

import (
	"context"
	"errors"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/windows"
)

func hostProcessName(ctx context.Context, pid int32) string {
	p := &process.Process{Pid: pid}
	name, _ := p.NameWithContext(ctx)
	return name
}

func stopHostProcess(ctx context.Context, pid int32, startedAt int64) error {
	if err := checkHostStop(pid); err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return errHostProcessChanged
		}
		return err
	}
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return errHostProcessChanged
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil {
		return err
	}
	if created.Nanoseconds()/1000000 != startedAt || exited.HighDateTime != 0 || exited.LowDateTime != 0 {
		return errHostProcessChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := windows.TerminateProcess(handle, 1); err != nil {
		if state, _ := windows.WaitForSingleObject(handle, 0); state == windows.WAIT_OBJECT_0 {
			return errHostProcessChanged
		}
		return err
	}
	return nil
}
