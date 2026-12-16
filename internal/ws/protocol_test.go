// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"strings"
	"testing"
)

const helloStr = "hello"

// TestStripANSI_DoesNotGlueAcrossRemovedEscapeSequence covers the actual
// root cause of a real grading incident: a cursor-repositioning CSI
// sequence sitting directly between the last payload line of a response and
// the terminal's returning shell prompt, with no \r\n in between (this is
// how a real SAC/EMS console emits it - the terminal repaints in place
// rather than scrolling). Deleting the escape sequence outright glues the
// chunk payload's last character onto the prompt's first character
// (both draw from the same alphanumeric alphabet), which a
// greedy payload match then silently absorbs into the chunk - corrupting the
// decoded payload by a few bits.
func TestStripANSI_DoesNotGlueAcrossRemovedEscapeSequence(t *testing.T) {
	in := "OUT:0:ABCDEFGH\x1b[18;1HC:\\Windows\\System32>"
	got := stripANSI(in)
	if strings.Contains(got, "ABCDEFGHC") {
		t.Fatalf("stripANSI glued the prompt's leading character onto the chunk payload: %q", got)
	}
}

func TestLimitString(t *testing.T) {
	if got := limitString(helloStr, 10); got != helloStr {
		t.Errorf("got %q", got)
	}
	if got := limitString("hello world", 5); got != "hello...[truncated]" {
		t.Errorf("got %q", got)
	}
	if got := limitString(helloStr, 0); got != helloStr {
		t.Errorf("got %q for max=0", got)
	}
}
