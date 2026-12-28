//go:build !no_selfupdate

package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	updates "github.com/skobkin/go4updates"
	"github.com/skobkin/go4updates/selfupdate"
	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"
)

func TestSetupSelfUpdate(t *testing.T) {
	tests := []struct {
		name        string
		executable  string
		wantRestart bool
	}{
		{name: "known executable", executable: filepath.Join(t.TempDir(), "yave"), wantRestart: true},
		// Without the startup path there is nothing safe to relaunch.
		{name: "unknown executable", executable: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &Controller{}
			c.upd.lockPath = "/nonexistent/update.lock"

			c.setupSelfUpdate(tc.executable)

			if c.upd.guard == nil || c.upd.selfUpdate.Updater != c.upd.guard {
				t.Fatal("expected the dialog to update through the install guard")
			}
			if c.upd.guard.lockPath != c.upd.lockPath || c.upd.lockPath == "" {
				t.Fatalf("lock paths = %q, %q; want the guard to share it", c.upd.guard.lockPath, c.upd.lockPath)
			}
			if c.upd.selfUpdate.Disabled || c.upd.selfUpdate.OnApplied == nil || c.upd.cleanup == nil {
				t.Fatalf("self-update = %+v, want outcome logging and cleanup", c.upd.selfUpdate)
			}
			if got := c.upd.selfUpdate.Restart != nil; got != tc.wantRestart {
				t.Fatalf("restart offered = %v, want %v", got, tc.wantRestart)
			}
			if c.selfUpdateSettled() {
				t.Fatal("no update may be offered before the startup cleanup")
			}
		})
	}
}

// The guard set up at startup must know the file it was started from.
func TestSetupSelfUpdateRecordsTheExecutable(t *testing.T) {
	swapUpdateLogger(t, nil)
	path := startedExecutable(t)
	c := &Controller{}
	c.setupSelfUpdate(path)
	checks, applies := 0, 0
	c.upd.guard.Updater = countingUpdater(&checks, &applies)
	replaceExecutable(t, path)

	_, err := c.upd.guard.Check(context.Background(), updates.Result{})

	assertAlreadyInstalled(t, "Check", err)
}

func assertNewSelfUpdate(t *testing.T, c *Controller) {
	t.Helper()
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cache, "yave", "update.lock"); c.upd.guard == nil || c.upd.guard.lockPath != want {
		t.Fatalf("guard = %+v, want one locking %q", c.upd.guard, want)
	}
}

// installedResult offers a release with an asset for this platform.
func installedResult() updates.Result {
	asset := updates.Asset{Name: "yave_9.0.0_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"}

	return updates.Result{
		Status: updates.StatusUpdateAvailable,
		Latest: &updates.Release{Version: "9.0.0", Assets: []updates.Asset{asset}},
	}
}

// executableWithBackup is what another copy's update leaves until the new
// version starts.
func executableWithBackup(t *testing.T, targetExists bool) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "yave")
	files := []string{target + ".go4updates.old"}
	if targetExists {
		files = append(files, target)
	}
	for _, path := range files {
		if err := os.WriteFile(path, []byte("x"), 0o700); err != nil { // #nosec G306 -- a dummy executable
			t.Fatal(err)
		}
	}

	return target
}

func assertInstalledElsewhere(t *testing.T, err error, targetExists bool) {
	t.Helper()
	var updateErr *fyneupdate.Error
	if !errors.As(err, &updateErr) || !errors.Is(err, selfupdate.ErrBackupExists) {
		t.Fatalf("error = %v, want an update error keeping its cause", err)
	}
	restart := updateErr.Summary == "An update is already installed; restart YAVE to use it"
	if restart != targetExists {
		t.Fatalf("summary = %q with target present %v", updateErr.Summary, targetExists)
	}
	if targetExists && updateErr.Retryable {
		t.Fatal("trying again cannot help before a restart")
	}
}

// Another window's update leaves a backup behind. While the program is in
// place that only calls for a restart; without it the library's advice to
// recover it stands.
func TestBackupOfAnotherCopyAsksForRestart(t *testing.T) {
	for _, targetExists := range []bool{true, false} {
		t.Run(fmt.Sprintf("target present %v", targetExists), func(t *testing.T) {
			target := executableWithBackup(t, targetExists)
			selfUpdate, _, err := newSelfUpdate(target)
			if err != nil {
				t.Fatal(err)
			}

			_, err = selfUpdate.Updater.Check(context.Background(), installedResult())

			assertInstalledElsewhere(t, err, targetExists)
		})
	}
}

// Restarting only repeats a cleanup that lacks the permission to delete the
// backup, so it must not be advised.
func TestBackupThatCannotBeRemoved(t *testing.T) {
	tests := []struct {
		name        string
		cleanupErr  error
		wantRestart bool
	}{
		{name: "cleanup succeeded", wantRestart: true},
		{name: "cleanup may succeed later", cleanupErr: errors.New("busy"), wantRestart: true},
		{name: "read-only filesystem", cleanupErr: errors.Join(syscall.EROFS)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			selfUpdate, _, err := newSelfUpdate(executableWithBackup(t, true))
			if err != nil {
				t.Fatal(err)
			}
			updater, ok := selfUpdate.Updater.(*backupAware)
			if !ok {
				t.Fatalf("updater = %T, want *backupAware", selfUpdate.Updater)
			}
			if got := updater.recordCleanup(tc.cleanupErr); got != tc.cleanupErr { //nolint:errorlint // the very same error must come back
				t.Fatalf("recordCleanup = %v, want %v", got, tc.cleanupErr)
			}

			_, err = updater.Check(context.Background(), installedResult())

			var updateErr *fyneupdate.Error
			if !errors.As(err, &updateErr) || !errors.Is(err, selfupdate.ErrBackupExists) || updateErr.Retryable {
				t.Fatalf("error = %v, want a final update error keeping its cause", err)
			}
			if got := updateErr.Summary == errUpdateInstalled().Summary; got != tc.wantRestart {
				t.Fatalf("summary = %q, want restart advice %v", updateErr.Summary, tc.wantRestart)
			}
		})
	}
}

// The cleanup newSelfUpdate returns must feed that decision.
func TestCleanupRecordsMissingPermission(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs directory permissions that apply to this user")
	}
	target := executableWithBackup(t, true)
	dir := filepath.Dir(target)
	if err := os.Chmod(dir, 0o500); err != nil { // #nosec G302 -- a directory needs its execute bit
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // #nosec G302 -- restored so it can be removed
	selfUpdate, cleanup, err := newSelfUpdate(target)
	if err != nil {
		t.Fatal(err)
	}

	if err := cleanup(context.Background()); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("cleanup = %v, want a permission error", err)
	}
	_, err = selfUpdate.Updater.Check(context.Background(), installedResult())

	var updateErr *fyneupdate.Error
	if !errors.As(err, &updateErr) || updateErr.Summary == errUpdateInstalled().Summary {
		t.Fatalf("error = %v, want no advice to restart", err)
	}
}

// Apply only meets the backup after a download, so the library's answer is
// scripted.
func TestBackupDuringApply(t *testing.T) {
	backupExists := &fyneupdate.Error{Summary: "A previous update is awaiting confirmation.", Err: selfupdate.ErrBackupExists}
	replaced := &fyneupdate.Error{Summary: "did not finish", Err: errors.Join(selfupdate.ErrReplaced, selfupdate.ErrBackupExists)}
	tests := []struct {
		name         string
		targetExists bool
		applied      fyneupdate.Applied
		err          error
		wantKept     bool
	}{
		{name: "target present", targetExists: true, err: backupExists},
		{name: "target missing", err: backupExists, wantKept: true},
		// The program may have changed: never talk that down.
		{name: "replaced", targetExists: true, err: replaced, wantKept: true},
		{name: "paths reported", targetExists: true, applied: fyneupdate.Applied{Path: "/opt/yave"}, err: backupExists, wantKept: true},
		{name: "success", targetExists: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			updater := &backupAware{
				target: executableWithBackup(t, tc.targetExists),
				Updater: stubUpdater{apply: func(context.Context, func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
					return tc.applied, tc.err
				}},
			}

			applied, err := updater.Apply(context.Background(), installedResult(), nil)

			if applied != tc.applied {
				t.Fatalf("applied = %+v, want %+v", applied, tc.applied)
			}
			switch {
			case tc.wantKept || tc.err == nil:
				if err != tc.err { //nolint:errorlint // the very same error must come back
					t.Fatalf("error = %v, want the library's", err)
				}
			default:
				assertInstalledElsewhere(t, err, true)
			}
		})
	}
}

// The names GoReleaser publishes must keep matching the name self-update
// looks for.
func TestReleaseAssetNameMatches(t *testing.T) {
	name := "yave_0.10.1_linux_amd64.tar.gz"

	if !selfupdate.MatchAssetName(name, executableName, "linux", "amd64") {
		t.Fatalf("asset %q does not match linux/amd64 of %q", name, executableName)
	}
}
