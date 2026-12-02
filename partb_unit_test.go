package main

import (
	"strings"
	"testing"
	"time"
)

// A prompt that ends with a space, given with the space, still matches: the
// screen is read with trailing spaces trimmed.
func TestRunInReplPromptWithTrailingSpace(t *testing.T) {
	c, _ := agentPaneFixture(t)
	c.callToolJSON(t, "send-keys", map[string]any{
		"slot": 3, "keys": "env PS1='calc> ' sh", "enter": true,
	}, &map[string]any{})
	time.Sleep(700 * time.Millisecond)
	var repl map[string]any
	c.callToolJSON(t, "run-in-repl", map[string]any{
		"slot": 3, "input": "echo $((20 + 22))", "promptPattern": "calc> ", "timeout": 8,
	}, &repl)
	if out, _ := repl["output"].(string); !strings.Contains(out, "42") {
		t.Fatalf("run-in-repl with a trailing-space prompt answered %v", repl)
	}
	if repl["timedOut"] == true {
		t.Fatalf("run-in-repl timed out on a prompt ending in a space: %v", repl)
	}
}

// TestStartAndWatchTypesTheBareCommand: in a slot this server spawned,
// start-and-watch types the command as it is, the status comes from the
// prompt hook, and what the command does to its shell stays.
func TestStartAndWatchTypesTheBareCommand(t *testing.T) {
	c, self := agentPaneFixture(t)
	c.callToolJSON(t, "execute-command", map[string]any{"slot": 3, "command": "true"}, &map[string]any{})
	requireExited(t, watch(t, c, "start-and-watch", map[string]any{
		"slot": 3, "command": "printf 'SAW-%s\\n' one; sh -c 'exit 4'", "timeout": 20,
	}), 4)
	screen := tmuxExec(t, "capture-pane", "-p", "-J", "-S", "-50", "-t", slotPaneID(t, self, 3))
	if !strings.Contains(screen, "printf 'SAW-%s\\n' one; sh -c 'exit 4'") || strings.Contains(screen, "tmux-mcp-r-") {
		t.Errorf("the typed line is not the bare command:\n%s", screen)
	}
	requireExited(t, watch(t, c, "start-and-watch", map[string]any{
		"slot": 3, "command": "cd /", "timeout": 20,
	}), 0)
	var res map[string]any
	c.callToolJSON(t, "execute-command", map[string]any{"slot": 3, "command": "pwd"}, &res)
	if out, _ := res["output"].(string); strings.TrimSpace(out) != "/" {
		t.Errorf("cd in start-and-watch did not stay with the slot: pwd = %q", out)
	}
}

func TestPromptPatternLosesTrailingSpaces(t *testing.T) {
	for pattern, want := range map[string]string{
		">>> ":    ">>>",
		">>>   ":  ">>>",
		">>> $":   ">>>$",
		`^\$ `:    `^\$`,
		`>\ `:     `>\ `,
		"   ":     "   ",
		"mysql> ": "mysql>",
		`\$`:      `\$`,
		"(pdb)":   "(pdb)",
	} {
		if got := trimPromptSpaces(pattern); got != want {
			t.Errorf("trimPromptSpaces(%q) = %q, want %q", pattern, got, want)
		}
	}
}
