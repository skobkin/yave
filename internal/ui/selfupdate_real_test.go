//go:build !no_selfupdate

package ui

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	updates "github.com/skobkin/go4updates"

	appupdates "git.skobk.in/skobkin/yave/internal/updates"
)

// Installs the latest published release over a dummy executable, proving
// that the real feed, checksums and archive work with self-update. It needs
// the network, so it only runs on request:
//
//	YAVE_TEST_REAL_UPDATE=1 go test -run RealRelease -v ./internal/ui
func TestSelfUpdateFromRealRelease(t *testing.T) {
	if os.Getenv("YAVE_TEST_REAL_UPDATE") != "1" {
		t.Skip("set YAVE_TEST_REAL_UPDATE=1 to download a real release")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	manager, err := appupdates.New(appupdates.Options{CurrentVersion: "0.10.0"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := manager.CheckNow(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != updates.StatusUpdateAvailable || result.Latest == nil {
		t.Fatalf("result = %+v, want an update over 0.10.0", result)
	}

	dir := t.TempDir()
	target := filepath.Join(dir, executableName)
	old := []byte("old executable")
	if err := os.WriteFile(target, old, 0o700); err != nil { // #nosec G306 -- the dummy executable
		t.Fatal(err)
	}
	c := &Controller{}
	c.upd.lockPath = filepath.Join(dir, "update.lock")
	c.setupSelfUpdate(target)

	asset, err := c.upd.selfUpdate.Updater.Check(ctx, result)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	applied, err := c.upd.selfUpdate.Updater.Apply(ctx, result, nil)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	t.Logf("installed %s from %s at %s, backup %s", applied.Version, asset, applied.Path, applied.Backup)

	installed, err := os.ReadFile(target) // #nosec G304 -- inside the test directory
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(installed, []byte("\x7fELF")) {
		t.Fatalf("installed file (%d bytes) is not an ELF executable", len(installed))
	}
	if backup, err := os.ReadFile(applied.Backup); err != nil || !bytes.Equal(backup, old) {
		t.Fatalf("backup = %q, %v; want the previous executable", backup, err)
	}

	if err := c.upd.cleanup(ctx); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if _, err := os.Stat(applied.Backup); !os.IsNotExist(err) {
		t.Fatalf("backup after cleanup: %v, want it removed", err)
	}
}
