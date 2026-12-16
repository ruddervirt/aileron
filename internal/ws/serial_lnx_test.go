// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakePromptServer upgrades to a websocket, counts every message the client
// sends (the wake newlines waitForPromptWithRegex sends between attempts),
// and, if sendAfter is non-negative, writes promptText to the client after
// that delay. A negative sendAfter means a matching prompt is never sent -
// the client is left to time out.
func fakePromptServer(t *testing.T, promptText string, sendAfter time.Duration) (*httptest.Server, *int32) {
	t.Helper()
	upgrader := websocket.Upgrader{}
	var writes int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				atomic.AddInt32(&writes, 1)
			}
		}()

		if sendAfter >= 0 {
			select {
			case <-time.After(sendAfter):
				_ = conn.WriteMessage(websocket.BinaryMessage, []byte(promptText))
			case <-done:
				return
			}
		}

		<-done
	}))
	t.Cleanup(srv.Close)
	return srv, &writes
}

func dialTestConsole(t *testing.T, srv *httptest.Server) *wsConsole {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsTestURL(srv), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return newWSConsole(conn, &consoleScrollback{})
}

// This is a regression test for a production incident: two Linux grading
// runs against a healthy VM failed with "timed out waiting for pattern"
// after exactly 15s, even though the command budget was 90s. The bug was
// that waitForPromptWithRegex's retry loop was bounded by a fixed attempt
// count instead of the deadline, so its real ceiling was
// attempts*wakeDelay - 15s - regardless of the much larger totalTimeout
// the caller asked for.
func TestWaitForPromptWithRegex_HonorsFullTotalTimeout(t *testing.T) {
	const prompt = "\r\nroot@debian:~# "
	wakeDelay := 40 * time.Millisecond
	totalTimeout := 300 * time.Millisecond
	oldBuggyCeiling := 3 * wakeDelay // the old fixed-attempts cap
	sendAfter := oldBuggyCeiling + 80*time.Millisecond

	srv, _ := fakePromptServer(t, prompt, sendAfter)
	// Start the clock before dialing: the server's sendAfter timer starts at
	// the websocket upgrade, so measuring from after the dial can come in a
	// few ms under sendAfter even though the prompt was waited for.
	start := time.Now()
	console := dialTestConsole(t, srv)
	defer console.Close()

	_, _, err := waitForPromptWithRegex(console, linuxPromptRe, totalTimeout, wakeDelay)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("expected success once the prompt arrives at %v (well within the %v budget), got error: %v", sendAfter, totalTimeout, err)
	}
	if elapsed < sendAfter {
		t.Fatalf("returned before the prompt was even sent: elapsed %v < sendAfter %v", elapsed, sendAfter)
	}
}

// Verifies every retry uses the wakeDelay the caller passed in, not a
// hardcoded constant - a second bug in the same function that made
// waitForLinuxShell's 1s initial wake cadence silently jump to 5s after its
// first retry.
func TestWaitForPromptWithRegex_WakesAtProvidedInterval(t *testing.T) {
	wakeDelay := 30 * time.Millisecond
	totalTimeout := 300 * time.Millisecond // ~10 wake intervals at this cadence

	srv, writes := fakePromptServer(t, "", -1) // never produces a matching prompt
	console := dialTestConsole(t, srv)
	defer console.Close()

	if _, _, err := waitForPromptWithRegex(console, linuxPromptRe, totalTimeout, wakeDelay); err == nil {
		t.Fatalf("expected a timeout error, got success")
	}

	got := atomic.LoadInt32(writes)
	// The old fixed-attempts (3) loop would send at most 2 wake newlines for
	// any totalTimeout/wakeDelay combination.
	if got <= 2 {
		t.Fatalf("expected more than 2 wake newlines for a %v budget at %v cadence, got %d", totalTimeout, wakeDelay, got)
	}
}

func TestWaitForPromptWithRegex_TimesOutWhenNoMatch(t *testing.T) {
	totalTimeout := 150 * time.Millisecond
	wakeDelay := 30 * time.Millisecond

	srv, _ := fakePromptServer(t, "", -1)
	console := dialTestConsole(t, srv)
	defer console.Close()

	start := time.Now()
	_, _, err := waitForPromptWithRegex(console, linuxPromptRe, totalTimeout, wakeDelay)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected a timeout error")
	}
	if elapsed < totalTimeout {
		t.Fatalf("returned before totalTimeout elapsed: %v < %v", elapsed, totalTimeout)
	}
}

func TestWaitForPromptWithRegex_PropagatesNonTimeoutErrorImmediately(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close() // hang up before the client ever reads anything
	}))
	defer srv.Close()

	console := dialTestConsole(t, srv)
	defer console.Close()

	start := time.Now()
	_, _, err := waitForPromptWithRegex(console, linuxPromptRe, 5*time.Second, 50*time.Millisecond)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected an error from the closed console")
	}
	if elapsed > time.Second {
		t.Fatalf("expected fast failure on a closed connection, took %v", elapsed)
	}
}

// scriptedServer upgrades to a websocket and writes each step's text
// after its delay (measured from the previous step), ignoring client input.
func scriptedServer(t *testing.T, steps []scriptStep) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		go func() {
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		for _, s := range steps {
			time.Sleep(s.after)
			if conn.WriteMessage(websocket.BinaryMessage, []byte(s.text)) != nil {
				return
			}
		}
		time.Sleep(5 * time.Second)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type scriptStep struct {
	after time.Duration
	text  string
}

// Each newly finished command restarts the result window, so a run longer
// than one window still succeeds while it keeps making progress.
func TestWaitForLinuxResult_ExtendsOnMarkerProgress(t *testing.T) {
	steps := make([]scriptStep, 0, 6)
	for i := range 5 {
		steps = append(steps, scriptStep{150 * time.Millisecond, fmt.Sprintf("G:%d:X:0:0:0\r\n", i)})
	}
	steps = append(steps, scriptStep{150 * time.Millisecond, "G:END:5\r\n$ "})
	console := dialTestConsole(t, scriptedServer(t, steps))
	defer console.Close()

	out, err := waitForLinuxResult(console, 400*time.Millisecond, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatalf("expected success after progress extensions, got %v", err)
	}
	if !strings.Contains(out, "G:END:5") {
		t.Fatalf("output is missing the end marker: %q", out)
	}
}

// Bytes without markers (wake-newline echoes, noise) are not progress: the
// wait must give up after one window.
func TestWaitForLinuxResult_StopsWithoutMarkers(t *testing.T) {
	steps := make([]scriptStep, 0, 20)
	for range 20 {
		steps = append(steps, scriptStep{50 * time.Millisecond, "\r\nnoise"})
	}
	console := dialTestConsole(t, scriptedServer(t, steps))
	defer console.Close()

	start := time.Now()
	if _, err := waitForLinuxResult(console, 300*time.Millisecond, time.Now().Add(5*time.Second)); err == nil {
		t.Fatal("expected a timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("kept waiting %v without marker progress", elapsed)
	}
}

// The wait never runs past the deadline, however much progress is made.
func TestWaitForLinuxResult_CapsTotalWait(t *testing.T) {
	steps := make([]scriptStep, 0, 100)
	for i := range 100 {
		steps = append(steps, scriptStep{50 * time.Millisecond, fmt.Sprintf("G:%d:X:0:0:0\r\n", i)})
	}
	console := dialTestConsole(t, scriptedServer(t, steps))
	defer console.Close()

	start := time.Now()
	if _, err := waitForLinuxResult(console, 200*time.Millisecond, start.Add(700*time.Millisecond)); err == nil {
		t.Fatal("expected a timeout")
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("waited %v, deadline was 700ms", elapsed)
	}
}

// An already-passed deadline fails at once with a clear error.
func TestWaitForLinuxResult_PastDeadline(t *testing.T) {
	console := dialTestConsole(t, scriptedServer(t, nil))
	defer console.Close()
	_, err := waitForLinuxResult(console, time.Second, time.Now().Add(-time.Second))
	if err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("want a deadline error, got %v", err)
	}
}

func TestGradeDeadline(t *testing.T) {
	want := time.Now().Add(time.Hour)
	if got := gradeDeadline(want); !got.Equal(want) {
		t.Fatalf("gradeDeadline kept %v, want %v", got, want)
	}
	got := gradeDeadline(time.Time{})
	if d := time.Until(got); d < defaultGradeBudget-time.Second || d > defaultGradeBudget {
		t.Fatalf("zero deadline should become now+%v, got now+%v", defaultGradeBudget, d)
	}
}
