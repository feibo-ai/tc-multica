//go:build windows

package usageledger

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// flockExclusive takes a non-blocking exclusive LockFileEx on file — the
// Windows analog of flock(LOCK_EX|LOCK_NB). A lock held by another process
// surfaces as ERROR_LOCK_VIOLATION and is translated into ErrRootLocked.
func flockExclusive(file *os.File) error {
	err := windows.LockFileEx(windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, new(windows.Overlapped))
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return ErrRootLocked
		}
		return err
	}
	return nil
}

func flockRelease(file *os.File) error {
	return windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, new(windows.Overlapped))
}

// checkLockFilePerm is a no-op on Windows: Go synthesizes the 0666/0444 mode
// bits from the read-only attribute, so the unix group/world-bit doctrine
// cannot be evaluated here. Mutual exclusion is enforced by LockFileEx
// itself, not by the mode check.
func checkLockFilePerm(os.FileInfo) error { return nil }
