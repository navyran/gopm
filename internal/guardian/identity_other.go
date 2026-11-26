//go:build !darwin && !linux && !windows

package guardian

import "errors"

func processIdentity(int) (string, error) {
	return "", errors.New("guardian: process identity is unsupported on this Unix platform")
}
