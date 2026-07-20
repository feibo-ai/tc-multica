//go:build unix

package usageledger

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// acquireFileLock takes an exclusive, non-blocking advisory lock on file.
// It returns ErrRootLocked when another process already holds the lock.
func acquireFileLock(file *os.File) error {
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return ErrRootLocked
		}
		return fmt.Errorf("lock usage collector: %w", err)
	}
	return nil
}

// releaseFileLock releases the advisory lock held on file.
func releaseFileLock(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_UN)
}
