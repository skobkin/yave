package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/queue"
	"git.skobk.in/skobkin/yave/internal/templates"
	"git.skobk.in/skobkin/yave/internal/transcode"
	"git.skobk.in/skobkin/yave/internal/validation"
)

const (
	cancelGracePeriod   = 5 * time.Second
	runLogFlushInterval = 100 * time.Millisecond
)

type cancellationStage uint8

type conversionControl interface {
	RequestCancel()
	Terminate()
}

const (
	cancellationRunning cancellationStage = iota
	cancellationRequested
	cancellationTerminateAvailable
	cancellationTerminating
)

func (c *Controller) refresh() {
	// Materialize the automatic VAAPI device so the previewed command
	// shows the resolved -vaapi_device, not the empty auto value.
	p := c.commandProfile()
	c.outputPath = ""
	c.command.SetText("")
	if c.inputPath != "" {
		req := c.templateRequest(p, time.Now())
		// A multi-part separate export only seeds its part names from
		// the base and never writes it: resolving with the
		// input-collision check would mark a template like
		// {dir}/{name}.{ext} invalid whenever the base equals the
		// input, even though every actual target is safe.
		var resolved string
		var err error
		if c.trimEnabled && c.trimExportMode == model.TrimExportSeparate && len(c.trimSelection.Segments) > 1 {
			resolved, err = templates.ResolveParts(p.OutputTemplate, req)
		} else {
			resolved, err = templates.Resolve(p.OutputTemplate, req)
		}
		if err != nil {
			c.outputPreview.SetText("Invalid template: " + err.Error())
		} else {
			c.outputPath = resolved
			c.renderExportPreview(p, resolved)
		}
	}
	queued := c.queue.Items()
	// Trim availability follows the input: no file or an unknown
	// duration leaves trimming off until inspection completes. A queue
	// has no single file to cut.
	reason := trimUnavailableReason(c.inputPath, c.inspecting, c.media)
	inQueue := c.queueActive()
	if inQueue {
		reason = "Trimming is unavailable while files are queued"
	}
	setStatusLabel(c.trimHint, reason)
	if reason == "" {
		c.trimEnable.Enable()
	} else {
		c.trimEnable.Disable()
		if c.trimEnabled {
			c.setTrimEnabled(false)
		}
	}
	// The Trim tab's validation message (boundary errors + stream-copy
	// warning + join-export checks) recomputes here so it stays
	// synchronized with every state change that flows through refresh().
	c.updateTrimMessages(trimValidationInputs(p))
	c.updateKeyframes()
	c.updateSceneControls()
	c.updateWaveform()
	c.updateSegmentButtons()
	c.updateSegmentList()
	c.updatePlaybackControls()
	c.updateRetryDetect()
	c.updateStreamIncludeControls()
	c.updateDefaultMarker()
	c.updateProfileDirtyMarker()
	c.syncQueueRun()
	c.updateQueuePanel(queued)
	var startReason string
	if inQueue {
		startReason = queueBlockReason(queued, c.caps.FFmpegPath != "", c.numericFieldProblems())
	} else {
		startReason = startBlockReason(c.inputPath, c.inputEntry.Text, c.inspecting, c.caps.FFmpegPath != "", c.numericFieldProblems())
	}
	c.startHint.SetText(startReason)
	if c.runControl == nil && startReason == "" {
		c.start.Enable()
	} else {
		c.start.Disable()
	}
	// While a run goes only Cancel is offered; a greyed Start beside it
	// said nothing.
	setShown(c.start, c.runControl == nil)
	setShown(c.startHint, c.runControl == nil)
}

func (c *Controller) startConversion() {
	if c.queueActive() {
		c.startQueue()
		return
	}
	p := c.withStreamOverrides(c.profileFromWidgets())
	trimEncoder, trimAudio := trimValidationInputs(p)
	// A multi-part separate export never writes the resolved base —
	// every target carries a _partNN suffix — so its base resolves
	// without the input-collision check and validation sees the
	// per-part targets (the base equaling the input is not a defect:
	// nothing writes it). Every other mode writes the base itself.
	resolve := c.resolveOutput
	trim := c.trimRequest()
	multiPart := trim.Active() && c.trimExportMode == model.TrimExportSeparate && len(trim.Segments) > 1
	if multiPart {
		resolve = c.resolveOutputParts
	}
	resolved, resolveErr := resolve(p, time.Now())
	var result validation.Result
	switch {
	case resolveErr != nil:
		// The resolution error alone is reported below; deriving
		// targets from an unresolved base would only add noise.
	case multiPart:
		result = validation.ValidateTargets(p, &c.media, c.caps, c.inputPath,
			exportTargetPaths(model.TrimExportSeparate, trim, resolved))
	default:
		result = validation.Validate(p, &c.media, c.caps, c.inputPath, resolved)
	}
	if c.trimEnabled {
		result.Merge(validation.ValidateTrim(c.trimSelection, &c.media, trimEncoder))
		// Join-export checks (video-copy rejection, copied-FLAC encoder
		// availability, audio-copy warning) gate BEFORE any dialog or
		// staging directory is created.
		result.Merge(validation.ValidateTrimExport(c.trimSelection, c.trimExportMode, &c.media, c.caps, trimEncoder, trimAudio))
		// Invalid timecode entries keep the last valid selection for
		// display, but Start must never silently use those stale
		// boundaries.
		result.Errors = append(result.Errors, c.trimEntryIssues()...)
	}
	for _, problem := range c.numericFieldProblems() {
		result.Errors = append(result.Errors, validation.Issue{
			Severity: validation.SeverityError, Field: "profile.video", Message: problem,
		})
	}
	messages := issueMessages(result)
	if resolveErr != nil {
		messages = append([]string{"Error: " + resolveErr.Error()}, messages...)
	}
	if resolveErr != nil || !result.Valid() {
		tab := firstErrorTab(result.Errors)
		if resolveErr != nil && tab == "" {
			tab = "Output"
		}
		c.showValidationErrors(strings.Join(messages, "\n"), tab)
		return
	}
	// The run uses the materialized profile (automatic VAAPI device
	// resolved to a concrete path); validation above deliberately saw
	// the raw profile so its auto semantics could apply.
	cp := c.commandProfile()

	// Stat every target before the dialog: exactly the files that exist
	// now are named, and only those may later be published with replace
	// semantics. The base template is resolved once here so every part
	// of a multi-segment export shares one {datetime}.
	// Fyne delivers file drops while a dialog is open, so everything the
	// answer to the overwrite dialog acts on is captured here: it must be
	// about the file the question named, not the one selected by then.
	src, caps := c.exportSource(), c.caps
	targets := src.targets(resolved)
	// A target that exists but is not a regular file (typically a
	// directory) can never be published over — reject the run before
	// the overwrite dialog instead of failing halfway through a
	// multi-segment export after every part encoded successfully.
	if problem := unpublishableTarget(targets); problem != "" {
		c.showRunError("Validation failed", "Error: "+problem)
		return
	}
	existing := existingPaths(targets)
	// Files queued while the overwrite dialog is open do not call this off:
	// the user had already asked for this conversion.
	start := func(approved map[string]bool) {
		job, err := buildTrimExportJob(src, cp, resolved, approved)
		if err != nil {
			c.showRunError("Export planning failed", err.Error())
			return
		}
		c.keepQueuedInputs(job)
		c.outputPath = resolved
		c.runJob(job, messages)
	}
	if len(existing) > 0 {
		c.showOverwriteDialog(existing, func() {
			approved := make(map[string]bool, len(existing))
			for _, path := range existing {
				approved[path] = true
			}
			start(approved)
		}, func() {
			c.startAutoRenamed(src, caps, p, cp, resolved, messages)
		})
		return
	}
	start(map[string]bool{})
}

// keepQueuedInputs withdraws job's overwrite approval of a file that is in the
// queue by the time it would be replaced: files can be queued while the
// question is open and while the conversion runs. The publication then fails
// and the file stays. It reads only the queue, which is safe on the run
// goroutine.
func (c *Controller) keepQueuedInputs(job *trimExportJob) {
	for i := range job.stages {
		publish, path := job.stages[i].Publish, job.stages[i].OutputPath
		if publish == nil || !job.approved[path] {
			continue
		}
		job.stages[i].Publish = func() error {
			if !newQueuePaths(c.queue.Items(), nil).taken(path, queue.Item{}) {
				return publish()
			}
			delete(job.approved, path)
			err := publish()
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			return &noteError{
				filepath.Base(path) + " is in the queue and was kept",
				fmt.Errorf("publish %s: it is in the queue and was kept: %w", path, os.ErrExist),
			}
		}
	}
}

// startAutoRenamed runs the export under a free "_N" name instead of
// replacing the existing files, re-validating the new output paths.
func (c *Controller) startAutoRenamed(src exportSource, caps model.Capabilities, p, cp model.Profile, resolved string, messages []string) {
	renamed, ok := freeOutputBase(resolved, src.inputPath, src.targets)
	if !ok {
		c.showValidationErrors("Error: could not find a free output name next to "+resolved, "Output")
		return
	}
	result := validation.ValidateTargets(p, &src.media, caps, src.inputPath, src.targets(renamed))
	if !result.Valid() {
		c.showValidationErrors(strings.Join(issueMessages(result), "\n"), firstErrorTab(result.Errors))
		return
	}
	job, err := buildTrimExportJob(src, cp, renamed, map[string]bool{})
	if err != nil {
		c.showRunError("Export planning failed", err.Error())
		return
	}
	c.outputPath = renamed
	c.runJob(job, append([]string{"Auto-rename: writing to " + renamed}, messages...))
}

// showValidationErrors reports why Start was refused in a dialog, with a
// button that jumps to the tab holding the offending control. The run log
// of the previous conversion stays untouched.
func (c *Controller) showValidationErrors(message, tab string) {
	c.status.SetText("Validation failed")
	label := widget.NewLabel(message)
	label.Wrapping = fyne.TextWrapWord
	scroll := container.NewVScroll(label)
	scroll.SetMinSize(fyne.NewSize(480, 140))
	if tab == "" {
		dialog.NewCustom("Cannot start", "Close", scroll, c.window).Show()
		return
	}
	dialog.NewCustomConfirm("Cannot start", "Go to "+tab, "Close", scroll, func(goTo bool) {
		if !goTo {
			return
		}
		for _, item := range c.tabs.Items {
			if item.Text == tab {
				c.tabs.Select(item)
				return
			}
		}
	}, c.window).Show()
}

func (c *Controller) showRunError(status, message string) {
	c.status.SetText(status)
	c.runView.reset()
	c.setLogText(message)
	c.tabs.Select(c.outputTab)
	c.setProgressVisible(false)
}

// runStagesFunc executes a staged conversion sequence.
type runStagesFunc func(*transcode.RunControl, []transcode.Stage, transcode.Callbacks) error

// runJob starts a staged export job. The job carries every stage's
// command, duration, and publication closure plus the config snapshot,
// so nothing below this point touches mutable controller state.
func (c *Controller) runJob(job *trimExportJob, messages []string) {
	control := transcode.NewRunControl()
	// The input stays selectable during a run; notifications must name the
	// file this job is converting, not whatever is selected at the end.
	runDone := c.beginRun(control, job.inputPath, runPhaseText(job.stages[0].Label, len(job.stages)))
	runStarted := time.Now()
	durationKnown := job.durationKnown()

	preview := job.stages[0].Plan.Preview
	if len(job.stages) > 1 {
		preview += "\n\n" + stagedExportNote(len(job.stages))
	}
	c.command.SetText(preview)

	runLog := c.beginRunLog()
	writeJobLogHeader(runLog, job.stages, messages)
	initialLog, _ := runLog.LiveSnapshot()
	c.setLogText(initialLog)
	stopLogUpdates := c.startRunLogUpdates(runLog, control)

	runStages := c.runStages
	go func() {
		// quitApplication waits on this after Terminate: cleanup below
		// must run before the process exits (see quitApplication).
		defer close(runDone)
		published, err := executeJob(runStages, control, job, runLog, func(p model.Progress, phase string) {
			c.dispatchUI(func() {
				c.runView.set(runFiguresFor(p, time.Since(runStarted), durationKnown))
				c.setTrayProgress(p.Percentage)
				// "Canceling…" / "Terminating…" own the line once asked for.
				if c.runControl == control && c.cancelStage == cancellationRunning && c.status.Text != phase {
					c.status.SetText(phase)
				}
				c.setRunProgressTitle(percentValue(p.Percentage))
			})
		})
		close(stopLogUpdates)
		_ = runLog.Close()
		finalLog, _ := runLog.LiveSnapshot()
		c.dispatchUI(func() {
			if c.runControl != control {
				return
			}
			c.endRun(finalLog)
			c.setRunResult(err, published, len(job.outputs), time.Since(runStarted), job.outputs)
			c.refresh()
		})
	}()
}

// beginRun puts the UI into the running state under control. input is the
// file notifications will name and status the first phase text. The caller
// closes the returned channel once the run goroutine has cleaned up.
func (c *Controller) beginRun(control conversionControl, input, status string) chan struct{} {
	// An export owns the CPU and the preview display: playback stops
	// before it starts and stays unavailable until it finishes.
	c.cancelPlayback()
	c.cancelAnalysisWork()
	c.runControl = control
	c.runInput = input
	c.updateRetryDetect()
	c.cancelStage = cancellationRunning
	c.cancelSince = time.Time{}
	c.start.Disable()
	setShown(c.start, false)
	setShown(c.startHint, false)
	c.cancel.SetText("Cancel")
	c.cancel.Enable()
	c.status.SetText(status)
	c.runView.reset()
	c.setTrayProgress(0)
	c.setProgressVisible(true)
	c.hideRunActions()
	c.setRunProgressTitle(0)
	runDone := make(chan struct{})
	c.runDone = runDone
	return runDone
}

// endRun returns the UI from the running state and shows the complete log.
// The caller reports the result and refreshes afterwards.
func (c *Controller) endRun(finalLog string) {
	c.stopRun()
	c.setLogText(finalLog)
}

// stopRun is endRun for a run that may have logged nothing, and leaves the
// log view alone.
func (c *Controller) stopRun() {
	c.stopCancelTimer()
	c.runControl = nil
	c.activeRunLog = nil
	c.cancelStage = cancellationRunning
	c.cancelSince = time.Time{}
	c.cancel.SetText("Cancel")
	c.cancel.Disable()
}

// beginRunLog opens the log of a new run. A log file that cannot be
// written is reported in the log itself, which then lives in memory only.
func (c *Controller) beginRunLog() *runLog {
	runLog, err := newLastRunLog()
	c.adoptRunLog(runLog, err)
	return runLog
}

// newLastRunLog is the part of beginRunLog that touches no widget.
func newLastRunLog() (*runLog, error) {
	runLog, err := openLastRunLog()
	if err != nil {
		runLog.AppendLine("Warning: complete conversion log is unavailable: " + err.Error())
	}
	return runLog, err
}

// adoptRunLog makes runLog the run's log in the window; openErr is what
// newLastRunLog returned.
func (c *Controller) adoptRunLog(runLog *runLog, openErr error) {
	c.activeRunLog = runLog
	if openErr == nil {
		c.openLog.Enable()
	}
}

// writeJobLogHeader writes a job's commands, plan warnings, and messages,
// followed by an empty line.
func writeJobLogHeader(runLog *runLog, stages []transcode.Stage, messages []string) {
	if len(stages) == 1 {
		runLog.AppendLine("Command: " + stages[0].Plan.Preview)
	} else {
		for i, stage := range stages {
			runLog.AppendLine(fmt.Sprintf("Command (%d of %d): %s", i+1, len(stages), stage.Plan.Preview))
		}
	}
	// Warnings deduplicate across plans: every segment of a
	// subtitle-carrying input repeats the skip warning, and once is
	// enough.
	seen := make(map[string]bool)
	for _, stage := range stages {
		for _, warning := range stage.Plan.Warnings {
			if !seen[warning] {
				seen[warning] = true
				runLog.AppendLine("Warning: " + warning)
			}
		}
	}
	for _, message := range messages {
		runLog.AppendLine(message)
	}
	runLog.AppendLine("")
}

// executeJob runs the job's stages, removes its staging directory, and
// appends publication warnings to the log. published counts the user
// outputs written: join intermediates (empty OutputPath) are never counted
// and never described as published.
//
// It touches no controller or widget state, so it may run on any
// goroutine; report is called from the runner's goroutine with each
// progress update and the current phase text.
func executeJob(run runStagesFunc, control *transcode.RunControl, job *trimExportJob, runLog *runLog,
	report func(p model.Progress, phase string),
) (published int, err error) {
	stagesDone := 0
	err = run(control, job.stages, transcode.Callbacks{
		OnLog: func(line string) {
			runLog.AppendLine(line)
		},
		OnProgress: func(p model.Progress) {
			report(p, runPhaseText(job.stages[min(stagesDone, len(job.stages)-1)].Label, len(job.stages)))
		},
		OnStageDone: func(_ int, _ int, stage transcode.Stage, err error) {
			stagesDone++
			if err != nil {
				// The failure is reported by the returned error and
				// the status line; no per-stage line needed.
				return
			}
			if stage.OutputPath != "" {
				runLog.AppendLine(stage.Label + " published → " + stage.OutputPath)
				published++
				return
			}
			// Processing-only stage (join intermediates): staging is
			// deliberately not described as published.
			runLog.AppendLine(stage.Label + " encoded → " + stage.Plan.OutputPath)
		},
	})
	job.cleanup()
	for _, warning := range job.warnings.drain() {
		runLog.AppendLine("Warning: " + warning)
	}
	return published, err
}

func (c *Controller) startRunLogUpdates(runLog *runLog, control conversionControl) chan struct{} {
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(runLogFlushInterval)
		defer ticker.Stop()
		completed := make(chan struct{}, 1)
		var displayedVersion uint64
		updatePending := false
		for {
			select {
			case <-ticker.C:
				if updatePending {
					continue
				}
				text, version := runLog.LiveSnapshot()
				if version == displayedVersion {
					continue
				}
				displayedVersion = version
				updatePending = true
				c.dispatchUI(func() {
					if c.runControl == control {
						c.setLiveLogText(text)
					}
					completed <- struct{}{}
				})
			case <-completed:
				updatePending = false
			case <-stop:
				return
			}
		}
	}()
	return stop
}

func (c *Controller) setRunResult(err error, published, total int, elapsed time.Duration, outputs []string) {
	c.resetTrayProgress()
	c.setRunProgressTitle(-1)
	c.notifyRun(err, elapsed, outputs, published, total)
	switch err {
	case nil:
		c.status.SetText(formatRunSummary(elapsed, outputs, outputSizes(outputs)))
		c.showRunActions(outputs)
	case context.Canceled: //nolint:errorlint // context.Canceled is a sentinel; == comparison is intentional
		c.status.SetText(partialStatus("Canceled", published, total))
	default:
		c.status.SetText(partialStatus("Failed: "+err.Error(), published, total))
		c.tabs.Select(c.outputTab)
	}
	c.setProgressVisible(false)
}

// partialStatus augments a canceled/failed status with the number of
// published user outputs. A zero tally keeps today's plain texts — in
// join mode the intermediates were temporary processing and must not be
// claimed as outputs; a partial tally can only arise in separate mode,
// where every published part survives the failure.
func partialStatus(base string, published, total int) string {
	if published == 0 || published >= total {
		return base
	}
	return fmt.Sprintf("%s (%d of %d parts written)", base, published, total)
}

// setProgressVisible switches the status bar between a run (bold phase,
// progress view) and idle (the last result in plain text).
func (c *Controller) setProgressVisible(visible bool) {
	c.runView.setVisible(visible)
	if c.status.TextStyle.Bold != visible {
		c.status.TextStyle.Bold = visible
		c.status.Refresh()
	}
}

func (c *Controller) cancelConversion() {
	control := c.runControl
	if control == nil {
		return
	}
	switch c.cancelStage {
	case cancellationRunning:
		c.cancelStage = cancellationRequested
		c.cancelSince = time.Now()
		c.status.SetText("Canceling…")
		// Keep the control clickable. Under normal conditions the timer changes
		// its label to Terminate; if the UI callback is delayed, a click after
		// the grace period can still force termination based on wall time.
		c.cancel.Enable()
		control.RequestCancel()
		delay := c.cancellationDelay()
		c.cancelTimer = time.AfterFunc(delay, func() {
			c.dispatchUI(func() {
				if c.runControl != control || c.cancelStage != cancellationRequested {
					return
				}
				c.cancelStage = cancellationTerminateAvailable
				c.status.SetText("FFmpeg is not responding")
				c.cancel.SetText("Terminate")
				c.cancel.Enable()
			})
		})
	case cancellationRequested:
		if time.Since(c.cancelSince) < c.cancellationDelay() {
			return
		}
		c.terminateConversion(control)
	case cancellationTerminateAvailable:
		c.terminateConversion(control)
	}
}

func (c *Controller) cancellationDelay() time.Duration {
	if c.cancelDelay > 0 {
		return c.cancelDelay
	}
	return cancelGracePeriod
}

func (c *Controller) terminateConversion(control conversionControl) {
	c.cancelStage = cancellationTerminating
	c.status.SetText("Terminating…")
	c.cancel.SetText("Terminate")
	c.cancel.Disable()
	control.Terminate()
}

func (c *Controller) stopCancelTimer() {
	if c.cancelTimer != nil {
		c.cancelTimer.Stop()
		c.cancelTimer = nil
	}
}

// templateRequest gathers the output-template values for profile p from
// the current input.
func (c *Controller) templateRequest(p model.Profile, at time.Time) templates.Request {
	return templateRequest(p, c.inputPath, c.media, at)
}

// templateRequest gathers the output-template values for one input.
func templateRequest(p model.Profile, inputPath string, media model.MediaInfo, at time.Time) templates.Request {
	width, height := dimensions(p, media)
	ext, codec, videoSettings, audioSettings := templateFields(p)
	return templates.Request{
		InputPath: inputPath, Extension: ext, Profile: p.Name,
		Codec: codec, Width: width, Height: height, Time: at,
		VideoSettings: videoSettings, AudioSettings: audioSettings,
	}
}

func (c *Controller) resolveOutput(p model.Profile, at time.Time) (string, error) {
	return templates.Resolve(p.OutputTemplate, c.templateRequest(p, at))
}

// resolveOutputParts resolves the naming base for a multi-part separate
// export. The base is only a seed there — every written target carries
// a _partNN suffix — so the input-collision check that guards
// single-target runs is skipped: a template like {dir}/{name}.{ext}
// stays usable even though the base equals the input, and the per-part
// targets are validated when the export is planned.
func (c *Controller) resolveOutputParts(p model.Profile, at time.Time) (string, error) {
	return templates.ResolveParts(p.OutputTemplate, c.templateRequest(p, at))
}

func issueMessages(result validation.Result) []string {
	items := make([]string, 0, len(result.Errors)+len(result.Warnings))
	for _, issue := range result.Errors {
		items = append(items, "Error: "+issue.Message)
	}
	for _, issue := range result.Warnings {
		items = append(items, "Warning: "+issue.Message)
	}
	return items
}

// setLogText replaces the log view's text and, when "Follow output" is
// checked, moves the cursor to the last line so the entry scrolls to it:
// SetText alone leaves the viewport where it was.
func (c *Controller) setLogText(text string) {
	c.logPending, c.logPendingSet = "", false
	c.log.SetText(text)
	if c.logFollow != nil && c.logFollow.Checked {
		c.log.CursorRow, c.log.CursorColumn = lastLinePosition(text)
		c.log.Refresh()
	}
}

// setLiveLogText applies a streaming update. With "Follow output" off the
// view is left untouched: every Entry refresh scrolls back to the cursor,
// so rewriting the text would yank a reader away from the lines they
// scrolled to. The latest text is kept and shown when following resumes
// or the run ends.
func (c *Controller) setLiveLogText(text string) {
	if c.logFollow != nil && !c.logFollow.Checked {
		c.logPending, c.logPendingSet = text, true
		return
	}
	c.setLogText(text)
}

// flushPendingLog shows the update held back while following was off.
func (c *Controller) flushPendingLog() {
	if c.logPendingSet {
		c.setLogText(c.logPending)
	}
}

// lastLinePosition returns the cursor position at the end of text: the
// row of the last line and its length in runes.
func lastLinePosition(text string) (row, column int) {
	text = strings.TrimSuffix(text, "\n")
	row = strings.Count(text, "\n")
	last := text[strings.LastIndex(text, "\n")+1:]
	return row, len([]rune(last))
}

// openLogFile opens the last conversion's log in the system viewer.
func (c *Controller) openLogFile() {
	path, err := lastRunLogPath()
	if err == nil {
		_, err = os.Stat(path)
	}
	if err == nil {
		err = openFile(path)
	}
	if err != nil {
		dialog.ShowError(fmt.Errorf("open log file: %w", err), c.window)
	}
}

// copyCommandText puts the previewed command on the clipboard.
func (c *Controller) copyCommandText() {
	if text := strings.TrimSpace(c.command.Text); text != "" {
		fyne.CurrentApp().Clipboard().SetContent(text)
	}
}
