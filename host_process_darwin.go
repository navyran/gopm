package main

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

func hostProcessName(_ context.Context, pid int32) string {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil {
		return ""
	}
	return unix.ByteSliceToString(info.Proc.P_comm[:])
}

func stopHostProcess(ctx context.Context, pid int32, startedAt int64) error {
	if err := checkHostStop(pid); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return errHostProcessChanged
		}
		return err
	}
	// Darwin signals by PID. Check the kernel's start time immediately before
	// sending TERM to minimize the window in which the PID could be reused.
	if err := checkHostStartTime(ctx, pid, startedAt); err != nil {
		if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOMEM) {
			return errHostProcessChanged
		}
		return err
	}
	if err := unix.Kill(int(pid), unix.SIGTERM); errors.Is(err, unix.ESRCH) {
		return errHostProcessChanged
	} else {
		return err
	}
}
