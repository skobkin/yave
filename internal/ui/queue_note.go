package ui

import (
	"fmt"
	"regexp"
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
	// "[libx264 @ 0x55…] " and the like name a part of FFmpeg, not the fault.
	ffmpegTags = regexp.MustCompile(`^(\[[^\]]* @ [^\]]*\] *)+`)
	// What FFmpeg prints after any failure, and its closing statistics.
	ffmpegTrailer = regexp.MustCompile(`^(frame=|Conversion failed!|Nothing was written into output file|Task finished with error|Terminating thread|frame [IPB]:|kb/s:|Qavg:)`)
	// Printed by successful runs too.
	ffmpegNoise = regexp.MustCompile(`^Could not find codec parameters`)
	ffmpegError = regexp.MustCompile(`(?i)error|invalid|fail|unable|cannot|could not|not divisible|not found|doesn't support|not (currently )?supported|unsupported|are supported|no such|no space|no va display|permission denied|unknown`)
)

// failureCause picks the line that says why from FFmpeg's error output, fed to
// it line by line: the first that reads like an error, else the last.
type failureCause struct{ first, last string }

func (c *failureCause) add(line string) {
	// Indented lines describe the streams.
	if strings.HasPrefix(line, " ") {
		return
	}
	line = strings.TrimSpace(ffmpegTags.ReplaceAllString(strings.TrimSpace(line), ""))
	if line == "" || ffmpegTrailer.MatchString(line) || ffmpegNoise.MatchString(line) {
		return
	}
	c.last = line
	if c.first == "" && ffmpegError.MatchString(line) {
		c.first = line
	}
}

func (c failureCause) String() string {
	if c.first != "" {
		return c.first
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
	rest = strings.ReplaceAll(rest, input+": ", "")
	rest = strings.ReplaceAll(rest, input, "the input")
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
