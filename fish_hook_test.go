package main

import (
	"os/exec"
	"strings"
	"testing"
)

// TestFishSlotRunsTheBareCommand runs execute-command in a slot whose shell is
// fish. The server starts that shell with the prompt hook, so the command is
// typed as it is: the pane shows the bare line, the exit codes are the
// command's own, and output longer than one read comes back as its end.
func TestFishSlotRunsTheBareCommand(t *testing.T) {
	fish, err := exec.LookPath("fish")
	if err != nil {
		t.Skip("fish is not installed")
	}
	oldShell := tmuxExec(t, "show-options", "-gv", "default-shell")
	tmuxExec(t, "set-option", "-g", "default-shell", fish)
	t.Cleanup(func() { tmuxExec(t, "set-option", "-g", "default-shell", oldShell) })
	c, _ := agentPaneFixture(t)

	out, _ := runExec(t, c, map[string]any{"slot": 2, "command": "echo hook=$_tmux_mcp_dir"})
	if dir, ok := strings.CutPrefix(strings.TrimSpace(out.Output), "hook="); !ok || !strings.HasPrefix(dir, "/") {
		t.Fatalf("the fish slot has no prompt hook: %q", out.Output)
	}

	for _, tc := range []struct {
		command string
		code    int
	}{{"true", 0}, {"false", 1}, {"sh -c 'exit 42'", 42}, {"echo fish-out", 0}} {
		got, _ := runExec(t, c, map[string]any{"slot": 2, "command": tc.command})
		if got.ExitCode != tc.code {
			t.Errorf("%q in the fish slot exited %d, want %d", tc.command, got.ExitCode, tc.code)
		}
		if tc.command == "echo fish-out" && strings.TrimSpace(got.Output) != "fish-out" {
			t.Errorf("echo in the fish slot returned %q", got.Output)
		}
	}

	screen := captureOf(t, c, map[string]any{"slot": 2, "lines": 200})
	typed := 0
	for _, line := range strings.Split(screen, "\n") {
		if strings.HasSuffix(strings.TrimRight(line, " "), "sh -c 'exit 42'") {
			typed++
		}
		for _, wrapper := range []string{" tee ", "trap ", "tmux-mcp-r-"} {
			if strings.Contains(line, wrapper) {
				t.Errorf("the fish slot shows %q, which the bare command does not have: %q", wrapper, line)
			}
		}
	}
	if typed != 1 {
		t.Errorf("the fish slot shows the typed line %d times, want once:\n%s", typed, screen)
	}

	var long struct {
		Output     string `json:"output"`
		ExitCode   int    `json:"exitCode"`
		HasEarlier bool   `json:"hasEarlier"`
	}
	c.callToolJSON(t, "execute-command", map[string]any{"slot": 2, "command": "seq 1 1300", "timeoutSeconds": 20}, &long)
	lines := strings.Split(long.Output, "\n")
	if long.ExitCode != 0 || !long.HasEarlier || lines[len(lines)-1] != "1300" {
		t.Errorf("seq 1 1300 in the fish slot: exit %d, hasEarlier %v, last line %q",
			long.ExitCode, long.HasEarlier, lines[len(lines)-1])
	}
}
