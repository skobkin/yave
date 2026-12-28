package ui

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	updates "github.com/skobkin/go4updates"
	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"

	"git.skobk.in/skobkin/yave/internal/filelock"
)

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil { // #nosec G306 -- a dummy executable
		t.Fatal(err)
	}
}

// startedExecutable is the file a window was started from.
func startedExecutable(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "yave")
	writeExecutable(t, path, "v1")
	return path
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// replaceExecutable renames another file over path that only the identity
// tells apart: it has the same size and modification time.
func replaceExecutable(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	must(t, err)
	staged := path + ".new"
	writeExecutable(t, staged, "v2")
	must(t, os.Chtimes(staged, info.ModTime(), info.ModTime()))
	must(t, os.Rename(staged, path))
}

// countingUpdater counts the calls that reach the wrapped updater.
func countingUpdater(checks, applies *int) stubUpdater {
	return stubUpdater{
		check: func() (string, error) {
			*checks++
			return "asset", nil
		},
		apply: func(context.Context, func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
			*applies++
			return fyneupdate.Applied{}, nil
		},
	}
}

func assertAlreadyInstalled(t *testing.T, name string, err error) {
	t.Helper()
	var updateErr *fyneupdate.Error
	if !errors.As(err, &updateErr) || updateErr.Retryable || updateErr.Summary != errUpdateInstalled().Summary {
		t.Fatalf("%s error = %v, want a final advice to restart", name, err)
	}
}

// Another window may have updated twice since this one started, leaving no
// backup behind: installing what this one offers would then downgrade.
func TestInstallGuardNoticesAChangedExecutable(t *testing.T) {
	tests := []struct {
		name        string
		change      func(t *testing.T, path string)
		wantRefused bool
	}{
		{name: "unchanged", change: func(*testing.T, string) {}},
		{name: "replaced", change: replaceExecutable, wantRefused: true},
		{name: "overwritten with another size", wantRefused: true, change: func(t *testing.T, path string) {
			info, err := os.Stat(path)
			must(t, err)
			writeExecutable(t, path, "a longer v2")
			must(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
		}},
		{name: "overwritten at another time", wantRefused: true, change: func(t *testing.T, path string) {
			info, err := os.Stat(path)
			must(t, err)
			writeExecutable(t, path, "v2")
			later := info.ModTime().Add(time.Minute)
			must(t, os.Chtimes(path, later, later))
		}},
		// The library's advice for recovering the program must get through.
		{name: "missing", change: func(t *testing.T, path string) { must(t, os.Remove(path)) }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := startedExecutable(t)
			checks, applies := 0, 0
			guard := newInstallGuard(countingUpdater(&checks, &applies), "", path)
			tc.change(t, path)

			_, checkErr := guard.Check(context.Background(), updates.Result{})
			applyErr := applyOnce(guard)

			if !tc.wantRefused {
				if checkErr != nil || applyErr != nil || checks != 1 || applies != 1 {
					t.Fatalf("Check = %v, Apply = %v with %d and %d calls; want both passed through",
						checkErr, applyErr, checks, applies)
				}
				return
			}
			assertAlreadyInstalled(t, "Check", checkErr)
			assertAlreadyInstalled(t, "Apply", applyErr)
			if checks != 0 || applies != 0 {
				t.Fatalf("inner calls = %d, %d; want none", checks, applies)
			}
		})
	}
}

func TestInstallGuardWithoutIdentity(t *testing.T) {
	tests := []struct {
		name        string
		executable  string
		wantWarning bool
	}{
		{name: "unknown path"},
		{name: "not recorded", executable: filepath.Join(t.TempDir(), "yave"), wantWarning: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			swapUpdateLogger(t, &log)
			checks, applies := 0, 0
			guard := newInstallGuard(countingUpdater(&checks, &applies), "", tc.executable)
			if tc.executable != "" {
				writeExecutable(t, tc.executable, "v1")
			}

			_, checkErr := guard.Check(context.Background(), updates.Result{})
			applyErr := applyOnce(guard)

			if checkErr != nil || applyErr != nil || checks != 1 || applies != 1 {
				t.Fatalf("Check = %v, Apply = %v with %d and %d calls; want both passed through",
					checkErr, applyErr, checks, applies)
			}
			if got := strings.Contains(log.String(), "level=WARN"); got != tc.wantWarning {
				t.Fatalf("log = %q, want warning %v", log.String(), tc.wantWarning)
			}
		})
	}
}

// The dialog checks long before the user presses Update.
func TestInstallGuardNoticesAChangeAfterCheck(t *testing.T) {
	path := startedExecutable(t)
	checks, applies := 0, 0
	guard := newInstallGuard(countingUpdater(&checks, &applies), "", path)
	if _, err := guard.Check(context.Background(), updates.Result{}); err != nil {
		t.Fatalf("Check: %v", err)
	}
	replaceExecutable(t, path)

	assertAlreadyInstalled(t, "Apply", applyOnce(guard))
	if applies != 0 {
		t.Fatalf("inner Apply calls = %d, want none", applies)
	}
}

// Only under the lock is the comparison sure to hold until the install: a
// busy lock is therefore reported before anything is compared.
func TestInstallGuardComparesUnderTheUpdateLock(t *testing.T) {
	path := startedExecutable(t)
	lockPath := filepath.Join(t.TempDir(), "update.lock")
	release, err := filelock.Acquire(lockPath)
	must(t, err)
	defer release()
	checks, applies := 0, 0
	guard := newInstallGuard(countingUpdater(&checks, &applies), lockPath, path)
	replaceExecutable(t, path)

	var updateErr *fyneupdate.Error
	if err := applyOnce(guard); !errors.As(err, &updateErr) || !updateErr.Retryable {
		t.Fatalf("Apply error = %v, want the retryable busy lock", err)
	}
}

// What the library does to the program when it undoes a failed install must
// not look like a change.
func TestInstallGuardRetriesAfterARollback(t *testing.T) {
	tests := []struct {
		name     string
		rollback func(t *testing.T, path, backup string)
	}{
		{name: "backup linked and removed", rollback: func(t *testing.T, path, backup string) {
			must(t, os.Link(path, backup))
			must(t, os.Remove(backup))
		}},
		{name: "moved aside and restored", rollback: func(t *testing.T, path, backup string) {
			must(t, os.Rename(path, backup))
			must(t, os.Rename(backup, path))
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := startedExecutable(t)
			calls := 0
			guard := newInstallGuard(stubUpdater{apply: func(context.Context, func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
				calls++
				tc.rollback(t, path, path+".go4updates.old")
				return fyneupdate.Applied{}, errors.New("replacing failed")
			}}, "", path)

			_ = applyOnce(guard)
			_ = applyOnce(guard)

			if calls != 2 {
				t.Fatalf("inner Apply calls = %d, want the retry to reach it", calls)
			}
		})
	}
}
