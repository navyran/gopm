package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func hostProcessName(_ context.Context, pid int32) string {
	name, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(int(pid)), "comm"))
	return strings.TrimSuffix(string(name), "\n")
}

func stopHostProcess(ctx context.Context, pid int32, startedAt int64) error {
	if err := checkHostStop(pid); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	fd, err := unix.PidfdOpen(int(pid), 0)
	if errors.Is(err, unix.ESRCH) {
		return errHostProcessChanged
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := checkHostStartTime(ctx, pid, startedAt); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) {
			return errHostProcessChanged
		}
		return err
	}
	if err := checkHostStop(pid); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return errHostProcessChanged
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGTERM, nil, 0); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return errHostProcessChanged
		}
		return err
	}
	return nil
}
