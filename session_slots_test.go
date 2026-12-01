package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
)

// The tests in this file use the tool surface only: a server process, its
// tools, and raw tmux or herdr to look at what the tools did. No test seam is
// involved, so they mean the same thing against any build of the server.
//
// Two agent sessions are two server processes with different PARENTS, which is
// what they are in production: each agent launches its own server. A server
// started directly by the test process belongs to the test process's session;
// one started through a shell that stays alive as its parent belongs to that
// shell's.

// startMCPClientUnder starts a server whose parent is a shell of its own rather
// than the test process, so it is a different agent session from every server
// the test starts directly. extraEnv is added to the child's environment.
//
// The shell runs the server and then `exit $?` rather than exec-ing it, which
// is what keeps the shell alive as the server's parent.
func startMCPClientUnder(t *testing.T, extraEnv []string, extraArgs ...string) *mcpClient {
	t.Helper()
	args := append([]string{"-c", `"$0" "$@"; exit $?`, testBinaryPath, "--shell-type=zsh"}, extraArgs...)
	cmd := exec.Command("/bin/sh", args...)
	cmd.Env = append(os.Environ(), extraEnv...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the server under a shell: %v", err)
	}
	c := &mcpClient{
		cmd:                  cmd,
		stdin:                stdin,
		pending:              make(map[int64]*pendingCall),
		channelNotifications: make(chan map[string]any, 64),
	}
	go c.readLoop(bufio.NewReader(stdout))
	c.call(t, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "e2e-test", "version": "1.0.0"},
	})
	data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	_, _ = fmt.Fprintf(c.stdin, "%s\n", data)
	t.Cleanup(func() { c.close() })
	return c
}

// slotNumbers is list-slots as a sorted list of slot numbers.
func slotNumbers(t *testing.T, c *mcpClient) []int {
	t.Helper()
	var entries []struct {
		Slot int `json:"slot"`
	}
	c.callToolJSON(t, "list-slots", map[string]any{}, &entries)
	slots := make([]int, 0, len(entries))
	for _, e := range entries {
		slots = append(slots, e.Slot)
	}
	sort.Ints(slots)
	return slots
}

// closeAll is close-pane({slot:"all"}) as the raw entries.
func closeAll(t *testing.T, c *mcpClient) []map[string]any {
	t.Helper()
	var entries []map[string]any
	c.callToolJSON(t, "close-pane", map[string]any{"slot": "all"}, &entries)
	return entries
}

// paneMarksOf reads a pane's witness and slot marker with raw tmux.
func paneMarksOf(t *testing.T, pane string) (witness, slot string) {
	t.Helper()
	out := tmuxExec(t, "display-message", "-p", "-t", pane, "#{@mcp_pane}\t#{@mcp_slot}")
	witness, slot, _ = strings.Cut(out, "\t")
	return witness, slot
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestNestedAgentDoesNotTouchParentSlots is an agent started inside one of its
// parent's helper panes. Its server runs in the parent's slot-1 pane, as a
// different agent session, and must see, reuse, list, close and erase none of
// the parent's slots.
//
// REGRESSION: a nested agent's server erased the slot marker on the pane it ran in and listed, reused and closed its parent's slots
func TestNestedAgentDoesNotTouchParentSlots(t *testing.T) {
	parent, self := agentPaneFixture(t)
	one := openSlot(t, parent, self, 1)
	two := openSlot(t, parent, self, 2)

	nested := startMCPClientUnder(t, []string{"TMUX_PANE=" + one})

	if got := slotNumbers(t, nested); len(got) != 0 {
		t.Errorf("the nested agent lists slots %v; it has opened none, and its parent's are not its own", got)
	}
	if got := closeAll(t, nested); len(got) != 0 {
		t.Errorf("close-pane all from the nested agent answered %v; it holds nothing to close", got)
	}
	for slot, pane := range map[int]string{1: one, 2: two} {
		witness, marker := paneMarksOf(t, pane)
		if witness != pane || marker != fmt.Sprint(slot) {
			t.Errorf("the parent's slot %d pane now carries witness %q and slot %q; the nested agent changed "+
				"marks it does not own", slot, witness, marker)
		}
	}

	before := panesInWindow(t, self)
	var opened map[string]any
	nested.callToolJSON(t, "open-pane", map[string]any{"slot": 1}, &opened)
	after := panesInWindow(t, self)
	if opened["created"] != true || len(after) != len(before)+1 {
		t.Errorf("open-pane slot 1 from the nested agent answered %v and the window went from %d to %d panes; "+
			"it must open a pane of its own", opened, len(before), len(after))
	}

	if got := slotNumbers(t, parent); !sameInts(got, []int{1, 2}) {
		t.Errorf("the parent lists %v after the nested agent's calls, want [1 2]", got)
	}
}

// TestListSlotsOnlyThisAgent is two agents in one window, each with a server
// of its own: each lists its own slots and none of the other's.
//
// REGRESSION: list-slots listed every slotted pane in the window, including another agent's
func TestListSlotsOnlyThisAgent(t *testing.T) {
	first, self := agentPaneFixture(t)
	other := tmuxExec(t, "split-window", "-d", "-t", self, "-P", "-F", "#{pane_id}")
	second := startMCPClientUnder(t, []string{"TMUX_PANE=" + other})

	openSlot(t, first, self, 1)
	openSlot(t, first, self, 2)
	second.callToolJSON(t, "open-pane", map[string]any{"slot": 3}, &map[string]any{})

	if got := slotNumbers(t, first); !sameInts(got, []int{1, 2}) {
		t.Errorf("the first agent lists %v, want only its own [1 2]", got)
	}
	if got := slotNumbers(t, second); !sameInts(got, []int{3}) {
		t.Errorf("the second agent lists %v, want only its own [3]", got)
	}
}

// TestHerdrNestedAgentDoesNotTouchParentSlots is the nested agent on herdr.
func TestHerdrNestedAgentDoesNotTouchParentSlots(t *testing.T) {
	h := startHerdrSession(t)
	parent := h.mcpClient(t)
	one := h.newPane(t, func() {
		parent.callToolJSON(t, "open-pane", map[string]any{"slot": 1}, &map[string]any{})
	})
	h.newPane(t, func() {
		parent.callToolJSON(t, "open-pane", map[string]any{"slot": 2}, &map[string]any{})
	})

	nested := startMCPClientUnder(t, h.paneEnv(one), "--backend=herdr")
	if got := slotNumbers(t, nested); len(got) != 0 {
		t.Errorf("the nested agent lists slots %v; it has opened none", got)
	}
	if got := closeAll(t, nested); len(got) != 0 {
		t.Errorf("close-pane all from the nested agent answered %v; it holds nothing to close", got)
	}
	if got := slotNumbers(t, parent); !sameInts(got, []int{1, 2}) {
		t.Errorf("the parent lists %v after the nested agent's calls, want [1 2]", got)
	}
	added := h.newPane(t, func() {
		nested.callToolJSON(t, "open-pane", map[string]any{"slot": 1}, &map[string]any{})
	})
	if added == one {
		t.Errorf("the nested agent's slot 1 is its own pane")
	}
	var again map[string]any
	parent.callToolJSON(t, "open-pane", map[string]any{"slot": 1}, &again)
	if again["created"] != false {
		t.Errorf("the parent's slot 1 answered %v after the nested agent's calls; it must still be there", again)
	}
}

// paneEnv is the environment herdr gives a process in one of this session's
// panes, for a server that runs there.
func (h *herdrSession) paneEnv(pane string) []string {
	return []string{
		"HERDR_ENV=1",
		"HERDR_PANE_ID=" + pane,
		"HERDR_TAB_ID=" + h.tab,
		"HERDR_WORKSPACE_ID=" + h.workspace,
		"HERDR_SESSION=" + h.name,
		"HERDR_SOCKET_PATH=" + h.socket,
	}
}
