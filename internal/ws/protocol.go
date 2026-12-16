// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"regexp"
	"strings"
)

var (
	// ansiCSIRe matches CSI sequences (ESC [ ... final-byte), e.g. cursor
	// positioning and erase-in-line. ansiOSCRe matches OSC sequences
	// (ESC ] ... BEL), e.g. window-title sets emitted by cmd.exe.
	ansiCSIRe = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)
	ansiOSCRe = regexp.MustCompile(`\x1b\][^\x07]*\x07`)
)

// stripANSI removes ANSI control sequences and stray NULs from terminal
// output so regex matching reflects what a human would see rather than the
// raw byte stream. Useful for prompt/chunk detection when the shell is
// repainting the screen (e.g. PowerShell progress bars).
//
// CSI/OSC sequences are replaced with a newline, not deleted outright. The
// last line of a grader response is often immediately followed - with no
// intervening \r\n - by a cursor-repositioning escape sequence and then
// the returning shell prompt (e.g. "...ZAXFM\x1b[18;1HC:\Windows\..."),
// since the terminal repaints in place rather than scrolling. Deleting the
// escape sequence outright would glue the prompt's leading characters onto
// the payload (both draw from an alphanumeric alphabet), and a greedy
// payload regex would silently absorb them. A newline is a real boundary
// the original stream never has mid-payload, so it can't be mistaken for
// payload content.
func stripANSI(s string) string {
	s = ansiOSCRe.ReplaceAllString(s, "\n")
	s = ansiCSIRe.ReplaceAllString(s, "\n")
	s = strings.ReplaceAll(s, "\x00", "")
	return s
}

func limitString(input string, max int) string {
	if max <= 0 {
		return input
	}
	runes := []rune(input)
	if len(runes) <= max {
		return input
	}
	return string(runes[:max]) + "...[truncated]"
}
