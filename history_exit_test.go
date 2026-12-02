package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// historyBinEnv names an atuin binary for the tests that need one, for a
// machine that has none on PATH.
const historyBinEnv = "TMUX_MCP_TEST_ATUIN"

// historyShell is a zsh pane of the user's that records its commands with
// atuin, in a home of its own.
type historyShell struct {
	home string
	path string // PATH with atuin's directory first
	pane string
}

// historyBin is the atuin binary the tests use; the test is skipped without
// one, or without zsh or sqlite3.
func historyBin(t *testing.T) string {
	t.Helper()
	bin := os.Getenv(historyBinEnv)
	if bin == "" {
		p, err := exec.LookPath("atuin")
		if err != nil {
			t.Skipf("no atuin on PATH and %s is not set: the shell history path needs atuin", historyBinEnv)
		}
		bin = p
	}
	for _, need := range []string{"zsh", "sqlite3"} {
		if _, err := exec.LookPath(need); err != nil {
			t.Skipf("%s is not installed", need)
		}
	}
	return bin
}

// newHistoryShell splits a pane beside self running zsh with `atuin init zsh`,
// HOME in a temporary directory, and commands whose name starts with nohist
// left out of the history by atuin's own filter.
func newHistoryShell(t *testing.T, self string) historyShell {
	t.Helper()
	h, env := newHistoryHome(t)
	zsh, _ := exec.LookPath("zsh")
	args := []string{"split-window", "-d", "-t", self, "-P", "-F", "#{pane_id}"}
	for _, kv := range env {
		args = append(args, "-e", kv)
	}
	h.pane = tmuxExec(t, append(args, "exec "+zsh)...)
	waitForPaneIdle(t, h.pane)
	// The user has run something in it, so its history session has a row.
	tmuxExec(t, "send-keys", "-t", h.pane, "-l", "echo warm")
	tmuxExec(t, "send-keys", "-t", h.pane, "Enter")
	h.awaitDB(t)
	waitForPaneIdle(t, h.pane)
	return h
}

// newHerdrHistoryShell is newHistoryShell in a private herdr session whose
// panes run zsh: a pane split beside the agent's with the same environment.
func newHerdrHistoryShell(t *testing.T, s *herdrSession) historyShell {
	t.Helper()
	h, env := newHistoryHome(t)
	args := []string{"pane", "split", s.agent, "--direction", "right", "--no-focus"}
	for _, kv := range env {
		args = append(args, "--env", kv)
	}
	var split struct {
		Result struct {
			Pane struct {
				PaneID string `json:"pane_id"`
			} `json:"pane"`
		} `json:"result"`
	}
	s.cli(t, &split, args...)
	h.pane = split.Result.Pane.PaneID
	s.waitIdleShell(t, h.pane)
	s.cli(t, nil, "pane", "send-text", h.pane, "echo warm")
	s.cli(t, nil, "pane", "send-keys", h.pane, "Enter")
	h.awaitDB(t)
	s.waitIdleShell(t, h.pane)
	return h
}

// awaitDB waits for the shell's first command to create its history database.
func (h historyShell) awaitDB(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for historyDBIn(h.home) == "" {
		if time.Now().After(deadline) {
			t.Fatalf("the shell wrote no history database under %s", h.home)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// newHistoryHome writes the home of a zsh that records its commands with
// atuin, and returns it with the environment a pane needs to use it.
func newHistoryHome(t *testing.T) (historyShell, []string) {
	t.Helper()
	bin := historyBin(t)
	home := t.TempDir()
	zdot := filepath.Join(home, "zdot")
	cfg := filepath.Join(home, ".config", "atuin")
	for _, d := range []string{zdot, cfg} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h := historyShell{home: home, path: filepath.Dir(bin) + ":" + os.Getenv("PATH")}
	files := map[string]string{
		filepath.Join(cfg, "config.toml"): "history_filter = [\"^nohist\"]\n",
		filepath.Join(zdot, ".zshrc"): "export PATH=" + shellQuote(h.path) + "\n" +
			"PROMPT='P> '\n" +
			"nohist-seven() { return 7 }\n" +
			"eval \"$(atuin init zsh --disable-up-arrow --disable-ctrl-r)\"\n",
	}
	for path, text := range files {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return h, []string{"HOME=" + home, "ZDOTDIR=" + zdot,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "ATUIN_AUTO_SYNC=false"}
}

// historyDBIn is the history database under home, "" while there is none.
func historyDBIn(home string) string {
	db := filepath.Join(home, ".atuin", "data", "history.db")
	if _, err := os.Stat(db); err == nil {
		return db
	}
	return ""
}

// serverEnv is the environment a server needs to read this shell's history.
func (h historyShell) serverEnv(self string) []string {
	return append([]string{"TMUX_PANE=" + self}, h.historyEnv()...)
}

// historyEnv is the part of serverEnv that finds the history.
func (h historyShell) historyEnv() []string {
	return []string{"HOME=" + h.home, "PATH=" + h.path,
		"XDG_CONFIG_HOME=" + filepath.Join(h.home, ".config"), "XDG_DATA_HOME=" + filepath.Join(h.home, ".local", "share")}
}

// borrowPane lends the user pane to the server and returns its slot.
func borrowPane(t *testing.T, c *mcpClient, pane string) int {
	t.Helper()
	var panes []listedPane
	raw := c.callToolText(t, "list-panes", map[string]any{"screen": false})
	if err := json.Unmarshal([]byte(raw), &panes); err != nil {
		t.Fatalf("list-panes: %v\n%s", err, raw)
	}
	ref := ""
	for _, p := range panes {
		if p.Role == roleUser && p.State == stateIdle {
			ref = p.Ref
		}
	}
	if ref == "" {
		t.Fatalf("no idle user pane listed: %+v", panes)
	}
	var opened map[string]any
	c.callToolJSON(t, "open-pane", map[string]any{"borrow": ref}, &opened)
	slot, _ := opened["slot"].(float64)
	if opened["borrowed"] != true || slot == 0 {
		t.Fatalf("borrow answered %v", opened)
	}
	return int(slot)
}

// execJSON is execute-command's result as these tests read it.
type execJSON struct {
	Output     string `json:"output"`
	ExitCode   int    `json:"exitCode"`
	TimedOut   bool   `json:"timedOut"`
	TotalLines *int   `json:"totalLines"`
	Notes      []string
}

func execIn(t *testing.T, c *mcpClient, slot int, command string) execJSON {
	t.Helper()
	res := callTool(t, c, "execute-command", map[string]any{"slot": slot, "command": command, "timeoutSeconds": 20})
	text := res.text(t, "execute-command")
	if res.IsError {
		t.Fatalf("execute-command %q failed: %s", command, text)
	}
	var out execJSON
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode: %v\n%s", err, text)
	}
	for _, c := range res.Content[1:] {
		out.Notes = append(out.Notes, c.Text)
	}
	return out
}

// TestBorrowedPaneExitCodesFromHistory: in a borrowed pane whose shell records
// its commands, execute-command and start-and-watch type the bare command and
// read its exit code from the shell's history; a command the history leaves
// out has an unknown status and no code. The screen shows the commands as
// typed, never the wrapper.
func TestBorrowedPaneExitCodesFromHistory(t *testing.T) {
	_, self := agentPaneFixture(t)
	h := newHistoryShell(t, self)
	c := startMCPClient(t, h.serverEnv(self))
	t.Cleanup(func() { c.callToolJSON(t, "close-pane", map[string]any{"slot": "all"}, &[]closedPane{}) })
	slot := borrowPane(t, c, h.pane)
	requireHistoryExitCodes(t, c, slot, func() string { return tmuxExec(t, "capture-pane", "-p", "-t", h.pane) })
}

// TestHerdrBorrowedPaneExitCodesFromHistory is the same borrowed pane in a
// private herdr session.
func TestHerdrBorrowedPaneExitCodesFromHistory(t *testing.T) {
	historyBin(t)
	zsh, _ := exec.LookPath("zsh")
	s := startHerdrSessionEnv(t, []string{"SHELL=" + zsh})
	h := newHerdrHistoryShell(t, s)
	c := startMCPClient(t, append([]string{
		"HERDR_ENV=1",
		"HERDR_PANE_ID=" + s.agent,
		"HERDR_TAB_ID=" + s.tab,
		"HERDR_WORKSPACE_ID=" + s.workspace,
		"HERDR_SESSION=" + s.name,
		"HERDR_SOCKET_PATH=" + s.socket,
		"SHELL=" + zsh,
	}, h.historyEnv()...), "--backend=herdr")
	t.Cleanup(func() { c.callToolJSON(t, "close-pane", map[string]any{"slot": "all"}, &[]closedPane{}) })
	slot := borrowPane(t, c, h.pane)
	requireHistoryExitCodes(t, c, slot, func() string { return s.screen(t, h.pane) })
}

// requireHistoryExitCodes runs commands in a borrowed pane whose shell records
// its history and checks their exit codes, output and what the pane shows.
func requireHistoryExitCodes(t *testing.T, c *mcpClient, slot int, screenOf func() string) {
	t.Helper()
	for _, tc := range []struct {
		command string
		code    int
		output  string
	}{
		{"true", 0, ""},
		{"false", 1, ""},
		{"(exit 42)", 42, ""},
		{"echo from-history", 0, "from-history"},
	} {
		out := execIn(t, c, slot, tc.command)
		if out.ExitCode != tc.code || out.TimedOut || containsString(out.Notes, statusUnreadableNote) {
			t.Errorf("%s: exitCode %d, timedOut %v, notes %q; want %d with no note",
				tc.command, out.ExitCode, out.TimedOut, out.Notes, tc.code)
		}
		if out.Output != tc.output {
			t.Errorf("%s: output %q, want %q", tc.command, out.Output, tc.output)
		}
	}

	w := watch(t, c, "start-and-watch", map[string]any{"slot": slot, "command": "(exit 3)", "timeout": 20})
	requireExited(t, w, 3)

	screen := screenOf()
	if !strings.Contains(screen, "P> (exit 42)") || strings.Contains(screen, "tmux-mcp-") {
		t.Fatalf("the borrowed pane was not typed the bare commands:\n%s", screen)
	}

	// Last: a shell found to record nothing takes the wrapper afterwards.
	out := execIn(t, c, slot, "nohist-seven")
	if out.ExitCode != -1 || !containsString(out.Notes, statusUnreadableNote) {
		t.Fatalf("a command left out of the history: exitCode %d, notes %q; want -1 with %q",
			out.ExitCode, out.Notes, statusUnreadableNote)
	}
}

// TestBorrowedPaneWatchUnknownWithoutRecord: start-and-watch of a command the
// history leaves out ends once the shell is back, with no exit code.
func TestBorrowedPaneWatchUnknownWithoutRecord(t *testing.T) {
	_, self := agentPaneFixture(t)
	h := newHistoryShell(t, self)
	c := startMCPClient(t, h.serverEnv(self))
	t.Cleanup(func() { c.callToolJSON(t, "close-pane", map[string]any{"slot": "all"}, &[]closedPane{}) })
	slot := borrowPane(t, c, h.pane)

	started := time.Now()
	w := watch(t, c, "start-and-watch", map[string]any{"slot": slot, "command": "nohist-seven", "timeout": 20})
	requireUnknown(t, w)
	if w.Event != "exit" || time.Since(started) > 10*time.Second {
		t.Fatalf("event %q (%s) after %v, want the exit trigger soon after the shell is back",
			w.Event, w.Detail, time.Since(started))
	}
}

// TestMeasureHistoryGrace measures how long after the shell is back at its
// line editor the history row of a command is finished. It runs only when
// TMUX_MCP_MEASURE_HISTORY is set, as a measurement, not a check.
func TestMeasureHistoryGrace(t *testing.T) {
	runs, _ := strconv.Atoi(os.Getenv("TMUX_MCP_MEASURE_HISTORY"))
	if runs <= 0 {
		t.Skip("set TMUX_MCP_MEASURE_HISTORY=<runs> to measure")
	}
	sl, self := slotFixture(t)
	h := newHistoryShell(t, self.target())
	t.Setenv("HOME", h.home)
	t.Setenv("PATH", h.path)
	pane := newPaneRef(h.pane)
	ctx := context.Background()
	state, err := sl.b.Foreground(ctx, pane)
	if err != nil {
		t.Fatal(err)
	}
	key := shellKey{pane: pane, pid: state.PanePID}
	if !sl.history.recording(ctx, key) {
		t.Fatal("the shell does not count as recording")
	}
	facts, _ := sl.b.PaneFacts(ctx, pane)
	var gaps []time.Duration
	for i := 0; i < runs; i++ {
		command := fmt.Sprintf("true %d", i)
		t0 := time.Now()
		tmuxExec(t, "send-keys", "-t", h.pane, "-l", command)
		tmuxExec(t, "send-keys", "-t", h.pane, "Enter")
		// Wait for the shell to leave its editor, then to come back.
		var back time.Time
		left := false
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			st, err := sl.b.Foreground(ctx, pane)
			editing := err == nil && st != nil && st.ForegroundPID == st.PanePID && st.InputKnown &&
				st.LineEditing && st.PendingInput == 0
			if !editing {
				left = true
			} else if left || time.Since(t0) > 200*time.Millisecond {
				back = time.Now()
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if back.IsZero() {
			t.Fatalf("%s: the shell never came back", command)
		}
		for deadline := time.Now().Add(5 * time.Second); ; {
			if _, m, _ := sl.history.lookup(ctx, key, command, t0, facts.Cwd); m == matchFinished {
				gaps = append(gaps, time.Since(back))
				break
			}
			if time.Now().After(deadline) {
				_, m, rows := sl.history.lookup(ctx, key, command, t0, facts.Cwd)
				raw, err := queryHistoryDB(ctx, historyDBIn(h.home),
					"select timestamp, duration, exit, session, cwd, command from history order by timestamp desc limit 4")
				var stderr []byte
				if ee, ok := err.(*exec.ExitError); ok {
					stderr = ee.Stderr
				}
				t.Fatalf("%s: no finished row 5s after the prompt (match %v, %d rows; cwd %q; t0 %d)\n%s %v %s\nscreen:\n%s",
					command, m, rows, facts.Cwd, t0.UnixNano(), raw, err, stderr,
					tmuxExec(t, "capture-pane", "-p", "-t", h.pane))
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
	pct := func(p float64) time.Duration { return gaps[int(p*float64(len(gaps)-1))] }
	t.Logf("history row finished after the editor came back, %d runs: min %v median %v p90 %v max %v",
		len(gaps), gaps[0].Round(time.Millisecond), pct(0.5).Round(time.Millisecond),
		pct(0.9).Round(time.Millisecond), gaps[len(gaps)-1].Round(time.Millisecond))
}
