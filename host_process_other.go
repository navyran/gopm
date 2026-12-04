//go:build !linux && !darwin && !windows

package main

import "context"

func hostProcessName(context.Context, int32) string { return "" }

func stopHostProcess(context.Context, int32, int64) error {
	return errHostStopUnsupported
}
