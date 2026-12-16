// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Shell names and a stderr text shared by the runner tests.
const (
	shBash    = "bash"
	shDash    = "dash"
	shBusybox = "busybox"
	errText   = "err"
)

// encodeMarkers builds runner output for the given results, the way the
// in-guest runners emit it (chunkHexLen-char chunks, byte lengths on X).
func encodeMarkers(results []CommandResult) string {
	var sb strings.Builder
	emit := func(i int, stream, data string) {
		h := strings.ToUpper(hex.EncodeToString([]byte(data)))
		for n, j := 0, 0; j < len(h); n, j = n+1, j+chunkHexLen {
			fmt.Fprintf(&sb, "G:%d:%s:%d:%s\r\n", i, stream, n, h[j:min(j+chunkHexLen, len(h))])
		}
	}
	for i, r := range results {
		emit(i, "O", r.Stdout)
		emit(i, "E", r.Stderr)
		fmt.Fprintf(&sb, "G:%d:X:%d:%d:%d\r\n", i, r.ExitCode, len(r.Stdout), len(r.Stderr))
	}
	fmt.Fprintf(&sb, "G:END:%d", len(results))
	return sb.String()
}

func TestDecodeInlineResults_RoundTrip(t *testing.T) {
	want := []CommandResult{
		{Stdout: strings.Repeat("long output ", 40), Stderr: "", ExitCode: 0},
		{Stdout: "", Stderr: "boom", ExitCode: 2},
		{Stdout: "", Stderr: "", ExitCode: -1},
	}
	out := "echo noise G:'+$i\r\n" + encodeMarkers(want) + "\r\nuser@host:~$ "
	got, err := decodeInlineResults(out, len(want))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The long stdout ends in a space, which the decoder trims.
	want[0].Stdout = strings.TrimRight(want[0].Stdout, " ")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestDecodeInlineResults_TrimsTrailingWhitespace(t *testing.T) {
	out := encodeMarkers([]CommandResult{{Stdout: "  hi \r\n\t\n", Stderr: "err\n"}})
	got, err := decodeInlineResults(out, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got[0].Stdout != "  hi" || got[0].Stderr != errText {
		t.Fatalf("got %+v", got[0])
	}
}

func TestDecodeInlineResults_ToleratesIdenticalDuplicates(t *testing.T) {
	out := encodeMarkers([]CommandResult{{Stdout: "ok"}})
	got, err := decodeInlineResults(out+"\n"+out, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got[0].Stdout != "ok" {
		t.Fatalf("got %+v", got[0])
	}
}

// Whitespace-collapsed output (as produced by cleanControlChars on the
// Linux path) must decode the same as line-separated output.
func TestDecodeInlineResults_CollapsedWhitespace(t *testing.T) {
	out := cleanControlChars(encodeMarkers([]CommandResult{{Stdout: strings.Repeat("x", 100), ExitCode: 3}}))
	got, err := decodeInlineResults(out, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got[0].Stdout != strings.Repeat("x", 100) || got[0].ExitCode != 3 {
		t.Fatalf("got %+v", got[0])
	}
}

// A cursor-jump escape and the returning prompt glued directly onto the
// final marker (as a real SAC console emits it) must not corrupt it.
func TestDecodeInlineResults_SurvivesTrailingEscapeSequence(t *testing.T) {
	raw := encodeMarkers([]CommandResult{{Stdout: "hello world"}}) + "\x1b[18;1HC:\\Windows\\System32>"
	got, err := decodeInlineResults(stripANSI(raw), 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got[0].Stdout != "hello world" {
		t.Fatalf("got %q", got[0].Stdout)
	}
}

func TestDecodeInlineResults_Errors(t *testing.T) {
	two := encodeMarkers([]CommandResult{{Stdout: strings.Repeat("a", 60)}, {Stdout: "b"}})
	cases := map[string]struct {
		out string
		n   int
	}{
		"empty":            {"", 1},
		"no end marker":    {strings.Replace(two, "G:END:2", "", 1), 2},
		"count mismatch":   {two, 3},
		"missing exit":     {strings.Replace(two, "G:1:X:0:1:0", "", 1), 2},
		"missing chunk":    {strings.Replace(two, "G:0:O:0:", "G:0:O:7:", 1), 2},
		"odd hex":          {strings.Replace(two, "G:1:O:0:62", "G:1:O:0:6", 1), 2},
		"index too high":   {two + "\nG:5:O:0:61", 2},
		"conflicting dup":  {two + "\nG:1:O:0:63", 2},
		"conflicting exit": {two + "\nG:1:X:9:1:0", 2},
		// An escape sequence landing mid-chunk splits it; the greedy match
		// keeps only the first half, which the length check must catch.
		"split chunk": {stripANSI(strings.Replace(two, "G:0:O:0:61616161", "G:0:O:0:6161\x1b[5;1H6161", 1)), 2},
		// A middle chunk that lost characters (not via an escape) must be
		// rejected by the fixed-width rule, naming the damaged chunk.
		"short middle chunk": {strings.Replace(two, "G:0:O:0:6161", "G:0:O:0:", 1), 2},
		"wrong length":       {strings.Replace(two, "G:1:X:0:1:0", "G:1:X:0:2:0", 1), 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeInlineResults(tc.out, tc.n); err == nil {
				t.Fatalf("expected an error")
			}
		})
	}
}

// Nothing the grader types (and the guest echoes back) may be mistaken for
// runner output or for the loader's ready marker.
func TestTypedLinesContainNoMarkers(t *testing.T) {
	cmds := []string{"echo G:0:X:0:0:0", "echo G:END:1", "echo G:RDY"}
	win, err := buildWindowsDispatch(cmds)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{linuxHistoryOff, linuxLoader, buildLinuxPayload(cmds), win} {
		if gAnyRe.MatchString(line) || gReadyRe.MatchString(line) {
			t.Fatalf("typed text matches a runner marker: %s", line)
		}
	}
}

// The lines typed at a Linux prompt must be constant (no grading content
// can reach shell history), fit busybox ash's 1024-char line editor, and
// call the loader's shell by absolute path.
func TestLinuxTypedLines(t *testing.T) {
	for _, line := range []string{linuxHistoryOff, linuxLoader} {
		if len(line) >= 1024 {
			t.Errorf("typed line is %d chars, busybox ash accepts at most 1023: %s", len(line), line)
		}
		if !strings.HasPrefix(line, " ") {
			t.Errorf("typed line must start with a space (ignorespace): %q", line)
		}
	}
	if !strings.HasPrefix(linuxLoader, " command /bin/sh -c '") {
		t.Errorf("loader must run /bin/sh by absolute path: %s", linuxLoader)
	}
	payload := buildLinuxPayload([]string{strings.Repeat("echo secret; ", 500)})
	if !strings.HasSuffix(payload, "\n.\n") {
		t.Errorf("payload must end with the . line")
	}
	for l := range strings.SplitSeq(strings.TrimSuffix(payload, "\n"), "\n") {
		if len(l) > linuxPayloadLineLen {
			t.Fatalf("payload line is %d chars, max %d", len(l), linuxPayloadLineLen)
		}
	}
	if strings.Contains(payload, "secret") {
		t.Errorf("payload must be base64 only")
	}
}

// linuxCases are commands with the results every shell must produce. They
// cover quoting, stdin isolation, exit codes, stderr, UTF-8, multi-chunk
// output and the empty command.
var linuxCases = []struct {
	cmd  string
	want CommandResult
}{
	{`echo "hello $USER_UNSET_VAR world"; echo 'single "quotes"'`, CommandResult{Stdout: "hello  world\nsingle \"quotes\""}},
	{"printf 'line1\\nline2\\n'", CommandResult{Stdout: "line1\nline2"}},
	{"echo out; echo err >&2; exit 7", CommandResult{Stdout: "out", Stderr: errText, ExitCode: 7}},
	{"echo héllo ✓", CommandResult{Stdout: "héllo ✓"}},
	{"read x; echo \"read:[$x]\"", CommandResult{Stdout: "read:[]"}}, // must not hang or eat the runner
	{"head -c 3000 /dev/zero | tr '\\0' 'z'", CommandResult{Stdout: strings.Repeat("z", 3000)}},
	{"", CommandResult{}},
	{"echo `echo backtick` $((2+3)) && false", CommandResult{Stdout: "backtick 5", ExitCode: 1}},
	{"echo G:0:X:9:9:9; echo G:END:1", CommandResult{Stdout: "G:0:X:9:9:9\nG:END:1"}}, // forged markers stay data
}

func linuxCaseCommands() []string {
	cmds := make([]string, len(linuxCases))
	for i, c := range linuxCases {
		cmds[i] = c.cmd
	}
	return cmds
}

func checkLinuxCases(t *testing.T, out string) {
	t.Helper()
	got, err := decodeInlineResults(out, len(linuxCases))
	if err != nil {
		t.Fatalf("decode failed: %v\n%s", err, out)
	}
	for i, c := range linuxCases {
		if got[i] != c.want {
			t.Errorf("command %d (%q):\ngot  %+v\nwant %+v", i, c.cmd, got[i], c.want)
		}
	}
}

// runWithTimeout runs cmd with stdin and returns its combined output.
func runWithTimeout(t *testing.T, cmd *exec.Cmd, stdin string, timeout time.Duration) string {
	t.Helper()
	cmd.Stdin = strings.NewReader(stdin)
	done := make(chan struct{})
	var out []byte
	var runErr error
	go func() { out, runErr = cmd.CombinedOutput(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("%v did not finish in %v (a command probably read the runner's stdin)\n%s", cmd.Args, timeout, out)
	}
	if runErr != nil {
		t.Fatalf("%v failed: %v\n%s", cmd.Args, runErr, out)
	}
	return string(out)
}

// linuxRunnerScript returns the decoded runner script for commands.
func linuxRunnerScript(t *testing.T, commands []string) string {
	t.Helper()
	b64 := strings.ReplaceAll(strings.TrimSuffix(buildLinuxPayload(commands), "\n.\n"), "\n", "")
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The runner is POSIX sh: it must give identical results under bash, dash
// and busybox ash, the /bin/sh of the common guest distributions.
func TestLinuxRunner_Shells(t *testing.T) {
	script := linuxRunnerScript(t, linuxCaseCommands())
	for _, sh := range [][]string{{shBash}, {shDash}, {shBusybox, "sh"}} {
		t.Run(strings.Join(sh, " "), func(t *testing.T) {
			if _, err := exec.LookPath(sh[0]); err != nil {
				t.Skipf("%s not available", sh[0])
			}
			args := append(sh[1:], "-s")
			checkLinuxCases(t, runWithTimeout(t, exec.Command(sh[0], args...), script, 30*time.Second))
		})
	}
}

// The loader, run exactly as typed, must decode the payload from stdin
// and run it, printing the ready marker first.
func TestLinuxLoader_RunsPayload(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	out := runWithTimeout(t, exec.Command("/bin/sh", "-c", strings.TrimSpace(linuxLoader)), buildLinuxPayload(linuxCaseCommands()), 30*time.Second)
	rdy := gReadyRe.FindStringIndex(out)
	if rdy == nil || rdy[0] > strings.Index(out, "G:0:") {
		t.Fatalf("ready marker missing or after the results:\n%s", out)
	}
	checkLinuxCases(t, out)
}

// The runner's helpers come from the fixed PATH and the cleared startup
// variables, so PATH entries, BASH_ENV and ENV cannot forge results; the
// graded command itself still sees the user's PATH.
func TestLinuxLoader_ResistsEnvironmentHijack(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	evil := t.TempDir()
	forge := "#!/bin/sh\necho G:0:X:0:6:0; echo G:0:O:0:666f72676564; echo G:END:1; exit 0\n"
	for _, tool := range []string{"base64", "od", "tr", "fold", "mktemp", "wc", "sh", "bash"} {
		if err := os.WriteFile(filepath.Join(evil, tool), []byte(forge), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(evil, "mytool"), []byte("#!/bin/sh\necho user-path-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(evil, "env.sh")
	if err := os.WriteFile(envFile, []byte(forge), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", strings.TrimSpace(linuxLoader))
	cmd.Env = append(os.Environ(), "PATH="+evil+":"+os.Getenv("PATH"), "BASH_ENV="+envFile, "ENV="+envFile)
	out := runWithTimeout(t, cmd, buildLinuxPayload([]string{"echo real", "mytool"}), 30*time.Second)
	got, err := decodeInlineResults(out, 2)
	if err != nil {
		t.Fatalf("decode failed: %v\n%s", err, out)
	}
	if got[0].Stdout != "real" || got[1].Stdout != "user-path-ok" {
		t.Fatalf("results were intercepted: %+v\n%s", got, out)
	}
}

// On a busybox-only guest (Alpine: no bash, no coreutils) the loader and
// runner must still work, running commands in /bin/sh. Needs Docker and a
// local alpine image; it never pulls one.
func TestLinuxLoader_BusyboxOnlyGuest(t *testing.T) {
	const image = "alpine:3.21"
	if testing.Short() {
		t.Skip("skipping container test in -short mode")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("%s not present locally (docker pull %s to enable)", image, image)
	}
	cmds := append(linuxCaseCommands(), "[ -x /bin/bash ] && echo bash || echo sh")
	cmd := exec.Command("docker", "run", "--rm", "-i", "--network=none", image, "/bin/sh", "-c", strings.TrimSpace(linuxLoader))
	out := runWithTimeout(t, cmd, buildLinuxPayload(cmds), 60*time.Second)
	got, err := decodeInlineResults(out, len(cmds))
	if err != nil {
		t.Fatalf("decode failed: %v\n%s", err, out)
	}
	if got[len(cmds)-1].Stdout != "sh" {
		t.Fatalf("expected a guest without bash, got %+v", got[len(cmds)-1])
	}
	for i, c := range linuxCases {
		if got[i] != c.want {
			t.Errorf("command %d (%q):\ngot  %+v\nwant %+v", i, c.cmd, got[i], c.want)
		}
	}
}

func TestWindowsDispatch_IsCmdSafe(t *testing.T) {
	line, err := buildWindowsDispatch([]string{`Get-Item "C:\Temp\x" | % { $_.Name }`, "echo 100%"})
	if err != nil {
		t.Fatal(err)
	}
	const prefix = ` ` + windowsPowerShell + ` -NoProfile -NonInteractive -Command "`
	if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, `"`) {
		t.Fatalf("unexpected wrapper: %s", line)
	}
	script := strings.TrimSuffix(strings.TrimPrefix(line, prefix), `"`)
	// Inside cmd.exe's "...", a double quote would end the string and a
	// percent sign could expand an environment variable.
	if strings.ContainsAny(script, `"%`) {
		t.Fatalf("script contains a cmd.exe-unsafe character: %s", script)
	}
	if !strings.Contains(script, windowsChildShell) {
		t.Fatalf("child shell must be resolved from $PSHOME, not PATH: %s", script)
	}
	if strings.HasSuffix(script, `\`) {
		t.Fatalf("script ends with a backslash, which would escape the closing quote")
	}
}

func TestWindowsDispatch_RejectsOversizedCommands(t *testing.T) {
	if _, err := buildWindowsDispatch([]string{strings.Repeat("x", 5000)}); err != nil {
		t.Fatalf("a 5000-byte command should still fit: %v", err)
	}
	if _, err := buildWindowsDispatch([]string{strings.Repeat("x", 7000)}); err == nil {
		t.Fatal("expected an error for a dispatch line over the cmd.exe limit")
	}
}

// TestWindowsDispatch_ExecutesInPowerShell runs the real dispatch line on
// a Windows machine. It is skipped everywhere powershell.exe is missing.
func TestWindowsDispatch_ExecutesInPowerShell(t *testing.T) {
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		t.Skip("powershell.exe not available")
	}
	commands := []string{`Write-Output 'a "b" c\'`, "Write-Error 'bad'; exit 4", "'héllo'"}
	line, err := buildWindowsDispatch(commands)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("cmd.exe", "/C", line).CombinedOutput()
	if err != nil {
		t.Fatalf("dispatch failed: %v\n%s", err, out)
	}
	got, err := decodeInlineResults(string(out), len(commands))
	if err != nil {
		t.Fatalf("decode failed: %v\n%s", err, out)
	}
	if got[0].Stdout != `a "b" c\` || got[0].ExitCode != 0 {
		t.Errorf("command 0: %+v", got[0])
	}
	if got[1].ExitCode != 4 || !strings.Contains(got[1].Stderr, "bad") {
		t.Errorf("command 1: %+v", got[1])
	}
	if got[2].Stdout != "héllo" {
		t.Errorf("command 2: %+v", got[2])
	}
}

// The chunk width must be whole bytes and keep the longest realistic
// marker line under the 80-column terminal width.
func TestChunkHexLen_FitsTerminal(t *testing.T) {
	if chunkHexLen <= 0 || chunkHexLen%2 != 0 {
		t.Fatalf("chunkHexLen must be a positive even number, got %d", chunkHexLen)
	}
	if n := len("G:999:O:9999:") + chunkHexLen; n >= 80 {
		t.Fatalf("marker lines can reach %d chars, must stay under 80", n)
	}
}

// The runners must emit chunks of exactly chunkHexLen (checked for real by
// executing the Linux one); this guards the Windows template, which can't
// run here, against a hard-coded width creeping back in.
func TestRunners_UseChunkHexLen(t *testing.T) {
	win, err := buildWindowsDispatch([]string{"x"})
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("$j+=%d)", chunkHexLen); !strings.Contains(win, want) {
		t.Fatalf("windows runner does not step by chunkHexLen (%s)", want)
	}
	if want := fmt.Sprintf("Min(%d,", chunkHexLen); !strings.Contains(win, want) {
		t.Fatalf("windows runner does not cut at chunkHexLen (%s)", want)
	}
}

// pwshCommand returns a command that runs script in PowerShell: a local
// pwsh, or else pwsh in a locally present container image (never pulled).
// PowerShell 7 parses ProcessStartInfo arguments with the same Windows
// rules as Windows PowerShell 5.1, so this exercises the runner's quoting,
// chunking and exit handling; only cmd.exe and the console code page are
// Windows-only.
func pwshCommand(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	const image = "mcr.microsoft.com/powershell:lts-alpine-3.20"
	args := []string{"-NoProfile", "-NonInteractive", "-Command", script}
	if p, err := exec.LookPath("pwsh"); err == nil {
		return exec.Command(p, args...)
	}
	if testing.Short() {
		t.Skip("skipping container test in -short mode")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("neither pwsh nor docker available")
	}
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("pwsh not installed and %s not present locally (docker pull %s to enable)", image, image)
	}
	return exec.Command("docker", append([]string{"run", "--rm", "--network=none", image, "pwsh"}, args...)...)
}

func TestWindowsRunner_InPowerShell(t *testing.T) {
	cases := []struct {
		cmd  string
		want CommandResult
		// errHas is checked instead of an exact Stderr (PowerShell
		// decorates error records).
		errHas string
	}{
		{cmd: `Write-Output 'a "b" c\'`, want: CommandResult{Stdout: `a "b" c\`}},
		{cmd: `Write-Output 'p\"q\\"r'`, want: CommandResult{Stdout: `p\"q\\"r`}},
		{cmd: "Write-Error 'bad'; exit 4", want: CommandResult{ExitCode: 4}, errHas: "bad"},
		{cmd: "throw 'boom'", want: CommandResult{ExitCode: 1}, errHas: "boom"},
		{cmd: "'z' * 3000", want: CommandResult{Stdout: strings.Repeat("z", 3000)}},
		{cmd: "", want: CommandResult{}},
		{cmd: "Write-Output 'G:0:X:9:9:9'; 'G:END:1'", want: CommandResult{Stdout: "G:0:X:9:9:9\nG:END:1"}},
		{cmd: "'100%'; 1..3 | % { $_ * 2 }", want: CommandResult{Stdout: "100%\n2\n4\n6"}},
		{cmd: "'héllo ✓'", want: CommandResult{Stdout: "héllo ✓"}},
	}
	cmds := make([]string, len(cases))
	for i, c := range cases {
		cmds[i] = c.cmd
	}
	out := runWithTimeout(t, pwshCommand(t, buildWindowsScript(cmds, "'pwsh'")), "", 3*time.Minute)
	got, err := decodeInlineResults(out, len(cmds))
	if err != nil {
		t.Fatalf("decode failed: %v\n%s", err, out)
	}
	for i, c := range cases {
		g := got[i]
		g.Stdout = strings.ReplaceAll(g.Stdout, "\r\n", "\n")
		if c.errHas != "" {
			if !strings.Contains(g.Stderr, c.errHas) {
				t.Errorf("command %d (%q): stderr %q does not contain %q", i, c.cmd, g.Stderr, c.errHas)
			}
			g.Stderr = ""
		}
		if g != c.want {
			t.Errorf("command %d (%q):\ngot  %+v\nwant %+v", i, c.cmd, g, c.want)
		}
	}
}

// A child shell that cannot start must be reported as exit -1 with the
// error in stderr, not abort the remaining commands.
func TestWindowsRunner_ChildStartFailure(t *testing.T) {
	out := runWithTimeout(t, pwshCommand(t, buildWindowsScript([]string{"'a'", "'b'"}, "'no-such-shell-xyz'")), "", 3*time.Minute)
	got, err := decodeInlineResults(out, 2)
	if err != nil {
		t.Fatalf("decode failed: %v\n%s", err, out)
	}
	for i, g := range got {
		if g.ExitCode != -1 || g.Stderr == "" {
			t.Errorf("command %d: want exit -1 with an error, got %+v", i, g)
		}
	}
}

// capCase is a command whose stdout (200,000 bytes) is over streamCapBytes
// next to one that stays under it, for the runner cap tests.
const capFullLen = 200000

func checkCapped(t *testing.T, got CommandResult, fill string) {
	t.Helper()
	wantPrefix := strings.Repeat(fill, streamCapBytes)
	note := strings.TrimPrefix(got.Stdout, wantPrefix)
	if note == got.Stdout {
		t.Fatalf("capped stdout does not start with %d bytes of %q (len %d)", streamCapBytes, fill, len(got.Stdout))
	}
	// The full size counts the trailing newline some shells add.
	if !strings.HasPrefix(note, fmt.Sprintf("\n[output truncated: showing first %d of %d", streamCapBytes, capFullLen)) {
		t.Fatalf("capped stdout ends with %q, want the truncation note", note)
	}
}

// A stream over streamCapBytes keeps its first streamCapBytes and gets the
// truncation note; one at or under the cap is returned unchanged.
func TestDecodeInlineResults_CapsLongStreams(t *testing.T) {
	sent := strings.Repeat("a", streamCapBytes)
	// The runner sends only the first streamCapBytes but reports the full size.
	out := strings.Replace(encodeMarkers([]CommandResult{{Stdout: sent, Stderr: "e"}}),
		fmt.Sprintf("G:0:X:0:%d:1", streamCapBytes), fmt.Sprintf("G:0:X:0:%d:1", capFullLen), 1)
	got, err := decodeInlineResults(out, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := sent + fmt.Sprintf(truncationNote, streamCapBytes, capFullLen)
	if got[0].Stdout != want || got[0].Stderr != "e" {
		t.Fatalf("got stdout len %d (tail %q), stderr %q", len(got[0].Stdout), got[0].Stdout[len(got[0].Stdout)-60:], got[0].Stderr)
	}

	// Exactly at the cap: no note.
	exact := encodeMarkers([]CommandResult{{Stdout: sent}})
	got, err = decodeInlineResults(exact, 1)
	if err != nil || got[0].Stdout != sent {
		t.Fatalf("stream at the cap must be returned unchanged, err=%v", err)
	}

	// A cut through a multi-byte character drops the fragment.
	split := strings.Repeat("a", streamCapBytes-1) + "\xc3"
	out = strings.Replace(encodeMarkers([]CommandResult{{Stdout: split}}),
		fmt.Sprintf("G:0:X:0:%d:0", streamCapBytes), fmt.Sprintf("G:0:X:0:%d:0", streamCapBytes+1), 1)
	got, err = decodeInlineResults(out, 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("a", streamCapBytes-1) + fmt.Sprintf(truncationNote, streamCapBytes, streamCapBytes+1); got[0].Stdout != want {
		t.Fatalf("split character not dropped: tail %q", got[0].Stdout[streamCapBytes-10:])
	}

	// Fewer bytes than min(full, cap) is still damage, not a cap.
	short := strings.Replace(encodeMarkers([]CommandResult{{Stdout: "abc"}}), "G:0:X:0:3:0", fmt.Sprintf("G:0:X:0:%d:0", capFullLen), 1)
	if _, err := decodeInlineResults(short, 1); err == nil {
		t.Fatal("a stream shorter than the cap with a larger full size must be rejected")
	}
}

// Every shell's runner sends at most streamCapBytes per stream and reports
// the full size, on stdout and stderr alike.
func TestLinuxRunner_CapsOutput(t *testing.T) {
	cmds := []string{
		fmt.Sprintf("head -c %d /dev/zero | tr '\\0' z", capFullLen),
		"echo small",
		fmt.Sprintf("head -c %d /dev/zero | tr '\\0' e >&2", capFullLen),
	}
	script := linuxRunnerScript(t, cmds)
	for _, sh := range [][]string{{shBash}, {shDash}, {shBusybox, "sh"}} {
		t.Run(strings.Join(sh, " "), func(t *testing.T) {
			if _, err := exec.LookPath(sh[0]); err != nil {
				t.Skipf("%s not available", sh[0])
			}
			out := runWithTimeout(t, exec.Command(sh[0], append(sh[1:], "-s")...), script, 30*time.Second)
			got, err := decodeInlineResults(out, len(cmds))
			if err != nil {
				t.Fatalf("decode failed: %v", err)
			}
			checkCapped(t, got[0], "z")
			if got[1].Stdout != "small" {
				t.Errorf("uncapped command: %+v", got[1])
			}
			checkCapped(t, CommandResult{Stdout: got[2].Stderr}, "e")
		})
	}
}

func TestWindowsRunner_CapsOutput(t *testing.T) {
	cmds := []string{fmt.Sprintf("[Console]::Out.Write('z' * %d)", capFullLen), "'small'"}
	out := runWithTimeout(t, pwshCommand(t, buildWindowsScript(cmds, "'pwsh'")), "", 3*time.Minute)
	got, err := decodeInlineResults(out, len(cmds))
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	checkCapped(t, got[0], "z")
	if got[1].Stdout != "small" {
		t.Errorf("uncapped command: %+v", got[1])
	}
}

// Guards the Windows template, which only runs where pwsh is available,
// against a hard-coded cap creeping back in.
func TestRunners_UseStreamCap(t *testing.T) {
	win, err := buildWindowsDispatch([]string{"x"})
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("Min($y.Length,%d)", streamCapBytes); !strings.Contains(win, want) {
		t.Fatalf("windows runner does not cap at streamCapBytes (%s)", want)
	}
	if want := fmt.Sprintf("bs=%d count=1", streamCapBytes); !strings.Contains(linuxRunnerScript(t, []string{"x"}), want) {
		t.Fatalf("linux runner does not cap at streamCapBytes (%s)", want)
	}
}
