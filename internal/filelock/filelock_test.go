//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAcquireExcludesASecondHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "update.lock")

	release, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// flock belongs to the open file, so a second open in the same process
	// conflicts just as another process would.
	if _, err := Acquire(path); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Acquire = %v, want ErrBusy", err)
	}

	release()

	// The file stays: deleting it would let two holders lock different files.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file after release: %v", err)
	}
	again, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	again()
}

func TestAcquireReportsAnUnusablePath(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Acquire(filepath.Join(blocker, "update.lock"))
	if err == nil || errors.Is(err, ErrBusy) {
		t.Fatalf("Acquire = %v, want an error other than ErrBusy", err)
	}
}
