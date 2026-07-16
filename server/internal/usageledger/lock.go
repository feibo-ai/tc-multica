package usageledger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var ErrRootLocked = errors.New("usage source root is already owned by another collector")

type RootLock struct {
	file *os.File
}

// AcquireRootLock prevents two daemon processes from advancing cursors for
// the same machine registry at once. SQLite protects the database, while
// this process lock protects filesystem scanning and source ownership.
func AcquireRootLock(registryDir string) (*RootLock, error) {
	if err := ensurePrivateDir(registryDir); err != nil {
		return nil, err
	}
	path := filepath.Join(registryDir, "collector.lock")
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: %s", ErrSymlink, path)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("collector lock is not a regular file: %s", path)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%w: %s mode=%04o", ErrInsecurePermissions, path, info.Mode().Perm())
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect collector lock: %w", err)
	}

	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open collector lock: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrRootLocked
		}
		return nil, fmt.Errorf("lock usage collector: %w", err)
	}
	return &RootLock{file: file}, nil
}

func (lock *RootLock) Close() error {
	if lock == nil || lock.file == nil {
		return nil
	}
	unlockErr := unix.Flock(int(lock.file.Fd()), unix.LOCK_UN)
	closeErr := lock.file.Close()
	lock.file = nil
	if unlockErr != nil {
		return fmt.Errorf("unlock usage collector: %w", unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close usage collector lock: %w", closeErr)
	}
	return nil
}
