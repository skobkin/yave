package ui

// What a queue run decides about its files: whether each can be converted and
// where its output goes. Nothing here touches the controller or a widget, so
// all of it runs on the run goroutine.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/queue"
	"git.skobk.in/skobkin/yave/internal/templates"
	"git.skobk.in/skobkin/yave/internal/validation"
)

// probeFunc inspects one input; ffprobe.Inspect outside tests.
type probeFunc func(ctx context.Context, executable, input string) (model.MediaInfo, error)

// queueSettings is what a queue run was started with. Edits made while it
// goes do not reach it.
type queueSettings struct {
	// profile is as the widgets showed it: stream overrides and the
	// automatic VAAPI device depend on the file, and are applied per file.
	profile     model.Profile
	caps        model.Capabilities
	ffmpegPath  string
	ffprobePath string
	run         runStagesFunc
	probe       probeFunc
}

// fileStamp tells whether a file changed since it was probed.
type fileStamp struct {
	size    int64
	modTime time.Time
}

func stampOf(path string) (fileStamp, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, false
	}
	return fileStamp{size: info.Size(), modTime: info.ModTime()}, true
}

// checkedInput is what a check found out about one file.
type checkedInput struct {
	at time.Time // the template time
	// media is valid while probed is set and the file still matches stamp.
	media  model.MediaInfo
	probed bool
	stamp  fileStamp

	profile  model.Profile // with the file's stream overrides
	base     string        // the wanted output
	warnings []string
	problem  string // why the file cannot be converted, "" when it can
	tab      string // the tab that may fix the problem
}

// checkInput probes input, unless prior already did and the file is unchanged,
// and validates the run's profile against it. It fails only when ctx is
// canceled: everything wrong with the file is reported in problem.
func checkInput(ctx context.Context, s queueSettings, input string, at time.Time, prior checkedInput) (checkedInput, error) {
	result := checkedInput{at: at}
	stamp, stamped := stampOf(input)
	if prior.probed && stamped && stamp == prior.stamp {
		result.media = prior.media
	} else {
		media, err := s.probe(ctx, s.ffprobePath, input)
		if ctx.Err() != nil {
			return checkedInput{}, ctx.Err()
		}
		if err != nil {
			result.problem, result.tab = err.Error(), "Input"
			return result, nil //nolint:nilerr // a problem of the file, not of the check
		}
		result.media = media
	}
	result.probed, result.stamp = stamped, stamp

	p := withStreamOverrides(s.profile, input, false, result.media)
	result.profile = p
	base, err := templates.Resolve(p.OutputTemplate, templateRequest(p, input, result.media, at))
	if err != nil {
		result.problem, result.tab = err.Error(), "Output"
		return result, nil //nolint:nilerr // reported in problem
	}
	result.base = base
	validated := validation.Validate(p, &result.media, s.caps, input, base)
	if !validated.Valid() {
		result.problem = joinIssues(validated.Errors)
		result.tab = firstErrorTab(validated.Errors)
		return result, nil
	}
	if problem := unpublishableTarget([]string{base}); problem != "" {
		result.problem, result.tab = problem, "Output"
		return result, nil
	}
	result.warnings = issueMessages(validated)
	return result, nil
}

func joinIssues(issues []validation.Issue) string {
	messages := make([]string, len(issues))
	for i, issue := range issues {
		messages[i] = issue.Message
	}
	return strings.Join(messages, "; ")
}

// publishedOutput is a file a queue run wrote, and what it was made from.
type publishedOutput struct{ path, input string }

// pathRef is one path the queue must not write to.
type pathRef struct {
	abs  string
	info os.FileInfo // nil while nothing is there
}

func refTo(path string) pathRef {
	ref := pathRef{abs: absolutePath(path)}
	if info, err := os.Stat(path); err == nil {
		ref.info = info
	}
	return ref
}

// same reports whether two refs name one file: by identity when both exist,
// which sees through symlinks, else by absolute path.
func (r pathRef) same(other pathRef) bool {
	return r.abs == other.abs ||
		(r.info != nil && other.info != nil && os.SameFile(r.info, other.info))
}

// queuePaths holds the files the user queued and those the queue made.
type queuePaths struct {
	inputs  map[queue.ID]pathRef
	outputs []struct {
		pathRef
		input string
	}
}

func newQueuePaths(items []queue.Item, published []publishedOutput) *queuePaths {
	p := &queuePaths{inputs: make(map[queue.ID]pathRef, len(items))}
	add := func(path, input string) {
		p.outputs = append(p.outputs, struct {
			pathRef
			input string
		}{refTo(path), input})
	}
	for _, item := range items {
		p.inputs[item.ID] = refTo(item.Input)
		for _, output := range item.Outputs {
			add(output, item.Input)
		}
	}
	for _, output := range published {
		add(output.path, output.input)
	}
	return p
}

// taken reports whether writing path while converting self would replace a
// queued file, or an output the queue made from another input. What it made
// from self's own input, converted again, is an ordinary existing file.
func (p *queuePaths) taken(path string, self queue.Item) bool {
	ref := refTo(path)
	for id, input := range p.inputs {
		if id != self.ID && input.same(ref) {
			return true
		}
	}
	for _, output := range p.outputs {
		if output.input != self.Input && output.same(ref) {
			return true
		}
	}
	return false
}

// overwriteAnswer is how existing outputs are to be treated.
type overwriteAnswer uint8

const (
	answerNone overwriteAnswer = iota // nothing was asked
	answerCancel
	answerOverwrite
	answerRename
	answerSkip
)

// askedFiles are the files the overwrite question named, as they were then,
// by absolute path.
type askedFiles map[string]os.FileInfo

// holds reports whether path is still the very file the user saw.
func (a askedFiles) holds(path string) bool {
	seen, ok := a[absolutePath(path)]
	if !ok {
		return false
	}
	now, err := os.Lstat(path)
	return err == nil && os.SameFile(seen, now) &&
		seen.Size() == now.Size() && seen.ModTime().Equal(now.ModTime())
}

// assignOutput decides where input is written, wanted being what the output
// template says. It is asked right before the file's job is built, with the
// queue as it is then. approved holds the returned path when it may be
// replaced; a queue.SkipError means the file is not to be converted.
func assignOutput(input, wanted string, taken func(string) bool, answer overwriteAnswer, asked askedFiles) (base string, approved map[string]bool, err error) {
	rename := func() (string, map[string]bool, error) {
		renamed, ok := freeOutputBaseExcept(wanted, input, func(b string) []string { return []string{b} }, taken)
		if !ok {
			return "", nil, errors.New("could not find a free output name next to " + wanted)
		}
		return renamed, map[string]bool{}, nil
	}
	// Skipping covers every file that wants a listed name, whatever has
	// happened to that name since.
	if _, listed := asked[absolutePath(wanted)]; listed && answer == answerSkip {
		return "", nil, &queue.SkipError{Reason: "output exists: " + filepath.Base(wanted)}
	}
	if taken(wanted) {
		return rename()
	}
	if problem := unpublishableTarget([]string{wanted}); problem != "" {
		return "", nil, errors.New(problem)
	}
	if len(existingPaths([]string{wanted})) == 0 {
		return wanted, map[string]bool{}, nil
	}
	switch {
	case answer == answerOverwrite && asked.holds(wanted):
		return wanted, map[string]bool{wanted: true}, nil
	case answer == answerRename:
		return rename()
	case answer == answerSkip:
		return "", nil, &queue.SkipError{Reason: "output exists: " + filepath.Base(wanted)}
	default:
		return "", nil, &queue.SkipError{Reason: filepath.Base(wanted) + " exists and was not confirmed for overwriting"}
	}
}

// wantedOutput is a checked file and where it would be written.
type wantedOutput struct {
	item queue.Item
	base string
}

// sameEntry reports whether two paths name one directory entry, which is what
// a rename replaces. Hard links to one file are different entries.
func sameEntry(a, b string) bool {
	a, b = absolutePath(a), absolutePath(b)
	if a == b {
		return true
	}
	// The names come first: every pair of queued files is compared, and
	// asking the disk about each takes seconds with a thousand of them.
	nameA, nameB := filepath.Base(a), filepath.Base(b)
	if !strings.EqualFold(nameA, nameB) {
		return false
	}
	dirA, errA := os.Stat(filepath.Dir(a))
	dirB, errB := os.Stat(filepath.Dir(b))
	if errA != nil || errB != nil || !os.SameFile(dirA, dirB) {
		return false
	}
	// Names that differ in case alone are one entry where case is ignored.
	return nameA == nameB || refTo(a).same(refTo(b))
}

// forecastOverwrites says what the overwrite question has to be about: the
// files an approval would really replace, in queue order, and how many files
// get a numbered name because the queue itself needs theirs.
func forecastOverwrites(files []wantedOutput, items []queue.Item, published []publishedOutput) (existing []string, collisions int) {
	paths := newQueuePaths(items, published)
	var claimed []string
	for _, file := range files {
		taken := paths.taken(file.base, file.item) ||
			slices.ContainsFunc(claimed, func(other string) bool { return sameEntry(other, file.base) })
		if taken {
			collisions++
			continue
		}
		claimed = append(claimed, file.base)
		if len(existingPaths([]string{file.base})) > 0 {
			existing = append(existing, file.base)
		}
	}
	return existing, collisions
}

// queueProblem is a file that failed the check.
type queueProblem struct{ input, reason, tab string }

// cannotStartMessage lists why no queued file can be converted, bounded in
// both directions, and the tab of the first problem that has one.
func cannotStartMessage(problems []queueProblem) (message, tab string) {
	lines := []string{"No queued file can be converted:", ""}
	for i, p := range problems {
		if tab == "" {
			tab = p.tab
		}
		switch {
		case i < noticeMaxNames:
			lines = append(lines, shortName(p.input)+": "+p.reason)
		case i == noticeMaxNames:
			lines = append(lines, fmt.Sprintf("…and %d more", len(problems)-i))
		}
	}
	return strings.Join(lines, "\n"), tab
}
