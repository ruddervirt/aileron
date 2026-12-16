// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// RunCommandsSerialWindows executes commands over the Windows SAC serial
// console using the inline PowerShell runner (see inline.go); no guest
// binary needed. It gives up on the result at deadline (see gradeDeadline).
//
//nolint:gocyclo // pre-existing complexity; serial console state machine
func RunCommandsSerialWindows(wsConn *websocket.Conn, username, password, domain string, commands []string, deadline time.Time) ([]CommandResult, error) {
	if username == "" {
		username = "skills"
	}
	if password == "" {
		password = "skills"
	}
	command, err := buildWindowsDispatch(commands)
	if err != nil {
		return nil, err
	}

	scroll := &consoleScrollback{}
	console := newWSConsole(wsConn, scroll)
	defer console.Close()

	sacPrompt := regexp.MustCompile(`SAC>`)
	channelRe := regexp.MustCompile(`(?i)Channel:\s+(Cmd\d+)\r?\n`)
	unableCmdRe := regexp.MustCompile(`Unable to launch a Command Prompt`)
	cmdAvailableRe := regexp.MustCompile(`EVENT: The CMD command is now available`)
	anyKeyRe := regexp.MustCompile(`(?i)any other key to view this channel`)
	channelSwitchPromptRe := regexp.MustCompile(`(?is)(Use any other key to view this channel|Error:\s+Could not find a channel with that name)`)
	usernameRe := regexp.MustCompile(`Username`)
	domainRe := regexp.MustCompile(`Domain`)
	passwordRe := regexp.MustCompile(`Password`)
	authFailRe := regexp.MustCompile(`(?i)unable to authenticate`)

	//nolint:unparam // first result is always nil so callers can `return failErr(err)` directly
	failErr := func(err error) ([]CommandResult, error) {
		if err == nil {
			err = fmt.Errorf("unknown error")
		}
		err = annotateOSMismatch(err, string(scroll.snapshot()), "windows")
		slog.Error("serial console interaction failed", "error", err)
		scroll.dumpToLogger()
		return nil, err
	}

	failf := func(format string, args ...any) ([]CommandResult, error) {
		return failErr(fmt.Errorf(format, args...))
	}

	for {
		if err := console.clearAndEnter(); err != nil {
			return failf("failed to clear console: %v", err)
		}

		if _, _, err := console.expectRegex(sacPrompt, 2*time.Second); err == nil {
			break
		} else if !isTimeoutError(err) {
			return failErr(err)
		}

		for range 4 {
			if err := console.sendSlow("\r"); err != nil {
				return failf("failed to send newline: %v", err)
			}
		}

		if err := console.sendSlow("exit\r"); err != nil {
			return failf("failed to send exit command: %v", err)
		}

		sleep(500 * time.Millisecond)

		if err := console.sendSlow("\x1b\t0"); err != nil {
			return failf("failed to send channel selection shortcut: %v", err)
		}
	}

	if err := console.clearAndEnter(); err != nil {
		return failf("failed to clear console before cmd: %v", err)
	}

	if _, _, err := console.expectRegex(sacPrompt, 5*time.Second); err != nil {
		slog.Warn("failed to get SAC prompt after clear", "error", err)
	}

	// Clean up orphaned command channels
	console.resetBuffer()
	if err := console.sendSlow("ch\r"); err != nil {
		return failf("failed to list channels for cleanup: %v", err)
	}

	initChOutput, _, err := console.expectRegex(sacPrompt, 5*time.Second)
	if err != nil {
		slog.Warn("failed to list channels for cleanup", "error", err)
	} else if channelListContainsCmd(initChOutput) {
		slog.Info("cleaning up orphaned command channels")
		for i := 1; i <= 9; i++ {
			if err := console.sendSlow(fmt.Sprintf("ch -ci %d\r", i)); err != nil {
				slog.Warn("failed to clean channel", "index", i, "error", err)
				break
			}
			sleep(500 * time.Millisecond)
			_, _, _ = console.expectRegex(sacPrompt, 3*time.Second)
		}
	}
	console.resetBuffer()

	errChannelUnavailable := fmt.Errorf("command channel unavailable")

	switchChannel := func(name string) error {
		if err := console.send(fmt.Sprintf("ch -sn %s\r", name)); err != nil {
			return fmt.Errorf("failed to switch to channel %s: %w", name, err)
		}

		_, matches, err := console.expectRegex(channelSwitchPromptRe, 15*time.Second)
		if err != nil {
			return err
		}

		if strings.Contains(strings.ToLower(matches[1]), "error") {
			return errChannelUnavailable
		}

		return console.send("\r")
	}

	const maxChannelAttempts = 3
	const maxSwitchRetries = 2
	var (
		channelName string
		switchErr   error
	)

	for attempt := range maxChannelAttempts {
		if attempt > 0 {
			if err := console.clearAndEnter(); err != nil {
				return failf("failed to clear console before retry: %v", err)
			}
			console.resetBuffer()
		}

		if err := console.send("cmd\r"); err != nil {
			return failf("failed to send cmd: %v", err)
		}

		name, err := captureCommandChannel(console, channelRe, unableCmdRe, cmdAvailableRe, 20*time.Second, 2*time.Second, 30*time.Second)
		if err != nil {
			return failErr(err)
		}
		channelName = name
		sleep(500 * time.Millisecond)

		var switched bool
		for range maxSwitchRetries {
			if err := switchChannel(channelName); err != nil {
				switchErr = err
				if err == errChannelUnavailable {
					sleep(time.Second)
					continue
				}
				return failErr(err)
			}
			switched = true
			break
		}

		if switched {
			switchErr = nil
			break
		}
	}

	if switchErr != nil {
		return failErr(switchErr)
	}

	expectSend := func(r *regexp.Regexp, answer string, timeout time.Duration) error {
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		if _, _, err := console.expectRegex(r, timeout); err != nil {
			return err
		}
		return console.send(answer + "\r")
	}

	if err := expectSend(usernameRe, username, 10*time.Second); err != nil {
		return failErr(err)
	}
	if err := expectSend(domainRe, domain, 5*time.Second); err != nil {
		return failErr(err)
	}
	if err := expectSend(passwordRe, password, 10*time.Second); err != nil {
		return failErr(err)
	}

	if err := console.clearAndEnter(); err != nil {
		return failf("failed to clear console before waiting for prompt: %v", err)
	}

	if err := expectSend(windowsPromptRe, "", 45*time.Second); err != nil {
		snapshot := console.snapshotForError()
		if authFailRe.MatchString(snapshot) {
			return failf("authentication failed: the username or password is incorrect (user: %q)", username)
		}
		return failErr(err)
	}

	sleep(10 * time.Second)

	if err := console.sendSlow("\r"); err != nil {
		return failf("failed to send newline after prompt wait: %v", err)
	}

	if err := expectSend(windowsPromptRe, "", 15*time.Second); err != nil {
		return failErr(err)
	}

	slog.Info("dispatching windows grader command", "dispatchLen", len(command), "commands", len(commands))
	if err := console.sendSlow(command); err != nil {
		return failf("failed to send grader command: %v", err)
	}
	if err := console.sendSlow("\r"); err != nil {
		return failf("failed to execute grader command: %v", err)
	}

	output, sawEndMarker, err := collectWindowsOutput(console, windowsResultWindow, gradeDeadline(deadline))
	if err != nil {
		return failErr(err)
	}

	strippedOutput := stripANSI(output)
	if !sawEndMarker && !gEndRe.MatchString(strippedOutput) {
		return failf("grader output did not include the end marker before timeout")
	}

	results, err := decodeInlineResults(strippedOutput, len(commands))
	if err != nil {
		return failf("failed to decode grader output: %v", err)
	}

	// Cleanup: exit channel and return to SAC
	sleep(2 * time.Second)
	console.mu.Lock()
	console.buf.Reset()
	console.mu.Unlock()

	_ = console.send("exit\r\r")
	if _, _, err := console.expectRegex(anyKeyRe, 15*time.Second); err == nil {
		_ = console.send("\x1b\t0")
	}

	return results, nil
}

// windowsResultWindow is how long the Windows runner may go without
// finishing a command (a new marker) before the grade fails. It is long
// because one command can be silent for minutes, e.g. a cold load of the
// ActiveDirectory module or SMB hashing.
const windowsResultWindow = 4 * time.Minute

// windowsPromptRe matches the cmd.exe prompt of a SAC Cmd channel.
var windowsPromptRe = regexp.MustCompile(`(?i)[A-Z]:\\Windows\\system32>\s*`)

// collectWindowsOutput collects console output after the dispatch until the
// runner's end marker arrives. It gives up once window passes without a
// newly finished command, or at deadline. Only runner markers count as
// progress: console repaints (e.g. PowerShell progress bars) keep bytes
// arriving without any command finishing. It returns everything collected,
// including what is still buffered, and whether the end marker was seen.
func collectWindowsOutput(console *wsConsole, window time.Duration, deadline time.Time) (string, bool, error) {
	const (
		maxPromptSegments   = 20
		promptCheckInterval = 10 * time.Second
	)
	var outputBuilder strings.Builder
	segments, lastMarkers, lastProgress := 0, 0, time.Now()
	sawEndMarker := false

	for segments < maxPromptSegments {
		console.mu.Lock()
		pending := console.buf.String()
		console.mu.Unlock()
		if n := len(gAnyRe.FindAllString(stripANSI(outputBuilder.String()+pending), -1)); n > lastMarkers {
			lastMarkers, lastProgress = n, time.Now()
		}
		limit := lastProgress.Add(window)
		if deadline.Before(limit) {
			limit = deadline
		}
		remaining := time.Until(limit)
		if remaining <= 0 {
			break
		}

		segment, _, err := console.expectRegex(windowsPromptRe, minDuration(remaining, promptCheckInterval))
		if err != nil {
			if isTimeoutError(err) {
				continue
			}
			return "", false, err
		}
		outputBuilder.WriteString(segment)

		// Only count a segment if its stripped form contains real content
		// between prompts; pure screen redraws (e.g. PowerShell module loader
		// progress bar) repaint the prompt without emitting new output.
		strippedSegment := stripANSI(segment)
		nonPromptContent := strings.TrimSpace(windowsPromptRe.ReplaceAllString(strippedSegment, ""))
		if nonPromptContent != "" {
			segments++
		}

		if gEndRe.MatchString(strippedSegment) {
			sawEndMarker = true
			break
		}
	}

	console.mu.Lock()
	outputBuilder.WriteString(console.buf.String())
	console.buf.Reset()
	console.mu.Unlock()
	return outputBuilder.String(), sawEndMarker, nil
}

// captureCommandChannel waits for SAC to report the Cmd channel created by a
// "cmd" command the caller already sent. If the CMD service hasn't
// registered yet, SAC rejects that "cmd" and later emits an
// "EVENT: The CMD command is now available" line once it has - but it does
// not retry the original invocation itself, so we have to resend "cmd" at
// that point or the channel will never appear.
func captureCommandChannel(console *wsConsole, channelRe, unableCmdRe, cmdAvailableRe *regexp.Regexp, channelTimeout, unableCmdCheckTimeout, cmdAvailableTimeout time.Duration) (string, error) {
	for range 6 {
		segment, matches, err := console.expectRegex(channelRe, channelTimeout)
		if err == nil {
			candidate := strings.TrimSpace(matches[1])
			lowerSegment := strings.ToLower(segment)
			if strings.Contains(lowerSegment, "a channel has been closed") && !strings.Contains(lowerSegment, "a new channel has been created") {
				continue
			}
			return candidate, nil
		}

		if !isTimeoutError(err) {
			return "", err
		}

		if _, _, err := console.expectRegex(unableCmdRe, unableCmdCheckTimeout); err != nil {
			if isTimeoutError(err) {
				return "", fmt.Errorf("cmd failed to produce a command channel")
			}
			return "", err
		}

		if _, _, err := console.expectRegex(cmdAvailableRe, cmdAvailableTimeout); err != nil {
			return "", err
		}

		if err := console.send("cmd\r"); err != nil {
			return "", fmt.Errorf("failed to resend cmd after service became available: %w", err)
		}
	}
	return "", fmt.Errorf("failed to identify command channel after retries")
}
