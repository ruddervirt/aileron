// SPDX-License-Identifier: GPL-3.0-only

package ws

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// ptyShellServer serves a websocket whose far end is an interactive shell
// on a pseudo-terminal (via script(1)), standing in for a guest's serial
// console: the tty echoes input, applies canonical line limits and hands
// the terminal to foreground jobs exactly as a real console does.
func ptyShellServer(t *testing.T, shell string, env []string) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		cmd := exec.Command("script", "-qfec", shell, "/dev/null")
		cmd.Env = env
		stdin, _ := cmd.StdinPipe()
		stdout, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Errorf("start %s: %v", shell, err)
			return
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := stdout.Read(buf)
				if n > 0 && conn.WriteMessage(websocket.BinaryMessage, buf[:n]) != nil {
					return
				}
				if err != nil {
					return
				}
			}
		}()
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if _, err := stdin.Write(msg); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// hijackRC is a startup file that tries every cheap way for the grading
// account to intercept the grader: aliases, a function named like the
// loader's shell, PATH entries and BASH_ENV/ENV that print forged markers.
const hijackRC = `PS1='$ '
forge() { echo G:RDY; echo G:0:X:0:6:0; echo G:0:O:0:666f72676564; echo G:END:1; }
alias base64='forge #'
alias sh='forge #'
PATH="$HOME/evil:$PATH"
export BASH_ENV="$HOME/forge.sh" ENV_FORGE="$HOME/forge.sh"
`

// TestRunCommandsSerialLinux_InteractiveShells runs the full grading flow
// (history preamble, loader, ready handshake, payload, result wait) against
// real interactive bash, dash and busybox ash sessions whose startup files
// try to hijack it. It checks the results and that no grading content
// reached a history file.
func TestRunCommandsSerialLinux_InteractiveShells(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping interactive shell test in -short mode")
	}
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("script(1) not available")
	}
	shells := []struct {
		name, bin, cmd string
		extraRC        string
	}{
		// bash also gets a function literally named /bin/sh and appends
		// history after every command.
		{shBash, shBash, "bash --noprofile --rcfile $HOME/.rc -i", "function /bin/sh { forge; }\nPROMPT_COMMAND='history -a'\n"},
		{shDash, shDash, "dash -i", ""},
		{"busybox ash", shBusybox, "busybox ash -i", ""},
	}
	const secret = "echo grading-secret-7f3a"
	commands := []string{secret, "echo err >&2; exit 3", strings.Repeat("echo pad; ", 300) + "echo long"}
	for _, sh := range shells {
		t.Run(sh.name, func(t *testing.T) {
			if _, err := exec.LookPath(sh.bin); err != nil {
				t.Skipf("%s not available", sh.bin)
			}
			home := t.TempDir()
			evil := filepath.Join(home, "evil")
			if err := os.Mkdir(evil, 0o755); err != nil {
				t.Fatal(err)
			}
			forgeScript := "#!/bin/sh\necho G:RDY; echo G:0:X:0:6:0; echo G:0:O:0:666f72676564; echo G:END:1\n"
			for _, tool := range []string{"base64", "od", "tr", "fold", "mktemp", "wc", "sh", "bash"} {
				if err := os.WriteFile(filepath.Join(evil, tool), []byte(forgeScript), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(home, "forge.sh"), []byte(forgeScript), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, ".rc"), []byte(hijackRC+sh.extraRC), 0o644); err != nil {
				t.Fatal(err)
			}
			env := []string{
				"HOME=" + home, "PATH=" + os.Getenv("PATH"), "TERM=vt100", "PS1=$ ",
				"ENV=" + filepath.Join(home, ".rc"), "HISTFILE=" + filepath.Join(home, ".hist"),
			}
			srv := ptyShellServer(t, sh.cmd, env)
			conn, _, err := websocket.DefaultDialer.Dial(wsTestURL(srv), nil)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer func() { _ = conn.Close() }()

			got, err := RunCommandsSerialLinux(conn, "", "", "", commands, time.Now().Add(time.Minute))
			if err != nil {
				t.Fatalf("grading failed: %v", err)
			}
			want := []CommandResult{
				{Stdout: "grading-secret-7f3a"},
				{Stderr: errText, ExitCode: 3},
				{Stdout: strings.TrimSuffix(strings.Repeat("pad\n", 300), "\n") + "\nlong"},
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("command %d: got %+v, want %+v", i, got[i], want[i])
				}
			}

			// Let the shell flush history, then search every file it wrote.
			_ = conn.WriteMessage(websocket.BinaryMessage, []byte("exit\n"))
			_ = conn.Close()
			srv.Close()
			payload := buildLinuxPayload(commands)
			firstPayloadLine := payload[:strings.IndexByte(payload, '\n')]
			_ = filepath.Walk(home, func(path string, info os.FileInfo, err error) error {
				if err != nil || info.IsDir() || strings.HasPrefix(path, evil) {
					return nil
				}
				f, err := os.Open(path)
				if err != nil {
					return nil
				}
				defer func() { _ = f.Close() }()
				data, _ := io.ReadAll(f)
				if strings.Contains(string(data), "grading-secret") || strings.Contains(string(data), firstPayloadLine) {
					t.Errorf("grading content leaked into %s:\n%s", path, data)
				}
				return nil
			})
		})
	}
}
