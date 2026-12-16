// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/gorilla/websocket"
)

const (
	linuxInitialWakeDelay     = 1 * time.Second
	linuxPostCommandWakeDelay = 5 * time.Second

	// linuxResultWindow is how long the runner may go without finishing a
	// command. Each finished command (a new marker) restarts it, up to the
	// grade's deadline (see gradeDeadline).
	linuxResultWindow = 90 * time.Second
)

var linuxPromptRe = regexp.MustCompile(`(?s)(?:^|[\r\n])[^\r\n]*[#$](?:\x1b\[[0-9;]*[A-Za-z]|[ \t])*(?:\r?\n)?\z`)
var linuxLoginRe = regexp.MustCompile(`(?i)login\s*:\s*$`)
var linuxPasswordRe = regexp.MustCompile(`(?i)password\s*:\s*$`)
var linuxPromptOrLoginRe = regexp.MustCompile(linuxPromptRe.String() + `|` + linuxLoginRe.String())

// RunCommandsSerialLinux executes commands over the Linux serial console
// using the inline runner (see inline.go); no guest binary needed. It gives
// up on the result at deadline (see gradeDeadline).
func RunCommandsSerialLinux(wsConn *websocket.Conn, username, password, _ string, commands []string, deadline time.Time) ([]CommandResult, error) {
	scroll := &consoleScrollback{}
	console := newWSConsole(wsConn, scroll)
	defer console.Close()

	//nolint:unparam // first result is always nil so callers can `return failErr(err)` directly
	failErr := func(err error) ([]CommandResult, error) {
		if err == nil {
			err = fmt.Errorf("unknown error")
		}
		err = annotateOSMismatch(err, string(scroll.snapshot()), "linux")
		slog.Error("linux serial interaction failed", "error", err)
		scroll.dumpToLogger()
		return nil, err
	}

	failf := func(format string, args ...any) ([]CommandResult, error) {
		return failErr(fmt.Errorf(format, args...))
	}

	if err := waitForLinuxShell(console, username, password); err != nil {
		return failErr(err)
	}

	// Switch history off first, then start the loader. Both lines are
	// constant: the grading commands only travel in the payload, which the
	// loader reads from the tty, so no shell ever records them.
	if err := console.send(linuxHistoryOff + "\n"); err != nil {
		return failf("failed to send history preamble: %v", err)
	}
	if _, _, err := waitForLinuxPrompt(console, 15*time.Second, linuxPostCommandWakeDelay); err != nil {
		return failf("no shell prompt after history preamble: %w", err)
	}
	if err := console.send(linuxLoader + "\n"); err != nil {
		return failf("failed to send grader loader: %v", err)
	}
	if _, _, err := console.expectRegex(gReadyRe, 15*time.Second); err != nil {
		return failf("grader loader did not start: %w", err)
	}

	payload := buildLinuxPayload(commands)
	slog.Info("sending linux grader payload", "payloadLen", len(payload), "commands", len(commands))
	if err := console.send(payload); err != nil {
		return failf("failed to send grader payload: %v", err)
	}

	outputWithPrompt, err := waitForLinuxResult(console, linuxResultWindow, gradeDeadline(deadline))
	if err != nil {
		return failErr(err)
	}

	results, err := decodeInlineResults(cleanControlChars(outputWithPrompt), len(commands))
	if err != nil {
		return failf("failed to decode grader output: %v", err)
	}

	return results, nil
}

// waitForLinuxShell gets the console to a shell prompt, logging in first if
// the VM is sitting at a login screen.
func waitForLinuxShell(console *wsConsole, username, password string) error {
	segment, _, err := waitForPromptWithRegex(console, linuxPromptOrLoginRe, 10*time.Second, linuxInitialWakeDelay)
	if err != nil {
		return err
	}

	if !linuxLoginRe.MatchString(segment) {
		return nil
	}

	slog.Info("detected login prompt, authenticating", "user", username)

	if err := console.send(username + "\n"); err != nil {
		return fmt.Errorf("failed to send username: %w", err)
	}

	if _, _, err := console.expectRegex(linuxPasswordRe, 10*time.Second); err != nil {
		return fmt.Errorf("timed out waiting for password prompt: %w", err)
	}

	if err := console.send(password + "\n"); err != nil {
		return fmt.Errorf("failed to send password: %w", err)
	}

	// Wait for the MOTD to finish, then reset and send a newline so the
	// next prompt match is a real shell prompt, not a false positive from
	// MOTD content (e.g. the "#1" in a kernel version string).
	sleep(3 * time.Second)
	console.resetBuffer()

	if err := console.send("\n"); err != nil {
		return fmt.Errorf("failed to send post-login newline: %w", err)
	}

	if _, _, err := waitForLinuxPrompt(console, 15*time.Second, linuxPostCommandWakeDelay); err != nil {
		return fmt.Errorf("failed to get shell prompt after login: %w", err)
	}

	return nil
}

// waitForLinuxResult waits for the shell prompt that follows the runner's
// output. It gives up after window without a newly finished command, or
// at deadline. Only runner markers count as progress: wake newlines are
// echoed by the tty and would otherwise always look like it.
func waitForLinuxResult(console *wsConsole, window time.Duration, deadline time.Time) (string, error) {
	start := time.Now()
	lastMarkers := 0
	for {
		budget := min(window, time.Until(deadline))
		if budget <= 0 {
			return "", fmt.Errorf("grade deadline passed before the linux runner finished")
		}
		out, _, err := waitForLinuxPrompt(console, budget, linuxPostCommandWakeDelay)
		if err == nil || !isTimeoutError(err) || !time.Now().Before(deadline) {
			return out, err
		}
		console.mu.Lock()
		markers := len(gAnyRe.FindAllString(console.buf.String(), -1))
		console.mu.Unlock()
		if markers <= lastMarkers {
			return "", err
		}
		slog.Info("linux grader still running, extending wait", "markers", markers, "elapsed", time.Since(start).Round(time.Second))
		lastMarkers = markers
	}
}

func waitForLinuxPrompt(console *wsConsole, totalTimeout, wakeDelay time.Duration) (string, []string, error) {
	return waitForPromptWithRegex(console, linuxPromptRe, totalTimeout, wakeDelay)
}

// waitForPromptWithRegex polls for re to match, waking the console with a
// newline every wakeDelay if it hasn't, until totalTimeout has elapsed. The
// loop is bounded by the deadline, not by an attempt count, so it always
// actually spends the full totalTimeout budget the caller asked for.
func waitForPromptWithRegex(console *wsConsole, re *regexp.Regexp, totalTimeout, wakeDelay time.Duration) (string, []string, error) {
	deadline := time.Now().Add(totalTimeout)
	if wakeDelay <= 0 || wakeDelay > totalTimeout {
		wakeDelay = totalTimeout
	}

	var lastErr error
	first := true

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}

		if !first {
			if err := console.send("\n"); err != nil {
				return "", nil, fmt.Errorf("failed to send wake newline: %w", err)
			}
			remaining = time.Until(deadline)
			if remaining <= 0 {
				break
			}
		}
		first = false

		currentDelay := min(wakeDelay, remaining)

		segment, matches, err := console.expectRegex(re, currentDelay)
		if err == nil {
			return segment, matches, nil
		}

		if !isTimeoutError(err) {
			return "", nil, err
		}

		lastErr = err
	}

	if lastErr != nil {
		return "", nil, lastErr
	}

	return "", nil, fmt.Errorf("timed out waiting for linux prompt")
}
