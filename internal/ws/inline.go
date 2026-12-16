// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The grader no longer depends on a ruddergrade binary inside the guest
// (students with root/admin could delete it and break every later grade).
// Instead it sends a small self-contained runner over the serial console
// that executes each command and prints its results as marker lines:
//
//	G:<i>:O:<seq>:<hex>                 stdout chunk(s) of command i
//	G:<i>:E:<seq>:<hex>                 stderr chunk(s) of command i
//	G:<i>:X:<exitcode>:<outlen>:<errlen> command i finished
//	G:END:<count>                       all commands finished
//
// outlen and errlen are the full stream sizes. The runner only sends the
// first streamCapBytes of each stream; the decoder expects that many bytes
// and marks a capped stream with a visible truncation note.
//
// Hex keeps the payload alphanumeric so console noise can't corrupt it.
// Every chunk is exactly chunkHexLen hex chars except the last one of each
// stream, so a damaged line is caught (and named) on its own; the byte
// lengths on the X line cover the final chunk of each stream.
// The runners build each marker at run time ('G:'+$i, "G:$i", "G%sRDY"),
// so nothing echoed back from what the grader types ever matches them.
//
// Trust: the runner executes in the login session of the grading account.
// Absolute paths, a fixed PATH and the cleared startup variables below stop
// aliases, PATH entries, BASH_ENV/ENV and doskey macros from intercepting
// it, but an account whose shell startup files the student controls can
// still replace the whole session. Grade as an account students cannot
// modify when results must be tamper-proof.

const (
	// chunkHexLen is the number of hex chars per payload line (2 per byte,
	// so it must be even). With the longest realistic prefix
	// ("G:999:O:9999:", 13 chars) a 48-char chunk gives 61-char lines, well
	// under the 80 columns past which terminals insert wrap/cursor
	// sequences that corrupt parsing. Both runners, the decoder and the
	// tests all derive from this constant.
	chunkHexLen = 48

	// streamCapBytes is the most of each stdout/stderr stream the runner
	// sends back. It bounds the serial transfer time, the grader's memory,
	// the pod log and the GradeRequest status (etcd rejects objects over
	// ~1.5 MiB). Grading commands should print verdicts, not files; a
	// capped stream ends with truncationNote.
	streamCapBytes = 96 * 1024

	// windowsMaxCommandLine is cmd.exe's maximum command-line length.
	windowsMaxCommandLine = 8191

	// linuxPayloadLineLen is the width of each base64 line of the Linux
	// payload. The lines are read by the loader's `read`, not by the shell's
	// line editor, so only the tty's 4095-char canonical limit applies.
	linuxPayloadLineLen = 76

	// linuxSafePath is the PATH the Linux loader and runner use for their
	// own tools, so entries the user put in front cannot intercept them.
	linuxSafePath = "/usr/sbin:/usr/bin:/sbin:/bin"
)

// truncationNote is appended to a stream the runner capped at
// streamCapBytes, with the bytes kept and the full size.
const truncationNote = "\n[output truncated: showing first %d of %d bytes]"

var (
	gChunkRe = regexp.MustCompile(`G:(\d+):([OE]):(\d+):([0-9A-Fa-f]+)`)
	gExitRe  = regexp.MustCompile(`G:(\d+):X:(-?\d+):(\d+):(\d+)`)
	gEndRe   = regexp.MustCompile(`G:END:(\d+)`)
	// gAnyRe matches any runner marker; used to detect output progress.
	gAnyRe = regexp.MustCompile(`G:(?:\d+:[OEX]|END:\d+)`)
	// gReadyRe matches the Linux loader's "ready for payload" marker.
	gReadyRe = regexp.MustCompile(`G:RDY`)
)

// linuxHistoryOff is typed first so that nothing typed after it is saved
// in the shell history, whatever the account's history configuration:
// HISTFILE is unset (bash, zsh: no history file is written) and history
// recording is switched off (bash). Shells without these options ignore
// them. The leading space also keeps the line itself out of history where
// ignorespace is in effect. Busybox ash still saves every typed line, which
// is why no grading content is ever typed at the prompt: see linuxLoader.
const linuxHistoryOff = ` unset HISTFILE; set +o history 2>/dev/null`

// linuxLoader is the only line typed at the shell prompt for the runner
// itself. It is constant (it holds no grading content), short enough for
// busybox ash's 1024-char line editor, and valid in any Bourne-style shell
// and in fish. "command" skips shell functions, which bash allows to be
// named "/bin/sh". It prints the ready marker, reads base64 lines
// from the tty until a "." line, decodes them with a fixed PATH and pipes
// the result to /bin/sh. The command substitution only ends after the "."
// line, so the tty has echoed the whole payload before any runner output
// starts and the two can never interleave mid-line.
const linuxLoader = ` command /bin/sh -c 'unset -f base64 2>/dev/null; printf "G%sRDY\n" :; ` +
	`s=$(PATH=` + linuxSafePath + `; while IFS= read -r l && [ "$l" != . ]; do printf "%s\n" "$l"; done | base64 -d) && ` +
	`printf "%s\n" "$s" | /bin/sh'`

// linuxRunner is the POSIX sh script (bash, dash and busybox ash all run
// it) that runs each base64-encoded command (%[1]s) with chunk width %[2]d
// and prints the result markers, sending at most %[3]d bytes of each
// stream. It runs its own tools with linuxSafePath
// and each command with the user's original PATH, in /bin/bash when the
// guest has it and in /bin/sh otherwise. Commands get </dev/null because
// the runner itself is read from stdin.
const linuxRunner = `unset BASH_ENV ENV CDPATH
unset -f dd od tr fold mktemp wc rm base64 2>/dev/null
P=$PATH
PATH=` + linuxSafePath + `
if [ -x /bin/bash ]; then s=/bin/bash; else s=/bin/sh; fi
d=$(mktemp -d) || exit 1
i=0
w() { n=0; dd if="$d/$2" bs=%[3]d count=1 2>/dev/null | od -An -v -tx1 | tr -d ' \n' | fold -w %[2]d | { while IFS= read -r l || [ -n "$l" ]; do echo "G:$1:$2:$n:$l"; n=$((n+1)); done; }; }
for b in %[1]s; do
c=$(printf %%s "$b" | base64 -d)
PATH=$P "$s" -c "$c" </dev/null >"$d/O" 2>"$d/E"; x=$?
w $i O; w $i E
echo "G:$i:X:$x:$(($(wc -c <"$d/O"))):$(($(wc -c <"$d/E")))"
i=$((i+1))
done
rm -rf "$d"
echo "G:END:$i"
`

// windowsPowerShell is the absolute path of Windows PowerShell 5.1, typed
// instead of a bare "powershell" so PATH entries cannot intercept it.
const windowsPowerShell = `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`

// windowsChildShell is the PowerShell expression for the executable that
// runs each command: the powershell.exe next to the running one, never a
// PATH or current-directory lookup.
const windowsChildShell = `($PSHOME+'\powershell.exe')`

// windowsRunner is the PowerShell script that runs each base64-encoded
// command (%[1]s) in a child shell (%[3]s), matching the old
// ruddergrade.exe behavior (same flags, same Go-style argument quoting),
// and prints chunks of width %[2]d, at most %[4]d bytes of each stream. It must contain no double quotes or
// percent signs because it is passed to cmd.exe inside "..." - [char]34
// stands in for a quote.
const windowsRunner = `$q=[char]34;$u=[Text.Encoding]::UTF8;$i=0;` +
	`function W($y,$k){$h=[BitConverter]::ToString($y,0,[Math]::Min($y.Length,%[4]d)).Replace('-','');$n=0;` +
	`for($j=0;$j -lt $h.Length;$j+=%[2]d){'G:'+$i+':'+$k+':'+$n+':'+$h.Substring($j,[Math]::Min(%[2]d,$h.Length-$j));$n++}}` +
	`foreach($b in @(%[1]s)){$c=$u.GetString([Convert]::FromBase64String($b));` +
	`$a=$q+(($c -replace ('(\\*)'+$q),('$1$1\'+$q)) -replace '(\\+)$','$1$1')+$q;` +
	`try{$p=New-Object Diagnostics.ProcessStartInfo(%[3]s,('-NoProfile -NonInteractive -Command '+$a));` +
	`$p.UseShellExecute=$false;$p.RedirectStandardOutput=$true;$p.RedirectStandardError=$true;` +
	`$x=[Diagnostics.Process]::Start($p);$e=$x.StandardError.ReadToEndAsync();$o=$x.StandardOutput.ReadToEnd();` +
	`$x.WaitForExit();$e=$e.Result;$r=$x.ExitCode}catch{$o='';$e=[string]$_;$r=-1}` +
	`$ob=$u.GetBytes([string]$o);$eb=$u.GetBytes([string]$e);W $ob 'O';W $eb 'E';` +
	`'G:'+$i+':X:'+$r+':'+$ob.Length+':'+$eb.Length;$i++}` +
	`'G:END:'+$i`

// buildLinuxPayload returns what the grader sends after the loader reports
// ready: the runner script as base64 lines, then the "." end line.
func buildLinuxPayload(commands []string) string {
	encoded := make([]string, len(commands))
	for i, c := range commands {
		// Quoted so an empty command still yields a (empty) loop item.
		encoded[i] = "'" + base64.StdEncoding.EncodeToString([]byte(c)) + "'"
	}
	script := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(linuxRunner, strings.Join(encoded, " "), chunkHexLen, streamCapBytes)))
	var sb strings.Builder
	for len(script) > linuxPayloadLineLen {
		sb.WriteString(script[:linuxPayloadLineLen])
		sb.WriteByte('\n')
		script = script[linuxPayloadLineLen:]
	}
	sb.WriteString(script)
	sb.WriteString("\n.\n")
	return sb.String()
}

// buildWindowsScript returns the PowerShell runner for commands, with
// child as the expression for the executable that runs each command.
func buildWindowsScript(commands []string, child string) string {
	quoted := make([]string, len(commands))
	for i, c := range commands {
		quoted[i] = "'" + base64.StdEncoding.EncodeToString([]byte(c)) + "'"
	}
	return fmt.Sprintf(windowsRunner, strings.Join(quoted, ","), chunkHexLen, child, streamCapBytes)
}

// buildWindowsDispatch returns the single line to type at a cmd.exe
// prompt, or an error if it would exceed cmd.exe's line-length limit. The
// leading space stops a doskey macro named like the command from
// replacing it.
func buildWindowsDispatch(commands []string) (string, error) {
	line := ` ` + windowsPowerShell + ` -NoProfile -NonInteractive -Command "` + buildWindowsScript(commands, windowsChildShell) + `"`
	if len(line) > windowsMaxCommandLine {
		return "", fmt.Errorf("grading commands are too large for the Windows serial console: dispatch line is %d chars, cmd.exe limit is %d", len(line), windowsMaxCommandLine)
	}
	return line, nil
}

// decodeInlineResults parses the runner's marker lines out of console
// output and returns one result per command. It tolerates echo/console
// noise between markers and identical duplicated lines (screen repaints),
// but rejects gaps, conflicts, malformed hex and missing commands.
// A stream longer than streamCapBytes keeps its first streamCapBytes and
// gets truncationNote appended.
func decodeInlineResults(output string, n int) ([]CommandResult, error) {
	endMatch := gEndRe.FindStringSubmatch(output)
	if endMatch == nil {
		return nil, fmt.Errorf("grader output is incomplete: no end marker")
	}
	if count, _ := strconv.Atoi(endMatch[1]); count != n {
		return nil, fmt.Errorf("grader reported %d results, expected %d", count, n)
	}

	type streamKey struct {
		cmd    int
		stream string
	}
	chunks := map[streamKey]map[int]string{}
	for _, m := range gChunkRe.FindAllStringSubmatch(output, -1) {
		idx, _ := strconv.Atoi(m[1])
		seq, _ := strconv.Atoi(m[3])
		if idx >= n {
			return nil, fmt.Errorf("grader output references command %d, only %d sent", idx, n)
		}
		k := streamKey{idx, m[2]}
		if chunks[k] == nil {
			chunks[k] = map[int]string{}
		}
		if prev, ok := chunks[k][seq]; ok && prev != m[4] {
			return nil, fmt.Errorf("conflicting chunk %d for command %d %s", seq, idx, m[2])
		}
		chunks[k][seq] = m[4]
	}

	type exitInfo struct {
		code           int32
		outLen, errLen int
	}
	exits := map[int]exitInfo{}
	for _, m := range gExitRe.FindAllStringSubmatch(output, -1) {
		idx, _ := strconv.Atoi(m[1])
		code, err := strconv.ParseInt(m[2], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid exit code %q for command %d", m[2], idx)
		}
		if idx >= n {
			return nil, fmt.Errorf("grader output references command %d, only %d sent", idx, n)
		}
		outLen, _ := strconv.Atoi(m[3])
		errLen, _ := strconv.Atoi(m[4])
		info := exitInfo{int32(code), outLen, errLen}
		if prev, ok := exits[idx]; ok && prev != info {
			return nil, fmt.Errorf("conflicting exit lines for command %d", idx)
		}
		exits[idx] = info
	}

	decode := func(k streamKey, fullLen int) (string, error) {
		wantLen := min(fullLen, streamCapBytes)
		parts := chunks[k]
		seqs := make([]int, 0, len(parts))
		for s := range parts {
			seqs = append(seqs, s)
		}
		sort.Ints(seqs)
		var sb strings.Builder
		for i, s := range seqs {
			if s != i {
				return "", fmt.Errorf("missing chunk %d for command %d %s", i, k.cmd, k.stream)
			}
			if i < len(seqs)-1 && len(parts[s]) != chunkHexLen {
				return "", fmt.Errorf("damaged chunk %d for command %d %s: got %d hex chars, expected %d", s, k.cmd, k.stream, len(parts[s]), chunkHexLen)
			}
			sb.WriteString(parts[s])
		}
		raw, err := hex.DecodeString(sb.String())
		if err != nil {
			return "", fmt.Errorf("invalid payload for command %d %s: %w", k.cmd, k.stream, err)
		}
		if len(raw) != wantLen {
			return "", fmt.Errorf("truncated payload for command %d %s: got %d bytes, expected %d", k.cmd, k.stream, len(raw), wantLen)
		}
		if fullLen > wantLen {
			// The cut can split a multi-byte character; drop the fragment.
			s := strings.TrimRight(strings.ToValidUTF8(string(raw), ""), " \t\r\n")
			return s + fmt.Sprintf(truncationNote, wantLen, fullLen), nil
		}
		return strings.TrimRight(string(raw), " \t\r\n"), nil
	}

	results := make([]CommandResult, n)
	for i := range n {
		info, ok := exits[i]
		if !ok {
			return nil, fmt.Errorf("grader output is missing the exit code for command %d", i)
		}
		stdout, err := decode(streamKey{i, "O"}, info.outLen)
		if err != nil {
			return nil, err
		}
		stderr, err := decode(streamKey{i, "E"}, info.errLen)
		if err != nil {
			return nil, err
		}
		results[i] = CommandResult{Stdout: stdout, Stderr: stderr, ExitCode: info.code}
	}
	return results, nil
}
