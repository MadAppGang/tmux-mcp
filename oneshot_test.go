package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// oneShot runs execute-command isolated with no slot, the one-shot form, and
// returns its JSON result.
func oneShot(t *testing.T, c *mcpClient, command string) (out struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exitCode"`
	TimedOut bool   `json:"timedOut"`
	Slot     *int   `json:"slot"`
}) {
	t.Helper()
	res := callTool(t, c, "execute-command", map[string]any{
		"command": command, "isolated": true, "timeoutSeconds": 20,
	})
	if res.IsError {
		t.Fatalf("one-shot %q: %s", command, res.text(t, "execute-command"))
	}
	if err := json.Unmarshal([]byte(res.text(t, "execute-command")), &out); err != nil {
		t.Fatal(err)
	}
	if out.TimedOut || out.Slot != nil {
		t.Fatalf("one-shot %q: timedOut %v, slot %v", command, out.TimedOut, out.Slot)
	}
	return out
}

// requireOneShot checks the one-shot form of execute-command: it types the
// bare command into a pane of its own, returns the command's exit code, and
// leaves neither the pane nor its slot directory behind.
func requireOneShot(t *testing.T, c *mcpClient) {
	t.Helper()
	panesBefore := len(isolatedPaneIDs(t))

	// The pane reads itself: its screen holds the typed line and nothing a
	// wrapper would add around it.
	const look = `tmux capture-pane -p -J -S - -t "$TMUX_PANE"; echo "dir=$_tmux_mcp_dir"`
	out := oneShot(t, c, look)
	if out.ExitCode != 0 {
		t.Errorf("the pane's own read exited %d: %q", out.ExitCode, out.Output)
	}
	var dir string
	typed := 0
	for _, line := range strings.Split(out.Output, "\n") {
		if d, ok := strings.CutPrefix(line, "dir="); ok {
			dir = d
			continue
		}
		if strings.HasSuffix(strings.TrimRight(line, " "), look) {
			typed++
		}
		for _, wrapper := range []string{"tmux-mcp-", " tee ", "trap ", "printf ''"} {
			if strings.Contains(line, wrapper) {
				t.Errorf("the one-shot pane shows %q, which the bare command does not have: %q", wrapper, line)
			}
		}
	}
	if typed != 1 {
		t.Errorf("the one-shot pane shows the typed line %d times, want once:\n%s", typed, out.Output)
	}
	if dir == "" {
		t.Fatalf("the one-shot pane has no slot directory, so it did not run with the prompt hook:\n%s", out.Output)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the one-shot slot directory %s is still there after the call (stat: %v)", dir, err)
	}

	for _, tc := range []struct {
		command string
		code    int
	}{{"true", 0}, {"false", 1}, {"sh -c 'exit 42'", 42}, {"(exit 7)", 7}} {
		if got := oneShot(t, c, tc.command); got.ExitCode != tc.code {
			t.Errorf("one-shot %q exited %d, want %d", tc.command, got.ExitCode, tc.code)
		}
	}
	if got := oneShot(t, c, "echo one-shot-out"); strings.TrimSpace(got.Output) != "one-shot-out" {
		t.Errorf("one-shot echo returned %q", got.Output)
	}

	if got := len(isolatedPaneIDs(t)); got != panesBefore {
		t.Errorf("the isolated server holds %d panes after the one-shot calls, want the %d it had", got, panesBefore)
	}
}

// TestOneShotTypesTheBareCommand runs the one-shot form under each backend.
func TestOneShotTypesTheBareCommand(t *testing.T) {
	t.Run("tmux", func(t *testing.T) {
		c, _ := agentPaneFixture(t)
		requireOneShot(t, c)
	})
	t.Run("herdr", func(t *testing.T) {
		h := startHerdrSession(t)
		requireOneShot(t, h.mcpClient(t))
	})
}
