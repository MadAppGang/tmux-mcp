package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests drive the tool surface only: start-and-watch, watch-pane and the
// tools around them, read back as JSON.

// watchJSON is the part of a WatchResult these tests read. ExitCode is a raw
// message so that null and 0 stay different answers.
type watchJSON struct {
	Slot          int             `json:"slot"`
	Event         string          `json:"event"`
	Detail        string          `json:"detail"`
	Output        string          `json:"output"`
	ExitStatus    string          `json:"exitStatus"`
	ExitCode      json.RawMessage `json:"exitCode"`
	TotalLines    *int            `json:"totalLines"`
	HasEarlier    bool            `json:"hasEarlier"`
	EarlierOffset *int            `json:"earlierOffset"`

	// Notes are the texts that came after the JSON.
	Notes []string `json:"-"`
}

// code is the exit code as text: "null", a number, or "absent".
func (w watchJSON) code() string {
	if len(w.ExitCode) == 0 {
		return "absent"
	}
	return string(w.ExitCode)
}

// watch calls a watching tool and decodes its result.
func watch(t *testing.T, c *mcpClient, tool string, args map[string]any) watchJSON {
	t.Helper()
	res := callTool(t, c, tool, args)
	if res.IsError {
		t.Fatalf("%s %v failed: %s", tool, args, res.text(t, tool))
	}
	return decodeWatch(t, tool, res)
}

// decodeWatch decodes the result of a watching tool that did not fail.
func decodeWatch(t *testing.T, tool string, res callToolResult) watchJSON {
	t.Helper()
	text := res.text(t, tool)
	var out watchJSON
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode %s result: %v\n%s", tool, err, text)
	}
	for _, c := range res.Content[1:] {
		out.Notes = append(out.Notes, c.Text)
	}
	return out
}

// requireShellEnded asserts that a watch reported the tracked command exited
// with code, and that the command ended the slot's shell and the slot with it.
func requireShellEnded(t *testing.T, w watchJSON, code int) {
	t.Helper()
	requireExited(t, w, code)
	if !containsString(w.Notes, shellExitedNote) {
		t.Fatalf("the watch of a command that ended its shell carries notes %q, want %q", w.Notes, shellExitedNote)
	}
}

// requireExited asserts that a watch reported the tracked command exited with
// code, through the exit trigger.
func requireExited(t *testing.T, w watchJSON, code int) {
	t.Helper()
	if w.ExitStatus != "exited" || w.code() != fmt.Sprint(code) {
		t.Fatalf("exitStatus %q, exitCode %s, want %q and %d (event %q, detail %q)\noutput:\n%s",
			w.ExitStatus, w.code(), "exited", code, w.Event, w.Detail, w.Output)
	}
	if w.Event != "exit" || w.Detail != fmt.Sprintf("the command exited with code %d", code) {
		t.Fatalf("event %q with detail %q, want exit with \"the command exited with code %d\"",
			w.Event, w.Detail, code)
	}
}

// requireUnknown asserts that a watch reported no exit status, and no code.
func requireUnknown(t *testing.T, w watchJSON) {
	t.Helper()
	if w.ExitStatus != "unknown" || w.code() != "null" {
		t.Fatalf("exitStatus %q, exitCode %s, want %q and null (event %q, detail %q)",
			w.ExitStatus, w.code(), "unknown", w.Event, w.Detail)
	}
}

// outputHasLine reports whether one line of output, trimmed, is exactly want.
func outputHasLine(output, want string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// runDirs lists the run directories a server process has made.
func runDirs(t *testing.T, c *mcpClient) []string {
	t.Helper()
	dirs, err := filepath.Glob(fmt.Sprintf("/tmp/tmux-mcp-r-%d-*", c.cmd.Process.Pid))
	if err != nil {
		t.Fatalf("glob the run directories: %v", err)
	}
	return dirs
}

// TestStartAndWatchExitCode runs a command that exits 0 and one that exits 3 in
// every kind of slot, and reads the code back from start-and-watch. exit runs
// in the slot's own shell, so it ends the slot, and the result says so; the
// second command opens the slot again.
func TestStartAndWatchExitCode(t *testing.T) {
	kinds := []struct {
		name string
		args map[string]any
	}{
		{"beside", map[string]any{"slot": 1}},
		{"window", map[string]any{"slot": 2, "window": true}},
		{"isolated", map[string]any{"slot": 3, "isolated": true}},
	}
	run := func(t *testing.T, c *mcpClient, base map[string]any) {
		for _, code := range []int{0, 3} {
			args := map[string]any{"command": fmt.Sprintf("exit %d", code), "timeout": 20}
			for k, v := range base {
				args[k] = v
			}
			requireShellEnded(t, watch(t, c, "start-and-watch", args), code)
		}
	}
	for _, kind := range kinds {
		t.Run("tmux/"+kind.name, func(t *testing.T) {
			c, _ := agentPaneFixture(t)
			run(t, c, kind.args)
		})
	}
	for _, kind := range kinds[:2] {
		t.Run("herdr/"+kind.name, func(t *testing.T) {
			h := startHerdrSession(t)
			c := h.mcpClient(t)
			t.Cleanup(func() { c.callToolJSON(t, "close-pane", map[string]any{"slot": "all"}, &[]closedPane{}) })
			run(t, c, kind.args)
		})
	}
}

// watchedShell is a shell a pane can run, and how to start it bare.
type watchedShell struct {
	name    string
	command string // tmux default-command
	posix   bool
}

// watchedShells are the shells TestWatchedCommandShapes covers, those present.
func watchedShells(t *testing.T) []watchedShell {
	t.Helper()
	var shells []watchedShell
	if bash, err := lookBash(); err == nil {
		shells = append(shells, watchedShell{"bash", "exec " + bash + " --norc --noprofile", true})
	} else {
		shells = append(shells, watchedShell{name: "bash"})
	}
	for _, name := range []string{"zsh", "dash"} {
		if path, err := exec.LookPath(name); err == nil {
			shells = append(shells, watchedShell{name, "exec " + path, true})
		} else {
			shells = append(shells, watchedShell{name: name})
		}
	}
	if path, err := exec.LookPath("fish"); err == nil {
		shells = append(shells, watchedShell{"fish", "exec " + path + " --no-config", false})
	} else {
		shells = append(shells, watchedShell{name: "fish"})
	}
	return shells
}

// requireShellAlive asserts that slot 1 is alive with the shell in front.
func requireShellAlive(t *testing.T, c *mcpClient, shell string) {
	t.Helper()
	got := listedSlots(t, c)[1]
	if !got.IsAlive || strings.TrimPrefix(got.ForegroundCmd, "-") != shell {
		t.Fatalf("slot 1 is alive=%v running %q, want the %s shell alive in front", got.IsAlive, got.ForegroundCmd, shell)
	}
}

// waitForScreenLine polls slot 1's screen until one line of it is exactly want.
func waitForScreenLine(t *testing.T, c *mcpClient, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var screen string
	for time.Now().Before(deadline) {
		screen = c.callToolText(t, "capture-pane", map[string]any{"slot": 1})
		if outputHasLine(screen, want) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no line of slot 1 reads %q within 5s:\n%s", want, screen)
}

// TestWatchedCommandShapes runs commands of every awkward shape through
// start-and-watch under each shell: one that exits, one that fails under
// errexit, a trailing comment, a background job, a heredoc and a quote. Each
// status is the command's own, and the pane's shell survives all of them.
func TestWatchedCommandShapes(t *testing.T) {
	for _, sh := range watchedShells(t) {
		t.Run(sh.name, func(t *testing.T) {
			if sh.command == "" {
				t.Skipf("%s is not installed", sh.name)
			}
			useDefaultCommand(t, sh.command)
			c, _ := agentPaneFixture(t)
			startW := func(command string) watchJSON {
				return watch(t, c, "start-and-watch", map[string]any{"command": command, "timeout": 20})
			}

			w := startW("exit 7")
			requireExited(t, w, 7)
			requireShellAlive(t, c, sh.name)

			if sh.posix {
				c.callToolJSON(t, "send-keys", map[string]any{"keys": "set -e", "enter": true}, &map[string]any{})
				w = startW("false")
				requireExited(t, w, 1)
				requireShellAlive(t, c, sh.name)
				c.callToolJSON(t, "send-keys", map[string]any{
					"keys": "case $- in *e*) echo ERREXIT-ON;; *) echo ERREXIT-OFF;; esac", "enter": true,
				}, &map[string]any{})
				waitForScreenLine(t, c, "ERREXIT-ON")
				c.callToolJSON(t, "send-keys", map[string]any{"keys": "set +e", "enter": true}, &map[string]any{})
			}

			w = startW("echo hi # c")
			requireExited(t, w, 0)
			if !outputHasLine(w.Output, "hi") {
				t.Errorf("the output of `echo hi # c` has no line \"hi\":\n%s", w.Output)
			}

			w = startW("sleep 0.2 &\necho x")
			requireExited(t, w, 0)
			if !outputHasLine(w.Output, "x") {
				t.Errorf("the output of a command with a background job has no line \"x\":\n%s", w.Output)
			}

			// fish has no heredoc; a multi-line pipe stands in for it there.
			multiLine := "cat <<'EOF'\nheredoc-body\nEOF"
			if !sh.posix {
				multiLine = "printf '%s\\n' heredoc-body |\ncat"
			}
			w = startW(multiLine)
			requireExited(t, w, 0)
			if !outputHasLine(w.Output, "heredoc-body") {
				t.Errorf("the output of %q has no line \"heredoc-body\":\n%s", multiLine, w.Output)
			}

			w = startW(`echo "don't"`)
			requireExited(t, w, 0)
			if !outputHasLine(w.Output, "don't") {
				t.Errorf("the output of `echo \"don't\"` has no line \"don't\":\n%s", w.Output)
			}
			requireShellAlive(t, c, sh.name)
		})
	}
}

// TestWatchedCommandKeepsTTY: the command's output is still the terminal.
func TestWatchedCommandKeepsTTY(t *testing.T) {
	c, _ := agentPaneFixture(t)
	w := watch(t, c, "start-and-watch", map[string]any{"command": "[ -t 1 ] && echo TTY-YES", "timeout": 20})
	requireExited(t, w, 0)
	if !outputHasLine(w.Output, "TTY-YES") {
		t.Fatalf("the command did not see a terminal on stdout:\n%s", w.Output)
	}
}

// TestStaleExitStatusNotReported: once input is sent after the tracked command
// ended, its status no longer describes the slot. The command ends the slot's
// shell, and the input opens the slot again.
func TestStaleExitStatusNotReported(t *testing.T) {
	c, _ := agentPaneFixture(t)
	requireShellEnded(t, watch(t, c, "start-and-watch", map[string]any{"command": "exit 0", "timeout": 20}), 0)

	c.callToolJSON(t, "send-keys", map[string]any{"keys": "sleep 5", "enter": true}, &map[string]any{})
	started := time.Now()
	w := watch(t, c, "watch-pane", map[string]any{"timeout": 2, "triggers": "exit"})
	if w.Event == "exit" || w.ExitStatus == "exited" {
		t.Fatalf("watch-pane after send-keys answered event %q, exitStatus %q, exitCode %s after %v: "+
			"the status of the command before it was reported for the one after",
			w.Event, w.ExitStatus, w.code(), time.Since(started).Round(time.Millisecond))
	}
	requireUnknown(t, w)
}

// TestUserTypedCommandAfterTrackedRun: a command the user types by hand after
// the tracked one ended is not the tracked command.
func TestUserTypedCommandAfterTrackedRun(t *testing.T) {
	c, self := agentPaneFixture(t)
	requireExited(t, watch(t, c, "start-and-watch", map[string]any{"command": "true", "timeout": 20}), 0)
	pane := slotPaneID(t, self, 1)

	tmuxExec(t, "send-keys", "-t", pane, "-l", "sleep 3")
	tmuxExec(t, "send-keys", "-t", pane, "Enter")
	waitForPaneRunning(t, pane, "sleep")

	w := watch(t, c, "watch-pane", map[string]any{"timeout": 1, "triggers": "exit"})
	requireUnknown(t, w)

	// The record is gone, so the shell coming back does not revive it.
	waitForPaneIdle(t, pane)
	requireUnknown(t, watch(t, c, "watch-pane", map[string]any{"timeout": 1, "triggers": "exit"}))
}

// TestWatchPaneAfterTimeoutKeepsExitCode: a watch that times out while the
// command runs says so, and a later watch reads its code, which the slot's
// shell reported as the command's exit ended it.
func TestWatchPaneAfterTimeoutKeepsExitCode(t *testing.T) {
	c, _ := agentPaneFixture(t)
	w := watch(t, c, "start-and-watch", map[string]any{"command": "sleep 2; exit 4", "timeout": 1})
	if w.Event != "timeout" || w.ExitStatus != "running" || w.code() != "null" {
		t.Fatalf("event %q, exitStatus %q, exitCode %s, want timeout, %q and null",
			w.Event, w.ExitStatus, w.code(), "running")
	}
	requireShellEnded(t, watch(t, c, "watch-pane", map[string]any{"timeout": 15, "triggers": "exit"}), 4)
}

// TestTypedCommandExitUnknown: a command sent with send-keys has no status,
// and its failure is never reported as 0.
func TestTypedCommandExitUnknown(t *testing.T) {
	c, self := agentPaneFixture(t)
	c.callToolJSON(t, "send-keys", map[string]any{"keys": "false", "enter": true}, &map[string]any{})
	waitForPaneIdle(t, slotPaneID(t, self, 1))
	requireUnknown(t, watch(t, c, "watch-pane", map[string]any{"timeout": 1, "triggers": "exit"}))
}

// TestWrapperSkippedInNestedForeground: when something other than the pane's
// own shell holds the terminal, the command is typed bare and its status is
// unknown.
func TestWrapperSkippedInNestedForeground(t *testing.T) {
	c, self := agentPaneFixture(t)
	nested, err := exec.LookPath("dash")
	if err != nil {
		nested = "/bin/sh"
	}
	pane := openSlot(t, c, self, 1)
	c.callToolJSON(t, "send-keys", map[string]any{"keys": nested, "enter": true}, &map[string]any{})
	waitForPaneRunning(t, pane, filepath.Base(nested))
	t.Cleanup(func() {
		c.callToolJSON(t, "send-keys", map[string]any{"keys": "exit", "enter": true}, &map[string]any{})
	})

	w := watch(t, c, "start-and-watch", map[string]any{
		"command": "echo nested-ok", "pattern": "^nested-ok$", "timeout": 15,
	})
	if w.Event != "pattern:^nested-ok$" {
		t.Fatalf("event %q (%s), want the pattern to match", w.Event, w.Detail)
	}
	requireUnknown(t, w)

	screen := c.callToolText(t, "capture-pane", map[string]any{"slot": 1})
	if !strings.Contains(screen, "echo nested-ok") || strings.Contains(screen, "tmux-mcp-r-") {
		t.Fatalf("the nested shell was not typed the bare command:\n%s", screen)
	}
}

// TestReadinessPatternIgnoresEcho: the readiness pattern is matched against
// the command's output, never against the typed line or the printed marker.
func TestReadinessPatternIgnoresEcho(t *testing.T) {
	c, _ := agentPaneFixture(t)
	w := watch(t, c, "start-and-watch", map[string]any{"command": "echo started", "pattern": "started", "timeout": 20})
	if w.Event != "pattern:started" || w.Detail != "Ready — matched: started" {
		t.Fatalf("event %q with detail %q, want the pattern matched on the line \"started\"", w.Event, w.Detail)
	}
}

// TestWrapperFilesRemoved: a run directory goes when its record is replaced
// and when its slot is closed. The slot runs a shell under a default-command,
// which gets no prompt hook, so start-and-watch takes the wrapper there.
func TestWrapperFilesRemoved(t *testing.T) {
	bash, err := lookBash()
	if err != nil {
		t.Skip("bash is not installed")
	}
	useDefaultCommand(t, "exec "+bash+" --norc --noprofile")
	c, _ := agentPaneFixture(t)
	requireExited(t, watch(t, c, "start-and-watch", map[string]any{"command": "true", "timeout": 20}), 0)
	first := runDirs(t, c)
	if len(first) != 1 {
		t.Fatalf("after one start-and-watch the server has run directories %v, want one", first)
	}

	requireExited(t, watch(t, c, "start-and-watch", map[string]any{"command": "true", "timeout": 20}), 0)
	second := runDirs(t, c)
	if _, err := os.Stat(first[0]); !os.IsNotExist(err) {
		t.Fatalf("the first run directory %s is still there after a second start-and-watch (%v)", first[0], err)
	}
	if len(second) != 1 {
		t.Fatalf("after a second start-and-watch the server has run directories %v, want one", second)
	}

	closedSlots(t, c, map[string]any{"slot": 1})
	if left := runDirs(t, c); len(left) != 0 {
		t.Fatalf("run directories %v are still there after close-pane", left)
	}
}

// TestForbiddenStatusWhileReadWaits: in a hooked slot a status file that may
// not be opened does not show whose it is, so a command that waits for a line
// beside one is not taken for ended. fish runs its read in the shell itself, in
// the same line editor as its prompt. The command removes the file after that,
// since the hook writes over a file in place, and its code then arrives.
func TestForbiddenStatusWhileReadWaits(t *testing.T) {
	t.Parallel()
	skipAsRoot(t)
	const timeout = 6
	s := hookedLostSlot(t, "fish")
	w, _ := s.start(t, "touch {dir}/done; chmod 000 {dir}/done; read -P 'Your name: ' x; rm -f {dir}/done; touch {ran}; sh -c 'exit 3'", timeout)
	if left := s.statusLeft(t); left != "forbidden" {
		t.Fatalf("the status file is %q while the read waits, want forbidden", left)
	}
	if _, err := os.Stat(s.ran); err == nil {
		t.Fatal("the read returned without input, so it was not waiting")
	}
	requireUnknown(t, w)
	requireTimedOut(t, w, fmt.Sprintf("Timed out after %ds", timeout)+noStatusTimeout)

	s.send(t, "answer", true)
	requireExited(t, watch(t, s.c, "watch-pane", map[string]any{"slot": s.n, "timeout": lostTimeout, "triggers": "exit"}), 3)
}
