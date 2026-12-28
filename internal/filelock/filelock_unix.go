//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package filelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Acquire takes an exclusive lock on path without waiting, creating the file
// and its directory as needed. It returns [ErrBusy] when the lock is taken.
// The file is never deleted: that would let two holders lock different files
// under one name.
func Acquire(path string) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- the caller names its own lock file
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	fd := int(file.Fd()) // #nosec G115 -- file descriptors fit in int
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		// Unlock explicitly: a child forked meanwhile may still hold the
		// descriptor until it execs.
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = file.Close()
	}, nil
}
