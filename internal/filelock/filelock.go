// Package filelock takes advisory locks shared between processes, so that
// several running copies of YAVE can take turns.
package filelock

import "errors"

// ErrBusy reports that the lock is held elsewhere.
var ErrBusy = errors.New("file lock is held by another process")
