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

	"git.skobk.in/skobkin/yave/internal/model"
	"git.skobk.in/skobkin/yave/internal/transcode"
)

// The files in testdata/ffmpeg are what /usr/bin/ffmpeg 9.1 wrote to stderr.
func TestFailureCause(t *testing.T) {
	for name, want := range map[string]string{
		"high444":         "x264 [error]: high profile doesn't support 4:4:4",
		"ffv1webm":        "Only VP8 or VP9 or AV1 video and Vorbis or Opus audio and WebVTT subtitles are supported for WebM.",
		"aacwebm":         "Only VP8 or VP9 or AV1 video and Vorbis or Opus audio and WebVTT subtitles are supported for WebM.",
		"subsmp4":         "Could not find tag for codec subrip in stream #1, codec not currently supported in container",
		"nospace-trailer": "Error writing trailer: No space left on device",
		"nospace-muxing":  "Error submitting a packet to the muxer: No space left on device",
		"corrupt":         "EBML header parsing failed",
		"locked":          "Error opening input: Permission denied",
		"truncated":       "Cannot determine format of input 0:0 after EOF",
		"odd":             "width not divisible by 2 (321x241)",
		"badrate":         "Invalid chars 'q' at the end of expression '12q'",
		"nodir":           "Error opening output /nonexistent/x.mkv: No such file or directory",
		"vaapi":           "No VA display found for device /dev/dri/renderD999.",
		"nvenc":           "Cannot load libcuda.so.1",
		// A damaged source: the decoder complains first, but goes on.
		"damaged-source": "x264 [error]: high profile doesn't support 4:4:4",
		// The input is failed/Unknown.mkv, which no error word may match.
		"path-echo": "x264 [error]: high profile doesn't support 4:4:4",
		// Nothing decodes: what is said of the frames beats what follows.
		"undecodable":     "Invalid NAL unit size (16909734 > 5155).",
		"nothing-encoded": "Invalid NAL unit size (-134216745 > 983).",
	} {
		t.Run(name, func(t *testing.T) {
			var cause failureCause
			for _, line := range strings.Split(readFile(t, filepath.Join("testdata", "ffmpeg", name+".stderr")), "\n") {
				cause.add(line)
			}
			if got := cause.String(); got != want {
				t.Errorf("cause = %q, want %q", got, want)
			}
		})
	}
	t.Run("indented lines describe the streams", func(t *testing.T) {
		var cause failureCause
		for _, line := range []string{"    title           : an error", "Unknown encoder 'x'"} {
			cause.add(line)
		}
		if got := cause.String(); got != "Unknown encoder 'x'" {
			t.Errorf("cause = %q", got)
		}
	})
	const input = "Input #0, matroska,webm, from 'in.mkv':"
	const fault = "[libx264 @ 0x1] Error setting profile."
	for name, tt := range map[string]struct {
		lines []string
		want  string
	}{
		"an SVT warning": {[]string{"Svt[warn]: Failed to set thread priority", fault}, "Error setting profile."},
		"the input's demuxer": {
			[]string{input, "[matroska,webm @ 0x1] Read error", fault},
			"Error setting profile.",
		},
		"a decoder that is not the native one": {
			[]string{"  Stream #0:0 -> #0:0 (av1 (libdav1d) -> h264 (libx264))", "[libdav1d @ 0x1] Error parsing", fault},
			"Error setting profile.",
		},
		"a decoder with a hyphen": {
			[]string{"  Stream #0:0 -> #0:0 (av1 (libaom-av1) -> h264 (libx264))", "[libaom-av1 @ 0x1] Failed to decode", fault},
			"Error setting profile.",
		},
		"an encoder named like an output stream": {
			[]string{
				input, "  Stream #0:0: Video: h264 (High)", "[h264 @ 0x1] error while decoding MB",
				"Output #0, flac, to 'out.flac':", "  Stream #0:0: Audio: flac", "[flac @ 0x2] invalid block size",
			},
			"invalid block size",
		},
		"an older FFmpeg's closing statistics": {
			[]string{
				input, "  Stream #0:0: Video: h264 (High)", "[h264 @ 0x1] Invalid NAL unit size",
				"video:0kB audio:0kB subtitle:0kB other streams:0kB global headers:0kB muxing overhead: unknown",
			},
			"Invalid NAL unit size",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var cause failureCause
			for _, line := range tt.lines {
				cause.add(line)
			}
			if got := cause.String(); got != tt.want {
				t.Errorf("cause = %q, want %q", got, tt.want)
			}
		})
	}
	t.Run("nothing looks like an error", func(t *testing.T) {
		var cause failureCause
		for _, line := range []string{"  Duration: 1", "something odd", "[libx264 @ 0x1] kb/s:271.22", "frame=    0 fps=0.0", "Conversion failed!", ""} {
			cause.add(line)
		}
		if got := cause.String(); got != "something odd" {
			t.Errorf("cause = %q", got)
		}
	})
}

func TestQueueNotesLeadWithTheCause(t *testing.T) {
	probeError := func(input string) error {
		return fmt.Errorf("inspect media %q with ffprobe: %s", input,
			"[mov,mp4,m4a,3gp,3g2,mj2 @ 0x55] moov atom not found\n"+input+": Invalid data found when processing input")
	}
	t.Run("probe", func(t *testing.T) {
		h := newRunHarness(t)
		h.queue("a.mkv", "bad.mkv")
		h.probe = func(_ context.Context, input string) (model.MediaInfo, error) {
			if filepath.Base(input) == "bad.mkv" {
				return model.MediaInfo{}, probeError(input)
			}
			return videoMedia(), nil
		}
		g := newGate()
		h.encode = gatedEncode(g, "a.mkv")
		h.start()
		<-g.reached
		if note := h.item("bad.mkv").Note; note != "Will fail: moov atom not found" {
			t.Errorf("note before its turn = %q", note)
		}
		g.release <- struct{}{}
		h.finish()
		if note := h.item("bad.mkv").Note; note != "moov atom not found" {
			t.Errorf("note = %q", note)
		}
		full := "Failed: inspect media " + fmt.Sprintf("%q", h.path("bad.mkv"))
		if !strings.Contains(h.c.log.Text, full) || !strings.Contains(h.c.log.Text, "Invalid data found") {
			t.Errorf("log lost the full text:\n%s", h.c.log.Text)
		}
	})
	t.Run("cannot start", func(t *testing.T) {
		h := newRunHarness(t)
		h.queue("a.mkv", "b.mkv")
		h.probe = func(_ context.Context, input string) (model.MediaInfo, error) {
			return model.MediaInfo{}, probeError(input)
		}
		h.start()
		h.finish()
		if text := h.dialogText(); !strings.Contains(text, "a.mkv: moov atom not found") || strings.Contains(text, h.dir) {
			t.Errorf("dialog = %q", text)
		}
	})
	t.Run("ffmpeg", func(t *testing.T) {
		h := newRunHarness(t)
		captured, err := filepath.Abs(filepath.Join("testdata", "ffmpeg", "high444.stderr"))
		if err != nil {
			t.Fatal(err)
		}
		h.c.config.FFmpeg.FFmpegPath = writeScript(t, h.dir, "ffmpeg", `cat '`+captured+`' >&2; exit 234`)
		h.c.runStages = (transcode.Runner{}).RunSequence
		h.queue("a.mkv", "b.mkv")
		h.start()
		h.finish()
		h.wantStatuses("failed failed")
		const cause = "x264 [error]: high profile doesn't support 4:4:4"
		if note := h.item("a.mkv").Note; note != cause {
			t.Errorf("note = %q", note)
		}
		if got := h.c.queueRowViews[0].status.Text; !strings.HasSuffix(got, cause) || strings.Contains(got, "exit status") {
			t.Errorf("row = %q", got)
		}
		if !strings.Contains(h.c.log.Text, "exit status 234: "+cause) || !strings.Contains(h.c.log.Text, "Conversion failed!") {
			t.Errorf("log = %q", h.c.log.Text)
		}
	})
	t.Run("ffmpeg that was killed", func(t *testing.T) {
		h := newRunHarness(t)
		h.c.config.FFmpeg.FFmpegPath = writeScript(t, h.dir, "ffmpeg", `echo '[libx264 @ 0x1] 264 - core 165' >&2; kill -9 $$`)
		h.c.runStages = (transcode.Runner{}).RunSequence
		h.queue("a.mkv", "b.mkv")
		h.start()
		h.finish()
		h.wantStatuses("failed failed")
		if note := h.item("a.mkv").Note; note != "FFmpeg crashed or was killed (signal: killed)" {
			t.Errorf("note = %q", note)
		}
		if !strings.Contains(h.c.log.Text, "Failed: conversion: FFmpeg failed: signal: killed\n") {
			t.Errorf("log = %q", h.c.log.Text)
		}
	})
	t.Run("ffmpeg that says nothing", func(t *testing.T) {
		h := newRunHarness(t)
		h.c.config.FFmpeg.FFmpegPath = writeScript(t, h.dir, "ffmpeg", `exit 1`)
		h.c.runStages = (transcode.Runner{}).RunSequence
		h.queue("a.mkv", "b.mkv")
		h.start()
		h.finish()
		if note := h.item("a.mkv").Note; note != "FFmpeg failed, see the log" {
			t.Errorf("note = %q", note)
		}
	})
}

func TestQueueSkipCoversEveryListedPath(t *testing.T) {
	h := newRunHarness(t)
	writeFile(t, h.path("a_test.mkv"), "old")
	h.queue("a.mkv", "a.mp4", "b.mkv")
	h.start()
	h.question()
	h.c.openInputs([]string{h.path("a_test.mkv")}, false)
	h.answer("Skip those files")
	h.finish()
	h.wantStatuses("skipped skipped done done")
	h.wantNoFile("a_test_1.mkv")
}

func TestQueueRefusedRunKeepsThePreviousResult(t *testing.T) {
	for _, refusal := range []string{"Cancel", "cannot start"} {
		t.Run(refusal, func(t *testing.T) {
			h := newRunHarness(t)
			h.queue("a.mkv", "b.mkv")
			h.start()
			h.finish()
			status, outputs := h.c.status.Text, slices.Clone(h.c.lastOutputs)

			h.c.openInputs(files(t, h.dir, "c.mkv"), false)
			if refusal == "Cancel" {
				writeFile(t, h.path("c_test.mkv"), "old")
				h.start()
				h.answer("Cancel")
			} else {
				h.probe = func(context.Context, string) (model.MediaInfo, error) {
					return model.MediaInfo{}, errors.New("broken")
				}
				h.start()
			}
			h.finish()
			if h.c.status.Text != status || !slices.Equal(h.c.lastOutputs, outputs) {
				t.Errorf("status %q, outputs %v; had %q, %v", h.c.status.Text, h.c.lastOutputs, status, outputs)
			}
			if !h.c.openFolder.Visible() || !h.c.playOutput.Visible() {
				t.Error("the output buttons are gone")
			}
		})
	}
}

func TestQueueRunThatDidNothingIsIdle(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	g := newGate()
	h.probe = gatedProbe(g)
	h.start()
	<-g.reached
	h.c.removeQueueItem(h.item("a.mkv").ID)
	h.c.removeQueueItem(h.item("b.mkv").ID)
	g.release <- struct{}{}
	h.finish()
	if h.c.status.Text != "Idle" || len(h.notifier.sent) != 0 {
		t.Errorf("status %q, notifications %v", h.c.status.Text, h.notifier.sent)
	}
}

func TestQueueListsBothHardLinkedOutputs(t *testing.T) {
	h := newRunHarness(t)
	writeFile(t, h.path("a_test.mkv"), "old")
	if err := os.Link(h.path("a_test.mkv"), h.path("b_test.mkv")); err != nil {
		t.Skip(err)
	}
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.question()
	text := h.dialogText()
	if !strings.Contains(text, h.path("a_test.mkv")) || !strings.Contains(text, h.path("b_test.mkv")) || strings.Contains(text, "numbered") {
		t.Errorf("question = %q", text)
	}
	h.answer("Overwrite")
	h.finish()
	h.wantStatuses("done done")
	h.wantFile("a_test.mkv", "new a.mkv")
	h.wantFile("b_test.mkv", "new b.mkv")
}

func TestQueueLogsSkippedFilesWhoseRowsAreGone(t *testing.T) {
	for _, phase := range []string{"check", "convert"} {
		t.Run(phase, func(t *testing.T) {
			h := newRunHarness(t)
			h.queue("a.mkv", "gone.mkv")
			g := newGate()
			if phase == "check" {
				h.probe = gatedProbe(g)
			} else {
				h.encode = gatedEncode(g, "a.mkv")
			}
			h.start()
			<-g.reached
			id := h.item("gone.mkv").ID
			h.c.skipQueueItem(id)
			h.c.removeQueueItem(id)
			g.release <- struct{}{}
			h.finish()
			line := "Skipped by the user: " + h.path("gone.mkv")
			if strings.Count(h.c.log.Text, line) != 1 {
				t.Errorf("log = %q", h.c.log.Text)
			}
		})
	}
}

// Only the input's whole path is taken out of a reason.
func TestShortReason(t *testing.T) {
	for reason, want := range map[string]string{
		"input file does not exist: /v/movie":         "input file does not exist: the input",
		`cannot access input file "/v/movie": denied`: `cannot access input file "the input": denied`,
		"/v/movie: broken":                            "broken",
		"cannot write /v/movie_test.mkv":              "cannot write /v/movie_test.mkv",
		"cannot write /v/movie.mkv":                   "cannot write /v/movie.mkv",
		"no directory /v/movie/out":                   "no directory /v/movie/out",
		"cannot read /x/v/movie: denied":              "cannot read /x/v/movie: denied",
		"exists: /v/movie 2.mkv":                      "exists: /v/movie 2.mkv",
		"first\n/v/movie: broken":                     "first broken",
		"cannot open:\n/v/movie":                      "cannot open: the input",
		"cannot open /v/movie.":                       "cannot open the input.",
		"(/v/movie)":                                  "(the input)",
		"one\r\ntwo":                                  "one two",
	} {
		if got := shortReason(reason, "/v/movie"); got != want {
			t.Errorf("shortReason(%q) = %q, want %q", reason, got, want)
		}
	}
}

func TestQueueBoundsAnFFmpegNote(t *testing.T) {
	h := newRunHarness(t)
	h.c.config.FFmpeg.FFmpegPath = writeScript(t, h.dir, "ffmpeg", `echo "Error: `+strings.Repeat("x", 500)+`" >&2; exit 1`)
	h.c.runStages = (transcode.Runner{}).RunSequence
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.finish()
	if n := len([]rune(h.item("a.mkv").Note)); n != 201 {
		t.Errorf("note has %d runes", n)
	}
}

func TestQueueSaysWhyAnOutputWasKept(t *testing.T) {
	for _, tt := range []struct {
		name, button, note string
		during             func(h *runHarness)
	}{
		{"approved then changed", "Overwrite", "a_test.mkv changed during the conversion and was kept", func(h *runHarness) {
			writeFile(h.t, h.path("a_test.mkv"), "somebody else's")
		}},
		{"approved then queued", "Overwrite", "a_test.mkv was queued during the conversion and was kept", func(h *runHarness) {
			h.c.openInputs([]string{h.path("a_test.mkv")}, false)
		}},
		{"appeared", "", "a_test.mkv appeared during the conversion and was kept", func(h *runHarness) {
			writeFile(h.t, h.path("a_test.mkv"), "somebody else's")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newRunHarness(t)
			if tt.button != "" {
				writeFile(t, h.path("a_test.mkv"), "old")
			}
			h.queue("a.mkv", "b.mkv")
			g := newGate()
			h.encode = gatedEncode(g, "a.mkv")
			h.start()
			if tt.button != "" {
				h.answer(tt.button)
			}
			<-g.reached
			tt.during(h)
			g.release <- struct{}{}
			h.finish()
			if note := h.item("a.mkv").Note; note != tt.note {
				t.Errorf("note = %q, want %q", note, tt.note)
			}
			if !strings.Contains(h.c.log.Text, h.path("a_test.mkv")) || strings.Contains(h.c.log.Text, "declined") {
				t.Errorf("log = %q", h.c.log.Text)
			}
		})
	}
}

func TestQueueEmptyRunKeepsThePreviousResult(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.finish()
	status, outputs := h.c.status.Text, slices.Clone(h.c.lastOutputs)

	h.c.openInputs(files(t, h.dir, "c.mkv"), false)
	g := newGate()
	h.probe = gatedProbe(g)
	h.start()
	<-g.reached
	h.c.removeQueueItem(h.item("c.mkv").ID)
	g.release <- struct{}{}
	h.finish()
	if h.c.status.Text != status || !slices.Equal(h.c.lastOutputs, outputs) || !h.c.openFolder.Visible() {
		t.Errorf("status %q, outputs %v; had %q, %v", h.c.status.Text, h.c.lastOutputs, status, outputs)
	}
	if len(h.notifier.sent) != 1 {
		t.Errorf("notifications = %v", h.notifier.sent)
	}
}

// A single export that finished while files were being queued left its parts.
func TestQueueRefusedRunKeepsThePartsList(t *testing.T) {
	h := newRunHarness(t)
	writeFile(t, h.path("a_test.mkv"), "old")
	h.queue("a.mkv", "b.mkv")
	h.pump(func() bool { return !h.c.inspecting }, "inspection")
	parts := []string{h.path("p1.mkv"), h.path("p2.mkv")}
	h.c.showRunActions(parts)
	h.start()
	h.answer("Cancel")
	h.finish()
	if !h.c.runResult.Visible() || h.c.runResult.Text != "p1.mkv\np2.mkv" || !slices.Equal(h.c.lastOutputs, parts) {
		t.Errorf("list %q (visible %v), outputs %v", h.c.runResult.Text, h.c.runResult.Visible(), h.c.lastOutputs)
	}
}

// Linux file names are bytes, and some are no UTF-8.
func TestShortReasonTakesAnyBytes(t *testing.T) {
	const input = "/v/caf\xe9 [1](2).mkv"
	for reason, want := range map[string]string{
		"input file does not exist: " + input: "input file does not exist: the input",
		input + ": broken \xff":               "broken \xff",
		"cannot write " + input + "_x":        "cannot write " + input + "_x",
		fmt.Sprintf("inspect media %q with ffprobe: %s: Invalid data found", input, input): "Invalid data found",
	} {
		if got := shortReason(reason, input); got != want {
			t.Errorf("shortReason(%q) = %q, want %q", reason, got, want)
		}
	}
}

func TestQueueRunsFilesWithNamesThatAreNotUTF8(t *testing.T) {
	h := newRunHarness(t)
	good, bad := "caf\xe9.mkv", "br\xf6ken.mkv"
	if err := os.WriteFile(h.path(bad), []byte("x"), 0o600); err != nil {
		t.Skip("the file system wants UTF-8 names:", err)
	}
	h.probe = func(_ context.Context, input string) (model.MediaInfo, error) {
		if filepath.Base(input) == bad {
			return model.MediaInfo{}, fmt.Errorf("inspect media %q with ffprobe: %s: Invalid data found", input, input)
		}
		return videoMedia(), nil
	}
	h.queue("a.mkv", good, bad)
	h.start()
	h.finish()
	h.wantStatuses("done done failed")
	// The template sanitizes a byte that is no letter.
	h.wantFile("caf_test.mkv", "new "+good)
	if note := h.item(bad).Note; note != "Invalid data found" {
		t.Errorf("note = %q", note)
	}
}

func TestQueueKeepsOtherPublishErrors(t *testing.T) {
	link := linkFile
	t.Cleanup(func() { linkFile = link })
	linkFile = func(string, string) error { return os.ErrPermission }
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.finish()
	if note := h.item("a.mkv").Note; !strings.Contains(note, "permission denied") || strings.Contains(note, "kept") {
		t.Errorf("note = %q", note)
	}
}

// Only a single export lists its outputs under the buttons.
func TestQueueRefusedRunDoesNotListAQueuesOutputs(t *testing.T) {
	h := newRunHarness(t)
	h.queue("a.mkv", "b.mkv")
	h.start()
	h.finish()
	h.c.openInputs(files(t, h.dir, "c.mkv"), false)
	writeFile(t, h.path("c_test.mkv"), "old")
	h.start()
	h.answer("Cancel")
	h.finish()
	if h.c.runResult.Visible() || !h.c.openFolder.Visible() || len(h.c.lastOutputs) != 2 {
		t.Errorf("list shown %v, outputs %v", h.c.runResult.Visible(), h.c.lastOutputs)
	}
}

func TestQueueDoesNotAskAboutAFileSkippedAfterItsCheck(t *testing.T) {
	h := newRunHarness(t)
	writeFile(t, h.path("b_test.mkv"), "old")
	h.queue("a.mkv", "b.mkv", "c.mkv")
	g := newGate()
	h.probe = gatedProbeOf(g, "c.mkv")
	h.start()
	<-g.reached
	h.c.skipQueueItem(h.item("b.mkv").ID)
	g.release <- struct{}{}
	h.pump(func() bool { return h.c.queueDialog != nil || h.c.runControl == nil }, "the run")
	if h.c.queueDialog != nil {
		t.Fatalf("asked: %q", h.dialogText())
	}
	h.finish()
	h.wantStatuses("done skipped done")
}

// gatedProbeOf holds the first probe of one file.
func gatedProbeOf(g gate, name string) func(context.Context, string) (model.MediaInfo, error) {
	held := false
	return func(_ context.Context, input string) (model.MediaInfo, error) {
		if !held && filepath.Base(input) == name {
			held = true
			g.wait()
		}
		return videoMedia(), nil
	}
}
