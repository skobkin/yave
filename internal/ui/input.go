package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/storage"

	"git.skobk.in/skobkin/yave/internal/ffmpeg"
	"git.skobk.in/skobkin/yave/internal/ffprobe"
	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/queue"
)

func (c *Controller) chooseInput() {
	d := dialog.NewFileOpen(c.inputChosen, c.window)
	if c.showAllFiles == nil || !c.showAllFiles.Checked {
		d.SetFilter(storage.NewExtensionFileFilter(mediaExtensions))
	}
	if loc := locationFor(c.dialogStartDir()); loc != nil {
		d.SetLocation(loc)
	}
	d.Resize(openFileDialogSize(c.window.Canvas().Size()))
	d.Show()
}

// inputChosen takes the answer of the open-file dialog.
func (c *Controller) inputChosen(reader fyne.URIReadCloser, err error) {
	if err != nil {
		dialog.ShowError(err, c.window)
		return
	}
	if reader == nil {
		return
	}
	_ = reader.Close()
	c.openInputs([]string{reader.URI().Path()}, false)
}

// skippedInput is a path openInputs did not take, and why.
type skippedInput struct{ path, reason string }

// openInputs is the one way files come in: drop, Browse, Recent, the path
// entry and the startup arguments. Without a queue one file replaces the
// input and several start a queue, loading the first. With a queue all of
// them are appended. onlyMedia leaves out files the open dialog would not
// offer.
func (c *Controller) openInputs(paths []string, onlyMedia bool) {
	var usable []string
	var skipped []skippedInput
	seen := make(map[string]bool)
	for _, path := range paths {
		if strings.TrimSpace(path) == "" || seen[absolutePath(path)] {
			continue
		}
		seen[absolutePath(path)] = true
		// A path that cannot be read is left for the inspection to report.
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			skipped = append(skipped, skippedInput{path, "folder"})
			continue
		}
		if onlyMedia && !slices.Contains(mediaExtensions, strings.ToLower(filepath.Ext(path))) {
			skipped = append(skipped, skippedInput{path, "not a media file"})
			continue
		}
		usable = append(usable, path)
	}
	queued := c.queueActive()
	switch {
	case len(usable) == 0:
	case !queued && len(usable) == 1:
		c.setInput(usable[0])
	default:
		if !queued {
			// A new queue: what an earlier one wrote is ordinary files now.
			c.queueOutputs = nil
		}
		added := c.queue.Add(usable...)
		for _, path := range usable {
			abs := absolutePath(path)
			if !slices.ContainsFunc(added, func(item queue.Item) bool { return item.Input == abs }) {
				skipped = append(skipped, skippedInput{path, "already in the queue"})
			}
		}
		c.showAppended(queued, added)
	}
	if len(skipped) > 0 {
		c.showNotice("Some files were skipped", skippedNotice(skipped))
	}
}

// showAppended updates the window after items went into the queue. A new
// queue loads its first file; an existing one keeps the current input, and
// the path entry returns to it. Only a file opened by itself, or the one
// loaded here, goes into the recent list: a large drop would flush it.
func (c *Controller) showAppended(queued bool, added []queue.Item) {
	if !queued {
		c.queueCurrent = added[0].ID
		c.rememberInput(added[0].Input)
		c.loadInput(added[0].Input, true)
		return
	}
	if len(added) == 1 {
		c.rememberInput(added[0].Input)
	}
	c.adoptCurrentInput(added)
	c.inputEntry.SetText(c.inputPath)
	c.refresh()
}

// adoptCurrentInput highlights the row of the current input when no row is
// highlighted, as after its row was removed and the file added again.
func (c *Controller) adoptCurrentInput(added []queue.Item) {
	if slices.ContainsFunc(c.queue.Items(), func(item queue.Item) bool { return item.ID == c.queueCurrent }) {
		return
	}
	current := absolutePath(c.inputPath)
	if i := slices.IndexFunc(added, func(item queue.Item) bool { return item.Input == current }); i >= 0 {
		c.queueCurrent = added[i].ID
	}
}

// absolutePath is path as the queue stores it.
func absolutePath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return abs
}

const (
	noticeMaxNames   = 10
	noticeMaxNameLen = 60
)

// skippedNotice lists what was left out, bounded in both directions so that
// no drop can make a dialog bigger than the window.
func skippedNotice(skipped []skippedInput) string {
	var lines []string
	for i, s := range skipped {
		if i == noticeMaxNames {
			lines = append(lines, fmt.Sprintf("…and %d more", len(skipped)-i))
			break
		}
		lines = append(lines, shortName(s.path)+" — "+s.reason)
	}
	return strings.Join(lines, "\n")
}

// shortName is path's file name cut in the middle to noticeMaxNameLen.
func shortName(path string) string {
	name := []rune(oneLine(filepath.Base(path)))
	if len(name) > noticeMaxNameLen {
		head := noticeMaxNameLen / 2
		name = slices.Concat(name[:head], []rune("…"), name[len(name)-head:])
	}
	return string(name)
}

// oneLine folds line breaks, which file names and error texts may hold.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }), " ")
}

func (c *Controller) showNotice(title, message string) {
	if c.noticeHook != nil {
		c.noticeHook(title, message)
		return
	}
	dialog.ShowInformation(title, message, c.window)
}

// dialogStartDir is the folder of the current input, else the last one.
func (c *Controller) dialogStartDir() string {
	if c.inputPath != "" {
		return filepath.Dir(c.inputPath)
	}
	return c.config.UI.LastInputDir
}

// setInput opens path as the current input.
func (c *Controller) setInput(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	c.rememberInput(path)
	c.loadInput(path, true)
}

// loadInput makes path the current input and inspects it. resetResult
// clears the last run's status and output actions.
func (c *Controller) loadInput(path string, resetResult bool) {
	c.inputGeneration++
	gen := c.inputGeneration
	// Reset every per-input piece of state synchronously: until the new
	// file inspects, no stale metadata, trim selection, thumbnail, or
	// preview may feed refresh, validation, or conversion.
	c.media = model.MediaInfo{}
	c.inputPath = path
	c.inputEntry.SetText(path)
	c.inspecting = true
	if resetResult && c.runControl == nil {
		// A finished run's status and output actions belong to the
		// previous input.
		c.status.SetText("Idle")
		c.hideRunActions()
	}
	c.cancelPoster()
	c.setMediaInspecting()
	c.cancelTrimWork()
	c.resetTrimForNewInput()
	c.refresh()
	ffprobePath := c.config.FFmpeg.FFprobePath
	go func() {
		info, err := ffprobe.Inspect(context.Background(), ffprobePath, path)
		c.dispatchUI(func() {
			// A late result from an older input must not overwrite the
			// newer input's state.
			if c.inputGeneration != gen {
				return
			}
			c.inspecting = false
			if err != nil {
				c.media = model.MediaInfo{}
				c.setMediaError("Inspection failed: " + err.Error())
			} else {
				c.media = info
				c.setMediaResult(info)
				c.startPoster(info)
				// Thumbnails and previews stay lazy: they start when
				// trimming is enabled (see setTrimEnabled).
				c.trimTimeline.SetDuration(info.Duration)
				c.syncChapterMarkers()
				c.loadCachedScenes()
				c.loadCachedWaveform()
			}
			c.refresh()
		})
	}()
}

func (c *Controller) detect() {
	// Snapshot the config and bump the generation on the UI thread: the
	// goroutine must not read c.config, which Settings and applyDetection
	// write, and a slow earlier detection must not overwrite a newer one.
	c.detectGeneration++
	gen := c.detectGeneration
	c.setDetecting(true)
	cfg := c.config.FFmpeg
	discover := c.discover
	if discover == nil {
		discover = ffmpeg.Discover
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		caps, err := discover(ctx, cfg)
		c.dispatchUI(func() {
			if c.detectGeneration != gen {
				return
			}
			c.setDetecting(false)
			if err != nil {
				c.caps = model.Capabilities{}
				c.setDetectionError("Detection failed: " + err.Error())
				// Re-derive the derived labels (the automatic-device
				// hint in particular): with caps emptied, a hint that
				// still names the previous detection's resolved device
				// would contradict the "no device detected" validation
				// error the next Start shows.
				c.updateVAAPIDeviceHint()
				c.updateQSVDeviceHint()
			} else {
				c.applyDetection(caps)
			}
			c.refresh()
		})
	}()
}

// applyDetection applies freshly discovered capabilities on the UI
// thread. The ordering is behavior: dropdown options are refreshed
// before anything selects from them (Fyne's Select.SetSelected
// silently drops values not in Options), devices are reconciled
// before a runnable profile is auto-selected because
// selectRunnableProfile may loadProfile a fallback candidate whose
// load-time reconciliation must win, and updateControlState runs
// before that selection so "encode + Encoder=copy" can never exist
// for it to trip over (the A3 silent-revert bug).
func (c *Controller) applyDetection(caps model.Capabilities) {
	// Detection reshapes dropdown options and may auto-select another
	// profile; a clean editor must stay clean through that.
	wasDirty := c.profileDirty()
	defer func() {
		if !wasDirty {
			c.markProfileSaved()
		}
	}()
	c.caps = caps
	prevFFmpeg := c.config.FFmpeg.FFmpegPath
	c.config.FFmpeg.FFmpegPath = caps.FFmpegPath
	c.config.FFmpeg.FFprobePath = caps.FFprobePath
	if c.config.FFmpeg.FFmpegPath != prevFFmpeg {
		// detect() resolves the configured path (a bare "ffmpeg" becomes
		// absolute) after the settings hook already ran; if resolution
		// moved the path again, rebind the preview extractor under it.
		c.onFFmpegExecutableChanged()
	}
	c.setDetectionResult(caps)
	c.updateEncoderOptions()
	c.updateDeviceOptions()
	c.updateGPUIndexOptions()
	c.reconcileDevices(false)
	c.updateControlState()
	c.selectRunnableProfile()
}

// setDetecting shows or hides the detection spinner and keeps the Retry
// button off while a detection or a conversion is running.
func (c *Controller) setDetecting(on bool) {
	c.detecting = on
	if c.detectActivity == nil {
		return
	}
	if on {
		c.detectActivity.Show()
		c.detectActivity.Start()
	} else {
		c.detectActivity.Stop()
		c.detectActivity.Hide()
	}
	c.updateRetryDetect()
}

// updateRetryDetect enables Retry detection only when nothing is running.
func (c *Controller) updateRetryDetect() {
	if c.retryDetect == nil {
		return
	}
	if c.detecting || c.runControl != nil {
		c.retryDetect.Disable()
	} else {
		c.retryDetect.Enable()
	}
}
