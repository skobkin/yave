package ui

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	fynetest "fyne.io/fyne/v2/test"

	updates "github.com/skobkin/go4updates"
)

// receive fails the test instead of hanging it when nothing arrives.
func receive[T any](t *testing.T, from <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-from:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal(what)
		var none T
		return none
	}
}

func stubUpdateCheckerFactory(t *testing.T, stub *stubUpdateChecker) {
	t.Helper()
	original := newUpdateChecker
	newUpdateChecker = func(func(updates.Result)) (updateChecker, error) { return stub, nil }
	t.Cleanup(func() { newUpdateChecker = original })
}

// queuedApp hands fyne.Do functions to the test instead of running them on
// the calling goroutine, as the test driver would.
type queuedApp struct {
	fyne.App

	driver queuedDriver
}

func (a *queuedApp) Driver() fyne.Driver { return a.driver }

type queuedDriver struct {
	fyne.Driver

	queue chan func()
}

func (d queuedDriver) DoFromGoroutine(f func(), _ bool) { d.queue <- f }

func TestNewWiresSelfUpdate(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(name, filepath.Join(dir, name))
	}
	// No FFmpeg and no notification service of the host.
	t.Setenv("PATH", dir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(dir, "no-bus"))
	swapUpdateLogger(t, nil)
	stubUpdateCheckerFactory(t, &stubUpdateChecker{})

	testApp := fynetest.NewApp()
	application := &queuedApp{App: testApp, driver: queuedDriver{Driver: testApp.Driver(), queue: make(chan func(), 16)}}
	fyne.SetCurrentApp(application)
	// Later tests must not find the queuing app still current.
	t.Cleanup(func() { fynetest.NewApp() })

	c, err := New(application, nil, filepath.Join(dir, "yave"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// FFmpeg detection is the one background job New starts.
	receive(t, application.driver.queue, "detection did not finish")()

	if c.selfUpdateSettled() {
		t.Fatal("no update may be offered before the startup cleanup")
	}
	assertNewSelfUpdate(t, c)
}

// startedHook captures the hook ShowAndRun registers.
type startedHook struct {
	fyne.Lifecycle

	started func()
}

func (h *startedHook) SetOnStarted(f func()) { h.started = f }

type hookedApp struct {
	fyne.App

	lifecycle *startedHook
}

func (a hookedApp) Lifecycle() fyne.Lifecycle { return a.lifecycle }

// loopWindow stands in for the event loop: it reports the start and runs
// until the startup work is done.
type loopWindow struct {
	fyne.Window

	run func()
}

func (w loopWindow) ShowAndRun() { w.run() }

type startSignal struct {
	*stubUpdateChecker

	started chan struct{}
}

func (s startSignal) Start() {
	s.stubUpdateChecker.Start()
	close(s.started)
}

func TestShowAndRunFinishesStartupOnceStarted(t *testing.T) {
	c, stub := startupController(t)
	checker := startSignal{stubUpdateChecker: stub, started: make(chan struct{})}
	c.updateChecker = checker
	hook := &startedHook{Lifecycle: c.app.Lifecycle()}
	c.app = hookedApp{App: c.app, lifecycle: hook}
	c.window = loopWindow{Window: c.window, run: func() {
		if hook.started == nil {
			t.Error("no started hook was registered")
			return
		}
		hook.started()
		receive(t, checker.started, "the update checks did not start")
	}}

	c.ShowAndRun()

	if !c.selfUpdateSettled() || stub.starts() != 1 {
		t.Fatalf("settled = %v, starts = %d; want the startup finished", c.selfUpdateSettled(), stub.starts())
	}
}

func TestQuitDropsAManualCheckInFlight(t *testing.T) {
	c, _ := selfUpdateTestController(t)
	dispatched := make(chan func(), 1)
	c.uiDispatch = func(update func()) { dispatched <- update }
	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stubUpdateCheckerFactory(t, &stubUpdateChecker{
		checkNow: func(ctx context.Context) (updates.Result, error) {
			close(entered)
			select {
			case <-ctx.Done():
			case <-release:
			}
			return updates.Result{}, ctx.Err()
		},
	})
	c.setupUpdateChecker()

	c.checkForUpdates()
	receive(t, entered, "the check did not start")
	c.quitApplication()

	receive(t, dispatched, "quitting did not cancel the check")()
	if hasOverlay(c) {
		t.Fatal("a result arriving after quit must not reach the UI")
	}
}
