package ui

// A queue run: check every pending file, ask about existing outputs once,
// then convert them in turn. One goroutine owns all three phases. It never
// waits for the UI thread, only posts to it, and every posted function first
// checks that the run is still the current one.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"git.skobk.in/skobkin/yave/internal/ffprobe"
	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/queue"
	"git.skobk.in/skobkin/yave/internal/transcode"
	"git.skobk.in/skobkin/yave/internal/validation"
)

type queuePhase uint8

const (
	queueChecking queuePhase = iota
	queueAsking
	queueConverting
)

// queueLive is what the window shows of a run in progress.
type queueLive struct {
	phase             queuePhase
	checking, toCheck int
	name              string // the file being converted
	finished          int    // files this run is through with
	running           bool
	fraction          float64 // of the running file; 0 while unknown
	known             bool
	progress          model.Progress
}

type queueOutcomeKind uint8

const (
	queueRan queueOutcomeKind = iota
	queueCanceled
	queueDeclined // the overwrite question was canceled
	queueCannotStart
)

type queueOutcome struct {
	kind         queueOutcomeKind
	summary      queue.Summary
	message, tab string // why nothing can start
	log          string
	logged       bool
}

type queueRun struct {
	c        *Controller
	control  *queue.Control
	settings queueSettings
	pending  []queue.Item // at Start
	started  time.Time
	// skippedBefore are the rows already skipped at Start, which this run's
	// summary does not count.
	skippedBefore map[queue.ID]bool
	// What the window showed before Start.
	previousStatus  string
	previousOutputs []string
	previousListed  bool // the outputs were listed under the buttons

	// Run goroutine only.
	checked map[queue.ID]checkedInput
	answer  overwriteAnswer
	asked   askedFiles
	log     *runLog
	stopLog chan struct{}
	logged  map[queue.ID]bool // rows the log already tells about

	// UI thread only.
	lastFraction float64
	lastTotal    int

	mu      sync.Mutex
	live    queueLive
	posted  bool // an update is on its way to the UI thread
	changed bool // and it has to refresh more than the progress
	// removed are the files skipped and then taken off the queue.
	removed []queue.Item
}

// startQueue runs the queued files with the settings as they are now.
func (c *Controller) startQueue() {
	if c.runControl != nil || c.caps.FFmpegPath == "" {
		return
	}
	var pending []queue.Item
	skipped := make(map[queue.ID]bool)
	for _, item := range c.queue.Items() {
		switch item.Status {
		case queue.StatusPending:
			pending = append(pending, item)
		case queue.StatusSkipped:
			skipped[item.ID] = true
		}
	}
	if len(pending) == 0 {
		return
	}
	if problems := c.numericFieldProblems(); len(problems) > 0 {
		c.showValidationErrors("Error: "+strings.Join(problems, "\nError: "), "Video")
		return
	}
	for _, item := range pending {
		c.queue.SetNote(item.ID, "")
	}
	probe := c.probe
	if probe == nil {
		probe = ffprobe.Inspect
	}
	r := &queueRun{
		c:       c,
		control: queue.NewControl(),
		settings: queueSettings{
			profile:     c.profileFromWidgets(),
			caps:        c.caps,
			ffmpegPath:  c.config.FFmpeg.FFmpegPath,
			ffprobePath: c.config.FFmpeg.FFprobePath,
			run:         c.runStages,
			probe:       probe,
		},
		pending:       pending,
		started:       time.Now(),
		skippedBefore: skipped,
		checked:       make(map[queue.ID]checkedInput),
		logged:        make(map[queue.ID]bool),
		live:          queueLive{checking: 1, toCheck: len(pending)},
	}
	c.queueRunning, c.activeQueueRun = true, r
	r.previousStatus, r.previousOutputs = c.status.Text, c.lastOutputs
	r.previousListed = c.runResult.Visible()
	runDone := c.beginRun(r.control, "", fmt.Sprintf("Checking 1 of %d", len(pending)))
	c.refresh()
	go func() {
		// quitApplication waits on this: staging directories are removed
		// inside execute, before it returns.
		defer close(runDone)
		outcome := r.execute()
		c.dispatchUI(func() {
			if c.runControl == r.control {
				c.finishQueueRun(r, outcome)
			}
		})
	}()
}

// update changes what the window shows and posts it, unless a post is already
// waiting: progress must not pile up behind a slow UI thread. changed asks for
// a full refresh, for when rows or notes changed.
func (r *queueRun) update(changed bool, change func(*queueLive)) {
	r.mu.Lock()
	change(&r.live)
	r.changed = r.changed || changed
	post := !r.posted
	r.posted = true
	r.mu.Unlock()
	if !post {
		return
	}
	c := r.c
	c.dispatchUI(func() {
		r.mu.Lock()
		changed := r.changed
		r.posted, r.changed = false, false
		r.mu.Unlock()
		if c.runControl != r.control {
			return
		}
		if changed {
			c.refresh()
			return
		}
		c.syncQueueRun()
		c.updateQueuePanel(c.queue.Items())
	})
}

// syncQueueRun brings the status bar, title and tray up to the run's state.
// The queue panel is updated by the caller.
func (c *Controller) syncQueueRun() {
	r := c.activeQueueRun
	if r == nil {
		return
	}
	r.mu.Lock()
	live := r.live
	r.mu.Unlock()

	figures := runFigures{Time: formatRunClock(time.Since(r.started))}
	var status string
	c.queueTitle, c.queuePercent = "", -1
	switch live.phase {
	case queueChecking:
		status = fmt.Sprintf("Checking %d of %d", live.checking, live.toCheck)
	case queueAsking:
		status = "Waiting for an answer"
	case queueConverting:
		position, current := live.finished, 0.0
		if live.running {
			position++
			current = live.fraction
			if live.known {
				c.queuePercent = percentValue(current)
			}
		}
		position = max(position, 1)
		total := max(c.queue.Progress().Total, position)
		status = fmt.Sprintf("%d of %d · Converting", position, total)
		c.queueTitle = fmt.Sprintf("%d of %d · %s", position, total, live.name)
		fraction := (float64(live.finished) + current) / float64(total)
		// Only files added to the queue may move the bar back.
		if total <= r.lastTotal {
			fraction = max(fraction, r.lastFraction)
		}
		r.lastFraction, r.lastTotal = fraction, total
		figures.Fraction = min(fraction, 1)
		figures.Percent = fmt.Sprintf("%d%%", percentValue(fraction))
		figures.Speed = formatSpeed(live.progress.Speed)
		if live.progress.TotalSize > 0 {
			figures.Size = formatByteSize(live.progress.TotalSize)
		}
	}
	// "Canceling…" / "Terminating…" own the line once asked for.
	if c.cancelStage == cancellationRunning && c.status.Text != status {
		c.status.SetText(status)
	}
	c.runView.set(figures)
	c.setTrayProgress(figures.Fraction)
	c.setRunProgressTitle(percentValue(figures.Fraction))
}

func (r *queueRun) noteRemoved(item queue.Item) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed = append(r.removed, item)
}

func (r *queueRun) removedRows() []queue.Item {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.removed)
}

// execute runs the three phases. Everything it created is cleaned up when it
// returns.
func (r *queueRun) execute() queueOutcome {
	outcome := r.phases()
	if r.log != nil {
		// The rows first: one removed meanwhile is then in both, not neither.
		items := r.c.queue.Items()
		for _, item := range r.removedRows() {
			if !slices.ContainsFunc(items, func(other queue.Item) bool { return other.ID == item.ID }) {
				items = append(items, item)
			}
		}
		for _, item := range items {
			if item.Status == queue.StatusSkipped && !r.logged[item.ID] && !r.skippedBefore[item.ID] {
				r.log.AppendLine("Skipped by the user: " + item.Input)
			}
		}
		close(r.stopLog)
		_ = r.log.Close()
		outcome.log, _ = r.log.LiveSnapshot()
		outcome.logged = true
	}
	return outcome
}

func (r *queueRun) phases() queueOutcome {
	ctx := r.control.Context()
	files, problems, err := r.check(ctx)
	if err != nil {
		return queueOutcome{kind: queueCanceled}
	}
	if len(files) == 0 && len(problems) > 0 && !r.hasUnchecked() {
		message, tab := cannotStartMessage(problems)
		return queueOutcome{kind: queueCannotStart, message: message, tab: tab}
	}
	existing, collisions := forecastOverwrites(files, r.c.queue.Items(), r.c.queueOutputs)
	if len(existing) > 0 {
		r.asked = make(askedFiles, len(existing))
		for _, path := range existing {
			if info, err := os.Lstat(path); err == nil {
				r.asked[absolutePath(path)] = info
			}
		}
		answer, err := r.ask(ctx, existing, collisions)
		switch {
		case err != nil:
			return queueOutcome{kind: queueCanceled}
		case answer == answerCancel:
			return queueOutcome{kind: queueDeclined}
		}
		r.answer = answer
	}

	summary := r.c.queue.Run(r.control, queue.Options{StopOnError: r.c.stopOnFirstError.Load}, r.runItem, r.queueChanged)
	outcome := queueOutcome{kind: queueRan, summary: summary}
	if summary.Canceled {
		outcome.kind = queueCanceled
	}
	return outcome
}

// check probes and validates the files that were pending at Start, with one
// template time for all. It returns those still pending that can be converted
// and, noted in their rows, those that cannot. The notes are set only once all
// are checked, so a canceled check leaves none behind.
func (r *queueRun) check(ctx context.Context) (files []wantedOutput, problems []queueProblem, err error) {
	at := time.Now()
	for i, item := range r.pending {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		r.update(false, func(live *queueLive) { live.checking = i + 1 })
		if !r.stillPending(item.ID) {
			continue
		}
		result, err := checkInput(ctx, r.settings, item.Input, at, checkedInput{})
		if err != nil {
			return nil, nil, err
		}
		r.checked[item.ID] = result
	}
	for _, item := range r.pending {
		result, ok := r.checked[item.ID]
		if !ok {
			continue
		}
		if result.problem != "" {
			// A row skipped or gone meanwhile takes no note and counts for
			// nothing.
			reason := shortReason(result.problem, item.Input)
			if r.c.queue.SetPendingNote(item.ID, "Will fail: "+reason) {
				problems = append(problems, queueProblem{item.Input, reason, result.tab})
			}
			continue
		}
		if r.stillPending(item.ID) {
			files = append(files, wantedOutput{item, result.base})
		}
	}
	r.update(true, func(*queueLive) {})
	return files, problems, nil
}

func (r *queueRun) stillPending(id queue.ID) bool {
	for _, item := range r.c.queue.Items() {
		if item.ID == id {
			return item.Status == queue.StatusPending
		}
	}
	return false
}

// hasUnchecked reports whether files were queued that no check has seen.
func (r *queueRun) hasUnchecked() bool {
	for _, item := range r.c.queue.Items() {
		if _, ok := r.checked[item.ID]; !ok && item.Status == queue.StatusPending {
			return true
		}
	}
	return false
}

// ask shows the overwrite question and waits for its answer or for the run to
// be canceled.
func (r *queueRun) ask(ctx context.Context, existing []string, collisions int) (overwriteAnswer, error) {
	c := r.c
	r.update(false, func(live *queueLive) { live.phase = queueAsking })
	answers := make(chan overwriteAnswer, 1) // the dialog never waits to send
	c.dispatchUI(func() {
		if c.runControl != r.control || ctx.Err() != nil {
			return
		}
		c.askQueueOverwrite(existing, collisions, answers)
	})
	select {
	case answer := <-answers:
		return answer, ctx.Err()
	case <-ctx.Done():
		c.dispatchUI(func() {
			if c.runControl == r.control {
				c.hideQueueDialog()
			}
		})
		return answerNone, ctx.Err()
	}
}

// askQueueOverwrite shows the question. One answer is sent however the dialog
// closes.
func (c *Controller) askQueueOverwrite(existing []string, collisions int, answers chan<- overwriteAnswer) {
	message := overwritePromptMessage(existing)
	switch {
	case collisions == 1:
		message += "\n\n1 file collides with another in the queue and will get a numbered name, unless its name is listed above and you skip those files."
	case collisions > 1:
		message += fmt.Sprintf("\n\n%d files collide inside the queue and will get numbered names, except any whose name is listed above if you skip those files.", collisions)
	}
	send := func(answer overwriteAnswer) func() {
		return func() {
			c.queueDialog = nil
			answers <- answer
		}
	}
	// A question nobody can see would stall the queue.
	c.revealMainWindowIfHidden()
	c.queueDialog = c.newOverwriteDialog(message, overwriteChoices{
		overwrite: send(answerOverwrite),
		rename:    send(answerRename),
		skip:      send(answerSkip),
		cancel:    send(answerCancel),
	})
}

func (c *Controller) hideQueueDialog() {
	if d := c.queueDialog; d != nil {
		c.queueDialog = nil
		d.Hide()
	}
}

// queueChanged is the queue's change callback. It runs on the run goroutine,
// where no file can start or finish meanwhile.
func (r *queueRun) queueChanged() {
	progress := r.c.queue.Progress()
	running := false
	for _, item := range r.c.queue.Items() {
		running = running || item.Status == queue.StatusRunning
	}
	r.update(true, func(live *queueLive) {
		if running || progress.Total == 0 {
			return
		}
		live.running, live.finished = false, progress.Position
		live.fraction, live.progress = 0, model.Progress{}
	})
}

// openLog starts the run's one log at its first converted file.
func (r *queueRun) openLog() {
	if r.log != nil {
		return
	}
	log, err := newLastRunLog()
	r.log = log
	r.stopLog = r.c.startRunLogUpdates(log, r.control)
	c := r.c
	c.dispatchUI(func() {
		if c.runControl == r.control {
			c.adoptRunLog(log, err)
		}
	})
}

// runItem is the queue's RunFunc.
func (r *queueRun) runItem(control *transcode.RunControl, item queue.Item) ([]string, error) {
	progress := r.c.queue.Progress()
	r.update(true, func(live *queueLive) {
		live.phase = queueConverting
		live.name = oneLine(filepath.Base(item.Input))
		live.finished, live.running = progress.Position-1, true
		live.fraction, live.known, live.progress = 0, false, model.Progress{}
	})
	r.openLog()
	r.logged[item.ID] = true
	r.log.AppendLine(fmt.Sprintf("=== %d of %d: %s ===", progress.Position, progress.Total, item.Input))

	outputs, err := r.convert(control, item)
	if err != nil && control.CancelContext().Err() != nil {
		err = context.Canceled
	}
	var skip *queue.SkipError
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled):
		r.log.AppendLine("Canceled")
	case errors.As(err, &skip):
		r.log.AppendLine("Skipped: " + skip.Reason)
	default:
		var noted *noteError
		if !errors.As(err, &noted) {
			noted = &noteError{shortReason(err.Error(), item.Input), err}
		}
		r.log.AppendLine("Failed: " + noted.full.Error())
		err = noted
	}
	r.log.AppendLine("")
	return outputs, err
}

// convert converts one file and returns what it published, also on failure.
func (r *queueRun) convert(control *transcode.RunControl, item queue.Item) ([]string, error) {
	ctx := control.CancelContext()
	prior, seen := r.checked[item.ID]
	at := prior.at
	if !seen {
		at = time.Now()
	}
	checked, err := checkInput(ctx, r.settings, item.Input, at, prior)
	if err != nil {
		return nil, context.Canceled
	}
	if checked.problem != "" {
		return nil, errors.New(checked.problem)
	}
	taken := r.takenBy(item)
	base, approved, err := assignOutput(item.Input, checked.base, taken, r.answer, r.asked)
	if err != nil {
		return nil, err
	}
	messages := checked.warnings
	if base != checked.base {
		validated := validation.ValidateTargets(checked.profile, &checked.media, r.settings.caps, item.Input, []string{base})
		if !validated.Valid() {
			return nil, errors.New(joinIssues(validated.Errors))
		}
		messages = append([]string{"Auto-rename: writing to " + base}, messages...)
	}
	job, err := buildTrimExportJob(exportSource{
		inputPath:   item.Input,
		media:       checked.media,
		ffmpegPath:  r.settings.ffmpegPath,
		ffprobePath: r.settings.ffprobePath,
	}, commandProfile(checked.profile, checked.media, r.settings.caps), base, approved)
	if err != nil {
		return nil, fmt.Errorf("export planning failed: %w", err)
	}
	r.guardPublication(job, item)
	writeJobLogHeader(r.log, job.stages, messages)

	var cause failureCause
	run := func(control *transcode.RunControl, stages []transcode.Stage, cb transcode.Callbacks) error {
		logLine := cb.OnLog
		cb.OnLog = func(line string) {
			cause.add(line)
			logLine(line)
		}
		return r.settings.run(control, stages, cb)
	}
	known := job.durationKnown()
	published, err := executeJob(run, control, job, r.log, func(p model.Progress, _ string) {
		r.update(false, func(live *queueLive) {
			live.progress, live.known = p, known
			if known {
				live.fraction = min(max(p.Percentage, 0), 1)
			}
		})
	})
	outputs := job.outputs[:published]
	for _, output := range outputs {
		r.c.queueOutputs = append(r.c.queueOutputs, publishedOutput{output, item.Input})
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		note := "FFmpeg failed, see the log"
		if !exit.Exited() {
			// Killed or crashed: it had no chance to say why, and its last
			// line is whatever it happened to print before.
			note = "FFmpeg crashed or was killed (" + exit.String() + ")"
		} else if why := cause.String(); why != "" {
			note = truncateReason(why)
			err = fmt.Errorf("%w: %s", err, why)
		}
		err = &noteError{note, err}
	}
	return outputs, err
}

// takenBy answers for item, against the queue as it is at each call.
func (r *queueRun) takenBy(item queue.Item) func(string) bool {
	paths := newQueuePaths(r.c.queue.Items(), r.c.queueOutputs)
	return func(path string) bool { return paths.taken(path, item) }
}

// guardPublication withdraws an overwrite approval when, during the encode,
// the file was queued as an input or stopped being the one the user saw. The
// publication then refuses to replace it.
func (r *queueRun) guardPublication(job *trimExportJob, item queue.Item) {
	for i := range job.stages {
		publish, path := job.stages[i].Publish, job.stages[i].OutputPath
		if publish == nil {
			continue
		}
		job.stages[i].Publish = func() error {
			why := "appeared"
			if job.approved[path] {
				// The identity check comes last, closest to the rename.
				switch {
				case r.takenBy(item)(path):
					why = "was queued"
				case !r.asked.holds(path):
					why = "changed"
				default:
					return publish()
				}
				delete(job.approved, path)
			}
			err := publish()
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			why += " during the conversion and was kept"
			return &noteError{filepath.Base(path) + " " + why, fmt.Errorf("publish %s: %s: %w", path, why, os.ErrExist)}
		}
	}
}

// finishQueueRun returns the window from a queue run and reports it. It runs
// on the UI thread.
func (c *Controller) finishQueueRun(r *queueRun, outcome queueOutcome) {
	c.stopRun()
	c.queueRunning, c.activeQueueRun = false, nil
	c.queueTitle, c.queuePercent = "", 0
	c.hideQueueDialog()
	c.resetTrayProgress()
	c.setRunProgressTitle(-1)
	c.setProgressVisible(false)
	if outcome.logged {
		c.setLogText(outcome.log)
	}
	switch outcome.kind {
	case queueDeclined:
		c.restoreRunResult(r)
	case queueCannotStart:
		c.showValidationErrors(outcome.message, outcome.tab)
		c.restoreRunResult(r)
	default:
		c.reportQueueRun(r, outcome)
	}
	if len(c.queue.Items()) == 0 {
		c.queueOutputs = nil
	}
	c.refresh()
}

// restoreRunResult brings back the previous run's summary and output buttons
// after a run that never started converting.
func (c *Controller) restoreRunResult(r *queueRun) {
	if r.previousListed {
		c.showRunActions(r.previousOutputs)
	} else {
		c.showOutputButtons(r.previousOutputs)
	}
	c.status.SetText(r.previousStatus)
}

// reportQueueRun shows how a run went and notifies about it once.
func (c *Controller) reportQueueRun(r *queueRun, outcome queueOutcome) {
	skipped, pending := len(r.removedRows()), 0
	for _, item := range c.queue.Items() {
		switch {
		case item.Status == queue.StatusSkipped && !r.skippedBefore[item.ID]:
			skipped++
		case item.Status == queue.StatusPending:
			pending++
		}
	}
	canceled := outcome.kind == queueCanceled
	stopped := !canceled && outcome.summary.StoppedOnError
	if !canceled && !stopped {
		pending = 0 // added after the run ended
	}
	if !canceled && outcome.summary.Done+outcome.summary.Failed+skipped == 0 {
		c.restoreRunResult(r) // every file left the queue before its turn
		return
	}
	elapsed := formatClock(time.Since(r.started))
	var counts []string
	for _, part := range []struct {
		n    int
		what string
	}{{outcome.summary.Done, "converted"}, {outcome.summary.Failed, "failed"}, {skipped, "skipped"}, {pending, "pending"}} {
		if part.n > 0 {
			counts = append(counts, fmt.Sprintf("%d %s", part.n, part.what))
		}
	}
	title, how := "Queue finished", "Queue finished in "+elapsed
	switch {
	case canceled:
		title, how = "Queue canceled", "Queue canceled after "+elapsed
	case stopped:
		title, how = "Queue stopped on the first error", "Queue stopped on the first error after "+elapsed
	}
	body := elapsed
	if len(counts) > 0 {
		how += ": " + strings.Join(counts, ", ")
		body = strings.Join(counts, ", ") + " — " + elapsed
	}
	c.status.SetText(how)
	c.showOutputButtons(outcome.summary.Outputs)

	kind := notifyCompleted
	switch {
	case canceled:
		kind = notifyCanceled
	case outcome.summary.Failed > 0:
		kind = notifyFailed
	}
	c.sendNotification(kind, title, body)
}
