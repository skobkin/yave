package ffprobe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"git.skobk.in/skobkin/yave/internal/model"
)

func TestParseCompleteDocument(t *testing.T) {
	data := []byte(`{
	  "streams": [
	    {
	      "index": 0, "codec_name": "hevc", "codec_type": "video",
	      "width": 3840, "height": 2160, "avg_frame_rate": "30000/1001",
	      "r_frame_rate": "30/1", "pix_fmt": "yuv420p10le", "color_range": "tv",
	      "tags": {"language": "eng"}, "disposition": {"default": 1}
	    },
	    {
	      "index": 1, "codec_name": "opus", "codec_type": "audio",
	      "sample_rate": "48000", "channels": 6, "bits_per_raw_sample": "24"
	    },
	    {"index": 2, "codec_name": "subrip", "codec_type": "subtitle"},
	    {"index": 3, "codec_name": "mjpeg", "codec_type": "attachment"}
	  ],
	  "chapters": [
	    {"id": 0, "time_base": "1/1000", "start_time": "0.000", "end_time": "10.000", "tags": {"title": "Intro"}}
	  ],
	  "format": {
	    "format_name": "matroska,webm", "duration": "61.250000",
	    "bit_rate": "8123456", "tags": {"title": "Example"}
	  }
	}`)

	got, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Format != "matroska,webm" || got.Duration != 61*time.Second+250*time.Millisecond || got.Bitrate != 8123456 {
		t.Fatalf("unexpected format metadata: %#v", got)
	}
	if len(got.VideoStreams) != 1 || got.VideoStreams[0].FrameRate != "30000/1001" {
		t.Fatalf("unexpected video streams: %#v", got.VideoStreams)
	}
	if got.VideoStreams[0].Width != 3840 || got.VideoStreams[0].PixelFormat != "yuv420p10le" {
		t.Fatalf("unexpected video metadata: %#v", got.VideoStreams[0])
	}
	if len(got.AudioStreams) != 1 || got.AudioStreams[0].SampleRate != 48000 || got.AudioStreams[0].Channels != 6 {
		t.Fatalf("unexpected audio streams: %#v", got.AudioStreams)
	}
	if got.AudioStreams[0].BitsPerSample != 24 {
		t.Fatalf("bits_per_raw_sample not parsed: %#v", got.AudioStreams[0])
	}
	if len(got.SubtitleStreams) != 1 || got.ChapterCount != 1 {
		t.Fatalf("unexpected subtitle/chapter counts: %#v", got)
	}
}

func TestParseToleratesMissingAndMalformedOptionalFields(t *testing.T) {
	data := []byte(`{
	  "streams": [
	    {"index": 4, "codec_type": "video", "avg_frame_rate": "0/0", "r_frame_rate": "24000/1001"},
	    {"index": 5, "codec_type": "audio", "sample_rate": "N/A", "bits_per_raw_sample": "N/A", "bits_per_sample": 16},
	    {"index": 6, "codec_type": "audio"}
	  ],
	  "format": {"duration": "N/A", "bit_rate": ""}
	}`)

	got, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Duration != 0 || got.Bitrate != 0 || got.AudioStreams[0].SampleRate != 0 {
		t.Fatalf("malformed optional values were not ignored: %#v", got)
	}
	// bits_per_raw_sample "N/A" is ignored; the container-level
	// bits_per_sample is the fallback. A stream with neither parses 0.
	if got.AudioStreams[0].BitsPerSample != 16 || got.AudioStreams[1].BitsPerSample != 0 {
		t.Fatalf("bit depth fallback wrong: %#v", got.AudioStreams)
	}
	if got.VideoStreams[0].FrameRate != "24000/1001" {
		t.Fatalf("frame rate fallback = %q", got.VideoStreams[0].FrameRate)
	}
}

// Regression: format.duration counts from the container's absolute
// zero only on Matroska, whose Duration element stores the maximum
// block timestamp — with a positive start_time it overshoots the
// playable span (an 8s MKV with start_time 10 reported 18.023s) — so
// trim validation accepted cuts past the video's actual end, which
// ffmpeg cannot seek into and which produce an empty, unreadable
// output. With a negative start_time (-copyts/-itsoffset recordings)
// it undershoots instead (a 4s MKV with start_time -1.028 reported
// 3.009s), and seeding the trim end with that dropped the leading
// second of content. Duration is reported input-relative there.
// Span-based containers (MP4/MOV, MPEG-TS) already report the playable
// span with a nonzero origin — subtracting universally shortened valid
// inputs (an 8s MP4 with start_time 2 reported 6s, an 8s MPEG-TS with
// start_time 3.4 reported 4.6s), making the timeline end inaccessible.
func TestParseNormalizesPositiveOriginDuration(t *testing.T) {
	cases := []struct {
		name            string
		format          string
		duration, start string
		want            time.Duration
	}{
		{"matroska positive origin shifted", "matroska,webm", "18.023000", "10.000000", 8*time.Second + 23*time.Millisecond},
		{"mp4 span preserved", "mov,mp4,m4a,3gp,3g2,mj2", "8.000000", "2.000000", 8 * time.Second},
		{"mov span preserved", "mov,mp4,m4a,3gp,3g2,mj2", "8.000000", "2.000000", 8 * time.Second},
		{"mpegts span preserved", "mpegts", "8.000000", "3.400000", 8 * time.Second},
		{"matroska zero origin unchanged", "matroska,webm", "61.250000", "0.000000", 61*time.Second + 250*time.Millisecond},
		{"matroska missing origin unchanged", "matroska,webm", "12.500000", "", 12*time.Second + 500*time.Millisecond},
		{"matroska negative origin shifted", "matroska,webm", "3.009000", "-1.028000", 4*time.Second + 37*time.Millisecond},
		{"matroska negative origin keeps missing duration", "matroska,webm", "", "-1.500000", 0},
		{"matroska duration not past origin", "matroska,webm", "5.000000", "10.000000", 5 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(`{"format": {"format_name": "` + tc.format + `", "duration": "` + tc.duration + `", "start_time": "` + tc.start + `"}}`)
			got, err := Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			if got.Duration != tc.want {
				t.Errorf("duration = %s, want %s", got.Duration, tc.want)
			}
		})
	}
}

func TestParseRejectsInvalidJSON(t *testing.T) {
	_, err := Parse([]byte(`{"streams":`))
	if err == nil || !strings.Contains(err.Error(), "decode ffprobe JSON") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// Regression, real toolchain: a Matroska recording whose first frames
// sit before timestamp zero (-copyts -itsoffset remux with
// -avoid_negative_ts disabled; the muxer clamps the offset away without
// them) reports a NEGATIVE start_time and a duration that undershoots
// the playable span, because the Matroska Duration element stores the
// maximum block timestamp on the shifted line. The origin must be
// subtracted there too — seeding the trim end with the raw duration
// silently dropped the leading second of content.
func TestParseNegativeOriginMatroskaRealDocument(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (real ffmpeg + ffprobe)")
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	input := dir + "/input.mkv"
	generate := exec.CommandContext(context.Background(), ffmpegPath, //nolint:gosec // G204: locally discovered FFmpeg on a t.TempDir file
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=duration=4:size=160x120:rate=30",
		"-f", "lavfi", "-i", "sine=duration=4",
		"-c:v", "mpeg4", "-q:v", "3", "-c:a", "aac", input)
	if out, err := generate.CombinedOutput(); err != nil {
		t.Fatalf("generating test media: %v: %s", err, out)
	}
	shifted := dir + "/shifted.mkv"
	shift := exec.CommandContext(context.Background(), ffmpegPath, //nolint:gosec // G204: as above
		"-hide_banner", "-loglevel", "error",
		"-copyts", "-itsoffset", "-1.014", "-i", input,
		"-c", "copy", "-avoid_negative_ts", "disabled", shifted)
	if out, err := shift.CombinedOutput(); err != nil {
		t.Fatalf("shifting test media: %v: %s", err, out)
	}

	info, err := Inspect(context.Background(), ffprobePath, shifted)
	if err != nil {
		t.Fatalf("inspecting shifted media: %v", err)
	}
	// The shifted file's raw duration is ~2.986 (max block timestamp at
	// origin -1.014); the playable span is the full 4s plus muxing slack.
	if info.Duration < 4*time.Second || info.Duration > 4*time.Second+100*time.Millisecond {
		t.Errorf("duration = %s, want ~4.03s (the raw value must be origin-shifted)", info.Duration)
	}
}

func TestInspectRunsExpectedCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper is a POSIX shell script")
	}
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	scriptPath := filepath.Join(dir, "ffprobe")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(argsPath) + "\nprintf '%s\\n' '{\"format\":{\"format_name\":\"matroska\"}}'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil { //nolint:gosec // G306: test helper script must be executable
		t.Fatal(err)
	}

	input := filepath.Join(dir, "input video.mkv")
	got, err := Inspect(context.Background(), scriptPath, input)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != input || got.Format != "matroska" {
		t.Fatalf("unexpected media info: %#v", got)
	}
	args, err := os.ReadFile(argsPath) //nolint:gosec // G304: path comes from t.TempDir, safe by construction
	if err != nil {
		t.Fatal(err)
	}
	want := "-v\nerror\n-print_format\njson\n-show_format\n-show_streams\n-show_chapters\n" + input + "\n"
	if string(args) != want {
		t.Fatalf("arguments:\n%s\nwant:\n%s", args, want)
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// A wrapper probe that exits while a descendant still holds its output pipes
// must yield its complete JSON.
func TestInspectToleratesDescendantHeldPipes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake executable")
	}
	script, target := spawnHeldPipeProbe(t, t.TempDir())
	shortenProbeWaitDelay(t)

	started := time.Now()
	info, err := Inspect(context.Background(), script, target)
	if elapsed := time.Since(started); err != nil || elapsed > 5*time.Second {
		t.Fatalf("Inspect = %v after %s", err, elapsed)
	}
	if len(info.VideoStreams) != 1 || info.VideoStreams[0].Codec != "hevc" {
		t.Fatalf("info from wrapper probe: %#v", info)
	}
}

// Canceling a file queue relies on this: its check probes every file.
func TestInspectCancelBoundsHeldPipes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake executable")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "wrapper-ffprobe")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\necho late\n"), 0o755); err != nil { //nolint:gosec // G306: executable bit required for the fake probe
		t.Fatal(err)
	}
	shortenProbeWaitDelay(t)

	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(50*time.Millisecond, cancel)
	defer timer.Stop()
	started := time.Now()
	_, err := Inspect(ctx, script, filepath.Join(dir, "input.mkv"))
	if elapsed := time.Since(started); !errors.Is(err, context.Canceled) || elapsed > 5*time.Second {
		t.Fatalf("err = %v after %s; want context.Canceled within the WaitDelay bound", err, elapsed)
	}
}

// TestInspectIgnoresStderrNoise pins that warnings ffprobe prints on stderr
// while exiting 0 do not corrupt the JSON document, and that stderr still
// reaches the error message when ffprobe fails.
func TestInspectIgnoresStderrNoise(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper is a POSIX shell script")
	}
	tests := []struct {
		name    string
		script  string
		wantErr string
	}{
		{
			name:   "stderr noise with success",
			script: "#!/bin/sh\necho '[h264 @ 0x1] error while decoding MB' >&2\nprintf '%s\\n' '{\"format\":{\"format_name\":\"matroska\"}}'\n",
		},
		{
			name:    "failure keeps stderr",
			script:  "#!/bin/sh\necho 'no such file' >&2\necho '{}'\nexit 1\n",
			wantErr: "no such file",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scriptPath := filepath.Join(dir, "ffprobe")
			if err := os.WriteFile(scriptPath, []byte(tc.script), 0o755); err != nil { //nolint:gosec // G306: test helper script must be executable
				t.Fatal(err)
			}
			got, err := Inspect(context.Background(), scriptPath, filepath.Join(dir, "in.mkv"))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "{}") {
					t.Fatalf("error = %v, want stderr %q only", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Format != "matroska" {
				t.Fatalf("format = %q", got.Format)
			}
		})
	}
}

func TestParseSeparatesAttachedPictures(t *testing.T) {
	got, err := Parse([]byte(`{"streams":[
	  {"index":0,"codec_name":"mp3","codec_type":"audio","sample_rate":"44100","channels":2},
	  {"index":1,"codec_name":"mjpeg","codec_type":"video","width":500,"height":500,"disposition":{"attached_pic":1}}
	],"format":{"format_name":"mp3","duration":"10"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.VideoStreams) != 0 || len(got.CoverArtStreams) != 1 || got.CoverArtStreams[0].Index != 1 {
		t.Fatalf("cover art must not count as video: %#v", got)
	}
	if _, ok := got.PrimaryVideo(); ok {
		t.Fatal("an audio file with cover art has no primary video")
	}
}

func TestParseVideoRotation(t *testing.T) {
	tests := []struct {
		name   string
		stream string
		want   int
	}{
		{"none", `{"index":0,"codec_type":"video"}`, 0},
		{"display matrix -90", `{"index":0,"codec_type":"video","side_data_list":[{"side_data_type":"Display Matrix","rotation":-90}]}`, 270},
		{"display matrix 90", `{"index":0,"codec_type":"video","side_data_list":[{"side_data_type":"Display Matrix","rotation":90}]}`, 90},
		{"side data without rotation", `{"index":0,"codec_type":"video","side_data_list":[{"side_data_type":"Other"}]}`, 0},
		{"legacy rotate tag", `{"index":0,"codec_type":"video","tags":{"rotate":"90"}}`, 270},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse([]byte(`{"streams":[` + tc.stream + `],"format":{}}`))
			if err != nil {
				t.Fatal(err)
			}
			if got.VideoStreams[0].Rotation != tc.want {
				t.Fatalf("rotation = %d, want %d", got.VideoStreams[0].Rotation, tc.want)
			}
		})
	}
}

func TestParseStreamDetails(t *testing.T) {
	got, err := Parse([]byte(`{"streams":[
	  {"index":0,"codec_name":"hevc","codec_type":"video","width":3840,"height":2160,"bit_rate":"7000000",
	   "color_space":"bt2020nc","color_transfer":"smpte2084","color_primaries":"bt2020","tags":{"LANGUAGE":"eng","title":"Main"}},
	  {"index":1,"codec_name":"opus","codec_type":"audio","channels":6,"channel_layout":"5.1(side)","bit_rate":"192000","tags":{"language":"jpn"}},
	  {"index":2,"codec_name":"subrip","codec_type":"subtitle","tags":{"language":"fra","title":"Forced"}}
	],"format":{"format_name":"matroska,webm","size":"123456","duration":"10"}}`))
	if err != nil {
		t.Fatal(err)
	}
	v, a, s := got.VideoStreams[0], got.AudioStreams[0], got.SubtitleStreams[0]
	if got.Size != 123456 || v.Bitrate != 7000000 || v.Language != "eng" || v.Title != "Main" || !v.IsHDR() || v.ColorPrimaries != "bt2020" {
		t.Fatalf("video/format details: size=%d %#v", got.Size, v)
	}
	if a.ChannelLayout != "5.1(side)" || a.Bitrate != 192000 || a.Language != "jpn" {
		t.Fatalf("audio details: %#v", a)
	}
	if s.Language != "fra" || s.Title != "Forced" {
		t.Fatalf("subtitle details: %#v", s)
	}
}

func TestParseChapters(t *testing.T) {
	t.Parallel()
	chapter := func(start, end, title string) string {
		tags := ""
		if title != "" {
			tags = `, "tags": {"title": "` + title + `"}`
		}
		endField := ""
		if end != "" {
			endField = `, "end_time": "` + end + `"`
		}
		return `{"id": 1, "time_base": "1/1000", "start_time": "` + start + `"` + endField + tags + `}`
	}
	doc := func(startTime string, chapters ...string) []byte {
		return []byte(`{"streams": [], "format": {"format_name": "matroska,webm", "duration": "100.000", "start_time": "` +
			startTime + `"}, "chapters": [` + strings.Join(chapters, ",") + `]}`)
	}
	s := time.Second
	tests := []struct {
		name         string
		data         []byte
		want         []model.Chapter
		wantReported int
	}{
		{
			name: "titled chapters",
			data: doc("0.000000", chapter("0.000", "10.000", "Intro"), chapter("10.000", "60.000", "Main")),
			want: []model.Chapter{{Title: "Intro", Start: 0, End: 10 * s}, {Title: "Main", Start: 10 * s, End: 60 * s}},

			wantReported: 2,
		},
		{
			name:         "missing titles stay empty",
			data:         doc("0.000000", chapter("0.000", "5.000", ""), chapter("5.000", "9.000", "  ")),
			want:         []model.Chapter{{Start: 0, End: 5 * s}, {Start: 5 * s, End: 9 * s}},
			wantReported: 2,
		},
		{
			name: "start_time is subtracted so Start is the -ss that lands on the chapter",
			data: doc("1.500000", chapter("2.000", "5.000", "A")),
			want: []model.Chapter{{Title: "A", Start: 500 * time.Millisecond, End: 3500 * time.Millisecond}},

			wantReported: 1,
		},
		{
			name: "a negative start_time shifts chapters later",
			data: doc("-0.023000", chapter("0.000", "2.000", "A")),
			want: []model.Chapter{{Title: "A", Start: 23 * time.Millisecond, End: 2023 * time.Millisecond}},

			wantReported: 1,
		},
		{
			name: "chapters before the origin clamp to zero",
			data: doc("3.000000", chapter("1.000", "6.000", "A")),
			want: []model.Chapter{{Title: "A", Start: 0, End: 3 * s}},

			wantReported: 1,
		},
		{
			name:         "unsorted input is sorted by start",
			data:         doc("0", chapter("20.000", "30.000", "B"), chapter("0.000", "20.000", "A")),
			want:         []model.Chapter{{Title: "A", Start: 0, End: 20 * s}, {Title: "B", Start: 20 * s, End: 30 * s}},
			wantReported: 2,
		},
		{
			name: "a missing end runs to the next chapter, the last one to the media end",
			data: doc("0", chapter("0.000", "N/A", "A"), chapter("40.000", "", "B")),
			want: []model.Chapter{{Title: "A", Start: 0, End: 40 * s}, {Title: "B", Start: 40 * s, End: 100 * s}},

			wantReported: 2,
		},
		{
			name:         "an end before the start counts as missing",
			data:         doc("0", chapter("10.000", "5.000", "A"), chapter("30.000", "", "B")),
			want:         []model.Chapter{{Title: "A", Start: 10 * s, End: 30 * s}, {Title: "B", Start: 30 * s, End: 100 * s}},
			wantReported: 2,
		},
		{
			name:         "zero-length chapters are kept as markers",
			data:         doc("0", chapter("10.000", "10.000", "Marker")),
			want:         []model.Chapter{{Title: "Marker", Start: 10 * s, End: 10 * s}},
			wantReported: 1,
		},
		{
			name:         "overlapping chapters are reported as they are",
			data:         doc("0", chapter("0.000", "30.000", "A"), chapter("20.000", "50.000", "B")),
			want:         []model.Chapter{{Title: "A", Start: 0, End: 30 * s}, {Title: "B", Start: 20 * s, End: 50 * s}},
			wantReported: 2,
		},
		{
			name:         "ends clamp to the media duration",
			data:         doc("0", chapter("90.000", "250.000", "Tail")),
			want:         []model.Chapter{{Title: "Tail", Start: 90 * s, End: 100 * s}},
			wantReported: 1,
		},
		{
			name:         "unusable chapters are dropped but still counted as reported",
			data:         doc("0", chapter("N/A", "5.000", "Bad"), chapter("150.000", "160.000", "Past the end"), chapter("1.000", "2.000", "Good")),
			want:         []model.Chapter{{Title: "Good", Start: 1 * s, End: 2 * s}},
			wantReported: 3,
		},
		{
			name:         "no chapters",
			data:         doc("0"),
			want:         nil,
			wantReported: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := Parse(tt.data)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Chapters, tt.want) {
				t.Errorf("chapters = %#v\nwant       %#v", got.Chapters, tt.want)
			}
			if got.ChapterCount != tt.wantReported {
				t.Errorf("ChapterCount = %d, want %d", got.ChapterCount, tt.wantReported)
			}
		})
	}
}

func TestParseWithoutChaptersKeyHasNone(t *testing.T) {
	t.Parallel()
	got, err := Parse([]byte(`{"streams": [], "format": {"format_name": "mp4", "duration": "5"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Chapters != nil || got.ChapterCount != 0 {
		t.Fatalf("absent chapters must yield none: %#v", got)
	}
}

// TestInspectChaptersFollowStartTime pins the chapter timeline against
// real files: ffprobe reports chapter times on the container clock, and
// the chapter at 2.000s must land where ffmpeg's input-side -ss reaches
// it — container time minus format.start_time — for both Matroska and
// MP4, with and without a timestamp offset (which moves start_time to
// ~1.98s while the authored chapter times stay put).
func TestInspectChaptersFollowStartTime(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (real ffmpeg + ffprobe)")
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	meta := dir + "/chapters.txt"
	const metadata = ";FFMETADATA1\n" +
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=2000\ntitle=Intro\n" +
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=2000\nEND=5000\ntitle=Main\n" +
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=5000\nEND=8000\n"
	if err := os.WriteFile(meta, []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, ext := range []string{"mkv", "mp4"} {
		for _, offset := range []string{"0", "2"} {
			t.Run(ext+" offset "+offset, func(t *testing.T) {
				input := dir + "/in-" + offset + "." + ext
				generate := exec.CommandContext(context.Background(), ffmpegPath, //nolint:gosec // G204: locally discovered FFmpeg on t.TempDir files
					"-hide_banner", "-loglevel", "error", "-y",
					"-f", "lavfi", "-i", "testsrc2=duration=8:size=160x120:rate=10",
					"-f", "lavfi", "-i", "sine=duration=8",
					"-i", meta, "-map_metadata", "2", "-map", "0:v", "-map", "1:a",
					"-c:v", "mpeg4", "-c:a", "aac", "-output_ts_offset", offset, input)
				if out, err := generate.CombinedOutput(); err != nil {
					t.Fatalf("generating test media: %v: %s", err, out)
				}
				probe := exec.CommandContext(context.Background(), ffprobePath, //nolint:gosec // G204: locally discovered ffprobe
					"-v", "error", "-show_entries", "format=start_time", "-of", "default=nw=1:nk=1", input)
				out, err := probe.Output()
				if err != nil {
					t.Fatal(err)
				}
				startTime, ok := parseSeconds(strings.TrimSpace(string(out)))
				if !ok {
					t.Fatalf("unparsable start_time %q", out)
				}

				info, err := Inspect(context.Background(), ffprobePath, input)
				if err != nil {
					t.Fatal(err)
				}
				if len(info.Chapters) != 3 {
					t.Fatalf("chapters = %#v, want 3", info.Chapters)
				}
				if got := info.Chapters[0].Title; got != "Intro" {
					t.Errorf("first title = %q", got)
				}
				want := 2*time.Second - startTime
				if got := info.Chapters[1].Start; got < want-2*time.Millisecond || got > want+2*time.Millisecond {
					t.Errorf("chapter 2 starts at %s, want %s (2s - start_time %s)", got, want, startTime)
				}
				for i, c := range info.Chapters {
					if c.End < c.Start || c.End > info.Duration {
						t.Errorf("chapter %d range [%s, %s] outside [start, duration %s]", i, c.Start, c.End, info.Duration)
					}
				}
			})
		}
	}
}
