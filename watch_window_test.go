package main

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// requireWindowEarlier asserts that a watch's output is the tail of seq 1 last:
// at most 1000 lines ending with want, hasEarlier with an offset and its note,
// totalLines as wantTotal (-1 for null), and that the offset reads the line
// just above the first one returned.
func requireWindowEarlier(t *testing.T, c *mcpClient, slot int, w watchJSON, want string, wantTotal int) {
	t.Helper()
	lines := strings.Split(w.Output, "\n")
	if len(lines) > 1000 {
		t.Fatalf("output has %d lines, want at most 1000", len(lines))
	}
	if !outputHasLine(w.Output, want) {
		t.Fatalf("output has no line %q; its last lines:\n%s", want, strings.Join(lines[max(0, len(lines)-5):], "\n"))
	}
	totalOK := (wantTotal < 0 && w.TotalLines == nil) || (wantTotal >= 0 && w.TotalLines != nil && *w.TotalLines == wantTotal)
	if !w.HasEarlier || w.EarlierOffset == nil || !totalOK {
		t.Fatalf("hasEarlier %v, earlierOffset %v, totalLines %v; want true, a number and %d (-1: null)",
			w.HasEarlier, w.EarlierOffset, w.TotalLines, wantTotal)
	}
	note := fmt.Sprintf("earlier lines: capture-pane offset=%d", *w.EarlierOffset)
	if !containsString(w.Notes, note) {
		t.Fatalf("notes %q lack %q", w.Notes, note)
	}
	first, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil {
		t.Fatalf("the first output line %q is not a number of seq's", lines[0])
	}
	page := capturePageOf(t, c, slot, map[string]any{"offset": *w.EarlierOffset, "lines": 3})
	above := strings.Split(strings.TrimRight(page.Content, "\n"), "\n")
	if got := strings.TrimSpace(above[len(above)-1]); got != strconv.Itoa(first-1) {
		t.Fatalf("capture-pane offset=%d ends with %q, want %d, the line above the output's first (%d)",
			*w.EarlierOffset, got, first-1, first)
	}
}

// TestWatchOutputWindow: start-and-watch and watch-pane return at most the
// last 1000 lines of what the command printed, with the totalLines,
// hasEarlier and earlierOffset that execute-command gives, on both backends.
// totalLines counts a long output while its command line is in the history.
// A short output is whole, with its count; a long one is its tail, and the
// offset it names reads the lines above it.
func TestWatchOutputWindow(t *testing.T) {
	run := func(t *testing.T, c *mcpClient) {
		w := watch(t, c, "start-and-watch", map[string]any{"command": "seq 1 5", "timeout": 20})
		requireExited(t, w, 0)
		if w.Output != "1\n2\n3\n4\n5" || w.TotalLines == nil || *w.TotalLines != 5 || w.HasEarlier ||
			w.EarlierOffset != nil {
			t.Fatalf("seq 1 5 gave output %q, totalLines %v, hasEarlier %v, earlierOffset %v; "+
				"want the five lines, 5, false and null", w.Output, w.TotalLines, w.HasEarlier, w.EarlierOffset)
		}

		w = watch(t, c, "start-and-watch", map[string]any{"command": "seq 1 1500", "timeout": 30})
		requireExited(t, w, 0)
		// The command line is still in the history above, so the whole
		// output's line count is known.
		requireWindowEarlier(t, c, 1, w, "1500", 1500)
		if last := w.Output[strings.LastIndex(w.Output, "\n")+1:]; last != "1500" {
			t.Fatalf("the output of seq 1 1500 ends with %q, want 1500 with the prompt left out", last)
		}

		w = watch(t, c, "start-and-watch", map[string]any{"command": "sleep 2; seq 1 1500", "timeout": 1})
		if w.Event != "timeout" || w.ExitStatus != "running" {
			t.Fatalf("event %q, exitStatus %q, want a timeout while the command runs", w.Event, w.ExitStatus)
		}
		w = watch(t, c, "watch-pane", map[string]any{"timeout": 20, "triggers": "exit"})
		requireExited(t, w, 0)
		// watch-pane starts from what the pane showed, not from a command
		// line, so it has no count of the lines above.
		requireWindowEarlier(t, c, 1, w, "1500", -1)
	}
	t.Run("tmux", func(t *testing.T) {
		c, _ := agentPaneFixture(t)
		run(t, c)
	})
	t.Run("herdr", func(t *testing.T) {
		h := startHerdrSession(t)
		c := h.mcpClient(t)
		t.Cleanup(func() { c.callToolJSON(t, "close-pane", map[string]any{"slot": "all"}, &[]closedPane{}) })
		run(t, c)
	})
}
