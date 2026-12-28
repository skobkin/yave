package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	fynetest "fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"git.skobk.in/skobkin/yave/internal/ffmpeg"
	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/queue"
	"git.skobk.in/skobkin/yave/internal/transcode"
	"git.skobk.in/skobkin/yave/internal/vaapi"
)

// runHarness is a controller whose queue runs touch neither ffmpeg nor
// ffprobe. FFmpeg is stood in for by runStages, which writes "new <input>" to
// the staged file and publishes it.
type runHarness struct {
	t        *testing.T
	c        *Controller
	dir      string
	updates  <-chan func()
	notifier *fakeNotifier
	// probe and encode, when set, run on the run goroutine before the
	// defaults; an error from them is the step's result.
	probe  func(ctx context.Context, input string) (model.MediaInfo, error)
	encode func(control *transcode.RunControl, input string, stage transcode.Stage, cb transcode.Callbacks) error
	// What was encoded, in order. Read it once the run is over.
	encoded []string
	args    map[string][]string
}

func newRunHarness(t *testing.T) *runHarness {
	t.Helper()
	c, dir, updates := exportTestController(t)
	c.app = fyne.CurrentApp()
	c.window = fynetest.NewWindow(nil)
	c.window.Resize(fyne.NewSize(900, 700))
	c.configPath = filepath.Join(t.TempDir(), "config.yaml")
	c.config.FFmpeg.FFprobePath = filepath.Join(dir, "no-ffprobe")
	c.caps = model.Capabilities{
		FFmpegPath: "/usr/bin/ffmpeg",
		Encoders:   map[string]model.Encoder{"libx264": {Name: "libx264", Media: ffmpeg.MediaVideo}},
	}
	c.media, c.inputPath = model.MediaInfo{}, ""
	c.showAllFiles = widget.NewCheck("All files", nil)
	c.videoEncoder.Selected = "libx264"
	c.audioMode.Selected = model.AudioCopy
	c.subtitles.Selected = model.SubtitleNone
	c.noticeHook = func(string, string) {}
	c.status.SetText("Idle") // as the window starts
	notifier := &fakeNotifier{}
	c.notifier = notifier
	c.notifyGo = func(send func()) { send() }
	h := &runHarness{t: t, c: c, dir: dir, updates: updates, notifier: notifier, args: map[string][]string{}}
	c.probe = func(ctx context.Context, _, input string) (model.MediaInfo, error) {
		if h.probe != nil {
			return h.probe(ctx, input)
		}
		return videoMedia(), nil
	}
	c.runStages = func(control *transcode.RunControl, stages []transcode.Stage, cb transcode.Callbacks) error {
		for i, stage := range stages {
			input := stage.Plan.Args[slices.Index(stage.Plan.Args, "-i")+1]
			h.encoded = append(h.encoded, filepath.Base(input))
			h.args[filepath.Base(input)] = stage.Plan.Args
			var err error
			if h.encode != nil {
				err = h.encode(control, input, stage, cb)
			}
			if err == nil {
				err = os.WriteFile(stage.Plan.OutputPath, []byte("new "+filepath.Base(input)), 0o600)
			}
			if err == nil && stage.Publish != nil {
				err = stage.Publish()
			}
			cb.OnStageDone(i, len(stages), stage, err)
			if err != nil {
				return err
			}
		}
		return nil
	}
	// Whatever a test leaves running must end before its directory goes.
	t.Cleanup(func() {
		if c.runControl != nil {
			c.quitApplication()
		}
	})
	return h
}

func videoMedia() model.MediaInfo {
	return model.MediaInfo{
		Duration:     30 * time.Second,
		VideoStreams: []model.VideoStream{{Codec: "h264", Width: 1280, Height: 720, PixelFormat: "yuv420p"}},
		AudioStreams: []model.AudioStream{{Codec: "aac"}},
	}
}

func (h *runHarness) path(name string) string { return filepath.Join(h.dir, name) }

// queue creates the named files and drops them on the window.
func (h *runHarness) queue(names ...string) {
	h.t.Helper()
	paths := files(h.t, h.dir, names...)
	h.c.openInputs(paths, false)
}

func (h *runHarness) pump(cond func() bool, what string) {
	h.t.Helper()
	if cond() {
		return
	}
	pumpUntil(h.t, h.updates, cond, what)
}

func (h *runHarness) start() {
	h.t.Helper()
	h.c.startConversion()
	if h.c.runControl == nil {
		h.t.Fatalf("no run started; status %q", h.c.status.Text)
	}
}

func (h *runHarness) finish() {
	h.t.Helper()
	h.pump(func() bool { return h.c.runControl == nil }, "queue run")
	<-h.c.runDone
	h.noStaging()
}

func (h *runHarness) question() {
	h.t.Helper()
	h.pump(func() bool { return h.c.queueDialog != nil || h.c.runControl == nil }, "overwrite question")
	if h.c.queueDialog == nil {
		h.t.Fatalf("no question; status %q", h.c.status.Text)
	}
}

func (h *runHarness) answer(button string) {
	h.t.Helper()
	h.question()
	fynetest.Tap(overlayButton(h.t, h.c.window, button))
}

// dialogText is what the open dialog says.
func (h *runHarness) dialogText() string {
	h.t.Helper()
	var texts []string
	for _, object := range releaseDialogObjects(h.t, h.c.window) {
		if label, ok := object.(*widget.Label); ok {
			texts = append(texts, label.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func (h *runHarness) noStaging() {
	h.t.Helper()
	left, err := filepath.Glob(filepath.Join(h.dir, "yave-export-*"))
	if err != nil || len(left) != 0 {
		h.t.Fatalf("staging directories left: %v %v", left, err)
	}
}

func (h *runHarness) statuses() string {
	var all []string
	for _, item := range h.c.queue.Items() {
		all = append(all, item.Status.String())
	}
	return strings.Join(all, " ")
}

func (h *runHarness) wantStatuses(want string) {
	h.t.Helper()
	if got := h.statuses(); got != want {
		h.t.Errorf("statuses = %q, want %q (items %+v)", got, want, h.c.queue.Items())
	}
}

func (h *runHarness) wantFile(name, content string) {
	h.t.Helper()
	if got := readFile(h.t, h.path(name)); got != content {
		h.t.Errorf("%s = %q, want %q", name, got, content)
	}
}

func (h *runHarness) wantNoFile(name string) {
	h.t.Helper()
	if _, err := os.Lstat(h.path(name)); !os.IsNotExist(err) {
		h.t.Errorf("%s must not exist (%v)", name, err)
	}
}

func (h *runHarness) wantNotification(summary, part string) {
	h.t.Helper()
	sent := h.notifier.sent
	if len(sent) != 1 || sent[0][0] != summary || !strings.Contains(sent[0][1], part) {
		h.t.Errorf("notifications = %v, want one %q with %q", sent, summary, part)
	}
}

func (h *runHarness) item(name string) queue.Item {
	h.t.Helper()
	for _, item := range h.c.queue.Items() {
		if filepath.Base(item.Input) == name {
			return item
		}
	}
	h.t.Fatalf("%s is not queued", name)
	return queue.Item{}
}

// blockUntilCanceled is an encode that lasts until its file is stopped.
func blockUntilCanceled(started chan<- string, only string) func(*transcode.RunControl, string, transcode.Stage, transcode.Callbacks) error {
	return func(control *transcode.RunControl, input string, _ transcode.Stage, _ transcode.Callbacks) error {
		if only != "" && filepath.Base(input) != only {
			return nil
		}
		started <- filepath.Base(input)
		<-control.CancelContext().Done()
		return context.Canceled
	}
}

// gate holds a step on the run goroutine until the test lets it go.
type gate struct{ reached, release chan struct{} }

func newGate() gate { return gate{make(chan struct{}), make(chan struct{})} }

func (g gate) wait() { g.reached <- struct{}{}; <-g.release }

func gatedEncode(g gate, only string) func(*transcode.RunControl, string, transcode.Stage, transcode.Callbacks) error {
	return func(_ *transcode.RunControl, input string, _ transcode.Stage, _ transcode.Callbacks) error {
		if filepath.Base(input) == only {
			g.wait()
		}
		return nil
	}
}

func gatedProbe(g gate) func(context.Context, string) (model.MediaInfo, error) {
	held := false
	return func(_ context.Context, input string) (model.MediaInfo, error) {
		if !held {
			held = true
			g.wait()
		}
		return videoMedia(), nil
	}
}

func TestQueueRunConvertsEveryFile(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.c.tabs.SelectIndex(0)
	h.start()
	if h.c.status.Text != "Checking 1 of 2" || !h.c.queueRunning || h.c.start.Visible() || h.c.cancel.Disabled() {
		t.Fatalf("running state: status %q", h.c.status.Text)
	}
	h.finish()

	h.wantStatuses("done done")
	h.wantFile("a_test.mkv", "new a.mkv")
	h.wantFile("b_test.mkv", "new b.mkv")
	h.wantFile("a.mkv", "x")
	if !strings.HasPrefix(h.c.status.Text, "Queue finished in ") || !strings.HasSuffix(h.c.status.Text, ": 2 converted") {
		t.Errorf("status = %q", h.c.status.Text)
	}
	h.wantNotification("Queue finished", "2 converted")
	if !h.c.openFolder.Visible() || !h.c.playOutput.Visible() || h.c.runResult.Visible() || len(h.c.lastOutputs) != 2 {
		t.Errorf("output actions: %v, list shown %v", h.c.lastOutputs, h.c.runResult.Visible())
	}
	if h.c.tabs.SelectedIndex() != 0 || h.c.queueRunning || h.c.runShowing || h.c.queueClear.Disabled() {
		t.Error("the run must leave the tab alone and give the queue back")
	}
	for _, header := range []string{"=== 1 of 2: " + h.path("a.mkv") + " ===", "=== 2 of 2: " + h.path("b.mkv") + " ==="} {
		if !strings.Contains(h.c.log.Text, header) {
			t.Errorf("log has no %q:\n%s", header, h.c.log.Text)
		}
	}
	// Looking at a file does not wipe the summary.
	summary := h.c.status.Text
	h.c.selectQueueItem(h.item("b.mkv").ID)
	if h.c.status.Text != summary || !h.c.openFolder.Visible() {
		t.Errorf("status after selecting a row = %q", h.c.status.Text)
	}
}

// Two files that want the same output, with and without something there.
func TestQueueCollidingOutputs(t *testing.T) {
	tests := []struct {
		name     string
		existing bool
		button   string
		statuses string
		files    map[string]string
		missing  []string
		status   string
	}{
		{
			name: "nothing there", statuses: "done done",
			files:  map[string]string{"a_test.mkv": "new a.mkv", "a_test_1.mkv": "new a.mp4"},
			status: "2 converted",
		},
		{
			name: "overwrite", existing: true, button: "Overwrite", statuses: "done done",
			files:  map[string]string{"a_test.mkv": "new a.mkv", "a_test_1.mkv": "new a.mp4"},
			status: "2 converted",
		},
		{
			name: "auto-rename", existing: true, button: "Auto-rename", statuses: "done done",
			files:  map[string]string{"a_test.mkv": "old", "a_test_1.mkv": "new a.mkv", "a_test_2.mkv": "new a.mp4"},
			status: "2 converted",
		},
		{
			name: "skip", existing: true, button: "Skip those files", statuses: "skipped skipped",
			files: map[string]string{"a_test.mkv": "old"}, missing: []string{"a_test_1.mkv"},
			status: "2 skipped",
		},
		{
			name: "cancel", existing: true, button: "Cancel", statuses: "pending pending",
			files: map[string]string{"a_test.mkv": "old"}, missing: []string{"a_test_1.mkv"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newRunHarness(t)
			if tt.existing {
				writeFile(t, h.path("a_test.mkv"), "old")
			}
			h.queue("a.mkv", "a.mp4")
			h.start()
			if tt.button != "" {
				h.question()
				text := h.dialogText()
				if strings.Count(text, h.path("a_test.mkv")) != 1 || !strings.Contains(text, "1 file collides with another in the queue and will get a numbered name, unless") {
					t.Errorf("question = %q", text)
				}
				if h.c.status.Text != "Waiting for an answer" {
					t.Errorf("status while asking = %q", h.c.status.Text)
				}
				h.answer(tt.button)
			}
			h.finish()

			if h.c.window.Canvas().Overlays().Top() != nil {
				t.Error("a dialog is still open")
			}
			h.wantStatuses(tt.statuses)
			for name, content := range tt.files {
				h.wantFile(name, content)
			}
			for _, name := range tt.missing {
				h.wantNoFile(name)
			}
			if tt.button == "Cancel" {
				if h.c.status.Text != "Idle" || len(h.notifier.sent) != 0 || len(h.encoded) != 0 {
					t.Errorf("after Cancel: status %q, notifications %v", h.c.status.Text, h.notifier.sent)
				}
				return
			}
			if !strings.Contains(h.c.status.Text, tt.status) {
				t.Errorf("status = %q, want %q", h.c.status.Text, tt.status)
			}
			h.wantNotification("Queue finished", tt.status)
		})
	}
}

func TestQueueNeverReplacesAQueuedInput(t *testing.T) {
	t.Run("output approved, then queued as an input", func(t *testing.T) {
		h := newRunHarness(t)
		writeFile(t, h.path("a_test.mkv"), "old")
		h.queue("a.mkv", "b.mkv")
		h.start()
		h.question()
		h.c.openInputs([]string{h.path("a_test.mkv")}, false)
		h.answer("Overwrite")
		h.finish()

		h.wantStatuses("done done done")
		h.wantFile("a_test.mkv", "old")
		h.wantFile("a_test_1.mkv", "new a.mkv")
		h.wantFile("a_test_test.mkv", "new a_test.mkv")
	})
	t.Run("queued while its predecessor is encoded", func(t *testing.T) {
		h := newRunHarness(t)
		writeFile(t, h.path("a_test.mkv"), "old")
		h.queue("a.mkv", "b.mkv")
		g := newGate()
		h.encode = gatedEncode(g, "a.mkv")
		h.start()
		h.answer("Overwrite")
		<-g.reached
		h.c.openInputs([]string{h.path("a_test.mkv")}, false)
		g.release <- struct{}{}
		h.finish()

		h.wantStatuses("failed done done")
		h.wantFile("a_test.mkv", "old")
	})
	t.Run("an input of a finished file", func(t *testing.T) {
		h := newRunHarness(t)
		h.c.output.Text = "{dir}/done.{ext}"
		h.queue("done.mkv", "b.mkv")
		// done.mkv cannot be converted onto itself; b must not replace it.
		h.start()
		h.finish()
		h.wantStatuses("failed done")
		h.wantFile("done.mkv", "x")
		h.wantFile("done_1.mkv", "new b.mkv")
	})
	t.Run("output is a symlink to a queued input", func(t *testing.T) {
		h := newRunHarness(t)
		h.queue("a.mkv", "b.mkv")
		if err := os.Symlink(h.path("b.mkv"), h.path("a_test.mkv")); err != nil {
			t.Skip(err)
		}
		h.start()
		h.finish()
		h.wantStatuses("done done")
		h.wantFile("b.mkv", "x")
		h.wantFile("a_test_1.mkv", "new a.mkv")
		if target, err := os.Readlink(h.path("a_test.mkv")); err != nil || target != h.path("b.mkv") {
			t.Errorf("the link was replaced: %q %v", target, err)
		}
	})
}

// A single conversion may already run, or wait for its overwrite answer, when
// the file it is about to replace is queued.
func TestSingleConversionKeepsAQueuedFile(t *testing.T) {
	for _, when := range []string{"before the answer", "during the conversion", "never"} {
		t.Run(when, func(t *testing.T) {
			h := newRunHarness(t)
			writeFile(t, h.path("a_test.mkv"), "old")
			h.queue("a.mkv")
			h.c.media, h.c.inspecting = videoMedia(), false
			g := newGate()
			h.encode = gatedEncode(g, "a.mkv")
			add := func() {
				writeFile(t, h.path("b.mkv"), "x")
				h.c.openInputs([]string{h.path("a_test.mkv"), h.path("b.mkv")}, false)
			}

			h.c.startConversion()
			answer := overlayButton(t, h.c.window, "Overwrite")
			if when == "before the answer" {
				add()
			}
			fynetest.Tap(answer)
			<-g.reached
			if when == "during the conversion" {
				add()
			}
			g.release <- struct{}{}
			h.finish()

			if when == "never" {
				h.wantFile("a_test.mkv", "new a.mkv")
				return
			}
			h.wantFile("a_test.mkv", "old")
			if want := "a_test.mkv is in the queue and was kept"; !strings.Contains(h.c.status.Text, want) {
				t.Errorf("status = %q, want %q", h.c.status.Text, want)
			}
		})
	}
}

// c's output appears after the check and the answer, while b is encoded.
func TestQueueOutputsAppearingAfterTheAnswer(t *testing.T) {
	tests := []struct {
		button, statuses string
		renamed          bool
		note             string
	}{
		{"", "done done skipped", false, "not confirmed"},
		{"Overwrite", "done done skipped", false, "not confirmed"},
		{"Skip those files", "skipped done skipped", false, "output exists: c_test.mkv"},
		{"Auto-rename", "done done done", true, ""},
	}
	for _, tt := range tests {
		t.Run("answer "+tt.button, func(t *testing.T) {
			h := newRunHarness(t)
			if tt.button != "" {
				writeFile(t, h.path("a_test.mkv"), "old")
			}
			h.queue("a.mkv", "b.mkv", "c.mkv")
			g := newGate()
			h.encode = gatedEncode(g, "b.mkv")
			h.start()
			if tt.button != "" {
				h.answer(tt.button)
			}
			<-g.reached
			writeFile(t, h.path("c_test.mkv"), "late")
			g.release <- struct{}{}
			h.finish()

			h.wantStatuses(tt.statuses)
			h.wantFile("c_test.mkv", "late")
			if note := h.item("c.mkv").Note; !strings.Contains(note, tt.note) {
				t.Errorf("note = %q, want %q", note, tt.note)
			}
			if tt.renamed {
				h.wantFile("c_test_1.mkv", "new c.mkv")
			}
		})
	}
}

func TestQueueQuestionClosedWithoutAButtonCancels(t *testing.T) {
	h := newRunHarness(t)
	writeFile(t, h.path("a_test.mkv"), "old")
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.question()
	question := h.c.queueDialog
	question.Hide()
	question.Hide() // a second close must not send a second answer
	h.finish()
	h.wantStatuses("pending pending")
	if h.c.status.Text != "Idle" || len(h.notifier.sent) != 0 || len(h.encoded) != 0 {
		t.Errorf("status %q, notifications %v", h.c.status.Text, h.notifier.sent)
	}
}

// The single-file question keeps its three choices.
func TestSingleFileQuestionHasNoSkip(t *testing.T) {
	h := newRunHarness(t)
	h.c.showOverwriteDialog([]string{h.path("a.mkv")}, func() {}, func() {})
	for _, object := range releaseDialogObjects(t, h.c.window) {
		if button, ok := object.(*widget.Button); ok && button.Text == "Skip those files" {
			t.Fatal("unexpected Skip button")
		}
	}
}

func TestQueueApprovalCoversOnlyTheFileThatWasShown(t *testing.T) {
	t.Run("replaced before its turn", func(t *testing.T) {
		h := newRunHarness(t)
		writeFile(t, h.path("a_test.mkv"), "old")
		h.queue("a.mkv", "b.mkv")
		h.start()
		h.question()
		writeFile(t, h.path("a_test.mkv"), "somebody else's")
		h.answer("Overwrite")
		h.finish()
		h.wantStatuses("skipped done")
		h.wantFile("a_test.mkv", "somebody else's")
		if note := h.item("a.mkv").Note; !strings.Contains(note, "not confirmed") {
			t.Errorf("note = %q", note)
		}
	})
	t.Run("replaced during the encode", func(t *testing.T) {
		h := newRunHarness(t)
		writeFile(t, h.path("a_test.mkv"), "old")
		h.queue("a.mkv", "b.mkv")
		g := newGate()
		h.encode = gatedEncode(g, "a.mkv")
		h.start()
		h.answer("Overwrite")
		<-g.reached
		writeFile(t, h.path("a_test.mkv"), "somebody else's")
		g.release <- struct{}{}
		h.finish()
		h.wantStatuses("failed done")
		h.wantFile("a_test.mkv", "somebody else's")
	})
}

func TestQueueResumeNeverDestroysAnEarlierOutput(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprintf("done row removed %v", remove), func(t *testing.T) {
			h := newRunHarness(t)
			h.queue("a.mkv", "a.mp4", "c.mkv")
			started := make(chan string)
			h.encode = blockUntilCanceled(started, "a.mp4")
			h.start()
			h.pumpFor(started)
			h.c.cancelConversion()
			h.finish()

			h.wantStatuses("done pending pending")
			if !strings.HasPrefix(h.c.status.Text, "Queue canceled after ") || !strings.Contains(h.c.status.Text, "1 converted, 2 pending") {
				t.Errorf("status = %q", h.c.status.Text)
			}
			h.wantNotification("Queue canceled", "1 converted")
			h.wantNoFile("a_test_1.mkv")

			if remove {
				h.c.removeQueueItem(h.item("a.mkv").ID)
			}
			writeFile(t, h.path("c_test.mkv"), "old")
			h.encode = nil
			h.start()
			h.question()
			if text := h.dialogText(); strings.Contains(text, h.path("a_test.mkv")) || !strings.Contains(text, h.path("c_test.mkv")) {
				t.Errorf("question = %q", text)
			}
			h.answer("Overwrite")
			h.finish()

			h.wantFile("a_test.mkv", "new a.mkv")
			h.wantFile("a_test_1.mkv", "new a.mp4")
			h.wantFile("c_test.mkv", "new c.mkv")
		})
	}
}

// pumpFor serves the UI queue until the run goroutine sends on ch.
func (h *runHarness) pumpFor(ch <-chan string) string {
	h.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case v := <-ch:
			// Whatever was posted before is shown first.
			for {
				select {
				case f := <-h.updates:
					f()
				default:
					return v
				}
			}
		case f := <-h.updates:
			f()
		case <-deadline:
			h.t.Fatal("timed out")
		}
	}
}

func TestQueueRequeuedFileMayReplaceItsOwnOutput(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.finish()

	writeFile(t, h.path("a_test.mkv"), "earlier")
	h.c.openInputs([]string{h.path("a.mkv")}, false)
	h.start()
	h.question()
	if text := h.dialogText(); !strings.Contains(text, h.path("a_test.mkv")) {
		t.Fatalf("question = %q", text)
	}
	h.answer("Overwrite")
	h.finish()
	h.wantFile("a_test.mkv", "new a.mkv")
	h.wantStatuses("done done done")
}

// A file added again while the queue runs finds the output this run wrote.
func TestQueueRequeuedDuringTheRunKeepsTheOutput(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	g := newGate()
	h.encode = gatedEncode(g, "b.mkv")
	h.start()
	<-g.reached
	h.c.openInputs([]string{h.path("a.mkv")}, false)
	g.release <- struct{}{}
	h.finish()
	h.wantStatuses("done done skipped")
}

func TestQueueUsesEachFilesOwnStreamsAndDevice(t *testing.T) {
	h := newRunHarness(t)
	main := []vaapi.Entrypoint{vaapi.EntrypointEncSlice}
	h.c.caps.Encoders = map[string]model.Encoder{"hevc_vaapi": {Name: "hevc_vaapi", Media: ffmpeg.MediaVideo}}
	h.c.caps.RenderNodes = []string{"/dev/dri/renderD128", "/dev/dri/renderD129"}
	h.c.caps.VAAPIDevices = []vaapi.DeviceInfo{
		{Path: "/dev/dri/renderD128", Driver: "fake", EntryPoints: map[vaapi.Profile][]vaapi.Entrypoint{vaapi.ProfileHEVCMain: main}},
		{Path: "/dev/dri/renderD129", Driver: "fake", EntryPoints: map[vaapi.Profile][]vaapi.Entrypoint{vaapi.ProfileHEVCMain: main, vaapi.ProfileHEVCMain10: main}},
	}
	h.c.videoEncoder.Selected, h.c.vaapiDevice.Selected, h.c.vaapiDeviceSeed = "hevc_vaapi", "", ""
	h.probe = func(_ context.Context, input string) (model.MediaInfo, error) {
		media := videoMedia()
		switch filepath.Base(input) {
		case "ten.mkv":
			media.VideoStreams[0].PixelFormat = "yuv420p10le"
		case "audio.mka":
			media.VideoStreams = nil
		case "mute.mkv":
			media.AudioStreams = nil
		}
		return media, nil
	}
	h.queue("ten.mkv", "audio.mka", "mute.mkv", "eight.mkv")
	h.start()
	h.finish()

	h.wantStatuses("done done done done")
	has := func(name, arg string) bool { return slices.Contains(h.args[name], arg) }
	if !has("ten.mkv", "/dev/dri/renderD129") || !has("eight.mkv", "/dev/dri/renderD128") {
		t.Errorf("devices: ten %v, eight %v", h.args["ten.mkv"], h.args["eight.mkv"])
	}
	if has("audio.mka", "hevc_vaapi") || !has("audio.mka", "-vn") || has("audio.mka", "-vaapi_device") {
		t.Errorf("audio only: %v", h.args["audio.mka"])
	}
	if !has("mute.mkv", "-an") || has("eight.mkv", "-an") || has("eight.mkv", "-vn") {
		t.Errorf("exclusions leaked: mute %v, eight %v", h.args["mute.mkv"], h.args["eight.mkv"])
	}
	// The audio-only file gets the audio-only extension, the next does not.
	h.wantFile("audio_test.mka", "new audio.mka")
	h.wantFile("eight_test.mkv", "new eight.mkv")
}

func TestQueueIgnoresChangesMadeWhileItRuns(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	g := newGate()
	var executables []string
	h.encode = func(control *transcode.RunControl, input string, stage transcode.Stage, cb transcode.Callbacks) error {
		executables = append(executables, stage.Plan.Executable)
		return gatedEncode(g, "a.mkv")(control, input, stage, cb)
	}
	h.start()
	<-g.reached
	h.c.crf.SetValue(h.c.crf.Value() + 5)
	h.c.output.SetText("{dir}/changed_{name}.{ext}")
	h.c.container.Selected = model.ContainerMP4
	h.c.config.FFmpeg.FFmpegPath = "/elsewhere/ffmpeg"
	h.c.caps = model.Capabilities{}
	h.c.runStages = nil
	h.c.probe = nil
	g.release <- struct{}{}
	h.finish()

	h.wantStatuses("done done")
	if !slices.Equal(executables, []string{"/usr/bin/ffmpeg", "/usr/bin/ffmpeg"}) {
		t.Errorf("executables = %v", executables)
	}
	if a, b := stagedArgs(h.args["a.mkv"]), stagedArgs(h.args["b.mkv"]); len(a) != len(b) {
		t.Errorf("args differ: %v / %v", a, b)
	}
	h.wantFile("b_test.mkv", "new b.mkv")
}

func TestQueueRowsChangedDuringEachPhase(t *testing.T) {
	for _, phase := range []string{"check", "ask", "convert"} {
		t.Run(phase, func(t *testing.T) {
			h := newRunHarness(t)
			writeFile(t, h.path("a_test.mkv"), "old")
			writeFile(t, h.path("removed_test.mkv"), "old")
			h.queue("a.mkv", "skipped.mkv", "removed.mkv", "d.mkv")
			g := newGate()
			change := func() {
				h.c.skipQueueItem(h.item("skipped.mkv").ID)
				h.c.removeQueueItem(h.item("removed.mkv").ID)
				h.c.openInputs(files(t, h.dir, "added.mkv"), false)
			}
			switch phase {
			case "check":
				h.probe = gatedProbe(g)
			case "convert":
				h.encode = gatedEncode(g, "a.mkv")
			}
			h.start()
			if phase == "check" {
				<-g.reached
				change()
				g.release <- struct{}{}
				h.question()
				if text := h.dialogText(); strings.Contains(text, "removed_test") {
					t.Errorf("a removed file is asked about: %q", text)
				}
			}
			h.question()
			if phase == "ask" {
				change()
			}
			h.answer("Overwrite")
			if phase == "convert" {
				<-g.reached
				change()
				g.release <- struct{}{}
			}
			h.finish()

			h.wantStatuses("done skipped done done")
			if !slices.Equal(h.encoded, []string{"a.mkv", "d.mkv", "added.mkv"}) {
				t.Errorf("encoded %v", h.encoded)
			}
			if !strings.HasSuffix(h.c.status.Text, ": 3 converted, 1 skipped") {
				t.Errorf("status = %q", h.c.status.Text)
			}
			h.wantFile("removed_test.mkv", "old")
		})
	}
}

// A file skipped and then removed before converting starts is still counted.
func TestQueueCountsSkippedFilesWhoseRowsAreGone(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	g := newGate()
	h.probe = gatedProbe(g)
	h.start()
	<-g.reached
	id := h.item("b.mkv").ID
	h.c.skipQueueItem(id)
	h.c.removeQueueItem(id)
	g.release <- struct{}{}
	h.finish()
	if !strings.HasSuffix(h.c.status.Text, ": 1 converted, 1 skipped") {
		t.Errorf("status = %q", h.c.status.Text)
	}
}

func TestQueueSkipsTheRunningFile(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	started := make(chan string)
	h.encode = blockUntilCanceled(started, "a.mkv")
	h.start()
	h.pumpFor(started)
	fynetest.Tap(h.c.queueRowViews[0].skip)
	h.finish()
	h.wantStatuses("skipped done")
	h.wantNoFile("a_test.mkv")
	if !strings.HasSuffix(h.c.status.Text, ": 1 converted, 1 skipped") {
		t.Errorf("status = %q", h.c.status.Text)
	}
	if !strings.Contains(h.c.log.Text, "Canceled") {
		t.Errorf("log = %q", h.c.log.Text)
	}
}

func TestQueueWithNoFileThatCanRun(t *testing.T) {
	h := newRunHarness(t)
	var names []string
	for i := range 14 {
		names = append(names, fmt.Sprintf("bad%02d.mkv", i))
	}
	h.queue(names...)
	h.probe = func(context.Context, string) (model.MediaInfo, error) {
		return model.MediaInfo{}, errors.New(strings.Repeat("no such codec ", 100))
	}
	h.c.log.SetText("previous log")
	h.start()
	h.finish()

	h.wantStatuses(strings.TrimSpace(strings.Repeat("pending ", 14)))
	text := h.dialogText()
	if !strings.Contains(text, "bad00.mkv: no such codec") || strings.Contains(text, "bad10.mkv") || !strings.Contains(text, "and 4 more") {
		t.Errorf("dialog = %q", text)
	}
	if len(text) > 3000 {
		t.Errorf("the dialog text is not bounded: %d", len(text))
	}
	overlayButton(t, h.c.window, "Go to Input")
	if h.c.status.Text != "Idle" || len(h.notifier.sent) != 0 || len(h.encoded) != 0 || h.c.log.Text != "previous log" {
		t.Errorf("status %q, notifications %v, log %q", h.c.status.Text, h.notifier.sent, h.c.log.Text)
	}
	if h.c.queueRunning || h.c.start.Disabled() {
		t.Error("Start must be back")
	}
	if note := h.item("bad00.mkv").Note; !strings.HasPrefix(note, "Will fail: ") {
		t.Errorf("note = %q", note)
	}
}

func TestQueueNumericFieldsBlockStart(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.c.maxWidth.Text = "720p"
	h.c.startQueue()
	if h.c.runControl != nil || !strings.Contains(h.dialogText(), "Maximum width") {
		t.Fatal("a numeric field problem must block the run")
	}
}

func TestQueueBadFileAmongGoodOnes(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "bad.mkv", "c.mkv", "fixed.mkv")
	g := newGate()
	h.encode = gatedEncode(g, "a.mkv")
	probes := map[string]int{}
	h.probe = func(_ context.Context, input string) (model.MediaInfo, error) {
		name := filepath.Base(input)
		probes[name]++
		if name == "bad.mkv" || (name == "fixed.mkv" && probes[name] == 1) {
			return model.MediaInfo{}, errors.New("moov atom not found")
		}
		return videoMedia(), nil
	}
	h.start()
	<-g.reached
	for len(h.updates) > 0 {
		(<-h.updates)()
	}
	if got := h.c.queueRowViews[1].status.Text; got != "Will fail: moov atom not found" {
		t.Errorf("row = %q", got)
	}
	// A file that changed since the check is probed again.
	writeFile(t, h.path("c.mkv"), "longer than before")
	g.release <- struct{}{}
	h.finish()

	h.wantStatuses("done failed done done")
	// bad and fixed are checked again at their turn; a is not.
	for name, want := range map[string]int{"a.mkv": 1, "bad.mkv": 2, "c.mkv": 2, "fixed.mkv": 2} {
		if probes[name] != want {
			t.Errorf("probes of %s = %d, want %d", name, probes[name], want)
		}
	}
	if !strings.Contains(h.c.log.Text, "Failed: moov atom not found") {
		t.Errorf("log = %q", h.c.log.Text)
	}
	h.wantNotification("Queue finished", "3 converted, 1 failed")
}

func TestQueueFailureNamesFFmpegsLastLine(t *testing.T) {
	h := newRunHarness(t)
	script := writeScript(t, h.dir, "ffmpeg", `echo "first line" >&2; echo "a.mkv: Invalid data found" >&2; echo >&2; exit 1`)
	h.c.config.FFmpeg.FFmpegPath = script
	h.c.runStages = (transcode.Runner{}).RunSequence
	h.queue("a.mkv", "b.mkv")
	h.c.stopOnFirstError.Store(true)
	h.start()
	h.finish()

	h.wantStatuses("failed pending")
	if note := h.item("a.mkv").Note; note != "a.mkv: Invalid data found" {
		t.Errorf("note = %q", note)
	}
	if !strings.HasPrefix(h.c.status.Text, "Queue stopped on the first error after ") || !strings.HasSuffix(h.c.status.Text, ": 1 failed, 1 pending") {
		t.Errorf("status = %q", h.c.status.Text)
	}
	h.wantNotification("Queue stopped on the first error", "1 failed")
}

func TestQueueProgress(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "unknown.mkv", "c.mkv", "d.mkv")
	h.probe = func(_ context.Context, input string) (model.MediaInfo, error) {
		media := videoMedia()
		if filepath.Base(input) == "unknown.mkv" {
			media.Duration = 0
		}
		return media, nil
	}
	reached := make(chan string)
	release := make(chan struct{})
	h.encode = func(_ *transcode.RunControl, input string, _ transcode.Stage, cb transcode.Callbacks) error {
		for range 1000 { // must not pile up on the UI queue
			cb.OnProgress(model.Progress{Percentage: 0.5, Speed: "2x", TotalSize: 2048})
		}
		reached <- filepath.Base(input)
		<-release
		return nil
	}
	h.start()
	check := func(status, row string, fraction float64, title string) {
		t.Helper()
		h.pumpFor(reached)
		if h.c.status.Text != status || h.c.queueRowViews[h.runningRow()].status.Text != row {
			t.Errorf("status = %q, row = %q, want %q and %q", h.c.status.Text, h.c.queueRowViews[h.runningRow()].status.Text, status, row)
		}
		if got := h.c.runView.bar.Value; got < fraction-0.001 || got > fraction+0.001 {
			t.Errorf("%s: bar = %v, want %v", status, got, fraction)
		}
		if !strings.HasPrefix(h.c.window.Title(), title) {
			t.Errorf("title = %q, want %q", h.c.window.Title(), title)
		}
		if strings.Contains(h.c.runView.figures.Time, "~") {
			t.Errorf("a queue must not estimate: %q", h.c.runView.figures.Time)
		}
		release <- struct{}{}
	}
	check("1 of 4 · Converting", "Converting 50%", 0.125, "12% - 1 of 4 · a.mkv - ")
	check("2 of 4 · Converting", "Converting", 0.25, "25% - 2 of 4 · unknown.mkv - ")
	h.pumpFor(reached)
	// Rows removed mid-run move the bar on, files added move it back.
	h.c.removeQueueItem(h.item("d.mkv").ID)
	for len(h.updates) > 0 {
		(<-h.updates)()
	}
	if h.c.status.Text != "3 of 3 · Converting" || h.c.runView.bar.Value < 0.83 {
		t.Errorf("after a removal: %q, bar %v", h.c.status.Text, h.c.runView.bar.Value)
	}
	h.c.openInputs(files(t, h.dir, "e.mkv", "f.mkv"), false)
	if h.c.status.Text != "3 of 5 · Converting" || h.c.runView.bar.Value != 0.5 {
		t.Errorf("after an add: %q, bar %v", h.c.status.Text, h.c.runView.bar.Value)
	}
	release <- struct{}{}
	for range 2 {
		h.pumpFor(reached)
		release <- struct{}{}
	}
	h.finish()
	if h.c.window.Title() != windowTitle()+" *" && h.c.window.Title() != windowTitle() {
		t.Errorf("title = %q", h.c.window.Title())
	}
}

func (h *runHarness) runningRow() int {
	for i, item := range h.c.queue.Items() {
		if item.Status == queue.StatusRunning {
			return i
		}
	}
	h.t.Fatal("nothing is running")
	return 0
}

// inPhase starts a run and returns once it waits in the phase, having checked
// that whatever guards a running conversion applies to it.
func inPhase(t *testing.T, phase string) *runHarness {
	t.Helper()
	h := newRunHarness(t)
	writeFile(t, h.path("a_test.mkv"), "old")
	h.queue("a.mkv", "b.mkv")
	reached := make(chan string)
	switch phase {
	case "check":
		h.probe = func(ctx context.Context, _ string) (model.MediaInfo, error) {
			reached <- ""
			<-ctx.Done()
			return model.MediaInfo{}, ctx.Err()
		}
	case "convert":
		h.encode = blockUntilCanceled(reached, "a.mkv")
	}
	h.start()
	switch phase {
	case "check":
		h.pumpFor(reached)
	case "ask":
		h.question()
	case "convert":
		h.answer("Overwrite")
		h.pumpFor(reached)
	}
	if h.c.restartBlocker() == nil {
		t.Error("an update restart must be blocked")
	}
	h.c.startFromShortcut()
	h.c.clearQueue()
	if !h.c.start.Disabled() || !h.c.queueClear.Disabled() || len(h.c.queue.Items()) != 2 {
		t.Error("Start and Clear must be off")
	}
	return h
}

func TestQuitDuringEachQueuePhase(t *testing.T) {
	for _, phase := range []string{"check", "ask", "convert"} {
		t.Run(phase, func(t *testing.T) {
			h := inPhase(t, phase)
			h.c.requestQuit()
			if h.c.quitPrompt == nil {
				t.Fatal("quitting a run must be confirmed")
			}
			began := time.Now()
			fynetest.Tap(findButton(h.c.quitPrompt.Content(), "Terminate and Quit"))
			if elapsed := time.Since(began); elapsed > quitCleanupTimeout/2 {
				t.Errorf("quit took %v", elapsed)
			}
			select {
			case <-h.c.runDone:
			default:
				t.Error("the run goroutine is still going")
			}
			h.noStaging()
			if h.c.window.Canvas().Overlays().Top() != nil || h.c.queueDialog != nil {
				t.Error("the question must be gone")
			}
			// What the run had posted must not touch the window any more.
			status := h.c.status.Text
			for len(h.updates) > 0 {
				(<-h.updates)()
			}
			if h.c.status.Text != status || h.c.queueRunning || len(h.notifier.sent) != 0 || h.c.queueDialog != nil {
				t.Errorf("after quit: status %q, notifications %v", h.c.status.Text, h.notifier.sent)
			}
			h.wantFile("a_test.mkv", "old")
		})
	}
}

func TestCancelDuringCheckAndConvert(t *testing.T) {
	for _, phase := range []string{"check", "ask", "convert"} {
		for _, terminate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s terminate %v", phase, terminate), func(t *testing.T) {
				h := inPhase(t, phase)
				if terminate {
					h.c.terminateConversion(h.c.runControl)
				} else {
					h.c.cancelConversion()
				}
				h.finish()
				h.wantStatuses("pending pending")
				if h.c.window.Canvas().Overlays().Top() != nil {
					t.Error("a dialog is still open")
				}
				for _, item := range h.c.queue.Items() {
					if item.Note != "" {
						t.Errorf("note = %q", item.Note)
					}
				}
				if !strings.HasPrefix(h.c.status.Text, "Queue canceled after ") || !strings.HasSuffix(h.c.status.Text, ": 2 pending") {
					t.Errorf("status = %q", h.c.status.Text)
				}
				h.wantNotification("Queue canceled", "2 pending")
				if h.c.start.Disabled() {
					t.Errorf("Start is blocked: %q", h.c.startHint.Text)
				}
			})
		}
	}
}

func TestQueueNotificationSettings(t *testing.T) {
	h := newRunHarness(t)
	h.c.config.Notifications.DisableCompleted = true
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.finish()
	if len(h.notifier.sent) != 0 {
		t.Errorf("notifications = %v", h.notifier.sent)
	}
}
