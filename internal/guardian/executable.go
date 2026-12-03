package guardian

import (
	"debug/buildinfo"
	"errors"
	"os"
	"runtime/debug"
)

// VerifyRunningExecutable detects a version change between the OS loading a
// gopm process and that process opening the executable path for maintenance or
// to start workers.
func VerifyRunningExecutable(path string) error {
	running, ok := debug.ReadBuildInfo()
	onDisk, err := buildinfo.ReadFile(path)
	if !ok || err != nil || running.String() != onDisk.String() {
		return errors.New("gopm executable no longer matches the running build; retry using the installed executable")
	}
	return nil
}

// WithOfflineExecutable excludes guardians sharing this executable even when
// they use different configs. The caller also holds its instance lock to
// protect against earlier versions which only take the per-config lock.
func WithOfflineExecutable(path string, original os.FileInfo, maintenance func() error) error {
	unlock, err := lockExecutable(path, original, true)
	if err != nil {
		return err
	}
	defer unlock()
	return maintenance()
}

func lockExecutable(path string, original os.FileInfo, exclusive bool) (func(), error) {
	file, err := openExecutableLock(path, exclusive)
	if err != nil {
		return nil, err
	}
	held, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	current, err := os.Stat(path)
	if err != nil || !os.SameFile(held, current) || (original != nil && !os.SameFile(held, original)) {
		file.Close()
		return nil, errors.New("gopm executable changed while acquiring its lock; retry with the installed executable")
	}
	return func() { file.Close() }, nil
}
