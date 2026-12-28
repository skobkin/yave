package ui

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	fynetest "fyne.io/fyne/v2/test"

	updates "github.com/skobkin/go4updates"
	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"

	"git.skobk.in/skobkin/yave/internal/app"
	"git.skobk.in/skobkin/yave/internal/filelock"
	"git.skobk.in/skobkin/yave/internal/model"
)

// stubUpdater scripts Apply, and Check when set.
type stubUpdater struct {
	check func() (string, error)
	apply func(ctx context.Context, onProgress func(fyneupdate.Progress)) (fyneupdate.Applied, error)
}

func (s stubUpdater) Check(context.Context, updates.Result) (string, error) {
	if s.check != nil {
		return s.check()
	}
	return "asset", nil
}

func (s stubUpdater) Apply(
	ctx context.Context, _ updates.Result, onProgress func(fyneupdate.Progress),
) (fyneupdate.Applied, error) {
	return s.apply(ctx, onProgress)
}

// succeeding is an updater whose Apply counts its calls and succeeds.
func succeeding(calls *int) stubUpdater {
	return stubUpdater{apply: func(context.Context, func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
		*calls++
		return fyneupdate.Applied{Version: "2.0.0"}, nil
	}}
}

func applyOnce(g *installGuard) error {
	_, err := g.Apply(context.Background(), updates.Result{}, nil)
	return err
}

// quitRecorder counts Quit calls instead of ending the application.
type quitRecorder struct {
	fyne.App

	quits int
}

func (q *quitRecorder) Quit() { q.quits++ }

// selfUpdateTestController is a shown window on a recording application.
func selfUpdateTestController(t *testing.T) (*Controller, *quitRecorder) {
	t.Helper()
	application := fynetest.NewApp()
	t.Cleanup(application.Quit)
	swapUpdateLogger(t, nil)
	recorder := &quitRecorder{App: application}

	return &Controller{
		app:           recorder,
		window:        application.NewWindow("YAVE"),
		windowVisible: true,
		configPath:    filepath.Join(t.TempDir(), "config.yaml"),
		uiDispatch:    func(update func()) { update() },
	}, recorder
}

func installingGuard() *installGuard {
	guard := &installGuard{}
	guard.installing.Store(true)

	return guard
}

func hasOverlay(c *Controller) bool {
	return c.window.Canvas().Overlays().Top() != nil
}

func releaseBuild(t *testing.T) {
	t.Helper()
	original := app.Version
	app.Version = "0.4.0"
	t.Cleanup(func() { app.Version = original })
}

func TestInstallGuardTracksInstalling(t *testing.T) {
	guard := &installGuard{}
	var seen []bool
	guard.Updater = stubUpdater{apply: func(_ context.Context, onProgress func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
		for _, stage := range []fyneupdate.Stage{
			fyneupdate.StageDownloading,
			fyneupdate.StageInstalling,
			fyneupdate.StageCompleted,
		} {
			onProgress(fyneupdate.Progress{Stage: stage})
			seen = append(seen, guard.installing.Load())
		}
		return fyneupdate.Applied{Version: "2.0.0"}, nil
	}}

	forwarded := 0
	applied, err := guard.Apply(context.Background(), updates.Result{}, func(fyneupdate.Progress) { forwarded++ })
	if err != nil || applied.Version != "2.0.0" || forwarded != 3 {
		t.Fatalf("Apply = %+v, %v with %d reports; want the stub's outcome", applied, err, forwarded)
	}
	if want := []bool{false, true, true}; len(seen) != 3 || seen[0] != want[0] || seen[1] != want[1] || seen[2] != want[2] {
		t.Fatalf("installing after each report = %v, want %v", seen, want)
	}
	if guard.installing.Load() {
		t.Fatal("installing must clear once Apply returns")
	}
}

func TestInstallGuardAllowsOneApplyAtATime(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	guard := &installGuard{Updater: stubUpdater{apply: func(context.Context, func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return fyneupdate.Applied{}, errors.New("download failed")
		}
		return fyneupdate.Applied{}, nil
	}}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = applyOnce(guard)
	}()
	<-entered

	var updateErr *fyneupdate.Error
	if err := applyOnce(guard); !errors.As(err, &updateErr) || !updateErr.Retryable {
		t.Fatalf("concurrent Apply error = %v, want a retryable update error", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("inner Apply calls = %d, want 1", got)
	}

	close(release)
	<-done
	if err := applyOnce(guard); err != nil {
		t.Fatalf("Apply after the first finished: %v", err)
	}
}

// The library would answer a second attempt with advice to recover from the
// backup the first one left behind.
func TestInstallGuardOffersNothingAfterInstall(t *testing.T) {
	calls := 0
	guard := &installGuard{Updater: succeeding(&calls)}
	if err := applyOnce(guard); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	_, checkErr := guard.Check(context.Background(), updates.Result{})
	for name, err := range map[string]error{"Check": checkErr, "Apply": applyOnce(guard)} {
		var updateErr *fyneupdate.Error
		if !errors.As(err, &updateErr) || updateErr.Retryable || !strings.Contains(updateErr.Summary, "restart") {
			t.Fatalf("%s error = %v, want a final advice to restart", name, err)
		}
	}
	if calls != 1 {
		t.Fatalf("inner Apply calls = %d, want 1", calls)
	}
}

// Another copy's cleanup can delete the files a check writes.
func TestInstallGuardChecksAgainAfterAForeignCleanup(t *testing.T) {
	swept := &fyneupdate.Error{Summary: "The update failed", Err: fs.ErrNotExist}
	denied := &fyneupdate.Error{Summary: "Cannot write", Err: fs.ErrPermission}
	tests := []struct {
		name      string
		errs      []error
		wantCalls int
		wantErr   error
	}{
		{name: "swept once", errs: []error{swept, nil}, wantCalls: 2},
		{name: "directory missing", errs: []error{swept, swept}, wantCalls: 2, wantErr: swept},
		{name: "other failure", errs: []error{denied}, wantCalls: 1, wantErr: denied},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			guard := &installGuard{Updater: stubUpdater{check: func() (string, error) {
				calls++
				return "asset", tc.errs[calls-1]
			}}}

			_, err := guard.Check(context.Background(), updates.Result{})

			if calls != tc.wantCalls || !errors.Is(err, tc.wantErr) {
				t.Fatalf("calls = %d, err = %v; want %d, %v", calls, err, tc.wantCalls, tc.wantErr)
			}
		})
	}
}

// blockedApply starts an Apply that stays running until release is closed and
// returns the context it runs with.
func blockedApply(guard *installGuard, installing bool) (ctx context.Context, release chan struct{}, finished *atomic.Bool) {
	entered := make(chan context.Context)
	release = make(chan struct{})
	finished = &atomic.Bool{}
	guard.Updater = stubUpdater{apply: func(ctx context.Context, onProgress func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
		if installing {
			onProgress(fyneupdate.Progress{Stage: fyneupdate.StageInstalling})
		}
		entered <- ctx
		<-release
		finished.Store(true)
		return fyneupdate.Applied{}, ctx.Err()
	}}
	go func() { _ = applyOnce(guard) }()

	return <-entered, release, finished
}

// awaitShutdown waits until the guard has begun shutting down.
func awaitShutdown(guard *installGuard) {
	for {
		guard.mu.Lock()
		closed := guard.closed
		guard.mu.Unlock()
		if closed {
			return
		}
		runtime.Gosched()
	}
}

func TestInstallGuardShutdown(t *testing.T) {
	tests := []struct {
		name         string
		installing   bool
		wantCanceled bool
	}{
		{name: "cancels a download", wantCanceled: true},
		{name: "waits for an installation", installing: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			guard := &installGuard{}
			ctx, release, finished := blockedApply(guard, tc.installing)

			stopped := make(chan bool)
			go func() {
				guard.shutdown()
				stopped <- finished.Load()
			}()
			awaitShutdown(guard)

			if got := ctx.Err() != nil; got != tc.wantCanceled {
				t.Fatalf("canceled = %v, want %v", got, tc.wantCanceled)
			}
			select {
			case <-stopped:
				t.Fatal("shutdown returned while Apply was still running")
			case <-time.After(20 * time.Millisecond):
			}
			close(release)
			if !<-stopped {
				t.Fatal("shutdown returned before Apply finished")
			}
			if err := applyOnce(guard); !errors.Is(err, context.Canceled) {
				t.Fatalf("Apply after shutdown = %v, want it refused", err)
			}
		})
	}
}

// After the event loop has ended fyne.Do runs on the calling goroutine, so a
// closed guard must not let progress reach the dialog.
func TestInstallGuardProgressDuringShutdown(t *testing.T) {
	guard := &installGuard{}
	entered := make(chan struct{})
	release := make(chan struct{})
	installing := true
	guard.Updater = stubUpdater{apply: func(_ context.Context, onProgress func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
		onProgress(fyneupdate.Progress{Stage: fyneupdate.StageDownloading})
		close(entered)
		<-release
		onProgress(fyneupdate.Progress{Stage: fyneupdate.StageInstalling})
		installing = guard.installing.Load()
		return fyneupdate.Applied{}, context.Canceled
	}}

	var forwarded []fyneupdate.Stage
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = guard.Apply(context.Background(), updates.Result{}, func(p fyneupdate.Progress) {
			// The dialog may call back into the guard.
			if !guard.mu.TryLock() {
				t.Error("progress was forwarded under the guard's lock")
			} else {
				guard.mu.Unlock()
			}
			forwarded = append(forwarded, p.Stage)
		})
	}()
	<-entered

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		guard.shutdown()
	}()
	awaitShutdown(guard)
	close(release)
	<-done
	<-stopped

	if len(forwarded) != 1 || forwarded[0] != fyneupdate.StageDownloading {
		t.Fatalf("forwarded stages = %v, want only the one before the shutdown", forwarded)
	}
	// The canceled run is not about to replace anything.
	if installing {
		t.Fatal("a closed guard must not report an installation")
	}
}

func TestInstallGuardHoldsTheUpdateLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.lock")
	calls := 0
	guard := &installGuard{lockPath: path}
	guard.Updater = stubUpdater{apply: func(context.Context, func(fyneupdate.Progress)) (fyneupdate.Applied, error) {
		calls++
		if _, err := filelock.Acquire(path); !errors.Is(err, filelock.ErrBusy) {
			t.Errorf("lock during Apply = %v, want it held", err)
		}
		return fyneupdate.Applied{}, errors.New("download failed")
	}}

	// Another copy of YAVE is installing.
	release, err := filelock.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	err = applyOnce(guard)
	var updateErr *fyneupdate.Error
	if !errors.As(err, &updateErr) || !updateErr.Retryable || updateErr.Summary != "Another YAVE window is installing or cleaning up an update; try again in a moment" {
		t.Fatalf("Apply while locked = %v, want a retryable refusal", err)
	}
	if calls != 0 {
		t.Fatalf("inner Apply calls = %d, want 0", calls)
	}
	release()

	// Retrying works, and a failed attempt releases the lock too.
	for range 2 {
		_ = applyOnce(guard)
	}
	if calls != 2 {
		t.Fatalf("inner Apply calls = %d, want 2", calls)
	}
	release, err = filelock.Acquire(path)
	if err != nil {
		t.Fatalf("lock after Apply: %v", err)
	}
	release()
}

// unusableLockPath lies below a regular file, so it cannot be created.
func unusableLockPath(t *testing.T) string {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	return filepath.Join(blocker, "update.lock")
}

func TestInstallGuardWithoutUsableLockStillUpdates(t *testing.T) {
	var buf bytes.Buffer
	swapUpdateLogger(t, &buf)
	calls := 0
	guard := &installGuard{Updater: succeeding(&calls), lockPath: unusableLockPath(t)}

	if err := applyOnce(guard); err != nil || calls != 1 {
		t.Fatalf("Apply = %v after %d calls, want the update to go ahead", err, calls)
	}
	if !strings.Contains(buf.String(), "level=WARN") {
		t.Fatalf("log = %q, want a warning", buf.String())
	}
}

func TestRetryCleanup(t *testing.T) {
	errBusy := errors.New("busy")
	tests := []struct {
		name      string
		failures  int
		wantCalls int
		wantErr   error
	}{
		{name: "succeeds at once", failures: 0, wantCalls: 1},
		{name: "succeeds after retries", failures: 2, wantCalls: 3},
		{name: "gives up", failures: 10, wantCalls: 3, wantErr: errBusy},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := retryCleanup(context.Background(), func(context.Context) error {
				calls++
				if calls <= tc.failures {
					return errBusy
				}
				return nil
			}, 3, time.Millisecond)

			if calls != tc.wantCalls || !errors.Is(err, tc.wantErr) {
				t.Fatalf("calls = %d, err = %v; want %d, %v", calls, err, tc.wantCalls, tc.wantErr)
			}
		})
	}
}

func TestRetryCleanupStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := retryCleanup(ctx, func(context.Context) error {
		calls++
		cancel()
		return errors.New("busy")
	}, 3, time.Hour)

	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("calls = %d, err = %v; want one canceled attempt", calls, err)
	}
}

// Retrying a hopeless cleanup would only hold up the update checks.
func TestRetryCleanupStopsOnPermanentError(t *testing.T) {
	calls := 0
	err := retryCleanup(context.Background(), func(context.Context) error {
		calls++
		return &fs.PathError{Op: "remove", Path: "/usr/bin/yave.go4updates.old", Err: syscall.EROFS}
	}, 3, time.Millisecond)

	if calls != 1 || !errors.Is(err, syscall.EROFS) {
		t.Fatalf("calls = %d, err = %v; want one failed attempt", calls, err)
	}
}

func TestPermanentCleanupError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		goos string
		want bool
	}{
		{name: "read-only filesystem", err: syscall.EROFS, goos: "linux", want: true},
		{name: "no permission", err: fs.ErrPermission, goos: "linux", want: true},
		// The replaced executable may still be running.
		{name: "no permission on Windows", err: fs.ErrPermission, goos: "windows"},
		{name: "other", err: errors.New("busy"), goos: "linux"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := permanentCleanupError(errors.Join(tc.err), tc.goos); got != tc.want {
				t.Fatalf("permanent = %v, want %v", got, tc.want)
			}
		})
	}
}

// startupController has a pending cleanup and a stub checker.
func startupController(t *testing.T) (*Controller, *stubUpdateChecker) {
	t.Helper()
	releaseBuild(t)
	c, _ := selfUpdateTestController(t)
	stub := &stubUpdateChecker{}
	c.updateChecker = stub
	c.config = model.Config{Updates: model.UpdatesConfig{CheckAutomatically: true}}
	c.upd.ready = make(chan struct{})

	return c, stub
}

func (s *stubUpdateChecker) starts() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.started
}

// Update checks start only once the startup cleanup is over, whether or not
// it succeeded: it would retire the backup of an update installed before it
// ends.
func TestFinishStartupStartsChecksAfterCleanup(t *testing.T) {
	tests := []struct {
		name       string
		cleanupErr error
	}{
		{name: "cleanup succeeded"},
		{name: "cleanup failed", cleanupErr: errors.New("locked")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, stub := startupController(t)
			c.upd.lockPath = filepath.Join(t.TempDir(), "update.lock")
			duringCleanup := -1
			c.upd.cleanup = func(context.Context) error {
				// A settings save during the cleanup must not start checks.
				c.applyUpdateCheckSetting(true)
				duringCleanup = stub.starts()
				if _, err := filelock.Acquire(c.upd.lockPath); !errors.Is(err, filelock.ErrBusy) {
					t.Errorf("lock during cleanup = %v, want it held", err)
				}
				return tc.cleanupErr
			}

			c.finishStartup(context.Background(), time.Millisecond)

			if !c.selfUpdateSettled() {
				t.Fatal("expected the startup to be settled")
			}
			if duringCleanup != 0 || stub.starts() != 1 {
				t.Fatalf("starts during cleanup = %d, after = %d; want 0 and 1", duringCleanup, stub.starts())
			}
			release, err := filelock.Acquire(c.upd.lockPath)
			if err != nil {
				t.Fatalf("lock after cleanup: %v", err)
			}
			release()
		})
	}
}

// Cleaning up now would delete the staging files of the other copy's update.
func TestFinishStartupSkipsCleanupWhileAnotherCopyUpdates(t *testing.T) {
	c, stub := startupController(t)
	c.upd.lockPath = filepath.Join(t.TempDir(), "update.lock")
	release, err := filelock.Acquire(c.upd.lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	c.upd.cleanup = func(context.Context) error {
		t.Error("cleanup ran while another copy held the lock")
		return nil
	}

	c.finishStartup(context.Background(), time.Hour)

	if !c.selfUpdateSettled() || stub.starts() != 1 {
		t.Fatalf("settled = %v, starts = %d; want checks started", c.selfUpdateSettled(), stub.starts())
	}
}

func TestFinishStartupWithoutUsableLockStillCleansUp(t *testing.T) {
	c, _ := startupController(t)
	c.upd.lockPath = unusableLockPath(t)
	cleanups := 0
	c.upd.cleanup = func(context.Context) error {
		cleanups++
		return nil
	}

	c.finishStartup(context.Background(), time.Millisecond)

	if cleanups != 1 {
		t.Fatalf("cleanups = %d, want 1", cleanups)
	}
}

func TestFinishStartupCanceledDoesNotStartChecks(t *testing.T) {
	c, stub := startupController(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c.finishStartup(ctx, time.Millisecond)

	if got := stub.starts(); got != 0 {
		t.Fatalf("starts = %d, want 0 after cancellation", got)
	}
}

func TestManualCheckWaitsForStartupCleanup(t *testing.T) {
	c, stub := startupController(t)
	dispatched := make(chan func(), 1)
	c.uiDispatch = func(update func()) { dispatched <- update }
	checked := make(chan struct{})
	stub.checkNow = func(context.Context) (updates.Result, error) {
		close(checked)
		return updates.Result{Status: updates.StatusUpToDate}, nil
	}

	c.checkForUpdates()
	select {
	case <-checked:
		t.Fatal("the check ran before the startup cleanup finished")
	case <-time.After(20 * time.Millisecond):
	}
	close(c.upd.ready)

	waitForUIUpdate(t, dispatched)()
	select {
	case <-checked:
	default:
		t.Fatal("the check did not run")
	}
}

// Update work finishing after the shutdown began must not touch the UI: once
// the event loop has ended Fyne runs dispatched functions inline.
func TestUpdateWorkIsDroppedAfterShutdown(t *testing.T) {
	c, stub := startupController(t)
	c.upd.ready = nil
	c.windowVisible = false
	c.upd.lifetime, c.upd.stop = context.WithCancel(context.Background())

	c.stopUpdateWork()

	if c.updateContext().Err() == nil {
		t.Fatal("stopUpdateWork must cancel the context of manual checks")
	}
	c.onAutoUpdateAvailable(updates.Result{Status: updates.StatusUpdateAvailable})
	c.dispatchUpdate(c.startUpdateChecks)
	if hasOverlay(c) || c.windowVisible || stub.starts() != 0 {
		t.Fatal("update work must be dropped after shutdown")
	}
}

func TestQuitIsRefusedWhileInstalling(t *testing.T) {
	c, recorder := selfUpdateTestController(t)
	c.upd.guard = installingGuard()
	c.windowVisible = false

	c.requestQuit()

	if recorder.quits != 0 {
		t.Fatalf("quits = %d, want none during an install", recorder.quits)
	}
	if !c.windowVisible || !hasOverlay(c) {
		t.Fatal("expected the window to be revealed with an explanation")
	}
}

func TestTerminateAndQuitIsRefusedWhileInstalling(t *testing.T) {
	c, recorder := selfUpdateTestController(t)
	control := &fakeConversionControl{}
	c.runControl = control
	c.upd.guard = &installGuard{}
	c.requestQuit()
	button := findButton(c.quitPrompt.Content(), "Terminate and Quit")

	// The installation begins while the prompt is open.
	c.upd.guard.installing.Store(true)
	fynetest.Tap(button)

	if recorder.quits != 0 || control.terminations != 0 {
		t.Fatalf("quits = %d, terminations = %d; want neither", recorder.quits, control.terminations)
	}
	if c.quitPrompt != nil || !hasOverlay(c) {
		t.Fatal("expected the prompt replaced by an explanation")
	}
}

// The unsaved-changes prompt is answered later, possibly during an install.
func TestQuitAfterUnsavedPromptIsRefusedWhileInstalling(t *testing.T) {
	c, recorder := dirtySelfUpdateController(t)
	c.upd.guard = &installGuard{}
	c.requestQuit()
	c.upd.guard.installing.Store(true)

	fynetest.Tap(overlayButton(t, c.window, "Discard"))

	if recorder.quits != 0 {
		t.Fatalf("quits = %d, want none during an install", recorder.quits)
	}
}

func dirtySelfUpdateController(t *testing.T) (*Controller, *quitRecorder) {
	t.Helper()
	c := dirtyTestController(t)
	application := fynetest.NewApp()
	t.Cleanup(application.Quit)
	recorder := &quitRecorder{App: application}
	c.app, c.windowVisible = recorder, true
	c.bitrate.SetText("5M")

	return c, recorder
}

// A tray click can leave the window hidden under the unsaved-changes prompt.
func TestRequestRestartRevealsAHiddenWindowToAsk(t *testing.T) {
	c, _ := dirtySelfUpdateController(t)
	c.windowVisible = false

	if err := c.requestRestart(); err != nil {
		t.Fatalf("requestRestart: %v", err)
	}

	if !c.windowVisible || !hasOverlay(c) {
		t.Fatal("expected the prompt on a visible window")
	}
}

func TestRequestRestartWhenIdle(t *testing.T) {
	c, recorder := selfUpdateTestController(t)

	if err := c.requestRestart(); err != nil {
		t.Fatalf("requestRestart: %v", err)
	}

	if !c.upd.restartRequested.Load() || recorder.quits != 1 {
		t.Fatalf("restart = %v, quits = %d; want a restart", c.upd.restartRequested.Load(), recorder.quits)
	}
}

func TestRequestRestartRefused(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(*Controller)
	}{
		{name: "while installing", prepare: func(c *Controller) { c.upd.guard = installingGuard() }},
		{name: "during a conversion", prepare: func(c *Controller) { c.runControl = &fakeConversionControl{} }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, recorder := selfUpdateTestController(t)
			tc.prepare(c)

			if err := c.requestRestart(); err == nil {
				t.Fatal("expected a refusal")
			}
			if c.upd.restartRequested.Load() || recorder.quits != 0 {
				t.Fatal("no restart or quit may happen")
			}
		})
	}
}

func TestRequestRestartWithUnsavedProfile(t *testing.T) {
	tests := []struct {
		name        string
		answer      string
		converting  bool
		wantRestart bool
	}{
		{name: "discard restarts", answer: "Discard", wantRestart: true},
		{name: "save restarts", answer: "Save", wantRestart: true},
		{name: "cancel keeps running", answer: "Cancel"},
		{name: "a conversion started meanwhile", answer: "Discard", converting: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, recorder := dirtySelfUpdateController(t)

			if err := c.requestRestart(); err != nil {
				t.Fatalf("requestRestart: %v", err)
			}
			if c.upd.restartRequested.Load() || recorder.quits != 0 {
				t.Fatal("nothing may happen before the prompt is answered")
			}
			if tc.converting {
				c.runControl = &fakeConversionControl{}
			}
			fynetest.Tap(overlayButton(t, c.window, tc.answer))

			wantQuits := 0
			if tc.wantRestart {
				wantQuits = 1
			}
			if got := c.upd.restartRequested.Load(); got != tc.wantRestart || recorder.quits != wantQuits {
				t.Fatalf("restart = %v, quits = %d; want %v, %d", got, recorder.quits, tc.wantRestart, wantQuits)
			}
		})
	}
}

// Not every way out passes the quit guard (termination signals do not), so
// an installation is also waited for after the event loop.
func TestShowAndRunWaitsForInstallation(t *testing.T) {
	c, _ := selfUpdateTestController(t)
	c.upd.guard = &installGuard{}
	c.upd.restartRequested.Store(true)
	_, release, finished := blockedApply(c.upd.guard, true)

	type outcome struct{ restart, waited bool }
	returned := make(chan outcome)
	go func() {
		restart := c.ShowAndRun()
		returned <- outcome{restart: restart, waited: finished.Load()}
	}()
	awaitShutdown(c.upd.guard)
	close(release)

	if got := <-returned; !got.restart || !got.waited {
		t.Fatalf("ShowAndRun = %+v, want a restart after the installation", got)
	}
	if !c.upd.quitting.Load() {
		t.Fatal("expected the quitting flag to be set")
	}
}

// Many tests build a bare Controller, so every new field must work unset.
func TestSelfUpdateZeroValue(t *testing.T) {
	c := &Controller{}

	if c.installing() || c.refuseWhileInstalling() || !c.selfUpdateSettled() {
		t.Fatal("a bare controller has nothing installing and nothing pending")
	}
	c.stopUpdateWork()
	c.shutdownSelfUpdate()
}

func TestLogUpdateOutcome(t *testing.T) {
	applied := fyneupdate.Applied{Version: "2.0.0", Path: "/opt/app", Backup: "/opt/app.old"}
	tests := []struct {
		name    string
		applied fyneupdate.Applied
		err     error
		want    []string
	}{
		{name: "installed", applied: applied, want: []string{"update installed", "version=2.0.0", "path=/opt/app", "backup=/opt/app.old"}},
		{name: "failed", applied: applied, err: errors.New("boom"), want: []string{"self-update failed", "error=boom", "path=/opt/app"}},
		// With paths set the executable may have changed, canceled or not.
		{name: "canceled after a change", applied: applied, err: context.Canceled, want: []string{"self-update failed", "path=/opt/app"}},
		{
			name: "canceled",
			err:  &fyneupdate.Error{Summary: "Update canceled", Err: context.Canceled},
			want: []string{"level=INFO", "self-update canceled"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			swapUpdateLogger(t, &buf)

			logUpdateOutcome(tc.applied, tc.err)

			for _, want := range tc.want {
				if !strings.Contains(buf.String(), want) {
					t.Fatalf("log = %q, want %q", buf.String(), want)
				}
			}
		})
	}
}
