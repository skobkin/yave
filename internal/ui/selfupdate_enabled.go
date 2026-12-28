//go:build !no_selfupdate

package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"

	updates "github.com/skobkin/go4updates"
	"github.com/skobkin/go4updates/selfupdate"
	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"
	"github.com/skobkin/go4updates/ui/fyne/update/selfupdater"
)

// executableName is the name of the binary in the release archives.
const executableName = "yave"

// newSelfUpdate wires self-update into release builds. executable is the path
// resolved at startup; empty lets the library resolve it. The returned
// function retires the version replaced by an earlier update.
func newSelfUpdate(executable string) (fyneupdate.SelfUpdate, func(context.Context) error, error) {
	options := []selfupdate.Option{selfupdate.WithAppName(executableName)}
	if executable != "" {
		options = append(options, selfupdate.WithTargetPath(executable))
	}

	updater, err := selfupdate.New(options...)
	if err != nil {
		return fyneupdate.SelfUpdate{Disabled: true, DisabledReason: "Self-update could not be set up."},
			func(context.Context) error { return nil },
			fmt.Errorf("configure self-update: %w", err)
	}
	adapted := &backupAware{Updater: selfupdater.New(updater), target: executable}
	cleanup := func(ctx context.Context) error {
		return adapted.recordCleanup(updater.Cleanup(ctx))
	}
	return fyneupdate.SelfUpdate{Updater: adapted}, cleanup, nil
}

// backupAware rewords the library's answer to the backup of an earlier
// update. installGuard already answers a window whose executable it saw
// replaced; a backup met while the program is in place only calls for a
// restart, unless it cannot be removed.
type backupAware struct {
	fyneupdate.Updater

	// target is the executable being updated; empty when unknown.
	target string
	// cleanupDenied is set when this copy may not delete the backup, so that
	// a restart would only find it again.
	cleanupDenied atomic.Bool
}

// recordCleanup notes whether the startup cleanup failed for good and returns
// its error unchanged.
func (b *backupAware) recordCleanup(err error) error {
	b.cleanupDenied.Store(err != nil && permanentCleanupError(err, runtime.GOOS))
	return err
}

// Check implements fyneupdate.Updater.
func (b *backupAware) Check(ctx context.Context, result updates.Result) (string, error) {
	asset, err := b.Updater.Check(ctx, result)
	return asset, b.explain(err)
}

// Apply implements fyneupdate.Updater.
func (b *backupAware) Apply(
	ctx context.Context, result updates.Result, onProgress func(fyneupdate.Progress),
) (fyneupdate.Applied, error) {
	applied, err := b.Updater.Apply(ctx, result, onProgress)
	// Paths are reported when the program may have changed: that failure
	// must be shown as it is.
	if applied.Path == "" {
		err = b.explain(err)
	}
	return applied, err
}

// explain replaces the backup error only while the program is in place.
// Without it the library's advice to recover the backup is right.
func (b *backupAware) explain(err error) error {
	if !errors.Is(err, selfupdate.ErrBackupExists) || errors.Is(err, selfupdate.ErrReplaced) {
		return err
	}
	if info, statErr := os.Stat(b.target); statErr != nil || !info.Mode().IsRegular() {
		return err
	}
	if b.cleanupDenied.Load() {
		return &fyneupdate.Error{
			Summary: "The previous version kept by an earlier update cannot be removed: no write access to the installation directory",
			Err:     err,
		}
	}
	installed := errUpdateInstalled()
	installed.Err = err
	return installed
}
