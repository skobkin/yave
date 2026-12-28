// Package relaunch starts the application again, for use after an update
// replaced its executable.
package relaunch

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// Executable returns the symlink-free path of the running binary. Call it at
// startup: once the file has been replaced, the running binary is no longer
// the one installed under that name.
func Executable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate executable: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve executable symlinks: %w", err)
	}
	return resolved, nil
}

// Start starts executable without arguments and without waiting for it.
func Start(executable string) error {
	return start(executable, (*exec.Cmd).Start)
}

func start(executable string, run func(*exec.Cmd) error) error {
	cmd := exec.Command(executable) // #nosec G204 -- restarting this very program
	// Assigned only when usable, as an invalid handle makes the start fail.
	if usableStream(os.Stdout) {
		cmd.Stdout = os.Stdout
	}
	if usableStream(os.Stderr) {
		cmd.Stderr = os.Stderr
	}
	if err := run(cmd); err != nil {
		return fmt.Errorf("start %s: %w", executable, err)
	}
	return nil
}

// usableStream reports whether a child process can inherit stream. A Windows
// GUI process may have been started with standard handles that are not valid.
func usableStream(stream *os.File) bool {
	_, err := stream.Stat()
	return err == nil
}
