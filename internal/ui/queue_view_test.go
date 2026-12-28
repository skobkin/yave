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

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/storage"
	fynetest "fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"git.skobk.in/skobkin/yave/internal/ffmpeg"
	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/queue"
	"git.skobk.in/skobkin/yave/internal/transcode"
)

type notice struct{ title, message string }

// queueTestController is a controller with no input yet, detected FFmpeg
// and recorded notices. Its ffprobe does not exist, so inspections fail
// without touching the host.
func queueTestController(t *testing.T) (*Controller, string, *[]notice) {
	t.Helper()
	c := dirtyTestController(t)
	dir := t.TempDir()
	c.config.FFmpeg.FFprobePath = filepath.Join(dir, "no-ffprobe")
	c.caps.FFmpegPath = "/usr/bin/ffmpeg"
	c.inputPath, c.media = "", model.MediaInfo{}
	c.showAllFiles = widget.NewCheck("All files", nil)
	var notices []notice
	c.noticeHook = func(title, message string) { notices = append(notices, notice{title, message}) }
	return c, dir, &notices
}

// files creates the named files in dir and returns their paths.
func files(t *testing.T, dir string, names ...string) []string {
	t.Helper()
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = filepath.Join(dir, name)
		writeFile(t, paths[i], "x")
	}
	return paths
}

func drop(c *Controller, paths ...string) {
	uris := make([]fyne.URI, len(paths))
	for i, path := range paths {
		uris[i] = storage.NewFileURI(path)
	}
	c.handleDrop(uris)
}

func queuedInputs(c *Controller) []string {
	var inputs []string
	for _, item := range c.queue.Items() {
		inputs = append(inputs, item.Input)
	}
	return inputs
}

func TestDroppingSeveralFilesStartsAQueue(t *testing.T) {
	c, dir, notices := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.MP4")
	drop(c, paths...)

	if got := queuedInputs(c); !slices.Equal(got, paths) {
		t.Fatalf("queue = %v, want %v", got, paths)
	}
	if c.inputPath != paths[0] || c.inputEntry.Text != paths[0] {
		t.Fatalf("input = %q, entry = %q, want the first file", c.inputPath, c.inputEntry.Text)
	}
	if !slices.Equal(c.config.UI.RecentFiles, paths[:1]) {
		t.Fatalf("recent = %v, want only the loaded file", c.config.UI.RecentFiles)
	}
	if len(*notices) != 0 {
		t.Fatalf("notices = %v, want none", *notices)
	}
	if !c.queuePanel.Visible() {
		t.Fatal("the queue panel must be visible")
	}
}

func TestSingleFileWithoutQueueIsUnchanged(t *testing.T) {
	c, dir, notices := queueTestController(t)
	paths := files(t, dir, "a.mkv", "notes.srt")
	for _, path := range paths {
		// A lone file is not filtered by extension.
		drop(c, path)
		if c.inputPath != path || len(c.queue.Items()) != 0 || c.queuePanel.Visible() {
			t.Fatalf("input = %q, queue = %v, want %q alone", c.inputPath, c.queue.Items(), path)
		}
	}
	if !slices.Equal(c.config.UI.RecentFiles, []string{paths[1], paths[0]}) {
		t.Fatalf("recent = %v", c.config.UI.RecentFiles)
	}
	if len(*notices) != 0 {
		t.Fatalf("notices = %v, want none", *notices)
	}
}

func TestEveryEntryPathAppendsToAQueue(t *testing.T) {
	c, dir, notices := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.mkv", "drop.mkv", "browse.mkv", "recent.mkv", "typed.mkv")
	drop(c, paths[:2]...)

	drop(c, paths[2])
	reader, err := storage.Reader(storage.NewFileURI(paths[3]))
	if err != nil {
		t.Fatal(err)
	}
	c.inputChosen(reader, nil)
	c.config.UI.RecentFiles = []string{paths[4]}
	c.recentMenu().Items[0].Action()
	c.inputEntry.SetText(paths[5])
	c.inputEntry.OnSubmitted(c.inputEntry.Text)

	if got := queuedInputs(c); !slices.Equal(got, paths) {
		t.Fatalf("queue = %v, want %v", got, paths)
	}
	if c.inputPath != paths[0] || c.inputEntry.Text != paths[0] {
		t.Fatalf("input = %q, entry = %q, want the first file", c.inputPath, c.inputEntry.Text)
	}
	if c.start.Disabled() {
		t.Fatalf("Start is blocked after an append: %q", c.startHint.Text)
	}
	if len(*notices) != 0 {
		t.Fatalf("notices = %v, want none", *notices)
	}
}

func TestMultiDropFiltersUnusableFiles(t *testing.T) {
	c, dir, notices := queueTestController(t)
	paths := files(t, dir, "a.mkv", "B.MKV", "a.srt", "info.nfo")
	folder := filepath.Join(dir, "sub.mkv")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	drop(c, append(paths, folder)...)

	if got := queuedInputs(c); !slices.Equal(got, paths[:2]) {
		t.Fatalf("queue = %v, want %v", got, paths[:2])
	}
	if len(*notices) != 1 {
		t.Fatalf("notices = %v, want exactly one", *notices)
	}
	for _, name := range []string{"a.srt", "info.nfo", "sub.mkv"} {
		if !strings.Contains((*notices)[0].message, name) {
			t.Errorf("notice %q does not name %s", (*notices)[0].message, name)
		}
	}
}

func TestMultiDropWithAllFilesKeepsEverything(t *testing.T) {
	c, dir, _ := queueTestController(t)
	c.showAllFiles.SetChecked(true)
	paths := files(t, dir, "a.mkv", "a.srt")
	drop(c, paths...)
	if got := queuedInputs(c); !slices.Equal(got, paths) {
		t.Fatalf("queue = %v, want %v", got, paths)
	}
}

func TestOneUsableFileOfSeveralOpensAsSingleInput(t *testing.T) {
	c, dir, notices := queueTestController(t)
	paths := files(t, dir, "a.mkv", "a.srt")
	drop(c, paths...)
	if c.inputPath != paths[0] || len(c.queue.Items()) != 0 {
		t.Fatalf("input = %q, queue = %v, want a single input", c.inputPath, c.queue.Items())
	}
	if len(*notices) != 1 || !strings.Contains((*notices)[0].message, "a.srt") {
		t.Fatalf("notices = %v", *notices)
	}
}

func TestNothingUsableChangesNothing(t *testing.T) {
	c, dir, notices := queueTestController(t)
	paths := files(t, dir, "current.mkv", "a.srt", "b.srt")
	drop(c, paths[0])

	drop(c, paths[1], paths[2])
	drop(c, dir)
	c.openInputs([]string{"", "  "}, false)

	if c.inputPath != paths[0] || len(c.queue.Items()) != 0 {
		t.Fatalf("input = %q, queue = %v, want nothing changed", c.inputPath, c.queue.Items())
	}
	if len(*notices) != 2 {
		t.Fatalf("notices = %v, want one per drop with skipped files", *notices)
	}
}

func TestDuplicatesAreNotQueuedTwice(t *testing.T) {
	c, dir, notices := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.mkv")

	drop(c, paths[0], paths[0])
	if len(c.queue.Items()) != 0 || c.inputPath != paths[0] {
		t.Fatalf("queue = %v: one file twice is a single input", c.queue.Items())
	}
	drop(c, paths...)
	drop(c, paths[1])
	if got := queuedInputs(c); !slices.Equal(got, paths) {
		t.Fatalf("queue = %v, want %v", got, paths)
	}
	if len(*notices) != 1 || !strings.Contains((*notices)[0].message, "already in the queue") {
		t.Fatalf("notices = %v", *notices)
	}
}

func TestQueuePathsAreAbsolute(t *testing.T) {
	c, dir, _ := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.mkv", "c.mkv")
	t.Chdir(dir)
	c.openInputs([]string{"a.mkv", "./b.mkv"}, false)
	c.openInputs([]string{"c.mkv"}, false)
	if got := queuedInputs(c); !slices.Equal(got, paths) {
		t.Fatalf("queue = %v, want %v", got, paths)
	}
	if c.inputPath != paths[0] {
		t.Fatalf("input = %q, want %q", c.inputPath, paths[0])
	}
}

func TestLargeDropDoesNotFloodRecent(t *testing.T) {
	c, dir, _ := queueTestController(t)
	names := make([]string, 30)
	for i := range names {
		names[i] = fmt.Sprintf("%02d.mkv", i)
	}
	paths := files(t, dir, names...)
	drop(c, paths[:15]...)
	drop(c, paths[15:]...)
	if !slices.Equal(c.config.UI.RecentFiles, paths[:1]) {
		t.Fatalf("recent = %v, want only the loaded file", c.config.UI.RecentFiles)
	}
}

func TestSkippedNoticeIsCapped(t *testing.T) {
	t.Parallel()
	skipped := make([]skippedInput, 200)
	for i := range skipped {
		skipped[i] = skippedInput{path: "/x/" + strings.Repeat("n", 250) + "\nsecond line.srt", reason: "not a media file"}
	}
	got := skippedNotice(skipped)
	if lines := strings.Count(got, "\n"); lines > 12 {
		t.Fatalf("notice has %d lines", lines)
	}
	for line := range strings.SplitSeq(got, "\n") {
		if len([]rune(line)) > 100 {
			t.Fatalf("line too long: %q", line)
		}
	}
	if !strings.Contains(got, "190 more") {
		t.Fatalf("notice %q does not count the rest", got)
	}
}

func TestQueueStartGate(t *testing.T) {
	c, dir, _ := queueTestController(t)
	drop(c, files(t, dir, "a.mkv", "b.mkv")...)

	check := func(want string) {
		t.Helper()
		c.refresh()
		if c.startHint.Text != want || c.start.Disabled() != (want != "") {
			t.Fatalf("hint = %q, disabled = %v, want %q", c.startHint.Text, c.start.Disabled(), want)
		}
	}
	// Neither the inspection nor the path entry matters.
	c.inspecting = true
	c.inputEntry.SetText("/half/typed")
	check("")

	c.caps.FFmpegPath = ""
	check("FFmpeg not detected")
	c.caps.FFmpegPath = "/usr/bin/ffmpeg"

	// The selected file having no video does not excuse a broken field.
	c.inspecting = false
	c.media = model.MediaInfo{AudioStreams: []model.AudioStream{{}}}
	c.maxWidth.SetText("720p")
	check("Maximum width must be a whole number")
	c.maxWidth.SetText("")

	for _, item := range c.queue.Items() {
		c.queue.Skip(item.ID)
	}
	check("No pending files in the queue")
}

func TestQueueingDuringASingleRun(t *testing.T) {
	c, dir, _ := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.mkv", "c.mkv")
	drop(c, paths[0])
	control := &fakeConversionControl{}
	c.runControl, c.runInput = control, paths[0]
	c.status.SetText("Converting")
	c.refresh()

	drop(c, paths[1], paths[2])

	if got := queuedInputs(c); !slices.Equal(got, paths[1:]) {
		t.Fatalf("queue = %v", got)
	}
	if c.runControl != control || control.cancelRequests+control.terminations != 0 ||
		c.runInput != paths[0] || c.status.Text != "Converting" {
		t.Fatal("queueing disturbed the run")
	}
	if !c.start.Disabled() || c.start.Visible() {
		t.Fatal("Start must stay off while the run goes")
	}
	c.runControl = nil
	c.refresh()
	if c.start.Disabled() {
		t.Fatalf("Start is blocked after the run: %q", c.startHint.Text)
	}
}

func TestQueueModeNeverStartsASingleConversion(t *testing.T) {
	c, dir, _ := queueTestController(t)
	drop(c, files(t, dir, "a.mkv", "b.mkv")...)
	started := make(chan struct{})
	c.probe = func(ctx context.Context, _, _ string) (model.MediaInfo, error) {
		started <- struct{}{}
		<-ctx.Done()
		return model.MediaInfo{}, ctx.Err()
	}
	c.inspecting = false
	c.startConversion()
	<-started
	if !c.queueRunning || c.runInput != "" {
		t.Fatal("queue mode must not take the single-file path")
	}
	c.cancelConversion()
	<-c.runDone
}

// trimReady gives the current input an inspected duration.
func trimReady(c *Controller) {
	c.inspecting = false
	c.media.Duration = 30e9
	c.refresh()
}

func TestTrimIsOffWhileAQueueExists(t *testing.T) {
	for _, end := range []string{"clear", "remove every row"} {
		t.Run(end, func(t *testing.T) {
			c, dir, _ := queueTestController(t)
			paths := files(t, dir, "a.mkv", "b.mkv")
			drop(c, paths...)
			trimReady(c)
			if !c.trimEnable.Disabled() || !strings.Contains(c.trimHint.Text, "queue") || !c.trimHint.Visible() {
				t.Fatalf("trim disabled = %v, hint = %q", c.trimEnable.Disabled(), c.trimHint.Text)
			}

			if end == "clear" {
				fynetest.Tap(c.queueClear)
			} else {
				for len(c.queue.Items()) > 0 {
					fynetest.Tap(c.queueRowViews[0].remove)
				}
			}

			if len(c.queue.Items()) != 0 || c.queuePanel.Visible() {
				t.Fatal("the queue must be gone")
			}
			if c.inputPath != paths[0] || c.inputEntry.Text != paths[0] {
				t.Fatalf("input = %q, want %q to stay", c.inputPath, paths[0])
			}
			if c.trimEnable.Disabled() || c.trimHint.Visible() {
				t.Fatalf("trim disabled = %v, hint = %q", c.trimEnable.Disabled(), c.trimHint.Text)
			}
			// Single-file mode again: a drop replaces the input.
			drop(c, paths[1])
			if c.inputPath != paths[1] || len(c.queue.Items()) != 0 {
				t.Fatalf("input = %q, queue = %v", c.inputPath, c.queue.Items())
			}
		})
	}
}

func TestRowClickLoadsTheFileOnly(t *testing.T) {
	c, dir, _ := queueTestController(t)
	other := filepath.Join(dir, "other")
	if err := os.Mkdir(other, 0o750); err != nil {
		t.Fatal(err)
	}
	paths := append(files(t, dir, "a.mkv"), files(t, other, "b.mkv")...)
	drop(c, paths...)
	recent, lastDir := slices.Clone(c.config.UI.RecentFiles), c.config.UI.LastInputDir
	c.status.SetText("Completed in 1s")
	c.showRunActions([]string{paths[0]})
	current := func() []widget.Importance {
		return []widget.Importance{c.queueRowViews[0].pick.Importance, c.queueRowViews[1].pick.Importance}
	}
	if got := current(); got[0] == got[1] {
		t.Fatal("the loaded row must be highlighted")
	}
	before := current()

	fynetest.Tap(c.queueRowViews[1].pick)

	if c.inputPath != paths[1] || c.inputEntry.Text != paths[1] || !c.inspecting {
		t.Fatalf("input = %q, inspecting = %v, want %q loading", c.inputPath, c.inspecting, paths[1])
	}
	if got := current(); got[0] != before[1] || got[1] != before[0] {
		t.Fatalf("highlight = %v, want it on the second row", got)
	}
	if !slices.Equal(c.config.UI.RecentFiles, recent) || c.config.UI.LastInputDir != lastDir {
		t.Fatalf("recent = %v, dir = %q: a row click must not touch them", c.config.UI.RecentFiles, c.config.UI.LastInputDir)
	}
	if c.status.Text != "Completed in 1s" || !c.openFolder.Visible() {
		t.Fatalf("status = %q: a row click must keep the run result", c.status.Text)
	}
}

func TestQueueRowStatuses(t *testing.T) {
	c, dir, _ := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.mkv", "c.mkv", "d.mkv")
	drop(c, paths...)
	output := files(t, dir, "a_out.mkv")[0]
	views := slices.Clone(c.queueRowViews)
	control := queue.NewControl()
	c.queue.Run(control, queue.Options{}, func(_ *transcode.RunControl, item queue.Item) ([]string, error) {
		switch item.Input {
		case paths[0]:
			return []string{output}, nil
		case paths[1]:
			return nil, errors.New("codec not\nsupported")
		case paths[2]:
			return nil, &queue.SkipError{Reason: "output exists"}
		}
		control.RequestCancel()
		return nil, context.Canceled
	}, nil)
	c.queue.SetNote(c.queue.Items()[3].ID, "Will fail: no video")
	c.refresh()

	want := []string{"Done → a_out.mkv (1 B)", "Failed: codec not supported", "Skipped: output exists", "Will fail: no video"}
	for i, row := range c.queueRowViews {
		if row.status.Text != want[i] {
			t.Errorf("row %d status = %q, want %q", i, row.status.Text, want[i])
		}
		if row != views[i] {
			t.Errorf("row %d was rebuilt although the count did not change", i)
		}
	}
	// Skip applies to pending and running files only.
	for i, row := range c.queueRowViews {
		if got := row.skip.Disabled(); got != (i != 3) {
			t.Errorf("row %d skip disabled = %v", i, got)
		}
		if row.remove.Disabled() {
			t.Errorf("row %d cannot be removed", i)
		}
	}
	if c.queueHeader.Text != "Queue: 4 files" {
		t.Fatalf("header = %q", c.queueHeader.Text)
	}
	fynetest.Tap(c.queueRowViews[3].skip)
	if got := c.queueRowViews[3].status.Text; got != "Skipped" {
		t.Fatalf("status after Skip = %q", got)
	}
}

func TestQueueRowsWhileRunning(t *testing.T) {
	c, dir, _ := queueTestController(t)
	drop(c, files(t, dir, "a.mkv", "b.mkv")...)
	started, release := make(chan struct{}), make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		c.queue.Run(nil, queue.Options{}, func(*transcode.RunControl, queue.Item) ([]string, error) {
			started <- struct{}{}
			<-release
			return nil, nil
		}, nil)
	}()
	<-started
	c.queueRunning = true
	c.setQueuePercent(34)
	c.refresh()

	first, second := c.queueRowViews[0], c.queueRowViews[1]
	if first.status.Text != "Converting 34%" {
		t.Errorf("status = %q", first.status.Text)
	}
	if !first.remove.Disabled() || first.skip.Disabled() {
		t.Error("the running file can be skipped, not removed")
	}
	if second.remove.Disabled() || second.skip.Disabled() {
		t.Error("a pending file can be skipped and removed")
	}
	if !c.queueClear.Disabled() {
		t.Error("Clear must be off during a queue run")
	}
	c.setQueuePercent(-1)
	if first.status.Text != "Converting" {
		t.Errorf("status without a percent = %q", first.status.Text)
	}

	close(release)
	<-started
	<-finished
	c.queueRunning = false
	c.refresh()
	if c.queueClear.Disabled() {
		t.Error("Clear must be back after the run")
	}
}

func TestStopOnFirstErrorCheck(t *testing.T) {
	c, _, _ := queueTestController(t)
	if c.stopOnFirstError.Load() || c.queueStop.Checked {
		t.Fatal("off by default")
	}
	c.queueStop.SetChecked(true)
	if !c.stopOnFirstError.Load() {
		t.Fatal("the check must set the flag")
	}
}

func TestQueuePanelNeverWidensTheWindow(t *testing.T) {
	c, dir, _ := queueTestController(t)
	drop(c, files(t, dir, "a.mkv", "b.mkv")...)
	before := c.queuePanel.MinSize()

	long := strings.Repeat("very-long-name-", 14) + ".mkv"
	drop(c, files(t, dir, long)...)
	c.queue.SetNote(c.queue.Items()[2].ID, strings.Repeat("long note ", 50))
	c.refresh()
	if got := c.queuePanel.MinSize().Width; got > before.Width {
		t.Fatalf("width grew from %v to %v", before.Width, got)
	}

	names := make([]string, 20)
	for i := range names {
		names[i] = fmt.Sprintf("more%02d.mkv", i)
	}
	drop(c, files(t, dir, names...)...)
	if got := c.queuePanel.MinSize().Height; got > queueMaxHeight*2 {
		t.Fatalf("height = %v: rows must scroll", got)
	}
}

func TestNewQueuesEveryArgument(t *testing.T) {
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
	t.Cleanup(func() { fynetest.NewApp() })

	// Arguments are not filtered by extension.
	paths := files(t, dir, "a.mkv", "b.bin")
	c, err := New(application, paths, filepath.Join(dir, "yave"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Detection and the first file's inspection.
	for range 2 {
		receive(t, application.driver.queue, "startup work did not finish")()
	}
	if got := queuedInputs(c); !slices.Equal(got, paths) {
		t.Fatalf("queue = %v, want %v", got, paths)
	}
	if c.inputPath != paths[0] {
		t.Fatalf("input = %q", c.inputPath)
	}
}

func manyFiles(t *testing.T, dir, prefix string, n int) []string {
	t.Helper()
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s%02d.mkv", prefix, i)
	}
	return files(t, dir, names...)
}

func TestQueueListStaysInViewWhenRowsGo(t *testing.T) {
	c, dir, _ := queueTestController(t)
	drop(c, manyFiles(t, dir, "a", 40)...)
	// No event loop lays the list out here.
	layoutList := func() {
		c.queueScroll.Resize(fyne.NewSize(600, c.queueScroll.MinSize().Height))
		c.queueRows.Resize(fyne.NewSize(600, c.queueRows.MinSize().Height))
	}
	maxOffset := func() float32 {
		return max(0, c.queueRows.MinSize().Height-c.queueScroll.MinSize().Height)
	}
	layoutList()
	c.queueScroll.ScrollToBottom()
	if c.queueScroll.Offset.Y == 0 {
		t.Fatal("the list must be scrolled for this test")
	}

	for _, item := range c.queue.Items()[:20] {
		c.queue.Remove(item.ID)
	}
	c.refresh()
	if got := c.queueScroll.Offset.Y; got > maxOffset() {
		t.Fatalf("offset = %v past the last row (%v)", got, maxOffset())
	}

	layoutList()
	c.queueScroll.ScrollToBottom()
	fynetest.Tap(c.queueClear)
	if got := c.queueScroll.Offset.Y; got != 0 {
		t.Fatalf("offset = %v after Clear", got)
	}
	drop(c, manyFiles(t, dir, "b", 40)...)
	if got := c.queueScroll.Offset.Y; got != 0 {
		t.Fatalf("offset = %v in a new queue", got)
	}
}

func TestRowWidgetsAreKeptWhenTheCountChanges(t *testing.T) {
	c, dir, _ := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.mkv", "c.mkv")
	drop(c, paths...)
	views := slices.Clone(c.queueRowViews)

	fynetest.Tap(c.queueRowViews[0].remove)

	if len(c.queueRowViews) != 2 || len(c.queueRows.Objects) != 2 ||
		c.queueRowViews[0] != views[1] || c.queueRowViews[1] != views[2] {
		t.Fatal("the removed item's own row must go, the others stay with theirs")
	}
	// The list is laid out again without waiting for a refresh.
	if y := c.queueRows.Objects[0].Position().Y; y != 0 {
		t.Fatalf("first row at %v", y)
	}
	row := c.queueRowViews[0]
	if row.name.Text != "b.mkv" || row.id != c.queue.Items()[0].ID || !strings.Contains(row.pick.tip(), "b.mkv") {
		t.Fatalf("row = %q %d %q", row.name.Text, row.id, row.pick.tip())
	}
	if row.name.TextStyle.Bold || row.pick.Importance != widget.LowImportance {
		t.Fatal("the highlight of the removed row stayed")
	}
	fynetest.Tap(row.pick)
	if c.inputPath != paths[1] {
		t.Fatalf("input = %q, want %q", c.inputPath, paths[1])
	}

	drop(c, files(t, dir, "d.mkv")...)
	if len(c.queueRows.Objects) != 3 || c.queueRowViews[0] != views[1] || c.queueRowViews[2].name.Text != "d.mkv" {
		t.Fatal("a row must be added after the existing ones")
	}
}

func TestQueueRunWithNoRowsKeepsQueueMode(t *testing.T) {
	c, dir, _ := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.mkv", "c.mkv")
	drop(c, paths[:2]...)
	trimReady(c)
	c.queueRunning = true
	for _, item := range c.queue.Items() {
		c.queue.Remove(item.ID)
	}
	c.refresh()

	if !c.queueActive() || !c.trimEnable.Disabled() || c.startHint.Text != "No pending files in the queue" {
		t.Fatalf("trim disabled = %v, hint = %q", c.trimEnable.Disabled(), c.startHint.Text)
	}
	drop(c, paths[2])
	if got := queuedInputs(c); !slices.Equal(got, paths[2:]) || c.inputPath != paths[0] {
		t.Fatalf("queue = %v, input = %q: the file must be appended", got, c.inputPath)
	}

	c.queue.Remove(c.queue.Items()[0].ID)
	c.queueRunning = false
	c.refresh()
	if c.queueActive() || c.trimEnable.Disabled() {
		t.Fatal("after the run an empty queue is single-file mode again")
	}
	drop(c, paths[1])
	if c.inputPath != paths[1] || len(c.queue.Items()) != 0 {
		t.Fatalf("input = %q, queue = %v", c.inputPath, c.queue.Items())
	}
}

func TestAppendedCurrentInputIsHighlighted(t *testing.T) {
	c, dir, _ := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.mkv")
	drop(c, paths...)
	fynetest.Tap(c.queueRowViews[0].remove)

	drop(c, paths[0])

	if got := c.queueRowViews[1]; got.pick.Importance != widget.MediumImportance || !got.name.TextStyle.Bold {
		t.Fatal("the row of the current input must be highlighted")
	}
}

func TestSingleAppendedFileIsRemembered(t *testing.T) {
	c, dir, _ := queueTestController(t)
	paths := files(t, dir, "a.mkv", "b.mkv", "c.mkv")
	drop(c, paths[:2]...)
	drop(c, paths[2])
	if want := []string{paths[2], paths[0]}; !slices.Equal(c.config.UI.RecentFiles, want) {
		t.Fatalf("recent = %v, want %v", c.config.UI.RecentFiles, want)
	}
}

func TestOverwriteAnswerStillRunsAfterFilesWereQueued(t *testing.T) {
	c, dir, _ := queueTestController(t)
	c.videoEncoder.Selected = "libx264"
	c.audioMode.Selected = model.AudioCopy
	c.subtitles.Selected = model.SubtitleNone
	c.caps.Encoders = map[string]model.Encoder{"libx264": {Name: "libx264", Media: ffmpeg.MediaVideo}}
	paths := files(t, dir, "a.mkv", "b.mkv", "c.mkv")
	files(t, dir, "a_test.mkv")
	drop(c, paths[0])
	media := model.MediaInfo{Duration: 30e9, VideoStreams: []model.VideoStream{{Codec: "h264", Width: 1280, Height: 720}}}
	c.media, c.inspecting = media, false
	ran := make(chan []string, 1)
	c.runStages = func(_ *transcode.RunControl, stages []transcode.Stage, _ transcode.Callbacks) error {
		ran <- stages[0].Plan.Args
		return nil
	}

	c.startConversion()
	answer := overlayButton(t, c.window, "Overwrite")
	drop(c, paths[1], paths[2])
	fynetest.Tap(answer)

	if c.runControl == nil {
		t.Fatalf("the confirmed conversion did not start: %q", c.status.Text)
	}
	if args := <-ran; !slices.Contains(args, paths[0]) {
		t.Fatalf("args = %v, want input %q", args, paths[0])
	}
	<-c.runDone
}

func TestQueueTooltipDoesNotGrowTheWindow(t *testing.T) {
	c, dir, _ := queueTestController(t)
	drop(c, files(t, dir, "a.mkv", "b.mkv")...)
	for name, note := range map[string]string{
		"words": strings.Repeat("ffprobe: invalid data found ", 215),
		"wide":  strings.Repeat("W", 6000),
		"lines": strings.Repeat("error\n", 1000),
	} {
		c.queue.SetNote(c.queue.Items()[1].ID, note)
		c.refresh()
		text := c.queueRowViews[1].pick.tip()
		c.tips.label.SetText(text)
		// The layer's minimum is part of the window's, shown or not.
		size := c.tips.layer.MinSize()
		if size.Width > minWindowWidth || size.Height > minWindowHeight/2 {
			t.Errorf("%s: tooltip minimum = %v", name, size)
		}
		if !strings.HasSuffix(text, "…") {
			t.Errorf("%s: a cut tooltip must say so: %q", name, text)
		}
	}
}

func TestQueueVideoFormFollowsTheUsersChoice(t *testing.T) {
	c, dir, _ := queueTestController(t)
	drop(c, files(t, dir, "a.mkv", "b.mkv")...)
	c.inspecting = false
	c.media = model.MediaInfo{AudioStreams: []model.AudioStream{{}}}
	c.refresh()
	if !c.videoFormBox.Visible() {
		t.Fatal("the form must stay reachable while a queue exists")
	}
	c.userIncludeVideo = false
	c.refresh()
	if c.videoFormBox.Visible() {
		t.Fatal("the user's choice hides the form")
	}
	c.userIncludeVideo = true
	fynetest.Tap(c.queueClear)
	if c.videoFormBox.Visible() {
		t.Fatal("without a queue the form follows the input")
	}
}

func TestQueueAudioFormFollowsTheUsersChoice(t *testing.T) {
	c, dir, _ := queueTestController(t)
	drop(c, files(t, dir, "silent.mkv", "b.mkv")...)
	c.inspecting = false
	c.media = model.MediaInfo{VideoStreams: []model.VideoStream{{Codec: "h264"}}}
	c.refresh()

	rows := func() string {
		var names []string
		for _, item := range c.audioFormItems() {
			names = append(names, item.Text)
		}
		return strings.Join(names, ",")
	}
	if c.includeAudio.Checked {
		t.Fatal("the checkbox must show what the selected file allows")
	}
	if got := rows(); !strings.HasPrefix(got, "Mode,") {
		t.Errorf("rows = %q: the queue's audio settings are hidden by a silent file", got)
	}
	c.userIncludeAudio = false
	c.refresh()
	if got := rows(); got != "Subtitles" {
		t.Errorf("rows = %q, want only the subtitles once audio is excluded", got)
	}
	c.userIncludeAudio = true
	c.clearQueue()
	if got := rows(); got != "Subtitles" {
		t.Errorf("rows = %q, want only the subtitles for a single silent file", got)
	}
}

func TestOpenQueueTooltipFollowsItsRow(t *testing.T) {
	c, dir, _ := queueTestController(t)
	c.window.SetContent(c.withTooltips(c.queuePanel))
	c.window.Resize(fyne.NewSize(800, 600))
	drop(c, files(t, dir, "a.mkv", "b.mkv")...)
	row := c.queueRowViews[0]
	c.tips.show(row.pick, row.pick.tip())

	c.queue.SetNote(row.id, "Will fail: no video")
	c.refresh()
	if !c.tips.bubble.Visible() || !strings.Contains(c.tips.label.Text, "Will fail: no video") {
		t.Fatalf("tooltip = %q", c.tips.label.Text)
	}

	// Another row's change leaves the open tooltip alone.
	shown := c.tips.label.Text
	c.queue.SetNote(c.queueRowViews[1].id, "Will fail: other")
	c.refresh()
	if c.tips.label.Text != shown {
		t.Fatalf("tooltip = %q", c.tips.label.Text)
	}

	// A hidden bubble stays hidden.
	c.tips.cancel()
	c.queue.SetNote(row.id, "again")
	c.refresh()
	if c.tips.bubble.Visible() {
		t.Fatal("a change must not open a tooltip")
	}
}

func TestRunningRowTooltipLeavesOutThePercent(t *testing.T) {
	c, dir, _ := queueTestController(t)
	c.window.SetContent(c.withTooltips(c.queuePanel))
	c.window.Resize(fyne.NewSize(800, 600))
	drop(c, files(t, dir, "a.mkv", "b.mkv")...)
	row := c.queueRowViews[0]
	c.tips.show(row.pick, row.pick.tip())
	started, release := make(chan struct{}), make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		c.queue.Run(nil, queue.Options{}, func(*transcode.RunControl, queue.Item) ([]string, error) {
			started <- struct{}{}
			<-release
			return nil, nil
		}, nil)
	}()
	<-started
	c.queueRunning = true
	c.setQueuePercent(34)

	if row.status.Text != "Converting 34%" {
		t.Errorf("status = %q", row.status.Text)
	}
	if got := c.tips.label.Text; !strings.HasSuffix(got, "Converting") {
		t.Errorf("tooltip = %q", got)
	}
	close(release)
	<-started
	<-finished
}
