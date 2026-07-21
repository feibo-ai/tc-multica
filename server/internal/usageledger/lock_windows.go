//go:build windows

package usageledger

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// acquireFileLock takes an exclusive, non-blocking lock on file via LockFileEx,
// mirroring the unix flock semantics. It returns ErrRootLocked when another
// process already holds the lock.
func acquireFileLock(file *os.File) error {
	// Lock a single byte at offset 0; LOCKFILE_FAIL_IMMEDIATELY makes the
	// acquisition non-blocking. A locked file reports ERROR_LOCK_VIOLATION.
	err := windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &windows.Overlapped{},
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return ErrRootLocked
		}
		return fmt.Errorf("lock usage collector: %w", err)
	}
	return nil
}

// releaseFileLock releases the lock held on file. The byte range must match the
// one taken in acquireFileLock.
func releaseFileLock(file *os.File) error {
	if err := windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &windows.Overlapped{}); err != nil {
		return fmt.Errorf("unlock usage collector: %w", err)
	}
	return nil
}
