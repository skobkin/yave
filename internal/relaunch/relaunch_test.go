package relaunch

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// No arguments are repeated: the loaded input belongs to the old process.
func TestStartRunsTheBareExecutable(t *testing.T) {
	var got *exec.Cmd

	err := start("/opt/yave/yave", func(cmd *exec.Cmd) error {
		got = cmd
		return nil
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if got == nil || got.Path != "/opt/yave/yave" || len(got.Args) != 1 {
		t.Fatalf("started %+v, want the bare executable", got)
	}
}

func TestStartReportsFailure(t *testing.T) {
	errStart := errors.New("exec format error")

	err := start("/opt/yave/yave", func(*exec.Cmd) error { return errStart })
	if !errors.Is(err, errStart) {
		t.Fatalf("start = %v, want the start failure", err)
	}
}

// An invalid standard handle, as a Windows GUI process may have, would make
// the start fail.
func TestUsableStream(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "stream"))
	if err != nil {
		t.Fatal(err)
	}
	if !usableStream(file) {
		t.Fatal("an open file must be usable")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if usableStream(file) {
		t.Fatal("a closed file must not be usable")
	}
}

func TestExecutableIsSymlinkFree(t *testing.T) {
	path, err := Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		t.Fatalf("Executable = %q, resolves to %q (%v)", path, resolved, err)
	}
}
