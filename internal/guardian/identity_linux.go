//go:build linux

package guardian

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

func processIdentity(pid int) (string, error) {
	b, e := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if e != nil {
		return "", e
	}
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return "", errors.New("guardian: malformed process identity")
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 20 {
		return "", errors.New("guardian: missing start time")
	}
	return f[19], nil
}
