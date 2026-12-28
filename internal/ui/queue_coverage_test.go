package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fynetest "fyne.io/fyne/v2/test"

	"git.skobk.in/skobkin/yave/internal/ffmpeg"
	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/queue"
	"git.skobk.in/skobkin/yave/internal/transcode"
)

// Each case changes one thing that tells the approved file from another.
func TestAskedFilesHoldOnlyTheFileThatWasShown(t *testing.T) {
	shown := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	setTime := func(t *testing.T, path string, at time.Time) {
		t.Helper()
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	for name, change := range map[string]func(t *testing.T, path string){
		"rewritten with the same size": func(t *testing.T, path string) {
			writeFile(t, path, "new")
			setTime(t, path, shown.Add(time.Hour))
		},
		"replaced by rename": func(t *testing.T, path string) {
			other := path + ".other"
			writeFile(t, other, "new")
			setTime(t, other, shown)
			if err := os.Rename(other, path); err != nil {
				t.Fatal(err)
			}
		},
		"rewritten with the time kept": func(t *testing.T, path string) {
			writeFile(t, path, "longer than before")
			setTime(t, path, shown)
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out.mkv")
			writeFile(t, path, "old")
			setTime(t, path, shown)
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			asked := askedFiles{path: info}
			if !asked.holds(path) {
				t.Fatal("an untouched file holds")
			}
			change(t, path)
			if asked.holds(path) {
				t.Error("another file must not hold")
			}
		})
	}
}

func TestQueueReplacesAnApprovedSymlink(t *testing.T) {
	h := newRunHarness(t)
	writeFile(t, h.path("elsewhere"), "kept")
	if err := os.Symlink(h.path("elsewhere"), h.path("a_test.mkv")); err != nil {
		t.Skip(err)
	}
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.answer("Overwrite")
	h.finish()
	h.wantStatuses("done done")
	h.wantFile("a_test.mkv", "new a.mkv")
	h.wantFile("elsewhere", "kept")
}

func TestQueuePathsProtectMissingFiles(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	self := queue.Item{ID: 1, Input: at("self.mkv")}
	paths := newQueuePaths(
		[]queue.Item{self, {ID: 2, Input: at("unmounted.mkv")}},
		[]publishedOutput{{at("moved.mkv"), at("other.mkv")}},
	)
	for _, name := range []string{"unmounted.mkv", "moved.mkv"} {
		if !paths.taken(at(name), self) {
			t.Errorf("%s must stay taken while it is missing", name)
		}
	}
}

func TestQueueNewQueueForgetsEarlierOutputs(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.finish()
	h.c.clearQueue()
	h.queue("a.mp4", "c.mkv")
	h.start()
	h.question() // the earlier a_test.mkv is an ordinary file now
	if text := h.dialogText(); !strings.Contains(text, h.path("a_test.mkv")) {
		t.Errorf("question = %q", text)
	}
}

func TestQueueFindsAnUnpublishableTargetWhileChecking(t *testing.T) {
	h := newRunHarness(t)
	for _, name := range []string{"a_test.mkv", "b_test.mkv"} {
		if err := os.Mkdir(h.path(name), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.finish()
	h.wantStatuses("pending pending")
	if len(h.encoded) != 0 || !strings.Contains(h.item("a.mkv").Note, "not a regular file") {
		t.Errorf("encoded %v, note %q", h.encoded, h.item("a.mkv").Note)
	}
}

// The numbered name is longer than the file system takes.
func TestQueueValidatesANumberedName(t *testing.T) {
	h := newRunHarness(t)
	name := strings.Repeat("n", 255-len("_test.mkv"))
	h.queue(name+".mkv", name+".mp4")
	h.start()
	h.finish()
	h.wantStatuses("done failed")
	if note := h.item(name + ".mp4").Note; len(h.encoded) != 1 || !strings.Contains(note, "cannot access output path") {
		t.Errorf("encoded %d, note %q", len(h.encoded), note)
	}
}

func TestQueueLogUpdaterStops(t *testing.T) {
	updaters := func() int {
		stacks := make([]byte, 1<<20)
		return strings.Count(string(stacks[:runtime.Stack(stacks, true)]), "created by "+
			"git.skobk.in/skobkin/yave/internal/ui.(*Controller).startRunLogUpdates")
	}
	before := updaters()
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.finish()
	for deadline := time.Now().Add(5 * time.Second); updaters() > before; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the log updater is still running")
		}
	}
}

func TestQueueProgressPostsAreCoalesced(t *testing.T) {
	h := newRunHarness(t)
	var posts atomic.Int32
	dispatch := h.c.uiDispatch
	h.c.uiDispatch = func(f func()) {
		posts.Add(1)
		dispatch(f)
	}
	h.queue("a.mkv", "b.mkv")
	reported := make(chan int32, 2)
	h.encode = func(_ *transcode.RunControl, _ string, _ transcode.Stage, cb transcode.Callbacks) error {
		before := posts.Load()
		for range 1000 {
			cb.OnProgress(model.Progress{Percentage: 0.5})
		}
		reported <- posts.Load() - before
		return nil
	}
	h.start()
	select {
	case n := <-reported:
		// The log updater may add one of its own.
		if n > 2 {
			t.Errorf("1000 reports made %d posts", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reports piled up on the UI queue")
	}
	h.finish()
}

func TestQueueProgressDoesNotOverwriteCanceling(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	reached := make(chan string)
	release := make(chan struct{})
	h.encode = func(_ *transcode.RunControl, _ string, _ transcode.Stage, cb transcode.Callbacks) error {
		reached <- ""
		<-release
		cb.OnProgress(model.Progress{Percentage: 0.9})
		reached <- ""
		<-release
		return context.Canceled
	}
	h.start()
	h.pumpFor(reached)
	h.c.cancelConversion()
	release <- struct{}{}
	h.pumpFor(reached)
	if h.c.status.Text != "Canceling…" {
		t.Errorf("status = %q", h.c.status.Text)
	}
	release <- struct{}{}
	h.finish()
}

func TestOverwriteDialogAnswersOnce(t *testing.T) {
	for _, button := range []string{"Cancel", "Overwrite", "Auto-rename", "Skip those files", ""} {
		h := newRunHarness(t)
		var answers []string
		say := func(answer string) func() { return func() { answers = append(answers, answer) } }
		d := h.c.newOverwriteDialog("?", overwriteChoices{
			cancel: say("Cancel"), overwrite: say("Overwrite"), rename: say("Auto-rename"), skip: say("Skip those files"),
		})
		want := "Cancel"
		if button != "" {
			want = button
			fynetest.Tap(overlayButton(t, h.c.window, button))
		}
		d.Hide()
		d.Hide()
		if !slices.Equal(answers, []string{want}) {
			t.Errorf("%q answered %v", button, answers)
		}
	}
}

// The answer and the cancel both reach a run that has not looked at either.
func TestQueueCancelRightAfterTheAnswerConvertsNothing(t *testing.T) {
	// The run picks between the two at random, so a wrong pick shows in some.
	for range 16 {
		h := newRunHarness(t)
		writeFile(t, h.path("a_test.mkv"), "old")
		h.queue("a.mkv", "b.mkv")
		// The inspection posts from its own goroutine: let it, before the
		// dispatcher is replaced.
		h.pump(func() bool { return !h.c.inspecting }, "inspection")
		var asking atomic.Bool
		h.probe = func(context.Context, string) (model.MediaInfo, error) {
			asking.Store(true)
			return videoMedia(), nil
		}
		answered := make(chan struct{})
		dispatch := h.c.uiDispatch
		h.c.uiDispatch = func(f func()) {
			// Run the question on the run goroutine, ahead of its wait.
			if asking.Load() && h.c.queueDialog == nil {
				f()
				if h.c.queueDialog != nil {
					asking.Store(false)
					fynetest.Tap(overlayButton(t, h.c.window, "Overwrite"))
					h.c.cancelConversion()
					close(answered)
				}
				return
			}
			dispatch(f)
		}
		h.start()
		<-answered
		h.finish()
		h.wantStatuses("pending pending")
		if len(h.encoded) != 0 {
			t.Fatalf("converted %v after Cancel", h.encoded)
		}
	}
}

func TestQueueStartDoesNothingDuringARun(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	g := newGate()
	h.encode = gatedEncode(g, "a.mkv")
	h.start()
	<-g.reached
	control, done := h.c.runControl, h.c.runDone
	h.c.startQueue()
	if h.c.runControl != control || h.c.runDone != done {
		t.Fatal("a second run started")
	}
	g.release <- struct{}{}
	h.finish()
}

func TestQueueShowsAHiddenWindowToAsk(t *testing.T) {
	h := newRunHarness(t)
	writeFile(t, h.path("a_test.mkv"), "old")
	h.queue("a.mkv", "b.mkv")
	h.c.windowVisible = false
	h.start()
	h.question()
	if !h.c.windowVisible {
		t.Error("the question is in a hidden window")
	}
}

func TestQueueNotificationKindsHaveTheirOwnSettings(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		h := newRunHarness(t)
		h.c.config.Notifications.DisableFailed = true
		h.encode = func(*transcode.RunControl, string, transcode.Stage, transcode.Callbacks) error {
			return errors.New("broken")
		}
		h.queue("a.mkv", "b.mkv")
		h.start()
		h.finish()
		if len(h.notifier.sent) != 0 {
			t.Errorf("notifications = %v", h.notifier.sent)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		h := newRunHarness(t)
		h.c.config.Notifications.DisableCanceled = true
		h.queue("a.mkv", "b.mkv")
		started := make(chan string)
		h.encode = blockUntilCanceled(started, "")
		h.start()
		h.pumpFor(started)
		h.c.cancelConversion()
		h.finish()
		if len(h.notifier.sent) != 0 {
			t.Errorf("notifications = %v", h.notifier.sent)
		}
	})
}

func TestQueueLeavesOutRowsSkippedBeforeTheRun(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "skipped.mkv", "kept.mkv", "c.mkv")
	h.c.skipQueueItem(h.item("skipped.mkv").ID)
	h.c.skipQueueItem(h.item("kept.mkv").ID)
	g := newGate()
	h.encode = gatedEncode(g, "a.mkv")
	h.start()
	<-g.reached
	h.c.removeQueueItem(h.item("skipped.mkv").ID)
	g.release <- struct{}{}
	h.finish()
	if !strings.HasSuffix(h.c.status.Text, ": 2 converted") || strings.Contains(h.c.log.Text, "Skipped by the user") {
		t.Errorf("status %q, log %q", h.c.status.Text, h.c.log.Text)
	}
}

func TestQueueDatesFilesByTheCheck(t *testing.T) {
	h := newRunHarness(t)
	h.c.output.Text = "{dir}/{name}_{datetime}.{ext}"
	h.queue("a.mkv", "b.mkv")
	checking, encoding := newGate(), newGate()
	h.probe = gatedProbe(checking) // before b is dated
	h.encode = gatedEncode(encoding, "a.mkv")
	h.start()
	// The template counts seconds, so one has to pass to tell times apart.
	<-checking.reached
	time.Sleep(1100 * time.Millisecond)
	checking.release <- struct{}{}
	<-encoding.reached
	h.c.openInputs(files(t, h.dir, "c.mkv"), false)
	time.Sleep(1100 * time.Millisecond)
	encoding.release <- struct{}{}
	h.finish()

	stamp := regexp.MustCompile(`\d{8}-\d{6}`)
	of := func(name string) string {
		outputs := h.item(name).Outputs
		if len(outputs) != 1 {
			t.Fatalf("outputs of %s = %v", name, outputs)
		}
		return stamp.FindString(filepath.Base(outputs[0]))
	}
	if a, b, c := of("a.mkv"), of("b.mkv"), of("c.mkv"); a == "" || a != b || c <= a {
		t.Errorf("times = %q %q %q", a, b, c)
	}
}

func TestQueueReadsStopOnFirstErrorWhileItRuns(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	g := newGate()
	h.encode = func(*transcode.RunControl, string, transcode.Stage, transcode.Callbacks) error {
		g.wait()
		return errors.New("broken")
	}
	h.start()
	<-g.reached
	h.c.stopOnFirstError.Store(true)
	g.release <- struct{}{}
	h.finish()
	h.wantStatuses("failed pending")
}

func TestQueueRunsAFileAddedWhileEveryOtherFailsTheCheck(t *testing.T) {
	h := newRunHarness(t)
	h.queue("bad.mkv", "worse.mkv")
	g := newGate()
	held := false
	h.probe = func(_ context.Context, input string) (model.MediaInfo, error) {
		if filepath.Base(input) == "good.mkv" {
			return videoMedia(), nil
		}
		if !held {
			held = true
			g.wait()
		}
		return model.MediaInfo{}, errors.New("broken")
	}
	h.start()
	<-g.reached
	h.c.openInputs(files(t, h.dir, "good.mkv"), false)
	g.release <- struct{}{}
	h.finish()
	h.wantStatuses("failed failed done")
}

func TestQueueStartClearsStaleNotes(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.c.queue.SetNote(h.item("b.mkv").ID, "Will fail: yesterday")
	g := newGate()
	h.probe = gatedProbe(g)
	h.start()
	<-g.reached
	if note := h.item("b.mkv").Note; note != "" {
		t.Errorf("note = %q", note)
	}
	g.release <- struct{}{}
	h.finish()
}

func TestQueueLogsWarningsAndRenames(t *testing.T) {
	h := newRunHarness(t)
	h.c.caps.Encoders["libopus"] = model.Encoder{Name: "libopus", Media: ffmpeg.MediaAudio}
	h.c.container.Selected = model.ContainerMP4
	h.c.audioMode.Selected = model.AudioEncode
	h.c.audioEncoder.Selected = "libopus"
	h.c.audioBitrate.Selected = "128k"
	h.queue("a.mkv", "a.mov")
	h.start()
	h.finish()
	h.wantStatuses("done done")
	for _, line := range []string{"Warning: Opus in MP4 has limited player compatibility", "Auto-rename: writing to " + h.path("a_test_1.mp4")} {
		if !strings.Contains(h.c.log.Text, line) {
			t.Errorf("log has no %q:\n%s", line, h.c.log.Text)
		}
	}
}

// The probe of the last file has no later step that would notice the cancel.
func TestQueueCancelDuringTheLastProbeLeavesNoNotes(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	reached := make(chan string)
	h.probe = func(ctx context.Context, input string) (model.MediaInfo, error) {
		if filepath.Base(input) != "b.mkv" {
			return videoMedia(), nil
		}
		reached <- ""
		<-ctx.Done()
		return model.MediaInfo{}, ctx.Err()
	}
	h.start()
	h.pumpFor(reached)
	h.c.cancelConversion()
	h.finish()
	for _, item := range h.c.queue.Items() {
		if item.Note != "" {
			t.Errorf("note = %q", item.Note)
		}
	}
}

func TestQueueLateErrorAfterCancelIsACancel(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	reached := make(chan string)
	h.encode = func(control *transcode.RunControl, _ string, _ transcode.Stage, _ transcode.Callbacks) error {
		reached <- ""
		<-control.CancelContext().Done()
		return errors.New("broken pipe")
	}
	h.start()
	h.pumpFor(reached)
	h.c.cancelConversion()
	h.finish()
	h.wantStatuses("pending pending")
	if !strings.Contains(h.c.log.Text, "Canceled") || strings.Contains(h.c.log.Text, "Failed:") {
		t.Errorf("log = %q", h.c.log.Text)
	}
}

func TestSameEntry(t *testing.T) {
	one, two := t.TempDir(), t.TempDir()
	at := func(dir, name string) string { return filepath.Join(dir, name) }
	if sameEntry(at(one, "out.mkv"), at(two, "out.mkv")) {
		t.Error("one name in two folders is two entries")
	}
	writeFile(t, at(one, "case.mkv"), "x")
	if _, err := os.Lstat(at(one, "CASE.mkv")); err == nil {
		t.Skip("the file system ignores case")
	}
	if sameEntry(at(one, "new.mkv"), at(one, "NEW.mkv")) {
		t.Error("missing names that differ in case are two entries")
	}
	writeFile(t, at(one, "CASE.mkv"), "y")
	if sameEntry(at(one, "case.mkv"), at(one, "CASE.mkv")) {
		t.Error("two files whose names differ in case are two entries")
	}
}

func TestQueueProgressBarNeverMovesBack(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	reached := make(chan string)
	release := make(chan struct{})
	h.encode = func(_ *transcode.RunControl, input string, _ transcode.Stage, cb transcode.Callbacks) error {
		if filepath.Base(input) != "a.mkv" {
			return nil
		}
		for _, percentage := range []float64{0.8, 0.2} {
			cb.OnProgress(model.Progress{Percentage: percentage})
			reached <- ""
			<-release
		}
		return nil
	}
	h.start()
	for range 2 {
		h.pumpFor(reached)
		if got := h.c.runView.bar.Value; got != 0.4 {
			t.Errorf("bar = %v", got)
		}
		release <- struct{}{}
	}
	h.finish()
}

// Notes wait for the whole check, and a row skipped meanwhile takes none.
func TestQueueNotesWaitForTheWholeCheck(t *testing.T) {
	h := newRunHarness(t)
	h.queue("bad.mkv", "skipped.mkv", "c.mkv")
	g := newGate()
	held := false
	h.probe = func(_ context.Context, input string) (model.MediaInfo, error) {
		switch filepath.Base(input) {
		case "c.mkv":
			if !held {
				held = true
				g.wait()
			}
			return videoMedia(), nil
		default:
			return model.MediaInfo{}, errors.New("broken")
		}
	}
	h.start()
	<-g.reached
	if note := h.item("bad.mkv").Note; note != "" {
		t.Errorf("note during the check = %q", note)
	}
	h.c.skipQueueItem(h.item("skipped.mkv").ID)
	g.release <- struct{}{}
	h.finish()
	if note := h.item("skipped.mkv").Note; note != "" {
		t.Errorf("skipped row's note = %q", note)
	}
}

func TestQueueDoesNotCountFilesAddedAfterTheRunEnded(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.pump(func() bool { return !h.c.inspecting }, "inspection")
	h.start()
	<-h.c.runDone // the end is posted, not yet shown
	h.c.openInputs(files(t, h.dir, "late.mkv"), false)
	h.finish()
	if !strings.HasSuffix(h.c.status.Text, ": 2 converted") {
		t.Errorf("status = %q", h.c.status.Text)
	}
}

func TestQueueLogsASkippedRunningFileOnce(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	started := make(chan string)
	h.encode = blockUntilCanceled(started, "a.mkv")
	g := newGate()
	block := h.encode
	h.encode = func(control *transcode.RunControl, input string, stage transcode.Stage, cb transcode.Callbacks) error {
		if filepath.Base(input) == "b.mkv" {
			g.wait()
			return nil
		}
		return block(control, input, stage, cb)
	}
	h.start()
	h.pumpFor(started)
	id := h.item("a.mkv").ID
	h.c.skipQueueItem(id)
	<-g.reached
	h.c.removeQueueItem(id)
	g.release <- struct{}{}
	h.finish()
	if strings.Contains(h.c.log.Text, "Skipped by the user") {
		t.Errorf("log = %q", h.c.log.Text)
	}
}
