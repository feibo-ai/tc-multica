//go:build unix

package usageledger

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// flockExclusive takes a non-blocking exclusive flock on file. A lock held
// by another process surfaces as EWOULDBLOCK/EAGAIN and is translated into
// ErrRootLocked; any other error is returned as-is for the caller to wrap.
func flockExclusive(file *os.File) error {
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return ErrRootLocked
		}
		return err
	}
	return nil
}

func flockRelease(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_UN)
}

// checkLockFilePerm rejects a lock file carrying group or world permission
// bits — the same private-by-owner doctrine ensurePrivateDir applies to the
// registry directory.
func checkLockFilePerm(info os.FileInfo) error {
	if info.Mode().Perm()&0o077 != 0 {
		return ErrInsecurePermissions
	}
	return nil
}
