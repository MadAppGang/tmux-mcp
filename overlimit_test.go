package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// lostRowsPattern reads the count out of the lost-rows note.
var lostRowsPattern = regexp.MustCompile(`the first ([0-9]+) rows of its output are gone`)

// overLimitRun runs a command that prints count numbered lines in a slot and
// returns the result's notes, and the first line the pane still holds, read
// from the top of its history with capture-pane.
func overLimitRun(t *testing.T, c *mcpClient, slotArgs map[string]any, count int) (notes []string, first int, held int) {
	t.Helper()
	args := map[string]any{"command": fmt.Sprintf("seq 1 %d", count), "timeoutSeconds": 300}
	for k, v := range slotArgs {
		args[k] = v
	}
	started := time.Now()
	res := callTool(t, c, "execute-command", args)
	if res.IsError {
		t.Fatalf("execute-command: %s", res.text(t, "execute-command"))
	}
	var out struct {
		Output        string `json:"output"`
		ExitCode      int    `json:"exitCode"`
		TimedOut      bool   `json:"timedOut"`
		HasEarlier    bool   `json:"hasEarlier"`
		EarlierOffset *int   `json:"earlierOffset"`
	}
	if err := json.Unmarshal([]byte(res.text(t, "execute-command")), &out); err != nil {
		t.Fatal(err)
	}
	if out.TimedOut || out.ExitCode != 0 {
		t.Fatalf("seq 1 %d: exit %d, timedOut %v", count, out.ExitCode, out.TimedOut)
	}
	if !strings.HasSuffix(out.Output, strconv.Itoa(count)) || !out.HasEarlier || out.EarlierOffset == nil {
		t.Fatalf("seq 1 %d: output ends %q, hasEarlier %v; want the last lines and an earlier offset",
			count, out.Output[max(0, len(out.Output)-20):], out.HasEarlier)
	}
	for _, b := range res.Content[1:] {
		notes = append(notes, b.Text)
	}
	t.Logf("seq 1 %d took %v; notes %q", count, time.Since(started).Round(time.Millisecond), notes)

	slot := slotArgs["slot"]
	top := capturePageOf(t, c, slot.(int), map[string]any{"offset": 0, "lines": 1})
	held = top.Total
	page := capturePageOf(t, c, slot.(int), map[string]any{"offset": held - 40, "lines": 40})
	for _, line := range strings.Split(page.Content, "\n") {
		if n, err := strconv.Atoi(strings.TrimSpace(line)); err == nil {
			return notes, n, held
		}
	}
	t.Fatalf("the top of the history holds no output line: %q", page.Content)
	return nil, 0, 0
}

// requireNothingLost runs an output longer than one result holds but shorter
// than the history: the result points at the earlier lines and says nothing
// is gone.
func requireNothingLost(t *testing.T, c *mcpClient, slotArgs map[string]any) {
	t.Helper()
	notes, first, _ := overLimitRun(t, c, slotArgs, 3000)
	for _, n := range notes {
		if strings.Contains(n, "history keeps") {
			t.Errorf("3000 lines fit in the history, but the result says %q", n)
		}
	}
	if first != 1 {
		t.Errorf("the history starts at line %d of 3000, want 1", first)
	}
}

// tmuxCountsDroppedRows reports whether the running tmux counts the rows a
// pane's history drops at its limit. A tmux without the history_collected and
// history_generation formats expands them to nothing.
func tmuxCountsDroppedRows(t *testing.T, pane string) bool {
	t.Helper()
	out := tmuxExec(t, "display-message", "-p", "-t", pane, "#{history_collected}:#{history_generation}")
	collected, generation, _ := strings.Cut(out, ":")
	return collected != "" && generation != ""
}

// TestOutputOverTheHistoryLimitTmux prints 250 000 lines in a slot whose
// history keeps 200 000 rows. Where tmux counts the rows its history drops,
// the result says how many rows of the output are gone, and that is exactly
// where the history now starts. Where it does not, the result says the start
// of the output is gone, and gives no count.
func TestOutputOverTheHistoryLimitTmux(t *testing.T) {
	c, self := agentPaneFixture(t)
	counted := tmuxCountsDroppedRows(t, self)
	const slot = 6
	requireNothingLost(t, c, map[string]any{"slot": slot, "isolated": true})
	notes, first, held := overLimitRun(t, c, map[string]any{"slot": slot, "isolated": true}, 250000)
	var lost int
	for _, n := range notes {
		if m := lostRowsPattern.FindStringSubmatch(n); m != nil {
			lost, _ = strconv.Atoi(m[1])
		}
	}
	if !counted {
		if lost != 0 {
			t.Errorf("this tmux does not count the rows its history drops, but a note gives %d: %q", lost, notes)
		}
		if !containsString(notes, lostStartNote) {
			t.Errorf("notes %q lack %q", notes, lostStartNote)
		}
		if first <= 1 {
			t.Errorf("the history still starts at line %d; the run did not go over the limit", first)
		}
		t.Logf("measured: this tmux does not count dropped rows; the slot holds %d rows; the history starts at line %d",
			held, first)
		return
	}
	if lost == 0 {
		t.Fatalf("no note gave the rows lost: %q", notes)
	}
	if first != lost+1 {
		t.Errorf("the note says %d rows are gone, but the history starts at line %d", lost, first)
	}
	t.Logf("measured: the slot holds %d rows; %d rows of output were dropped; the history starts at line %d",
		held, lost, first)
}

// TestLostRowsCountsOnlyTheOutput pins the arithmetic of the lost-rows count
// and when it is unknown.
func TestLostRowsCountsOnlyTheOutput(t *testing.T) {
	from := historyMark{Held: 10, Dropped: 100, Generation: "3", Counted: true}
	for _, tc := range []struct {
		name string
		to   historyMark
		n    int
		ok   bool
	}{
		{"nothing dropped", historyMark{Dropped: 100, Generation: "3", Counted: true}, 0, true},
		{"only rows from before the command", historyMark{Dropped: 110, Generation: "3", Counted: true}, 0, true},
		{"output rows too", historyMark{Dropped: 135, Generation: "3", Counted: true}, 25, true},
		{"history cleared in between", historyMark{Dropped: 135, Generation: "4", Counted: true}, 0, false},
		{"no count", historyMark{Dropped: 135, Generation: "3"}, 0, false},
		{"count went back", historyMark{Dropped: 50, Generation: "3", Counted: true}, 0, false},
	} {
		if n, ok := lostRows(from, tc.to); n != tc.n || ok != tc.ok {
			t.Errorf("%s: lostRows = %d, %v; want %d, %v", tc.name, n, ok, tc.n, tc.ok)
		}
	}
	if _, ok := lostRows(historyMark{}, from); ok {
		t.Error("a mark with no count gave a count")
	}
}

// TestCommandHeldFindsTheAcceptedLine pins how the history is searched for a
// command line.
func TestCommandHeldFindsTheAcceptedLine(t *testing.T) {
	before := []string{"old output", "P> "}
	cases := []struct {
		name    string
		history []string
		want    bool
	}{
		{"held", []string{"older", "old output", "P> seq 1 9", "1", "2"}, true},
		{"held after a two-line prompt", []string{"old output", "dir", "> seq 1 9", "1"}, false},
		{"the line above it differs", []string{"something else", "P> seq 1 9", "1"}, false},
		{"gone", []string{"5", "6", "7"}, false},
	}
	for _, tc := range cases {
		if got := commandHeld(before, tc.history, "seq 1 9"); got != tc.want {
			t.Errorf("%s: commandHeld = %v, want %v", tc.name, got, tc.want)
		}
	}
	twoLine := []string{"old output", "dir", "> "}
	if !commandHeld(twoLine, []string{"old output", "dir", "> seq 1 9", "1"}, "seq 1 9") {
		t.Error("a two-line prompt: the command line was not found")
	}
	if !commandHeld([]string{"P> "}, []string{"P> seq 1 9", "1"}, "seq 1 9") {
		t.Error("a pane that showed only its prompt: the command line was not found")
	}
}

// TestOutputOverTheHistoryLimitHerdr prints more than herdr's scrollback
// keeps. herdr does not count what it drops, so the result says the start of
// the output is gone, without a count.
func TestOutputOverTheHistoryLimitHerdr(t *testing.T) {
	h := startHerdrSession(t)
	c := h.mcpClient(t)
	const slot = 2
	requireNothingLost(t, c, map[string]any{"slot": slot})
	notes, first, held := overLimitRun(t, c, map[string]any{"slot": slot}, 60000)
	if !containsString(notes, lostStartNote) {
		t.Errorf("notes %q lack %q", notes, lostStartNote)
	}
	if first <= 1 {
		t.Errorf("the history still starts at line %d; the run did not go over the limit", first)
	}
	t.Logf("measured: the slot holds %d rows of 60000 printed; the history starts at line %d", held, first)
}
