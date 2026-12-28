package ui

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/storage"
	fynetest "fyne.io/fyne/v2/test"

	"git.skobk.in/skobkin/yave/internal/ffmpeg"
	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/templates"
	"git.skobk.in/skobkin/yave/internal/transcode"
)

func TestFreeOutputBase(t *testing.T) {
	single := func(base string) []string { return []string{base} }
	parts := func(base string) []string {
		return []string{templates.SegmentPath(base, 1, 2), templates.SegmentPath(base, 2, 2)}
	}
	tests := []struct {
		name     string
		existing []string
		targets  func(string) []string
		want     string
	}{
		{"first free", nil, single, "out_1.mkv"},
		{"skips taken", []string{"out_1.mkv", "out_2.mkv"}, single, "out_3.mkv"},
		{"fills gap", []string{"out_1.mkv", "out_3.mkv"}, single, "out_2.mkv"},
		{"multi-part renames as a unit", []string{"out_1_part02.mkv"}, parts, "out_2.mkv"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tt.existing {
				writeFile(t, filepath.Join(dir, name), "x")
			}
			got, ok := freeOutputBase(filepath.Join(dir, "out.mkv"), filepath.Join(dir, "in.mkv"), tt.targets)
			if !ok || got != filepath.Join(dir, tt.want) {
				t.Fatalf("got %q ok=%v, want %q", got, ok, tt.want)
			}
		})
	}
}

func TestFreeOutputBaseExceptSkipsTakenTargets(t *testing.T) {
	dir := t.TempDir()
	parts := func(base string) []string {
		return []string{templates.SegmentPath(base, 1, 2), templates.SegmentPath(base, 2, 2)}
	}
	taken := func(path string) bool { return path == filepath.Join(dir, "out_1_part02.mkv") }
	got, ok := freeOutputBaseExcept(filepath.Join(dir, "out.mkv"), filepath.Join(dir, "in.mkv"), parts, taken)
	if !ok || got != filepath.Join(dir, "out_2.mkv") {
		t.Fatalf("got %q ok=%v", got, ok)
	}
}

func TestFreeOutputBaseNeverPicksTheInput(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "out_1.mkv") // the input itself looks like the first free name
	got, ok := freeOutputBase(filepath.Join(dir, "out.mkv"), input, func(b string) []string { return []string{b} })
	if !ok || got != filepath.Join(dir, "out_2.mkv") {
		t.Fatalf("got %q", got)
	}
}

// Fyne delivers file drops while a dialog is open. The answer to the
// overwrite dialog belongs to the file it was asked about, not to the one
// selected by the time of the click. Nothing else that changes behind the
// dialog applies either: media, executable, profile, trim mode, capabilities.
func TestFileDroppedBehindTheOverwriteDialogIsNotConverted(t *testing.T) {
	ranges := []model.TimeRange{
		{Start: 0, End: 5 * time.Second},
		{Start: 10 * time.Second, End: 20 * time.Second},
	}
	tests := []struct {
		name     string
		button   string
		segments []model.TimeRange
		existing []string
		want     []string
		outPath  string
	}{
		{
			name: "overwrite", button: "Overwrite",
			existing: []string{"export-input_test.mkv"},
			want:     []string{"export-input_test.mkv"},
			outPath:  "export-input_test.mkv",
		},
		{
			name: "auto-rename", button: "Auto-rename",
			existing: []string{"export-input_test.mkv"},
			want:     []string{"export-input_test_1.mkv"},
			outPath:  "export-input_test_1.mkv",
		},
		{
			name: "overwrite trimmed parts", button: "Overwrite", segments: ranges,
			existing: []string{"export-input_test_part01.mkv"},
			want:     []string{"export-input_test_part01.mkv", "export-input_test_part02.mkv"},
			outPath:  "export-input_test.mkv",
		},
		{
			name: "auto-rename trimmed parts", button: "Auto-rename", segments: ranges,
			existing: []string{"export-input_test_part01.mkv"},
			want:     []string{"export-input_test_1_part01.mkv", "export-input_test_1_part02.mkv"},
			outPath:  "export-input_test_1.mkv",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, dir, updates := exportTestController(t)
			c.window = fynetest.NewWindow(nil)
			t.Cleanup(c.window.Close)
			c.window.Resize(fyne.NewSize(800, 600))
			// The dropped file must not be probed by the host's ffprobe.
			c.config.FFmpeg.FFprobePath = filepath.Join(dir, "no-ffprobe")
			c.videoEncoder.Selected = "libx264"
			c.audioMode.Selected = model.AudioCopy
			c.subtitles.Selected = model.SubtitleNone
			c.media.VideoStreams = []model.VideoStream{{Codec: "h264", Width: 1280, Height: 720}}
			c.media.AudioStreams = []model.AudioStream{{Codec: "aac"}}
			c.caps.Encoders = map[string]model.Encoder{"libx264": {Name: "libx264", Media: ffmpeg.MediaVideo}}
			confirmed := c.inputPath
			dropped := filepath.Join(dir, "dropped.mkv")
			writeFile(t, confirmed, "input")
			writeFile(t, dropped, "other input")
			if tt.segments != nil {
				setTrimSegments(c, tt.segments...)
			}
			for _, name := range tt.existing {
				writeFile(t, filepath.Join(dir, name), "old")
			}
			// What the question is about, planned before anything changes.
			planned, err := c.planExport(exportRequest{
				profile:     c.commandProfile(),
				baseOutput:  filepath.Join(dir, "export-input_test.mkv"),
				stagingDir:  previewStagingName,
				ffprobePath: c.config.FFmpeg.FFprobePath,
			})
			if err != nil {
				t.Fatal(err)
			}
			var runs []transcode.Stage
			fakeRunStages(c, func(_ int, stage transcode.Stage) error {
				runs = append(runs, stage)
				writeFile(t, stage.Plan.OutputPath, "new")
				return nil
			})

			c.startConversion()
			answer := overlayButton(t, c.window, tt.button)
			c.handleDrop([]fyne.URI{storage.NewFileURI(dropped)})
			// The dropped file's inspection may finish before the answer,
			// and the settings and controls may change too.
			c.inspecting = false
			c.media = model.MediaInfo{
				Duration:     90 * time.Second,
				VideoStreams: []model.VideoStream{{Codec: "h264", Width: 640, Height: 360}},
			}
			c.config.FFmpeg.FFmpegPath = "/elsewhere/ffmpeg"
			c.crf.SetValue(c.crf.Value() + 5)
			c.trimExportMode = model.TrimExportJoin
			c.caps = model.Capabilities{}
			fynetest.Tap(answer)
			if c.runControl == nil {
				t.Fatalf("no run started; status %q, log %q", c.status.Text, c.log.Text)
			}
			// Read before pumping: the run's last refresh previews the
			// dropped file, which is the selected input again.
			if want := filepath.Join(dir, tt.outPath); c.outputPath != want {
				t.Errorf("outputPath = %q, want %q", c.outputPath, want)
			}
			pumpUntil(t, updates, func() bool { return c.runControl == nil }, "run")

			if len(runs) != len(tt.want) {
				t.Fatalf("stages = %d, want %d", len(runs), len(tt.want))
			}
			for i, stage := range runs {
				want := planned.stages[i].stage
				if stage.Plan.Executable != "/usr/bin/ffmpeg" {
					t.Errorf("stage %d executable = %q", i, stage.Plan.Executable)
				}
				if got, args := stagedArgs(stage.Plan.Args), stagedArgs(want.Plan.Args); !slices.Equal(got, args) {
					t.Errorf("stage %d args = %v, want %v", i, got, args)
				}
				if !slices.Contains(stage.Plan.Args, confirmed) {
					t.Errorf("stage %d args = %v, want input %q", i, stage.Plan.Args, confirmed)
				}
				if stage.Duration != want.Duration {
					t.Errorf("stage %d duration = %v, want %v", i, stage.Duration, want.Duration)
				}
			}
			for _, name := range tt.want {
				if got := readFile(t, filepath.Join(dir, name)); got != "new" {
					t.Errorf("%s = %q, want the new output", name, got)
				}
			}
			if c.runInput != confirmed {
				t.Errorf("runInput = %q, want %q", c.runInput, confirmed)
			}
		})
	}
}

// stagedArgs drops the random staging directory from a command's output
// path, its last argument.
func stagedArgs(args []string) []string {
	out := slices.Clone(args)
	out[len(out)-1] = filepath.Base(out[len(out)-1])
	return out
}
