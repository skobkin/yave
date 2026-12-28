package ui

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fyne.io/fyne/v2/dialog"

	updates "github.com/skobkin/go4updates"
	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"

	"git.skobk.in/skobkin/yave/internal/filelock"
)

const (
	// cleanupAttempts and cleanupRetryDelay cover a just-restarted
	// application: the previous process may still be exiting while the
	// backup of the replaced executable is being retired.
	cleanupAttempts   = 5
	cleanupRetryDelay = 2 * time.Second
)

// selfUpdateState is the self-update and shutdown state of the controller.
// The zero value works: no self-update and nothing pending.
type selfUpdateState struct {
	// selfUpdate configures the Update action of the release dialog.
	selfUpdate fyneupdate.SelfUpdate
	// guard serializes installs and blocks exiting mid-install; nil when
	// the build has no self-update.
	guard *installGuard
	// cleanup retires the version replaced by an earlier update.
	cleanup func(context.Context) error
	// lockPath is the lock file shared with other running copies; empty
	// means no locking.
	lockPath string
	// ready is closed once the startup cleanup is over; nil means no
	// cleanup is pending.
	ready chan struct{}

	// lifetime bounds manual checks to the application's life; stop cancels
	// it. nil means unbounded.
	lifetime context.Context
	stop     context.CancelFunc
	// quitting is set once the application shuts down: update work that
	// finishes afterwards must not touch the UI, as Fyne runs fyne.Do
	// functions inline on the calling goroutine once the loop has ended.
	quitting atomic.Bool

	// restartRequested is set when the user chose Restart in the dialog.
	restartRequested atomic.Bool
}

// installGuard lets one update run at a time, as several update dialogs and
// several copies of YAVE can be open, offers nothing more once one is
// installed, and keeps the application from exiting halfway through
// replacing its executable.
type installGuard struct {
	fyneupdate.Updater

	// lockPath is the lock file held during Apply; empty means none.
	lockPath string

	// executable is the file YAVE was started from and started its identity
	// then; started is nil when unknown.
	executable string
	started    fs.FileInfo

	installing atomic.Bool
	installed  atomic.Bool

	mu sync.Mutex
	// cancel stops the running Apply and done is closed once it returns;
	// both are nil while none runs.
	cancel context.CancelFunc
	done   chan struct{}
	// closed is set once the application is shutting down.
	closed bool
}

// newInstallGuard records which file executable is now, so that a later
// replacement is noticed; empty records nothing.
func newInstallGuard(updater fyneupdate.Updater, lockPath, executable string) *installGuard {
	g := &installGuard{Updater: updater, lockPath: lockPath, executable: executable}
	if executable == "" {
		return g
	}
	info, err := os.Stat(executable)
	// Windows reads the file ID only when first compared, and by path: compare
	// now, or a replacement's ID would be read later.
	if err == nil && !os.SameFile(info, info) {
		err = errors.New("the file cannot be identified")
	}
	if err != nil {
		updateLogger.Warn("record the executable; an update by another window may go unnoticed", "error", err)
		return g
	}
	g.started = info
	return g
}

// replaced reports whether another file has taken the executable's place since
// startup, as another window's update does. Its backup is gone once the new
// version has started, so nothing else would stop a downgrade. A missing file
// is left to the library, which advises how to recover it.
func (g *installGuard) replaced() bool {
	if g.started == nil {
		return false
	}
	now, err := os.Stat(g.executable)
	if err != nil {
		return false
	}
	// An inode can be reused and a file overwritten in place.
	return !os.SameFile(g.started, now) ||
		now.Size() != g.started.Size() || !now.ModTime().Equal(g.started.ModTime())
}

// Check implements fyneupdate.Updater.
func (g *installGuard) Check(ctx context.Context, result updates.Result) (string, error) {
	if g.installed.Load() || g.replaced() {
		// The library would only find the backup and advise recovery, or,
		// with the backup gone, offer what may be a downgrade.
		return "", errUpdateInstalled()
	}
	asset, err := g.Updater.Check(ctx, result)
	if errors.Is(err, fs.ErrNotExist) {
		// Another copy's startup cleanup sweeps the files this check writes
		// beside the executable. It does so once, so checking again helps.
		return g.Updater.Check(ctx, result)
	}
	return asset, err
}

// Apply implements fyneupdate.Updater.
func (g *installGuard) Apply(
	ctx context.Context, result updates.Result, onProgress func(fyneupdate.Progress),
) (fyneupdate.Applied, error) {
	ctx, finish, err := g.begin(ctx)
	if err != nil {
		return fyneupdate.Applied{}, err
	}
	defer finish()

	release, busy := lockUpdates(g.lockPath)
	if busy {
		return fyneupdate.Applied{}, &fyneupdate.Error{
			Summary:   "Another YAVE window is installing or cleaning up an update; try again in a moment",
			Retryable: true,
		}
	}
	defer release()

	// While the lock is held, no other window replaces the executable after
	// this comparison.
	if g.replaced() {
		return fyneupdate.Applied{}, errUpdateInstalled()
	}

	applied, err := g.Updater.Apply(ctx, result, func(p fyneupdate.Progress) {
		if p.Stage == fyneupdate.StageInstalling {
			g.markInstalling()
		}
		// After the event loop has ended fyne.Do runs inline on this
		// goroutine, so a closing application gets no more reports.
		if onProgress != nil && !g.isClosed() {
			onProgress(p)
		}
	})
	if err == nil {
		g.installed.Store(true)
	}
	return applied, err
}

// begin claims the single Apply slot. The returned function releases it.
func (g *installGuard) begin(ctx context.Context) (context.Context, func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	switch {
	case g.closed:
		return nil, nil, context.Canceled
	case g.installed.Load():
		return nil, nil, errUpdateInstalled()
	case g.done != nil:
		return nil, nil, &fyneupdate.Error{
			Summary:   "Another update attempt is still running; try again in a moment",
			Retryable: true,
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	g.cancel, g.done = cancel, done

	return ctx, func() {
		cancel()

		g.mu.Lock()
		defer g.mu.Unlock()
		g.installing.Store(false)
		g.cancel, g.done = nil, nil
		close(done)
	}, nil
}

func (g *installGuard) isClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.closed
}

// markInstalling records that the executable is about to be replaced.
// During a shutdown the run is already canceled, which the installer honors.
func (g *installGuard) markInstalling() {
	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.closed {
		g.installing.Store(true)
	}
}

// shutdown cancels an update that is not installing yet, waits for the
// running one to return, and refuses later ones.
func (g *installGuard) shutdown() {
	g.mu.Lock()
	g.closed = true
	if g.cancel != nil && !g.installing.Load() {
		g.cancel()
	}
	done := g.done
	g.mu.Unlock()

	if done != nil {
		<-done
	}
}

// errUpdateInstalled is the answer once nothing is left to do but restart.
func errUpdateInstalled() *fyneupdate.Error {
	return &fyneupdate.Error{Summary: "An update is already installed; restart YAVE to use it"}
}

// updateLockPath is the lock file shared by all running copies, or empty when
// there is no cache directory to put it in.
func updateLockPath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		updateLogger.Warn("locate the update lock; updating without one", "error", err)
		return ""
	}
	return filepath.Join(dir, "yave", "update.lock")
}

// lockUpdates takes the update lock without waiting. busy reports that
// another copy holds it; otherwise release is never nil. An unusable lock
// file must not stop updates, so it only draws a warning.
func lockUpdates(path string) (release func(), busy bool) {
	unlocked := func() {}
	if path == "" {
		return unlocked, false
	}
	release, err := filelock.Acquire(path)
	switch {
	case errors.Is(err, filelock.ErrBusy):
		return nil, true
	case err != nil:
		updateLogger.Warn("lock updates; continuing without the lock", "error", err)
		return unlocked, false
	}
	return release, false
}

// setupSelfUpdate builds the dialog's self-update options for this build.
// executable is the path resolved at startup; empty offers no restart.
// Failures leave the update action disabled and never stop startup.
func (c *Controller) setupSelfUpdate(executable string) {
	selfUpdate, cleanup, err := newSelfUpdate(executable)
	if err != nil {
		updateLogger.Warn("set up self-update", "error", err)
	}

	if selfUpdate.Updater == nil {
		// Nothing to protect, so no lock file either.
		c.upd.lockPath = ""
	} else {
		c.upd.guard = newInstallGuard(selfUpdate.Updater, c.upd.lockPath, executable)
		selfUpdate.Updater = c.upd.guard
		selfUpdate.OnApplied = logUpdateOutcome
		if executable != "" {
			selfUpdate.Restart = c.requestRestart
		}
	}

	c.upd.selfUpdate = selfUpdate
	c.upd.cleanup = cleanup
	c.upd.ready = make(chan struct{})
}

// finishStartup retires the version replaced by an earlier update and then
// starts periodic checks. No update may be offered before the cleanup is
// over, as it retires whatever backup it finds. Runs outside the UI thread.
func (c *Controller) finishStartup(ctx context.Context, retryDelay time.Duration) {
	c.cleanUpEarlierUpdate(ctx, retryDelay)
	if c.upd.ready != nil {
		close(c.upd.ready)
	}
	if ctx.Err() != nil {
		return
	}
	c.dispatchUpdate(c.startUpdateChecks)
}

// cleanUpEarlierUpdate runs the cleanup under the update lock: it deletes
// every staging file beside the executable, including another copy's.
func (c *Controller) cleanUpEarlierUpdate(ctx context.Context, retryDelay time.Duration) {
	if c.upd.cleanup == nil {
		return
	}
	release, busy := lockUpdates(c.upd.lockPath)
	if busy {
		updateLogger.Info("another YAVE window is installing or cleaning up an update; leaving the cleanup to the next start")
		return
	}
	defer release()

	if err := retryCleanup(ctx, c.upd.cleanup, cleanupAttempts, retryDelay); err != nil && ctx.Err() == nil {
		updateLogger.Warn("clean up after an earlier update", "error", err)
	}
}

// retryCleanup runs cleanup until it succeeds, attempts run out, ctx ends, or
// it fails in a way that waiting cannot fix: updates stay unavailable
// meanwhile.
func retryCleanup(
	ctx context.Context, cleanup func(context.Context) error, attempts int, delay time.Duration,
) error {
	for attempt := 1; ; attempt++ {
		err := cleanup(ctx)
		if err == nil || attempt >= attempts || permanentCleanupError(err, runtime.GOOS) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(delay):
		}
	}
}

// permanentCleanupError reports whether cleaning up again cannot help. A
// read-only filesystem refuses even to delete a file that does not exist. On
// Windows a permission error may only mean that the replaced executable is
// still running.
func permanentCleanupError(err error, goos string) bool {
	return errors.Is(err, syscall.EROFS) || (goos != "windows" && errors.Is(err, fs.ErrPermission))
}

// selfUpdateSettled reports whether the startup cleanup is over.
func (c *Controller) selfUpdateSettled() bool {
	if c.upd.ready == nil {
		return true
	}
	select {
	case <-c.upd.ready:
		return true
	default:
		return false
	}
}

// waitSelfUpdate blocks until the startup cleanup is over or ctx ends.
func (c *Controller) waitSelfUpdate(ctx context.Context) {
	if c.upd.ready == nil {
		return
	}
	select {
	case <-c.upd.ready:
	case <-ctx.Done():
	}
}

// logUpdateOutcome records each attempt, also those whose dialog was closed.
// Runs on the goroutine that applied the update.
func logUpdateOutcome(applied fyneupdate.Applied, err error) {
	// A canceled run that may have changed the executable is still a
	// failure.
	if errors.Is(err, context.Canceled) && applied.Path == "" {
		updateLogger.Info("self-update canceled")
		return
	}
	if err != nil {
		// The paths are set only when the executable may have changed.
		updateLogger.Warn("self-update failed", "error", err, "path", applied.Path, "backup", applied.Backup)
		return
	}
	updateLogger.Info("update installed", "version", applied.Version, "path", applied.Path, "backup", applied.Backup)
}

// requestRestart is the dialog's Restart action. It quits, after the unsaved
// changes prompt if needed, and ShowAndRun then reports that the new version
// is to be started. Runs on the UI thread.
func (c *Controller) requestRestart() error {
	if err := c.restartBlocker(); err != nil {
		return err
	}
	if c.profileDirty() {
		c.revealMainWindowIfHidden()
	}
	c.guardUnsavedProfile(c.restartNow)
	return nil
}

// restartBlocker names what a restart would interrupt.
func (c *Controller) restartBlocker() error {
	switch {
	case c.installing():
		return errors.New("an update is still being installed")
	case c.runControl != nil:
		return errors.New("a conversion is running; restart YAVE once it has finished")
	}
	return nil
}

// restartNow runs once nothing is left to ask. It checks again, as a
// conversion or another install may have started while the prompt was open.
func (c *Controller) restartNow() {
	if err := c.restartBlocker(); err != nil {
		dialog.ShowError(err, c.window)
		return
	}
	c.upd.restartRequested.Store(true)
	c.quitApplication()
}

func (c *Controller) installing() bool {
	return c.upd.guard != nil && c.upd.guard.installing.Load()
}

// refuseWhileInstalling reports whether an update is being installed,
// telling the user why the application stays open.
func (c *Controller) refuseWhileInstalling() bool {
	if !c.installing() {
		return false
	}
	c.revealMainWindowIfHidden()
	dialog.ShowInformation("Update in progress",
		"An update is being installed. Quit once it has finished.", c.window)
	return true
}

// quitUnlessInstalling is quitApplication for quit paths answered later than
// they were asked.
func (c *Controller) quitUnlessInstalling() {
	if c.refuseWhileInstalling() {
		return
	}
	c.quitApplication()
}

// stopUpdateWork marks the shutdown and cancels in-flight manual checks.
// Safe to call more than once.
func (c *Controller) stopUpdateWork() {
	c.upd.quitting.Store(true)
	if c.upd.stop != nil {
		c.upd.stop()
	}
}

// shutdownSelfUpdate stops accepting updates and waits for a running one.
func (c *Controller) shutdownSelfUpdate() {
	if c.upd.guard != nil {
		c.upd.guard.shutdown()
	}
}

// updateContext is the context of update work bound to the application.
func (c *Controller) updateContext() context.Context {
	if c.upd.lifetime == nil {
		return context.Background()
	}
	return c.upd.lifetime
}

// dispatchUpdate is dispatchUI for update work: the function is dropped when
// the application is already shutting down.
func (c *Controller) dispatchUpdate(fn func()) {
	c.dispatchUI(func() {
		if c.upd.quitting.Load() {
			return
		}
		fn()
	})
}
