// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"strings"
	"testing"
	"time"
)

// A large result (well past the console's 1 MiB buffer cap) arriving in
// small fragments must be collected completely and quickly. Rescanning the
// whole buffer on every read made this quadratic, and the buffer trim lost
// the first markers.
func TestCollectRunnerOutput_LargeOutputIsLinearAndLossless(t *testing.T) {
	results := make([]CommandResult, 8)
	for i := range results {
		results[i] = CommandResult{Stdout: strings.Repeat(string(rune('a'+i)), streamCapBytes)}
	}
	payload := encodeMarkers(results) + "\r\nroot@vm:~# "
	if len(payload) <= maxBufferSize {
		t.Fatalf("payload is %d bytes, must exceed maxBufferSize (%d) to test the trim", len(payload), maxBufferSize)
	}
	const frag = 512
	steps := make([]scriptStep, 0, len(payload)/frag+1)
	for i := 0; i < len(payload); i += frag {
		steps = append(steps, scriptStep{0, payload[i:min(i+frag, len(payload))]})
	}
	console := dialTestConsole(t, scriptedServer(t, steps))
	defer console.Close()

	start := time.Now()
	out, sawEnd, err := collectRunnerOutput(console, 5*time.Second, time.Now().Add(30*time.Second))
	if err != nil || !sawEnd {
		t.Fatalf("want the end marker, got sawEnd=%v err=%v", sawEnd, err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("collecting %d bytes took %v", len(payload), elapsed)
	}
	got, err := decodeInlineResults(stripANSI(out), len(results))
	if err != nil {
		t.Fatalf("collected output does not decode (data lost?): %v", err)
	}
	for i := range results {
		if got[i] != results[i] {
			t.Fatalf("command %d differs after collection", i)
		}
	}
}

// "G:END:1" is only the end once a non-digit follows: with 12 commands the
// count can arrive split across reads.
func TestCollectRunnerOutput_SplitEndMarker(t *testing.T) {
	results := make([]CommandResult, 12)
	full := encodeMarkers(results)
	cut := strings.LastIndex(full, "G:END:1") + len("G:END:1")
	steps := []scriptStep{
		{0, full[:cut]},
		{300 * time.Millisecond, full[cut:] + "\r\n$ "},
	}
	console := dialTestConsole(t, scriptedServer(t, steps))
	defer console.Close()

	out, sawEnd, err := collectRunnerOutput(console, 5*time.Second, time.Now().Add(10*time.Second))
	if err != nil || !sawEnd {
		t.Fatalf("want the end marker, got sawEnd=%v err=%v", sawEnd, err)
	}
	if _, err := decodeInlineResults(stripANSI(out), 12); err != nil {
		t.Fatalf("stopped at a partial end marker: %v", err)
	}
}
