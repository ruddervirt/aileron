// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"bytes"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// gEndDoneRe matches a complete end marker: the count must be followed by
// a non-digit, so a partly received "G:END:1" of "G:END:12" is not taken
// as the end.
var gEndDoneRe = regexp.MustCompile(`G:END:\d+\D`)

// errNoRunnerProgress is returned by collectRunnerOutput when window passed
// without a newly finished runner marker.
var errNoRunnerProgress = fmt.Errorf("grader runner made no progress")

// collectRunnerOutput collects console output after the runner was started
// until its end marker arrives. It returns everything collected and
// whether the end marker was seen. It stops early, without error, once
// window passes without a new runner marker, or at deadline; the error
// return is only for console failures.
//
// The work is linear in the output size. Complete lines are moved out of
// the console buffer as they arrive and scanned once; only the partial last
// line stays behind. Matching the whole, growing buffer on every read made
// large outputs quadratic (a 1 MB stdout pegged a core and missed the
// deadline). The console buffer normally drops old data past
// maxBufferSize; trimming is off while collecting, because a grader that
// falls behind (a throttled pod) must not lose markers. The runner's
// per-stream cap (streamCapBytes) bounds what can pile up.
func collectRunnerOutput(console *wsConsole, window time.Duration, deadline time.Time) (string, bool, error) {
	console.setKeepAll(true)
	defer console.setKeepAll(false)
	var collected strings.Builder
	start := time.Now()
	markers, lastProgress, lastLog := 0, start, start

	for {
		console.mu.Lock()
		data := console.buf.Bytes()
		var lines string
		if nl := bytes.LastIndexByte(data, '\n'); nl >= 0 {
			lines = string(data[:nl+1])
			console.buf.Next(nl + 1)
		}
		partial := console.buf.String()
		console.mu.Unlock()

		if lines != "" {
			collected.WriteString(lines)
			stripped := stripANSI(lines)
			if n := len(gAnyRe.FindAllStringIndex(stripped, -1)); n > 0 {
				markers += n
				lastProgress = time.Now()
			}
			if gEndDoneRe.MatchString(stripped) {
				return collected.String() + takeBuffer(console), true, nil
			}
		}
		// The end marker is usually followed by the prompt on the same
		// line (no newline after it), so it can sit in the partial line.
		if gEndDoneRe.MatchString(stripANSI(partial)) {
			return collected.String() + takeBuffer(console), true, nil
		}

		if time.Since(lastLog) >= time.Minute {
			slog.Info("grader runner still running", "markers", markers, "bytes", collected.Len(), "elapsed", time.Since(start).Round(time.Second))
			lastLog = time.Now()
		}

		limit := lastProgress.Add(window)
		if deadline.Before(limit) {
			limit = deadline
		}
		remaining := time.Until(limit)
		if remaining <= 0 {
			return collected.String() + takeBuffer(console), false, nil
		}

		if err := console.getReadErr(); err != nil {
			return collected.String() + takeBuffer(console), false, fmt.Errorf("console read error while collecting grader output: %w", err)
		}
		select {
		case <-time.After(minDuration(remaining, 500*time.Millisecond)):
		case <-console.updates:
		case <-console.done:
			if err := console.getReadErr(); err != nil {
				return collected.String() + takeBuffer(console), false, err
			}
			return collected.String() + takeBuffer(console), false, fmt.Errorf("console closed while collecting grader output")
		}
	}
}

// outputTail returns the end of collected output, stripped of escape
// sequences, for error messages.
func outputTail(out string) string {
	s := strings.TrimSpace(stripANSI(out))
	if len(s) > 200 {
		s = "..." + s[len(s)-200:]
	}
	return s
}

// takeBuffer returns and clears what is still in the console buffer.
func takeBuffer(console *wsConsole) string {
	console.mu.Lock()
	defer console.mu.Unlock()
	s := console.buf.String()
	console.buf.Reset()
	return s
}
