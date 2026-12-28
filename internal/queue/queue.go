// Package queue runs a list of input files one at a time and tracks what
// became of each. It knows nothing about the GUI or about how a file is
// converted: the caller injects that.
package queue

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"git.skobk.in/skobkin/yave/internal/transcode"
)

// DefaultSkipGrace is how long a skipped running item gets to quit cleanly
// before it is force-stopped.
const DefaultSkipGrace = 5 * time.Second

// ID identifies an item for the lifetime of its queue and is never reused.
type ID uint64

// Status is where an item stands.
type Status int

// Item statuses.
const (
	StatusPending Status = iota
	StatusRunning
	StatusDone
	StatusFailed
	StatusSkipped
)

func (s Status) String() string {
	switch s {
	case StatusPending:
		return "pending"
	case StatusRunning:
		return "running"
	case StatusDone:
		return "done"
	case StatusFailed:
		return "failed"
	case StatusSkipped:
		return "skipped"
	default:
		return "unknown"
	}
}

// Item is one queued file. Values handed out by the queue are snapshots.
type Item struct {
	ID     ID
	Input  string // absolute path
	Status Status
	// Note explains the status: why the item failed or was skipped, or
	// what the caller set with SetNote.
	Note string
	// Outputs lists every file published for this item, whatever its
	// status: a failed or canceled item may have written some.
	Outputs []string
}

// SkipError is returned by a RunFunc that decided not to convert its item.
type SkipError struct{ Reason string }

func (e *SkipError) Error() string { return "skipped: " + e.Reason }

// RunFunc converts one item under its own control and returns the files it
// published, also when it fails. A canceled conversion must return an error
// matching context.Canceled.
type RunFunc func(control *transcode.RunControl, item Item) (outputs []string, err error)

// Options configure one run.
type Options struct {
	// StopOnError is asked after each failed item, so it may change while
	// the run goes. It is called on the Run goroutine and must be safe
	// against whatever changes the answer. Nil means never stop.
	StopOnError func() bool
	// SkipGrace overrides DefaultSkipGrace when positive.
	SkipGrace time.Duration
}

// Summary tells how one run went. It covers only what happened once Run was
// called: an item skipped before that is not counted.
type Summary struct {
	Done, Failed int
	// Skipped includes pending items the user skipped during the run.
	Skipped int
	// Canceled means the control asked to stop and items were left pending.
	// A request that came too late to leave any is a normal finish.
	Canceled       bool
	StoppedOnError bool // items were left pending because of a failure
	Refused        bool // another run was in progress; nothing was done
	Outputs        []string
}

// Progress is the "2 of 7" of the current run, zero when there is none. Both
// numbers cover this run only. Total is what the run has finished plus what
// is running or pending right now, so it follows items added, removed or
// skipped mid-run, while finished items stay counted even once removed.
type Progress struct {
	Position int // the running item, or the last finished one between items
	Total    int
}

// Queue is a list of files to convert. The zero value is empty and ready to
// use; all methods are safe for concurrent use.
type Queue struct {
	mu     sync.Mutex
	items  []*Item
	lastID ID
	run    *runState // nil while no run is in progress

	// afterFunc replaces time.AfterFunc in tests.
	afterFunc func(time.Duration, func()) (stop func())
}

type runState struct {
	grace    time.Duration
	finished int // items this run is through with
	summary  Summary
	active   *activeItem
}

type activeItem struct {
	item      *Item
	control   *transcode.RunControl
	skip      bool
	stopTimer func()
}

// Add appends the paths that are not already pending or running and returns
// the items created.
func (q *Queue) Add(paths ...string) []Item {
	q.mu.Lock()
	defer q.mu.Unlock()
	var added []Item
	for _, path := range paths {
		if path == "" {
			continue
		}
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		} else {
			path = filepath.Clean(path)
		}
		if slices.ContainsFunc(q.items, func(item *Item) bool {
			return item.Input == path && (item.Status == StatusPending || item.Status == StatusRunning)
		}) {
			continue
		}
		q.lastID++
		item := &Item{ID: q.lastID, Input: path}
		q.items = append(q.items, item)
		added = append(added, *item)
	}
	return added
}

// Remove drops an item. The running item cannot be removed.
func (q *Queue) Remove(id ID) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	i := q.index(id)
	if i < 0 || q.items[i].Status == StatusRunning {
		return false
	}
	q.items = slices.Delete(q.items, i, i+1)
	return true
}

// Skip marks a pending item skipped, or cancels the running one without
// stopping the run. It reports whether the request was taken. A running item
// that publishes before the cancel lands still ends up done.
func (q *Queue) Skip(id ID) bool {
	q.mu.Lock()
	i := q.index(id)
	if i < 0 {
		q.mu.Unlock()
		return false
	}
	item := q.items[i]
	switch item.Status {
	case StatusPending:
		item.Status, item.Note = StatusSkipped, ""
		if q.run != nil {
			q.run.summary.Skipped++
		}
		q.mu.Unlock()
		return true
	case StatusRunning:
		active := q.run.active
		if active.skip {
			q.mu.Unlock()
			return false
		}
		active.skip = true
		// The timer holds this item's own control, so even one that
		// fires late cannot reach the next item.
		active.stopTimer = q.startTimer(q.run.grace, active.control.Terminate)
		q.mu.Unlock()
		active.control.RequestCancel()
		return true
	default:
		q.mu.Unlock()
		return false
	}
}

// Clear empties the queue. It is refused during a run, which the queue knows
// about only from the call to Run on: a caller preparing one has to hold
// Clear off itself.
func (q *Queue) Clear() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.run != nil {
		return false
	}
	q.items = nil
	return true
}

// SetNote replaces an item's note. A note set before or while the item runs
// does not outlast that run of it.
func (q *Queue) SetNote(id ID, note string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	i := q.index(id)
	if i < 0 {
		return false
	}
	q.items[i].Note = note
	return true
}

// SetPendingNote sets an item's note unless it has started or been skipped, in
// one step, so that a note about its future never lands on a settled item.
func (q *Queue) SetPendingNote(id ID, note string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	i := q.index(id)
	if i < 0 || q.items[i].Status != StatusPending {
		return false
	}
	q.items[i].Note = note
	return true
}

// Items returns a snapshot of the queue in order.
func (q *Queue) Items() []Item {
	q.mu.Lock()
	defer q.mu.Unlock()
	items := make([]Item, len(q.items))
	for i, item := range q.items {
		items[i] = snapshot(item)
	}
	return items
}

// Progress returns the position within the current run.
func (q *Queue) Progress() Progress {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.run == nil {
		return Progress{}
	}
	p := Progress{Position: q.run.finished, Total: q.run.finished}
	for _, item := range q.items {
		switch item.Status {
		case StatusPending:
			p.Total++
		case StatusRunning:
			p.Position++
			p.Total++
		}
	}
	return p
}

// Run converts pending items in queue order, one at a time, including those
// added while it goes, and returns when none is left, control asks to stop or
// a failure does. A nil control is one that is never canceled. onChange, if
// not nil, is called on this goroutine, without the queue locked, whenever Run
// changed something; Add, Remove, Skip and the like do not call it.
//
// The queue knows about a run only from this call on. Until then Clear is
// accepted and skips are not counted in the Summary.
func (q *Queue) Run(control *Control, options Options, runItem RunFunc, onChange func()) Summary {
	if control == nil {
		control = NewControl()
	}
	if onChange == nil {
		onChange = func() {}
	}
	grace := options.SkipGrace
	if grace <= 0 {
		grace = DefaultSkipGrace
	}
	state := &runState{grace: grace}

	q.mu.Lock()
	if q.run != nil {
		q.mu.Unlock()
		return Summary{Refused: true}
	}
	q.run = state
	q.mu.Unlock()

	stopOnError := false
	for {
		item, itemControl, ok := q.startNext(control, stopOnError)
		if !ok {
			break
		}
		onChange()
		outputs, err := runItem(itemControl, item)
		failed := q.finish(control, outputs, err)
		stopOnError = failed && options.StopOnError != nil && options.StopOnError()
		onChange()
	}
	onChange()
	return state.summary
}

// startNext marks the next pending item running, or ends the run. Ending it
// in the same critical section as the search means an item added while the
// run is still in progress is never left behind.
func (q *Queue) startNext(control *Control, stopOnError bool) (Item, *transcode.RunControl, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	i := slices.IndexFunc(q.items, func(item *Item) bool { return item.Status == StatusPending })
	itemControl := transcode.NewRunControl()
	if i < 0 || stopOnError || !control.attach(itemControl) {
		q.run.summary.Canceled = i >= 0 && control.requested()
		q.run.summary.StoppedOnError = stopOnError && i >= 0
		q.run = nil
		return Item{}, nil, false
	}
	item := q.items[i]
	item.Status, item.Note = StatusRunning, ""
	q.run.active = &activeItem{item: item, control: itemControl}
	return snapshot(item), itemControl, true
}

// finish records the running item's result and reports whether it failed.
func (q *Queue) finish(control *Control, outputs []string, err error) (failed bool) {
	control.detach()
	q.mu.Lock()
	defer q.mu.Unlock()
	state := q.run
	active := state.active
	state.active = nil
	if active.stopTimer != nil {
		active.stopTimer()
	}

	item := active.item
	for _, output := range outputs {
		// A resumed item may publish the same file again.
		if !slices.Contains(item.Outputs, output) {
			item.Outputs = append(item.Outputs, output)
		}
	}
	state.summary.Outputs = append(state.summary.Outputs, outputs...)

	// Whatever was set with SetNote described the item before this result.
	item.Note = ""
	var skip *SkipError
	canceled := errors.Is(err, context.Canceled)
	switch {
	case err == nil:
		item.Status = StatusDone
		state.summary.Done++
	case errors.As(err, &skip):
		item.Status, item.Note = StatusSkipped, skip.Reason
		state.summary.Skipped++
	case canceled && active.skip:
		item.Status = StatusSkipped
		state.summary.Skipped++
	case canceled && control.requested():
		// Left for a resumed run, and not finished by this one.
		item.Status = StatusPending
		return false
	default:
		item.Status, item.Note = StatusFailed, err.Error()
		state.summary.Failed++
		failed = true
	}
	state.finished++
	return failed
}

func (q *Queue) index(id ID) int {
	return slices.IndexFunc(q.items, func(item *Item) bool { return item.ID == id })
}

func (q *Queue) startTimer(d time.Duration, f func()) (stop func()) {
	if q.afterFunc != nil {
		return q.afterFunc(d, f)
	}
	timer := time.AfterFunc(d, f)
	return func() { timer.Stop() }
}

func snapshot(item *Item) Item {
	s := *item
	s.Outputs = slices.Clone(item.Outputs)
	return s
}
