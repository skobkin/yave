package ui

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A queue row has room for one short line, so it says why a file failed, not
// which file or with what exit status. The log keeps the full text.

// noteError is a failure told shortly. full is what the log says.
type noteError struct {
	note string
	full error
}

func (e *noteError) Error() string { return e.note }

func (e *noteError) Unwrap() error { return e.full }

var (
	// "[libx264 @ 0x55…] " and the like, ahead of a message, name the part of
	// FFmpeg that says it.
	ffmpegTags    = regexp.MustCompile(`^(\[[^\]]* @ [^\]]*\] *)+`)
	ffmpegTagName = regexp.MustCompile(`\[([^\]@]*) @ `)
	// What FFmpeg prints after any failure, and its closing statistics, whose
	// sizes are in kB before FFmpeg 7.
	ffmpegTrailer = regexp.MustCompile(`^(frame=|Conversion failed!|Nothing was written into output file|Task finished with error|Terminating thread|frame [IPB]:|kb/s:|Qavg:|video:\d+(KiB|kB) )`)
	// A warning, printed by successful runs too, or a heading that only echoes
	// a path.
	ffmpegNoise = regexp.MustCompile(`^(Could not find codec parameters|(Input|Output) #|Svt\[warn\])`)
	// Says which file, not why, or what followed from an earlier fault.
	ffmpegSummary = regexp.MustCompile(`^(Error opening (input|output) files?\b|Cannot determine format of input |Could not open encoder before EOF)`)
	ffmpegError   = regexp.MustCompile(`(?i)error|invalid|fail|unable|cannot|could not|not divisible|not found|doesn't support|not (currently )?supported|unsupported|are supported|no such|no space|no va display|permission denied|unknown`)

	// The input's format and codecs, which name its demuxer and decoders.
	ffmpegInputFormat = regexp.MustCompile(`^Input #\d+, (.+?), from '`)
	ffmpegInputCodec  = regexp.MustCompile(`^\s+Stream #\d+:\d+.*?: (?:Video|Audio|Subtitle): (\w+)`)
	// "(av1 (libdav1d) -> ": the decoder, where it is not the native one.
	ffmpegDecoder = regexp.MustCompile(`-> #\d+:\d+ \(\w+ \(([\w-]+)\) -> `)
)

// failureCause picks the line that says why from FFmpeg's error output, fed to
// it line by line. A damaged source makes its demuxer and decoders complain
// without stopping anything, so their errors count only when nothing else
// does; then come the lines that only name a file or a consequence, then the
// last line.
type failureCause struct {
	// The first error of each kind of speaker, in order.
	errors        []ffmpegLine
	summary, last string
	inInput       bool
	source        map[string]bool // names of the input's demuxer and decoders
}

type ffmpegLine struct{ tags, message string }

// maxSpeakers bounds what a long run's output can make failureCause keep.
const maxSpeakers = 64

func (c *failureCause) add(line string) {
	c.learnSource(line)
	// Indented lines describe the streams.
	if strings.HasPrefix(line, " ") {
		return
	}
	line = strings.TrimSpace(line)
	prefix := ffmpegTags.FindString(line)
	message := strings.TrimSpace(line[len(prefix):])
	if message == "" || ffmpegTrailer.MatchString(message) || ffmpegNoise.MatchString(message) {
		return
	}
	c.last = message
	if !ffmpegError.MatchString(message) {
		return
	}
	if ffmpegSummary.MatchString(message) {
		if c.summary == "" {
			c.summary = message
		}
		return
	}
	var names []string
	for _, match := range ffmpegTagName.FindAllStringSubmatch(prefix, -1) {
		names = append(names, match[1])
	}
	tags := strings.Join(names, " ")
	seen := slices.ContainsFunc(c.errors, func(e ffmpegLine) bool { return e.tags == tags })
	if !seen && len(c.errors) < maxSpeakers {
		c.errors = append(c.errors, ffmpegLine{tags, message})
	}
}

func (c *failureCause) learnSource(line string) {
	name := func(n string) {
		if c.source == nil {
			c.source = map[string]bool{}
		}
		c.source[n] = true
	}
	switch {
	case strings.HasPrefix(line, "Input #"):
		c.inInput = true
		if match := ffmpegInputFormat.FindStringSubmatch(line); match != nil {
			name(match[1])
		}
	case strings.HasPrefix(line, "Output #"), strings.HasPrefix(line, "Stream mapping:"):
		c.inInput = false
	}
	if match := ffmpegInputCodec.FindStringSubmatch(line); c.inInput && match != nil {
		name(match[1])
	}
	if match := ffmpegDecoder.FindStringSubmatch(line); match != nil && match[1] != "native" {
		name(match[1])
	}
}

// fromSource reports whether a line was said by what reads the input. This is
// judged at the end: FFmpeg complains about a file before describing it.
func (c *failureCause) fromSource(tags string) bool {
	return slices.ContainsFunc(strings.Fields(tags), func(tag string) bool {
		for _, prefix := range []string{"in#", "vist#", "aist#", "sist#", "dec:"} {
			if strings.HasPrefix(tag, prefix) {
				return true
			}
		}
		// "NULL" is the parser ahead of a decoder.
		return tag == "NULL" || c.source[tag]
	})
}

func (c *failureCause) String() string {
	for _, e := range c.errors {
		if !c.fromSource(e.tags) {
			return e.message
		}
	}
	switch {
	case len(c.errors) > 0:
		return c.errors[0].message
	case c.summary != "":
		return c.summary
	}
	return c.last
}

// shortReason is reason as a row or a list shows it for input: without the
// input's own path, and for a failed probe only the cause.
func shortReason(reason, input string) string {
	probe := fmt.Sprintf("inspect media %q", input)
	rest, probed := strings.CutPrefix(reason, probe+" with ffprobe: ")
	if !probed {
		rest, probed = strings.CutPrefix(reason, probe+": ")
	}
	rest = withoutPath(rest, input)
	if probed {
		var cause failureCause
		for _, line := range strings.Split(rest, "\n") {
			cause.add(line)
		}
		if picked := cause.String(); picked != "" {
			rest = picked
		}
	}
	return truncateReason(oneLine(rest))
}

// withoutPath drops "path: " and calls any other mention of path "the input".
// Only the whole path counts, as other files' paths may start or end with it.
// No pattern is built from path: a file name may be any bytes.
func withoutPath(reason, path string) string {
	if path == "" {
		return reason
	}
	var out strings.Builder
	done := 0 // how much of reason is in out
	for from := 0; ; {
		i := strings.Index(reason[from:], path)
		if i < 0 {
			break
		}
		start, end := from+i, from+i+len(path)
		from = start + 1
		if start < done || !pathStartsAt(reason, start) || !pathEndsAt(reason, end) {
			continue
		}
		out.WriteString(reason[done:start])
		if strings.HasPrefix(reason[end:], ": ") {
			end += len(": ")
		} else {
			out.WriteString("the input")
		}
		done, from = end, end
	}
	return out.String() + reason[done:]
}

func pathStartsAt(s string, i int) bool {
	return i == 0 || strings.IndexByte("\n \"'(", s[i-1]) >= 0
}

func pathEndsAt(s string, i int) bool {
	rest := s[i:]
	switch {
	case rest == "", strings.IndexByte("\n\"':)", rest[0]) >= 0:
		return true
	default: // a sentence's final dot
		return rest == "." || strings.HasPrefix(rest, ".\n")
	}
}
