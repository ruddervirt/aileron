// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	_ "embed"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// windowsDispatchMarker is the fixed literal prefix
// RunCommandsSerialWindows uses for the command it types (see
// buildWindowsDispatch in inline.go) - used to detect, from the server
// side, when the client under test has actually dispatched its command.
const windowsDispatchMarker = "powershell.exe -NoProfile -NonInteractive -Command"

// incidentWindowsSession is the raw byte stream captured from a real,
// failed grading run against a Windows guest (SAC/EMS console). The
// pre-fix collection loop in RunCommandsSerialWindows could finalize on
// a stale/short capture of it. The original ruddergrade.exe OUT: payload
// was later rewritten in place to the inline runner's G: marker lines
// (same stdout), keeping every surrounding byte - including the cursor
// escape and prompt glued directly onto the final marker line - so the
// incident shape is still replayed faithfully. The echoed dispatch line
// in the transcript still shows the old ruddergrade.exe command.
//
//go:embed testdata/ruddergrade_windows_session.bin
var incidentWindowsSession []byte

const wantIncidentStdout = `{"pf_wan_80_to_dmz":false,"dmz_ip_ok":true,"admin_login_ok":false,"dhcp_dmz_50":false,"http_no_redirect":false,"dmz_block_lan":false,"dhcp_lan_50":false,"webgui_port_8443":false,"webgui_https":true,"lan_to_dmz_ok":true}`

// fakeSerialConsoleServer upgrades to a WebSocket and replays a fixed,
// pre-recorded byte sequence back to the client in small, delayed
// fragments (simulating a slow/fragmented serial console), following the
// dripped-write pattern used elsewhere in the repo
// (internal/vncbridge/rfbstream_test.go, internal/vncgateway/fake_test.go).
//
// It's mostly an open-loop playback (doesn't react to most client input),
// with one exception: everything from splitAt onward (the G: marker
// payload and cleanup) is withheld until the client actually sends its
// grader dispatch, detected via dispatchMarker in the client's
// outgoing bytes. Without this, replaying the whole fixed transcript at a
// constant fast pace would race ahead of the client's own real-time
// pacing sleeps (RunCommandsSerialWindows waits several real seconds
// around login/dispatch) and let it observe "future" output - such as the
// G: markers - before it has even sent the command, which the real SAC
// session this was captured from could never produce.
func fakeSerialConsoleServer(t *testing.T, data []byte, splitAt int, dispatchMarker string, fragment int, delay time.Duration) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()

		// Drain client sends in the background so RunCommandsSerialWindows
		// never blocks writing to us. clientDone closes when the client
		// hangs up (our cue the session is over); dispatched closes the
		// moment we see the client's own command go out.
		clientDone := make(chan struct{})
		dispatched := make(chan struct{})
		var dispatchedOnce sync.Once
		go func() {
			defer close(clientDone)
			for {
				_, msg, err := ws.ReadMessage()
				if err != nil {
					return
				}
				if strings.Contains(string(msg), dispatchMarker) {
					dispatchedOnce.Do(func() { close(dispatched) })
				}
			}
		}()

		writeFragmented := func(chunk []byte) bool {
			for i := 0; i < len(chunk); i += fragment {
				end := min(i+fragment, len(chunk))
				if err := ws.WriteMessage(websocket.BinaryMessage, chunk[i:end]); err != nil {
					return false
				}
				time.Sleep(delay)
			}
			return true
		}

		if !writeFragmented(data[:splitAt]) {
			return
		}

		select {
		case <-dispatched:
		case <-clientDone:
			return
		case <-time.After(60 * time.Second):
			return
		}

		if !writeFragmented(data[splitAt:]) {
			return
		}

		select {
		case <-clientDone:
		case <-time.After(60 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func wsTestURL(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// replaySession returns the incident transcript with its marker payload
// re-encoded at the current chunkHexLen, so changing the constant doesn't
// break the replay. Every byte around the payload - including the cursor
// escape and prompt glued onto the final marker line - is kept as captured.
func replaySession(t *testing.T) []byte {
	t.Helper()
	raw := string(incidentWindowsSession)
	start := strings.Index(raw, "G:0:O:0:")
	end := -1
	if start >= 0 {
		// The same cursor escape also appears earlier in the transcript.
		if off := strings.Index(raw[start:], "\x1b[18;1H"); off >= 0 {
			end = start + off
		}
	}
	if end < 0 {
		t.Fatal("fixture is missing the marker payload or the trailing cursor escape")
	}
	payload := encodeMarkers([]CommandResult{{Stdout: wantIncidentStdout}})
	return []byte(raw[:start] + payload + raw[end:])
}

func TestRunCommandsSerialWindows_RealIncidentReplay(t *testing.T) {
	commands := []string{`powershell -NoProfile -ExecutionPolicy Bypass -File "C:\\ProgramData\\grader.ps1"`}

	session := replaySession(t)
	splitAt := strings.Index(string(session), "G:0:O:0:")

	// Run several times with tight fragmentation to exercise the
	// settle-window fix under adversarial timing rather than relying on a
	// single lucky pass.
	for i := range 5 {
		srv := fakeSerialConsoleServer(t, session, splitAt, windowsDispatchMarker, 24, 8*time.Millisecond)
		conn, _, err := websocket.DefaultDialer.Dial(wsTestURL(srv), nil)
		if err != nil {
			t.Fatalf("run %d: dial: %v", i, err)
		}

		results, err := RunCommandsSerialWindows(conn, "skills", "skills", "", commands, time.Time{})
		_ = conn.Close()
		srv.Close()

		if err != nil {
			t.Fatalf("run %d: RunCommandsSerialWindows failed: %v", i, err)
		}
		if len(results) != 1 {
			t.Fatalf("run %d: expected 1 result, got %d", i, len(results))
		}
		if results[0].Stdout != wantIncidentStdout {
			t.Fatalf("run %d: stdout mismatch:\ngot:  %s\nwant: %s", i, results[0].Stdout, wantIncidentStdout)
		}
		if results[0].ExitCode != 0 {
			t.Fatalf("run %d: expected exit code 0, got %d", i, results[0].ExitCode)
		}
	}
}

const testWinPrompt = "\r\nC:\\Windows\\system32>"

// Each finished command restarts the result window, so a run longer than
// one window succeeds while commands keep finishing.
func TestCollectWindowsOutput_ExtendsOnMarkerProgress(t *testing.T) {
	steps := make([]scriptStep, 0, 6)
	for i := range 5 {
		steps = append(steps, scriptStep{150 * time.Millisecond, fmt.Sprintf("G:%d:X:0:0:0\r\n", i)})
	}
	steps = append(steps, scriptStep{150 * time.Millisecond, "G:END:5" + testWinPrompt})
	console := dialTestConsole(t, scriptedServer(t, steps))
	defer console.Close()

	out, sawEnd, err := collectWindowsOutput(console, 400*time.Millisecond, time.Now().Add(5*time.Second))
	if err != nil || !sawEnd {
		t.Fatalf("want the end marker, got sawEnd=%v err=%v out=%q", sawEnd, err, out)
	}
	if _, err := decodeInlineResults(stripANSI(out), 5); err != nil {
		t.Fatalf("collected output does not decode: %v", err)
	}
}

// Repaints and other bytes without markers are not progress: collection
// must stop after one window (the old byte-progress rule kept a session
// with a repainting progress bar alive for up to 14 minutes).
func TestCollectWindowsOutput_StopsWithoutMarkers(t *testing.T) {
	steps := make([]scriptStep, 0, 40)
	for range 40 {
		steps = append(steps, scriptStep{50 * time.Millisecond, "\x1b[2;1HLoading module ActiveDirectory..."})
	}
	console := dialTestConsole(t, scriptedServer(t, steps))
	defer console.Close()

	start := time.Now()
	_, sawEnd, err := collectWindowsOutput(console, 300*time.Millisecond, time.Now().Add(10*time.Second))
	if err != nil || sawEnd {
		t.Fatalf("want a plain stop without the end marker, got sawEnd=%v err=%v", sawEnd, err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("kept collecting %v without marker progress", elapsed)
	}
}

// Collection never runs past the deadline, however much progress is made.
func TestCollectWindowsOutput_StopsAtDeadline(t *testing.T) {
	steps := make([]scriptStep, 0, 100)
	for i := range 100 {
		steps = append(steps, scriptStep{50 * time.Millisecond, fmt.Sprintf("G:%d:X:0:0:0\r\n", i)})
	}
	console := dialTestConsole(t, scriptedServer(t, steps))
	defer console.Close()

	start := time.Now()
	out, sawEnd, err := collectWindowsOutput(console, time.Second, start.Add(600*time.Millisecond))
	if err != nil || sawEnd {
		t.Fatalf("want a stop at the deadline, got sawEnd=%v err=%v", sawEnd, err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("collected for %v, deadline was 600ms", elapsed)
	}
	if !strings.Contains(out, "G:0:X:0:0:0") {
		t.Fatalf("output collected before the deadline was lost: %q", out)
	}
}
