package queue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/transcode"
)

const testTimeout = 10 * time.Second

type result struct {
	outputs []string
	err     error
}

// call is one runItem invocation, held open until the test answers it.
type call struct {
	item    Item
	control *transcode.RunControl
	reply   chan result
}

func (c call) finish(err error, outputs ...string) { c.reply <- result{outputs, err} }

func (c call) canceled() bool { return c.control.CancelContext().Err() != nil }

type harness struct {
	t       *testing.T
	queue   *Queue
	control *Control
	calls   chan call
	done    chan Summary
}

func newHarness(t *testing.T, names ...string) *harness {
	t.Helper()
	h := &harness{t: t, queue: &Queue{}, control: NewControl()}
	h.add(names...)
	return h
}

func (h *harness) add(names ...string) []Item {
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = abs(h.t, name)
	}
	return h.queue.Add(paths...)
}

func (h *harness) start(options Options) {
	calls, done := make(chan call), make(chan Summary, 1)
	h.calls, h.done = calls, done
	control := h.control
	go func() {
		done <- h.queue.Run(control, options, func(c *transcode.RunControl, item Item) ([]string, error) {
			reply := make(chan result)
			calls <- call{item: item, control: c, reply: reply}
			r := <-reply
			return r.outputs, r.err
		}, nil)
	}()
}

func (h *harness) next(name string) call {
	h.t.Helper()
	select {
	case c := <-h.calls:
		if got := filepath.Base(c.item.Input); got != name {
			h.t.Fatalf("running %q, want %q", got, name)
		}
		return c
	case s := <-h.done:
		h.t.Fatalf("run ended before %q: %+v", name, s)
	case <-time.After(testTimeout):
		h.t.Fatalf("%q did not start", name)
	}
	return call{}
}

func (h *harness) summary() Summary {
	h.t.Helper()
	select {
	case s := <-h.done:
		return s
	case c := <-h.calls:
		h.t.Fatalf("unexpected item %q", c.item.Input)
	case <-time.After(testTimeout):
		h.t.Fatal("run did not end")
	}
	return Summary{}
}

func (h *harness) id(name string) ID {
	h.t.Helper()
	for _, item := range h.queue.Items() {
		if filepath.Base(item.Input) == name {
			return item.ID
		}
	}
	h.t.Fatalf("no item %q", name)
	return 0
}

// states renders the queue as "name:status[:note]" for compact comparison.
func (h *harness) states() []string {
	var out []string
	for _, item := range h.queue.Items() {
		s := filepath.Base(item.Input) + ":" + item.Status.String()
		if item.Note != "" {
			s += ":" + item.Note
		}
		out = append(out, s)
	}
	return out
}

func (h *harness) wantStates(want ...string) {
	h.t.Helper()
	if got := h.states(); !reflect.DeepEqual(got, want) {
		h.t.Fatalf("states = %q, want %q", got, want)
	}
}

func (h *harness) wantProgress(position, total int) {
	h.t.Helper()
	if got := h.queue.Progress(); got != (Progress{Position: position, Total: total}) {
		h.t.Fatalf("progress = %+v, want %d of %d", got, position, total)
	}
}

func abs(t *testing.T, path string) string {
	t.Helper()
	p, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func wantSummary(t *testing.T, got, want Summary) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("summary = %+v, want %+v", got, want)
	}
}

func TestAddDeduplicates(t *testing.T) {
	h := newHarness(t)
	added := h.add("a", "./a", "x/../a", "b")
	if len(added) != 2 || added[0].ID == added[1].ID || added[0].Input != abs(t, "a") {
		t.Fatalf("added = %+v", added)
	}
	if again := h.queue.Add("a"); len(again) != 0 {
		t.Fatalf("relative duplicate added: %+v", again)
	}
	if empty := h.queue.Add(""); len(empty) != 0 {
		t.Fatalf("empty path added: %+v", empty)
	}
	h.start(Options{})
	a := h.next("a")
	if again := h.add("a"); len(again) != 0 {
		t.Fatalf("running path added again: %+v", again)
	}
	a.finish(nil)
	h.next("b").finish(nil)
	h.summary()
	if again := h.add("a"); len(again) != 1 || again[0].ID <= added[1].ID {
		t.Fatalf("finished path not re-added with a new ID: %+v", again)
	}
}

func TestRunResultMapping(t *testing.T) {
	tests := []struct {
		name   string
		skip   bool
		cancel bool
		err    error
		want   string
	}{
		{name: "success", want: "a:done"},
		{name: "failure", err: errors.New("boom"), want: "a:failed:boom"},
		{name: "cancellation nobody asked for", err: context.Canceled, want: "a:failed:context canceled"},
		{name: "skip", skip: true, err: context.Canceled, want: "a:skipped"},
		{name: "skip after publishing", skip: true, want: "a:done"},
		{name: "cancel", cancel: true, err: context.Canceled, want: "a:pending"},
		{name: "wrapped cancel", cancel: true, err: fmt.Errorf("probe: %w", context.Canceled), want: "a:pending"},
		{name: "cancel after publishing", cancel: true, want: "a:done"},
		{name: "cancel with real failure", cancel: true, err: errors.New("boom"), want: "a:failed:boom"},
		{name: "skip and cancel", skip: true, cancel: true, err: context.Canceled, want: "a:skipped"},
		{name: "skip reason", err: &SkipError{Reason: "output exists"}, want: "a:skipped:output exists"},
		{name: "wrapped skip reason", err: fmt.Errorf("job: %w", &SkipError{Reason: "output exists"}), want: "a:skipped:output exists"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, "a")
			h.start(Options{})
			a := h.next("a")
			if tt.skip && !h.queue.Skip(a.item.ID) {
				t.Fatal("skip refused")
			}
			if tt.cancel {
				h.control.RequestCancel()
			}
			if a.canceled() != (tt.skip || tt.cancel) {
				t.Fatalf("item canceled = %v", a.canceled())
			}
			a.finish(tt.err, "out")
			s := h.summary()
			h.wantStates(tt.want)
			if got := h.queue.Items()[0].Outputs; !reflect.DeepEqual(got, []string{"out"}) {
				t.Fatalf("item outputs = %q", got)
			}
			if !reflect.DeepEqual(s.Outputs, []string{"out"}) || s.Canceled != (tt.want == "a:pending") {
				t.Fatalf("summary = %+v", s)
			}
		})
	}
}

func TestRunOrderContinuesAfterFailure(t *testing.T) {
	h := newHarness(t, "a", "b", "c")
	h.start(Options{StopOnError: func() bool { return false }})
	a := h.next("a")
	h.wantStates("a:running", "b:pending", "c:pending")
	h.wantProgress(1, 3)
	a.finish(nil, "a1", "a2")
	h.next("b").finish(errors.New("boom"))
	c := h.next("c")
	h.wantProgress(3, 3)
	c.finish(nil, "c1")
	wantSummary(t, h.summary(), Summary{Done: 2, Failed: 1, Outputs: []string{"a1", "a2", "c1"}})
	h.wantStates("a:done", "b:failed:boom", "c:done")
	h.wantProgress(0, 0)
}

func TestStopOnErrorIsReadLive(t *testing.T) {
	h := newHarness(t, "a", "b", "c")
	stop := make(chan bool, 1)
	stop <- false
	h.start(Options{StopOnError: func() bool {
		v := <-stop
		stop <- v
		return v
	}})
	h.next("a").finish(errors.New("one"))
	b := h.next("b")
	<-stop
	stop <- true
	b.finish(errors.New("two"))
	wantSummary(t, h.summary(), Summary{Failed: 2, StoppedOnError: true})
	h.wantStates("a:failed:one", "b:failed:two", "c:pending")
}

func TestStopOnErrorOnLastItemStopsNothing(t *testing.T) {
	h := newHarness(t, "a")
	h.start(Options{StopOnError: func() bool { return true }})
	h.next("a").finish(errors.New("boom"))
	wantSummary(t, h.summary(), Summary{Failed: 1})
}

func TestStopOnErrorIgnoresDoneAndSkipped(t *testing.T) {
	h := newHarness(t, "a", "b", "c", "d")
	h.start(Options{StopOnError: func() bool { return true }})
	h.next("a").finish(nil)
	h.next("b").finish(&SkipError{Reason: "output exists"})
	h.next("c").finish(errors.New("boom"))
	wantSummary(t, h.summary(), Summary{Done: 1, Failed: 1, Skipped: 1, StoppedOnError: true})
	h.wantStates("a:done", "b:skipped:output exists", "c:failed:boom", "d:pending")
}

func TestSkipAndRemovePendingAndAddDuringRun(t *testing.T) {
	h := newHarness(t, "a", "b", "c", "d")
	h.start(Options{})
	a := h.next("a")
	if h.queue.Remove(a.item.ID) {
		t.Fatal("removed the running item")
	}
	if h.queue.Clear() {
		t.Fatal("cleared during a run")
	}
	if !h.queue.Skip(h.id("b")) || h.queue.Skip(h.id("b")) {
		t.Fatal("skip pending: want accepted once")
	}
	h.wantProgress(1, 3)
	if !h.queue.Remove(h.id("c")) {
		t.Fatal("remove pending refused")
	}
	h.wantProgress(1, 2)
	h.add("e")
	h.wantProgress(1, 3)
	a.finish(nil)
	d := h.next("d")
	// Finished items stay counted even once their rows are gone.
	if !h.queue.Remove(a.item.ID) {
		t.Fatal("remove finished refused")
	}
	h.wantProgress(2, 3)
	d.finish(nil)
	h.next("e").finish(nil)
	wantSummary(t, h.summary(), Summary{Done: 3, Skipped: 1})
	h.wantStates("b:skipped", "d:done", "e:done")
	if !h.queue.Clear() || len(h.queue.Items()) != 0 {
		t.Fatal("clear after the run failed")
	}
}

func TestSkipRunningContinues(t *testing.T) {
	h := newHarness(t, "a", "b")
	h.start(Options{})
	a := h.next("a")
	h.queue.Skip(a.item.ID)
	a.finish(context.Canceled)
	b := h.next("b")
	if b.canceled() {
		t.Fatal("skip reached the next item")
	}
	b.finish(nil)
	wantSummary(t, h.summary(), Summary{Done: 1, Skipped: 1})
}

func TestSkipRacingWithCompletion(t *testing.T) {
	for range 50 {
		h := newHarness(t, "a", "b")
		h.start(Options{SkipGrace: time.Nanosecond})
		a := h.next("a")
		skipped := make(chan struct{})
		go func() {
			defer close(skipped)
			h.queue.Skip(a.item.ID)
		}()
		a.finish(nil)
		b := h.next("b")
		<-skipped
		if b.canceled() {
			t.Fatal("skip of a reached b")
		}
		b.finish(nil)
		wantSummary(t, h.summary(), Summary{Done: 2})
	}
}

func TestSkipTimerNeverTouchesNextItem(t *testing.T) {
	tests := []struct {
		name        string
		grace, want time.Duration
	}{
		{name: "default grace", want: DefaultSkipGrace},
		{name: "configured grace", grace: 7 * time.Second, want: 7 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, "a", "b")
			var fire func()
			var delay time.Duration
			stopped := false
			h.queue.afterFunc = func(d time.Duration, f func()) func() {
				delay, fire = d, f
				return func() { stopped = true }
			}
			h.start(Options{SkipGrace: tt.grace})
			a := h.next("a")
			if !h.queue.Skip(a.item.ID) {
				t.Fatal("skip refused")
			}
			if h.queue.Skip(a.item.ID) {
				t.Fatal("second skip accepted")
			}
			a.finish(context.Canceled)
			b := h.next("b")
			if delay != tt.want || !stopped {
				t.Fatalf("delay = %v, stopped = %v", delay, stopped)
			}
			fire() // a timer that had already fired when it was stopped
			if b.canceled() {
				t.Fatal("stale skip timer reached the next item")
			}
			b.finish(nil)
			h.summary()
		})
	}
}

func TestSkipPendingClearsNote(t *testing.T) {
	h := newHarness(t, "a")
	h.queue.SetNote(h.id("a"), "Will fail: no video")
	h.queue.Skip(h.id("a"))
	h.wantStates("a:skipped")
}

func TestCancelThenResumeCountsPerRun(t *testing.T) {
	h := newHarness(t, "a", "b", "c")
	h.start(Options{})
	h.next("a").finish(nil, "a1")
	b := h.next("b")
	h.control.RequestCancel()
	b.finish(context.Canceled, "b1")
	wantSummary(t, h.summary(), Summary{Done: 1, Canceled: true, Outputs: []string{"a1", "b1"}})
	h.wantStates("a:done", "b:pending", "c:pending")

	h.control = NewControl()
	h.start(Options{})
	b = h.next("b")
	h.wantProgress(1, 2)
	b.finish(nil, "b1", "b2")
	h.next("c").finish(nil)
	wantSummary(t, h.summary(), Summary{Done: 2, Outputs: []string{"b1", "b2"}})
	if got := h.queue.Items()[1].Outputs; !reflect.DeepEqual(got, []string{"b1", "b2"}) {
		t.Fatalf("outputs = %q", got)
	}
}

func TestCancelBeforeRunRunsNothing(t *testing.T) {
	for name, request := range map[string]func(*Control){
		"cancel":    (*Control).RequestCancel,
		"terminate": (*Control).Terminate,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "a")
			ctx := h.control.Context()
			if ctx.Err() != nil {
				t.Fatal("context canceled early")
			}
			request(h.control)
			if ctx.Err() == nil || h.control.Context().Err() == nil {
				t.Fatal("context not canceled")
			}
			h.start(Options{})
			wantSummary(t, h.summary(), Summary{Canceled: true})
			h.wantStates("a:pending")
		})
	}
}

func TestCancelWithNothingQueuedIsNotCanceled(t *testing.T) {
	control := NewControl()
	control.RequestCancel()
	got := (&Queue{}).Run(control, Options{}, func(*transcode.RunControl, Item) ([]string, error) {
		return nil, nil
	}, nil)
	wantSummary(t, got, Summary{})
}

func TestContextRequestedAfterCancel(t *testing.T) {
	control := NewControl()
	control.RequestCancel()
	if control.Context().Err() == nil {
		t.Fatal("late context not canceled")
	}
}

func TestCancelBetweenItems(t *testing.T) {
	queue, control := &Queue{}, NewControl()
	queue.Add("a", "b")
	runs := 0
	summary := queue.Run(control, Options{}, func(*transcode.RunControl, Item) ([]string, error) {
		runs++
		return nil, nil
	}, func() {
		// The change after "a" finished: nothing is running at this point.
		if queue.Items()[0].Status == StatusDone {
			control.RequestCancel()
		}
	})
	if runs != 1 {
		t.Fatalf("runs = %d", runs)
	}
	wantSummary(t, summary, Summary{Done: 1, Canceled: true})
}

func TestOnChangeSeesEveryTransition(t *testing.T) {
	queue := &Queue{}
	queue.Add("a")
	var seen []Status
	var progress []Progress
	queue.Run(nil, Options{}, func(*transcode.RunControl, Item) ([]string, error) { return nil, nil }, func() {
		seen = append(seen, queue.Items()[0].Status)
		progress = append(progress, queue.Progress())
	})
	if want := []Status{StatusRunning, StatusDone, StatusDone}; !reflect.DeepEqual(seen, want) {
		t.Fatalf("seen = %v", seen)
	}
	if want := []Progress{{1, 1}, {1, 1}, {}}; !reflect.DeepEqual(progress, want) {
		t.Fatalf("progress = %v", progress)
	}
}

func TestSecondRunRefused(t *testing.T) {
	h := newHarness(t, "a")
	h.start(Options{})
	a := h.next("a")
	got := h.queue.Run(NewControl(), Options{}, func(*transcode.RunControl, Item) ([]string, error) {
		t.Error("second run ran an item")
		return nil, nil
	}, func() { t.Error("second run reported a change") })
	wantSummary(t, got, Summary{Refused: true})
	a.finish(nil)
	wantSummary(t, h.summary(), Summary{Done: 1})
}

func TestSnapshotsDoNotAlias(t *testing.T) {
	queue := &Queue{}
	added := queue.Add("a")
	outputs := []string{"out"}
	summary := queue.Run(nil, Options{}, func(_ *transcode.RunControl, item Item) ([]string, error) {
		item.Input = "changed"
		return outputs, nil
	}, nil)
	outputs[0] = "changed"
	queue.Items()[0].Outputs[0] = "changed"
	added[0].Input = "changed"
	item := queue.Items()[0]
	if item.Outputs[0] != "out" || summary.Outputs[0] != "out" || item.Input == "changed" {
		t.Fatalf("aliased: %+v %+v", item, summary)
	}
}

func TestSetNote(t *testing.T) {
	h := newHarness(t, "a")
	if !h.queue.SetNote(h.id("a"), "Will fail: no video") || h.queue.SetNote(999, "x") {
		t.Fatal("SetNote result")
	}
	h.wantStates("a:pending:Will fail: no video")
	h.start(Options{})
	a := h.next("a")
	h.wantStates("a:running")
	a.finish(nil)
	h.summary()
}

func TestSetPendingNote(t *testing.T) {
	h := newHarness(t, "a", "b")
	if !h.queue.SetPendingNote(h.id("a"), "Will fail: no video") {
		t.Fatal("a pending item takes the note")
	}
	h.queue.Skip(h.id("b"))
	if h.queue.SetPendingNote(h.id("b"), "late") || h.queue.SetPendingNote(999, "nobody") {
		t.Fatal("only a pending item takes a note")
	}
	h.wantStates("a:pending:Will fail: no video", "b:skipped")
}

func TestNoteSetWhileRunningDoesNotSurvive(t *testing.T) {
	tests := []struct {
		name   string
		skip   bool
		cancel bool
		err    error
		want   string
	}{
		{name: "back to pending", cancel: true, err: context.Canceled, want: "a:pending"},
		{name: "user skip", skip: true, err: context.Canceled, want: "a:skipped"},
		{name: "done", want: "a:done"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, "a")
			h.start(Options{})
			a := h.next("a")
			h.queue.SetNote(a.item.ID, "stale")
			if tt.skip {
				h.queue.Skip(a.item.ID)
			}
			if tt.cancel {
				h.control.RequestCancel()
			}
			a.finish(tt.err)
			h.summary()
			h.wantStates(tt.want)
		})
	}
}

func TestUnknownID(t *testing.T) {
	queue := &Queue{}
	if queue.Remove(1) || queue.Skip(1) {
		t.Fatal("unknown ID accepted")
	}
}

func TestConcurrentUseDuringRun(t *testing.T) {
	const seeded, workers, rounds = 100, 4, 100
	queue := &Queue{}
	for i := range seeded {
		queue.Add(fmt.Sprintf("seed-%d", i))
	}
	checkProgress := func() {
		if p := queue.Progress(); p.Position > p.Total {
			t.Errorf("progress %d of %d", p.Position, p.Total)
		}
	}
	var running atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := range rounds {
				queue.Add(fmt.Sprintf("worker-%d-%d", w, i))
				items := queue.Items()
				if len(items) == 0 {
					continue
				}
				id := items[(w*31+i)%len(items)].ID
				switch i % 3 {
				case 0:
					queue.Skip(id)
				case 1:
					queue.Remove(id)
				case 2:
					queue.SetNote(id, "note")
				}
				checkProgress()
			}
		}()
	}
	var once sync.Once
	queue.Run(nil, Options{}, func(*transcode.RunControl, Item) ([]string, error) {
		if n := running.Add(1); n != 1 {
			t.Errorf("%d items running", n)
		}
		defer running.Add(-1)
		once.Do(func() { close(start) })
		checkProgress()
		runtime.Gosched()
		return nil, nil
	}, nil)
	wg.Wait()
	for _, item := range queue.Items() {
		if item.Status == StatusRunning {
			t.Errorf("%s left running", item.Input)
		}
	}
}

const stubbornEnv = "YAVE_QUEUE_STUBBORN_HELPER"

// TestStubbornHelper stands in for an FFmpeg that ignores the "q" quit
// request, so only a forced stop ends it.
func TestStubbornHelper(_ *testing.T) {
	if os.Getenv(stubbornEnv) != "1" {
		return
	}
	fmt.Fprintln(os.Stderr, "ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
	time.Sleep(time.Minute)
	os.Exit(0)
}

// Only a real process tells Terminate apart from RequestCancel on a
// transcode.RunControl.
func TestForcedStopReachesRunningProcess(t *testing.T) {
	tests := []struct {
		name  string
		grace time.Duration
		stop  func(*Queue, *Control, ID)
		want  Status
	}{
		{
			name: "skip after the grace period", grace: time.Millisecond,
			stop: func(q *Queue, _ *Control, id ID) { q.Skip(id) },
			want: StatusSkipped,
		},
		{
			name: "terminate after cancel",
			stop: func(_ *Queue, c *Control, _ ID) { c.RequestCancel(); c.Terminate() },
			want: StatusPending,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(stubbornEnv, "1")
			queue, control := &Queue{}, NewControl()
			id := queue.Add("a")[0].ID
			ready := make(chan struct{}, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				queue.Run(control, Options{SkipGrace: tt.grace}, func(c *transcode.RunControl, _ Item) ([]string, error) {
					plan := model.RunPlan{Executable: os.Args[0], Args: []string{"-test.run=^TestStubbornHelper$"}}
					return nil, transcode.Runner{}.Run(c, plan, 0, transcode.Callbacks{OnLog: func(string) {
						select {
						case ready <- struct{}{}:
						default:
						}
					}})
				}, nil)
			}()
			select {
			case <-ready:
			case <-time.After(testTimeout):
				t.Fatal("helper did not start")
			}
			tt.stop(queue, control, id)
			select {
			case <-done:
			case <-time.After(testTimeout):
				t.Fatal("process was not force-stopped")
			}
			if got := queue.Items()[0].Status; got != tt.want {
				t.Fatalf("status = %v, want %v", got, tt.want)
			}
		})
	}
}
