//go:build darwin

package guardian

import (
	"encoding/hex"
	"errors"
	"syscall"
	"unsafe"
)

// Darwin kinfo_proc begins with extern_proc.p_un.p_starttime (timeval).
// Both supported Darwin architectures use a 16-byte timeval. Unlike ps's
// formatted wall clock this includes microseconds and survives exec.
func processIdentity(pid int) (string, error) {
	mib := [4]int32{1, 14, 1, int32(pid)} // CTL_KERN, KERN_PROC, KERN_PROC_PID
	var b [4096]byte
	n := uintptr(len(b))
	_, _, e := syscall.Syscall6(syscall.SYS___SYSCTL, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)), uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&n)), 0, 0)
	if e != 0 {
		return "", e
	}
	if n < 16 {
		return "", errors.New("guardian: process identity unavailable")
	}
	return hex.EncodeToString(b[:16]), nil
}
