package ui

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"git.skobk.in/skobkin/yave/internal/queue"
)

// linkedDir returns a directory and a symlink to it.
func linkedDir(t *testing.T) (target, link string) {
	t.Helper()
	target = t.TempDir()
	link = filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	return target, link
}

func TestQueuePathsSeeThroughSymlinks(t *testing.T) {
	target, link := linkedDir(t)
	input, output := filepath.Join(target, "in.mkv"), filepath.Join(target, "out.mkv")
	writeFile(t, input, "x")
	writeFile(t, output, "x")
	self := queue.Item{ID: 1, Input: filepath.Join(target, "self.mkv")}
	paths := newQueuePaths(
		[]queue.Item{self, {ID: 2, Input: input}},
		[]publishedOutput{{output, input}},
	)
	for _, path := range []string{input, output, filepath.Join(link, "in.mkv"), filepath.Join(link, "out.mkv")} {
		if !paths.taken(path, self) {
			t.Errorf("%s must be taken", path)
		}
	}
	if paths.taken(filepath.Join(link, "other.mkv"), self) || paths.taken(self.Input, self) {
		t.Error("a free path and the file's own input are not taken here")
	}
	// What the queue made from a file is ordinary when it is converted again.
	if paths.taken(output, queue.Item{ID: 3, Input: input}) {
		t.Error("an own earlier output is not taken")
	}
}

func TestAssignOutput(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	writeFile(t, at("out.mkv"), "x")
	if err := os.Mkdir(at("folder.mkv"), 0o750); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(at("out.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	asked := askedFiles{at("out.mkv"): info}
	free := func(string) bool { return false }
	tests := []struct {
		name     string
		wanted   string
		taken    func(string) bool
		answer   overwriteAnswer
		asked    askedFiles
		want     string
		approved bool
		skip     bool
		fails    bool
	}{
		{name: "free", wanted: "new.mkv", taken: free, want: "new.mkv"},
		{name: "approved", wanted: "out.mkv", taken: free, answer: answerOverwrite, asked: asked, want: "out.mkv", approved: true},
		{name: "not named", wanted: "out.mkv", taken: free, answer: answerOverwrite, skip: true},
		{name: "rename", wanted: "out.mkv", taken: free, answer: answerRename, want: "out_1.mkv"},
		{name: "skip", wanted: "out.mkv", taken: free, answer: answerSkip, asked: asked, skip: true},
		{
			name: "skip beats taken", wanted: "out.mkv", answer: answerSkip, asked: asked, skip: true,
			taken: func(p string) bool { return p == at("out.mkv") },
		},
		{name: "nothing asked", wanted: "out.mkv", taken: free, skip: true},
		{
			name: "taken beats approval", wanted: "out.mkv", answer: answerOverwrite, asked: asked, want: "out_2.mkv",
			taken: func(p string) bool { return p == at("out.mkv") || p == at("out_1.mkv") },
		},
		{name: "directory", wanted: "folder.mkv", taken: free, answer: answerOverwrite, fails: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, approved, err := assignOutput(at("in.mkv"), at(tt.wanted), tt.taken, tt.answer, tt.asked)
			var skip *queue.SkipError
			if errors.As(err, &skip) != tt.skip || (err != nil) != (tt.skip || tt.fails) {
				t.Fatalf("err = %v", err)
			}
			if err != nil {
				return
			}
			if base != at(tt.want) || approved[base] != tt.approved || len(approved) > 1 {
				t.Fatalf("base = %q, approved = %v", base, approved)
			}
		})
	}
}

func TestForecastOverwrites(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	writeFile(t, at("old.mkv"), "x")
	writeFile(t, at("queued.mkv"), "x")
	items := []queue.Item{{ID: 1, Input: at("a.mkv")}, {ID: 2, Input: at("b.mkv")}, {ID: 3, Input: at("c.mkv")}, {ID: 4, Input: at("queued.mkv")}}
	existing, collisions := forecastOverwrites([]wantedOutput{
		{items[0], at("old.mkv")},
		{items[1], at("old.mkv")},    // wants the same file
		{items[2], at("queued.mkv")}, // wants a queued input
		{items[3], at("new.mkv")},
	}, items, nil)
	if !slices.Equal(existing, []string{at("old.mkv")}) || collisions != 2 {
		t.Fatalf("existing = %v, collisions = %d", existing, collisions)
	}
}

// A rename replaces one directory entry, so two names of one file are two
// targets; one entry reached by two paths is one.
func TestForecastOverwritesComparesDirectoryEntries(t *testing.T) {
	target, link := linkedDir(t)
	at := func(name string) string { return filepath.Join(target, name) }
	writeFile(t, at("one.mkv"), "x")
	if err := os.Link(at("one.mkv"), at("two.mkv")); err != nil {
		t.Skip(err)
	}
	items := []queue.Item{{ID: 1, Input: at("a.mkv")}, {ID: 2, Input: at("b.mkv")}, {ID: 3, Input: at("c.mkv")}, {ID: 4, Input: at("d.mkv")}}
	existing, collisions := forecastOverwrites([]wantedOutput{
		{items[0], at("one.mkv")},
		{items[1], at("two.mkv")},
		{items[2], at("new.mkv")},
		{items[3], filepath.Join(link, "new.mkv")},
	}, items, nil)
	if !slices.Equal(existing, []string{at("one.mkv"), at("two.mkv")}) || collisions != 1 {
		t.Fatalf("existing = %v, collisions = %d", existing, collisions)
	}
}
