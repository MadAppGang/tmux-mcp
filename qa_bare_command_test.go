package main

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The typed line is the user's command and nothing else.
//
// execute-command and start-and-watch type a command into a slot the server
// spawned. What the pane shows on the command's row must be the shell's
// prompt followed by exactly that command: no wrapper, no sourced run file
// under the temp dir, no subshell, no echoed "$ <command>" marker line.
//
// This file is self-contained on purpose: it uses only the tool surface and
// the long-standing test helpers (agentPaneFixture, tmuxExec, callTool,
// lookBash), so it can be dropped into an older checkout to show that an
// older server, which typed a wrapper line, fails it.

// TestTypedLineIsBareCommand is the negative control for the bare typed line.
func TestTypedLineIsBareCommand(t *testing.T) { bareCmdTypedLine(t) }

// TestQATypedLineIsBareCommand runs the same check under the QA run filter.
func TestQATypedLineIsBareCommand(t *testing.T) { bareCmdTypedLine(t) }

// bareCmdWrapperTraces are fragments that only a wrapper line or a sourced
// run file puts on screen; the bare commands below contain none. An echoed
// "$ <command>" marker is caught by the one-row rule instead.
var bareCmdWrapperTraces = []string{
	"tmux-mcp-", "trap ", "eval ", "| tee", "exit.tmp", ". /tmp/", "printf ''",
}

func bareCmdTypedLine(t *testing.T) {
	for _, name := range []string{"zsh", "bash"} {
		t.Run(name, func(t *testing.T) {
			var shell string
			if name == "bash" {
				p, err := lookBash()
				if err != nil {
					t.Skip(err)
				}
				shell = p
			} else {
				p, err := exec.LookPath(name)
				if err != nil {
					t.Skipf("%s is not installed", name)
				}
				shell = p
			}
			old := tmuxExec(t, "show-options", "-gv", "default-shell")
			tmuxExec(t, "set-option", "-g", "default-shell", shell)
			t.Cleanup(func() { tmuxExec(t, "set-option", "-g", "default-shell", old) })

			c, _ := agentPaneFixture(t)
			nonce := fmt.Sprintf("%d", time.Now().UnixNano()%1000000000)

			// execute-command in a slot the server spawns.
			execCmd := "echo bare-exec-" + nonce
			res := callTool(t, c, "execute-command", map[string]any{
				"slot": 2, "command": execCmd, "timeoutSeconds": 20,
			})
			text := res.text(t, "execute-command")
			if res.IsError || !strings.Contains(text, "bare-exec-"+nonce) {
				t.Fatalf("execute-command %q did not run: %s", execCmd, text)
			}
			bareCmdRequireTyped(t, c, 2, execCmd)

			// A second command in the same slot is typed bare too.
			execCmd2 := "echo again-" + nonce
			res = callTool(t, c, "execute-command", map[string]any{
				"slot": 2, "command": execCmd2, "timeoutSeconds": 20,
			})
			if res.IsError || !strings.Contains(res.text(t, "execute-command"), "again-"+nonce) {
				t.Fatalf("execute-command %q did not run: %s", execCmd2, res.text(t, "execute-command"))
			}
			bareCmdRequireTyped(t, c, 2, execCmd2)

			// start-and-watch in another slot the server spawns.
			watchCmd := "echo bare-watch-" + nonce
			res = callTool(t, c, "start-and-watch", map[string]any{
				"slot": 3, "command": watchCmd, "timeout": 20,
			})
			if res.IsError {
				t.Fatalf("start-and-watch %q failed: %s", watchCmd, res.text(t, "start-and-watch"))
			}
			bareCmdRequireTyped(t, c, 3, watchCmd)
		})
	}
}

// bareCmdRequireTyped reads the slot's screen and history and requires the
// command's row to be the prompt followed by exactly the command, once, with
// no wrapper trace anywhere on it.
func bareCmdRequireTyped(t *testing.T, c *mcpClient, slot int, command string) {
	t.Helper()
	var screen string
	var rows []string
	deadline := time.Now().Add(5 * time.Second)
	for {
		res := callTool(t, c, "capture-pane", map[string]any{"slot": slot, "lines": 200})
		if res.IsError {
			t.Fatalf("capture-pane slot %d failed: %s", slot, res.text(t, "capture-pane"))
		}
		screen = res.text(t, "capture-pane")
		rows = nil
		for _, row := range strings.Split(screen, "\n") {
			if strings.Contains(row, command) {
				rows = append(rows, strings.TrimRight(row, " "))
			}
		}
		if len(rows) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	for _, trace := range bareCmdWrapperTraces {
		for _, row := range strings.Split(screen, "\n") {
			if strings.Contains(row, trace) {
				t.Errorf("slot %d shows %q, which the bare command %q does not contain: %q",
					slot, trace, command, row)
				break
			}
		}
	}
	if len(rows) != 1 {
		t.Errorf("slot %d shows the command %q on %d rows, want exactly one typed row:\n%s",
			slot, command, len(rows), screen)
		return
	}
	row := rows[0]
	if !strings.HasSuffix(row, command) {
		t.Errorf("slot %d's typed row does not end with the command %q: %q\nscreen:\n%s",
			slot, command, row, screen)
		return
	}
	prompt := strings.TrimRight(strings.TrimSuffix(row, command), " ")
	for _, bad := range []string{"(", "{", ";", "|", "&&"} {
		if strings.Contains(prompt, bad) {
			t.Errorf("slot %d's typed row has %q before the command, so the command was wrapped: %q",
				slot, bad, row)
		}
	}
	if prompt == "" {
		t.Errorf("slot %d's typed row %q has no prompt before the command", slot, row)
	}
}
