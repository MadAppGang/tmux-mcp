package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests in this file are window slots, at the tool surface: a slot opened
// with window:true lives in a window of its own in the agent's tmux session,
// or a tab of its own in the agent's herdr workspace. Each scenario that runs
// on both multiplexers is written once against windowWorld and run on each.

// windowWorld is one multiplexer as a window-slot test sees it: an agent's
// pane, the windows (herdr: tabs) of its session (workspace), and the raw
// moves a user can make there.
type windowWorld interface {
	client() *mcpClient
	windows(t *testing.T) []string
	active(t *testing.T) string
	agentWindowPanes(t *testing.T) []string
	panesIn(t *testing.T, win string) []string
	name(t *testing.T, win string) string
	exists(t *testing.T, win string) bool
	userSplit(t *testing.T, win string) string
	paneAlive(t *testing.T, pane string) bool
	moveIntoAgentWindow(t *testing.T, pane string)
}

// openWindowSlot opens a window slot through open-pane and returns the window
// it added and the response.
func openWindowSlot(t *testing.T, w windowWorld, args map[string]any) (string, map[string]any) {
	t.Helper()
	before := w.windows(t)
	var res map[string]any
	w.client().callToolJSON(t, "open-pane", args, &res)
	var added []string
	for _, win := range w.windows(t) {
		if !slices.Contains(before, win) {
			added = append(added, win)
		}
	}
	if len(added) != 1 {
		t.Fatalf("open-pane %v added %d windows (%v), want exactly one; answered %v", args, len(added), added, res)
	}
	return added[0], res
}

// windowPane is the one pane in a window slot's window.
func windowPane(t *testing.T, w windowWorld, win string) string {
	t.Helper()
	panes := w.panesIn(t, win)
	if len(panes) != 1 {
		t.Fatalf("the window slot's window holds %v, want exactly one pane", panes)
	}
	return panes[0]
}

// eachWorld runs a scenario on tmux and on herdr.
func eachWorld(t *testing.T, body func(t *testing.T, w windowWorld)) {
	t.Run("tmux", func(t *testing.T) { body(t, newTmuxWorld(t)) })
	t.Run("herdr", func(t *testing.T) { body(t, newHerdrWorld(t)) })
}

// ---- tmux ----

type tmuxWorld struct {
	c       *mcpClient
	self    string
	session string
}

func newTmuxWorld(t *testing.T) *tmuxWorld {
	t.Helper()
	c, self := agentPaneFixture(t)
	return &tmuxWorld{c: c, self: self, session: tmuxExec(t, "display-message", "-p", "-t", self, "#{session_id}")}
}

func (w *tmuxWorld) client() *mcpClient { return w.c }

func (w *tmuxWorld) windows(t *testing.T) []string {
	return strings.Fields(tmuxExec(t, "list-windows", "-t", w.session, "-F", "#{window_id}"))
}

func (w *tmuxWorld) active(t *testing.T) string {
	return tmuxExec(t, "display-message", "-p", "-t", w.session, "#{window_id}")
}

func (w *tmuxWorld) agentWindowPanes(t *testing.T) []string { return panesInWindow(t, w.self) }

func (w *tmuxWorld) panesIn(t *testing.T, win string) []string {
	return strings.Fields(tmuxExec(t, "list-panes", "-t", win, "-F", "#{pane_id}"))
}

func (w *tmuxWorld) name(t *testing.T, win string) string {
	return tmuxExec(t, "display-message", "-p", "-t", win, "#{window_name}")
}

func (w *tmuxWorld) exists(t *testing.T, win string) bool {
	return slices.Contains(strings.Fields(tmuxExec(t, "list-windows", "-a", "-F", "#{window_id}")), win)
}

func (w *tmuxWorld) userSplit(t *testing.T, win string) string {
	return tmuxExec(t, "split-window", "-d", "-t", win, "-P", "-F", "#{pane_id}")
}

func (w *tmuxWorld) paneAlive(t *testing.T, pane string) bool { return paneExists(t, pane) }

func (w *tmuxWorld) moveIntoAgentWindow(t *testing.T, pane string) {
	tmuxExec(t, "join-pane", "-d", "-s", pane, "-t", w.self)
}

// ---- herdr ----

type herdrWorld struct {
	h *herdrSession
	c *mcpClient
}

func newHerdrWorld(t *testing.T) *herdrWorld {
	t.Helper()
	h := startHerdrSession(t)
	return &herdrWorld{h: h, c: h.mcpClient(t)}
}

func (w *herdrWorld) client() *mcpClient { return w.c }

// herdrTabInfo is the part of a herdr tab this file reads.
type herdrTabInfo struct {
	TabID     string `json:"tab_id"`
	Label     string `json:"label"`
	Focused   bool   `json:"focused"`
	PaneCount int    `json:"pane_count"`
}

func (w *herdrWorld) tabs(t *testing.T) []herdrTabInfo {
	t.Helper()
	var out struct {
		Result struct {
			Tabs []herdrTabInfo `json:"tabs"`
		} `json:"result"`
	}
	w.h.cli(t, &out, "tab", "list", "--workspace", w.h.workspace)
	return out.Result.Tabs
}

func (w *herdrWorld) windows(t *testing.T) []string {
	var ids []string
	for _, tab := range w.tabs(t) {
		ids = append(ids, tab.TabID)
	}
	return ids
}

func (w *herdrWorld) active(t *testing.T) string {
	for _, tab := range w.tabs(t) {
		if tab.Focused {
			return tab.TabID
		}
	}
	return ""
}

func (w *herdrWorld) agentWindowPanes(t *testing.T) []string { return w.panesIn(t, w.h.tab) }

func (w *herdrWorld) panesIn(t *testing.T, win string) []string {
	t.Helper()
	var out struct {
		Result struct {
			Panes []herdrPane `json:"panes"`
		} `json:"result"`
	}
	w.h.cli(t, &out, "pane", "list")
	var ids []string
	for _, p := range out.Result.Panes {
		if p.TabID == win {
			ids = append(ids, p.PaneID)
		}
	}
	return ids
}

func (w *herdrWorld) tabGet(t *testing.T, win string) (herdrTabInfo, bool) {
	t.Helper()
	raw, err := w.h.herdrRaw("tab", "get", win)
	if err != nil {
		if strings.Contains(string(raw), "tab_not_found") {
			return herdrTabInfo{}, false
		}
		t.Fatalf("herdr tab get: %v\n%s", err, raw)
	}
	var out struct {
		Result struct {
			Tab herdrTabInfo `json:"tab"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode herdr tab get: %v\n%s", err, raw)
	}
	return out.Result.Tab, true
}

func (w *herdrWorld) name(t *testing.T, win string) string {
	tab, ok := w.tabGet(t, win)
	if !ok {
		t.Fatalf("tab %s is gone", win)
	}
	return tab.Label
}

func (w *herdrWorld) exists(t *testing.T, win string) bool {
	// herdr removes an emptied tab on its own; give it a moment.
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, ok := w.tabGet(t, win)
		if ok && len(w.panesIn(t, win)) > 0 {
			return true
		}
		if time.Now().After(deadline) {
			return ok
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (w *herdrWorld) userSplit(t *testing.T, win string) string {
	t.Helper()
	panes := w.panesIn(t, win)
	if len(panes) == 0 {
		t.Fatalf("tab %s has no pane to split", win)
	}
	var split struct {
		Result struct {
			Pane herdrPane `json:"pane"`
		} `json:"result"`
	}
	w.h.cli(t, &split, "pane", "split", panes[0], "--direction", "right", "--no-focus")
	w.h.waitIdleShell(t, split.Result.Pane.PaneID)
	return split.Result.Pane.PaneID
}

func (w *herdrWorld) paneAlive(t *testing.T, pane string) bool {
	_, err := w.h.herdrRaw("pane", "get", pane)
	return err == nil
}

func (w *herdrWorld) moveIntoAgentWindow(t *testing.T, pane string) {
	w.h.cli(t, nil, "pane", "move", pane, "--tab", w.h.tab, "--split", "right", "--target-pane", w.h.agent, "--no-focus")
}

// ---- Opening ----

// TestWindowSlotOpensNewWindowWithoutFocus: window:true adds one window (herdr:
// one tab) to the agent's session (workspace), leaves the active one where it
// was, and adds no pane to the agent's window.
func TestWindowSlotOpensNewWindowWithoutFocus(t *testing.T) {
	eachWorld(t, func(t *testing.T, w windowWorld) {
		active := w.active(t)
		agentPanes := w.agentWindowPanes(t)
		windows := len(w.windows(t))

		win, res := openWindowSlot(t, w, map[string]any{"slot": 2, "window": true})
		want := map[string]any{"slot": float64(2), "created": true, "isolated": false, "window": true}
		for k, v := range want {
			if res[k] != v {
				t.Errorf("open-pane answered %s=%v, want %v (%v)", k, res[k], v, res)
			}
		}
		if got := len(w.windows(t)); got != windows+1 {
			t.Errorf("the session has %d windows, want %d", got, windows+1)
		}
		if now := w.active(t); now != active {
			t.Errorf("the active window moved from %s to %s; a window slot must not take the focus", active, now)
		}
		if now := w.agentWindowPanes(t); len(now) != len(agentPanes) {
			t.Errorf("the agent's window went from %v to %v; a window slot adds no pane there", agentPanes, now)
		}
		if got := len(w.panesIn(t, win)); got != 1 {
			t.Errorf("the new window holds %d panes, want 1", got)
		}
	})
}

// TestWindowSlotResponseCarriesNoId: nothing a window slot's tools answer
// names a pane, window, session, tab or terminal.
func TestWindowSlotResponseCarriesNoId(t *testing.T) {
	c, _ := agentPaneFixture(t)
	ids := regexp.MustCompile(`%\d|@\d|\$\d|w\d+:[pt]\d+|term_`)
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"open-pane", map[string]any{"slot": 2, "window": true, "label": "noid"}},
		{"open-pane", map[string]any{"slot": 2, "isolated": true}},
		{"send-keys", map[string]any{"slot": 2, "keys": "echo noid-check", "enter": true}},
		{"execute-command", map[string]any{"slot": 2, "command": "echo noid-exec"}},
		{"start-and-watch", map[string]any{"slot": 2, "command": "echo noid-watch", "pattern": "noid-watch", "timeout": 10}},
		{"pane-state", map[string]any{"slot": 2}},
		{"list-slots", map[string]any{}},
		{"close-pane", map[string]any{"slot": 2}},
	}
	for _, call := range calls {
		raw := string(c.callToolRaw(t, call.tool, call.args))
		if m := ids.FindString(raw); m != "" {
			t.Errorf("%s %v answered something shaped like an id (%q): %s", call.tool, call.args, m, raw)
		}
	}
}

// ---- Kind ----

// TestWindowSlotKindIsFixed: a stated kind that differs from the slot's
// stored kind is refused with a sentence naming the stored kind, and a false
// states no kind at all.
func TestWindowSlotKindIsFixed(t *testing.T) {
	c, _ := agentPaneFixture(t)
	c.callToolJSON(t, "open-pane", map[string]any{"slot": 2, "window": true}, &map[string]any{})
	c.callToolJSON(t, "open-pane", map[string]any{"slot": 3}, &map[string]any{})
	c.callToolJSON(t, "open-pane", map[string]any{"slot": 4, "isolated": true}, &map[string]any{})

	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"slot": 2, "isolated": true}, fmt.Sprintf(kindIsWindowText, 2)},
		{map[string]any{"slot": 3, "window": true}, fmt.Sprintf(kindIsBesideText, 3)},
		{map[string]any{"slot": 4, "window": true}, fmt.Sprintf(kindIsIsolatedText, 4)},
	} {
		res := callTool(t, c, "open-pane", tc.args)
		if !res.IsError || res.text(t, "open-pane") != tc.want {
			t.Errorf("open-pane %v answered %v, want the refusal %q", tc.args, res, tc.want)
		}
	}

	for _, args := range []map[string]any{
		{"slot": 2, "isolated": false},
		{"slot": 2, "window": false},
		{"slot": 2},
		{"slot": 2, "window": true},
	} {
		var got openedPane
		c.callToolJSON(t, "open-pane", args, &got)
		if got.created() || !got.Window || got.Isolated {
			t.Errorf("open-pane %v answered %+v, want the existing window slot with created:false", args, got)
		}
	}
}

// TestMovedWindowSlotKeepsKind: a window slot the user moves into the agent's
// window is still a window slot, wherever its pane is. It is no member of the
// agent's grid, so a grid over that window is refused.
func TestMovedWindowSlotKeepsKind(t *testing.T) {
	eachWorld(t, func(t *testing.T, w windowWorld) {
		win, _ := openWindowSlot(t, w, map[string]any{"slot": 2, "window": true})
		pane := windowPane(t, w, win)
		w.moveIntoAgentWindow(t, pane)
		if !slices.Contains(w.agentWindowPanes(t), pane) {
			t.Fatalf("the window slot's pane was not moved into the agent's window")
		}

		var listed []slotListing
		w.client().callToolJSON(t, "list-slots", map[string]any{}, &listed)
		if len(listed) != 1 || listed[0].Slot != 2 || !listed[0].Window || listed[0].Isolated {
			t.Errorf("after the move list-slots answered %+v, want slot 2 with window:true", listed)
		}
		var again openedPane
		w.client().callToolJSON(t, "open-pane", map[string]any{"slot": 2, "window": true}, &again)
		if again.created() || !again.Window {
			t.Errorf("open-pane {slot:2, window:true} after the move answered %+v, want the same window slot", again)
		}

		var grid openedPane
		w.client().callToolJSON(t, "open-pane", map[string]any{"slot": 1, "layout": "agent-grid"}, &grid)
		if grid.LayoutApplied || grid.LayoutDetail != foreignWindowSlot {
			t.Errorf("the grid over a window holding a moved window slot answered %+v, want it refused with %q",
				grid, foreignWindowSlot)
		}
	})
}

// TestBesideSlotAfterWindowSlotOne: a window slot is never an anchor. With
// slot 1 in a window of its own, slot 2 goes beside the agent, and the window
// slot's window is left with its one pane.
func TestBesideSlotAfterWindowSlotOne(t *testing.T) {
	w := newTmuxWorld(t)
	win, _ := openWindowSlot(t, w, map[string]any{"slot": 1, "window": true})
	w.c.callToolJSON(t, "open-pane", map[string]any{"slot": 2}, &map[string]any{})

	two := slotPaneID(t, w.self, 2)
	if !slices.Contains(w.agentWindowPanes(t), two) {
		t.Errorf("slot 2 is not in the agent's window")
	}
	if panes := w.panesIn(t, win); len(panes) != 1 {
		t.Errorf("the window slot's window holds %v; slot 2 was split out of it", panes)
	}
}

// TestWindowArgumentRefusals: every refusal of the window and label
// arguments, word for word, and none of them opens anything.
func TestWindowArgumentRefusals(t *testing.T) {
	w := newTmuxWorld(t)
	c := w.c
	c.callToolJSON(t, "open-pane", map[string]any{"slot": 5, "isolated": true}, &map[string]any{})
	windows := w.windows(t)
	panes := w.agentWindowPanes(t)
	before := isolatedSlots(t, c)

	long := strings.Repeat("x", 41)
	for _, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"send-keys", map[string]any{"slot": 2, "keys": "true", "window": true, "isolated": true}, bothKindsText},
		{"open-pane", map[string]any{"window": true}, windowNeedsSlotText},
		{"execute-command", map[string]any{"command": "true", "window": true}, windowNeedsSlotText},
		{"open-pane", map[string]any{"slot": 2, "window": "maybe"}, `window must be true or false, got "maybe"`},
		{"open-pane", map[string]any{"slot": 2, "window": 3}, `window must be true or false, got 3`},
		{"capture-pane", map[string]any{"slot": 2, "window": true}, windowNotAcceptedText},
		{"screenshot-pane", map[string]any{"slot": 2, "window": false}, windowNotAcceptedText},
		{"pane-state", map[string]any{"slot": 2, "window": true}, windowNotAcceptedText},
		{"watch-pane", map[string]any{"slot": 2, "window": true}, windowNotAcceptedText},
		{"close-pane", map[string]any{"slot": 2, "window": true}, closeWindowNotAcceptedText},
		{"close-pane", map[string]any{"slot": 2, "isolated": true}, closeKindNotAcceptedText},
		{"list-slots", map[string]any{"window": true}, fmt.Sprintf(noPaneArgumentText, "window")},
		{"notify", map[string]any{"message": "m", "window": true}, fmt.Sprintf(noPaneArgumentText, "window")},
		{"open-pane", map[string]any{"slot": 2, "window": true, "layout": "agent-grid"}, layoutBesideOnlyText},
		{"open-pane", map[string]any{"slot": 3, "isolated": true, "layout": "default"}, layoutBesideOnlyText},
		{"open-pane", map[string]any{"slot": 2, "window": true, "label": long}, labelTooLongText},
		{"open-pane", map[string]any{"slot": 3, "isolated": true, "label": "ci"}, labelVisibleOnlyText},
		{"open-pane", map[string]any{"slot": 5, "label": "ci"}, labelVisibleOnlyText},
	} {
		res := callTool(t, c, tc.tool, tc.args)
		if !res.IsError || res.text(t, tc.tool) != tc.want {
			t.Errorf("%s %v answered %v, want the refusal %q", tc.tool, tc.args, res, tc.want)
		}
	}
	if got := w.windows(t); !reflect.DeepEqual(got, windows) {
		t.Errorf("the refused calls changed the windows from %v to %v", windows, got)
	}
	if got := w.agentWindowPanes(t); !reflect.DeepEqual(got, panes) {
		t.Errorf("the refused calls changed the agent's window from %v to %v", panes, got)
	}
	if got := isolatedSlots(t, c); !reflect.DeepEqual(got, before) {
		t.Errorf("the refused calls changed the slots from %v to %v", before, got)
	}
	if !strings.HasSuffix(closeKindNotAcceptedText, "closes every kind") {
		t.Errorf("close-pane's isolated refusal %q does not say all closes every kind", closeKindNotAcceptedText)
	}
}

// isolatedSlots is list-slots as slot numbers, for the refusal test's "nothing
// opened" check.
func isolatedSlots(t *testing.T, c *mcpClient) []int { return slotNumbers(t, c) }

// TestWindowOutsideMultiplexer: a server not running in a terminal pane has no
// session to open a window in, and says so.
func TestWindowOutsideMultiplexer(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	c := newMCPClient(t)
	res := callTool(t, c, "open-pane", map[string]any{"slot": 2, "window": true})
	if !res.IsError || res.text(t, "open-pane") != noWindowToOpenText {
		t.Errorf("open-pane {slot:2, window:true} outside a multiplexer answered %v, want %q", res, noWindowToOpenText)
	}
}

// ---- Every tool ----

// TestWindowSlotEveryToolWorks: every slot tool works on a window slot by its
// number, as it does on a slot beside the agent.
func TestWindowSlotEveryToolWorks(t *testing.T) {
	eachWorld(t, func(t *testing.T, w windowWorld) {
		c := w.client()
		n := time.Now().UnixNano()
		ok := func(tool string, args map[string]any) string {
			t.Helper()
			res := callTool(t, c, tool, args)
			if res.IsError {
				t.Fatalf("%s %v failed on a window slot: %v", tool, args, res)
			}
			if len(res.Content) == 0 {
				return ""
			}
			return res.Content[0].Text
		}

		before := w.windows(t)
		var sent map[string]any
		c.callToolJSON(t, "send-keys", map[string]any{
			"slot": 2, "window": true, "keys": fmt.Sprintf("echo SK-%d", n), "enter": true,
		}, &sent)
		if sent["created"] != true || len(w.windows(t)) != len(before)+1 {
			t.Fatalf("send-keys {window:true} answered %v and did not open one window", sent)
		}
		if sent["submit"] != submitConfirmed {
			t.Errorf("send-keys {window:true} with Enter answered submit %v, want %q", sent["submit"], submitConfirmed)
		}

		if out := ok("execute-command", map[string]any{"slot": 2, "command": fmt.Sprintf("echo EC-%d", n)}); !strings.Contains(out, fmt.Sprintf("EC-%d", n)) {
			t.Errorf("execute-command answered %s", out)
		}
		if out := ok("start-and-watch", map[string]any{
			"slot": 2, "command": fmt.Sprintf("echo SW-%d", n), "pattern": fmt.Sprintf("SW-%d", n), "timeout": 15,
		}); !strings.Contains(out, `"event": "pattern:`) {
			t.Errorf("start-and-watch answered %s", out)
		}

		ok("send-keys", map[string]any{"slot": 2, "keys": "env PS1='REPL> ' sh", "enter": true})
		time.Sleep(500 * time.Millisecond)
		if out := ok("run-in-repl", map[string]any{
			"slot": 2, "input": "echo RR-$((2 + 2))", "promptPattern": "^REPL>", "timeout": 10,
		}); !strings.Contains(out, "RR-4") {
			t.Errorf("run-in-repl answered %s", out)
		}
		ok("send-keys", map[string]any{"slot": 2, "keys": "exit", "enter": true})
		time.Sleep(300 * time.Millisecond)

		ok("write-to-display", map[string]any{"slot": 2, "text": "WD-shown"})
		if out := ok("capture-pane", map[string]any{"slot": 2}); !strings.Contains(out, fmt.Sprintf("EC-%d", n)) {
			t.Errorf("capture-pane of the window slot shows:\n%s", out)
		}
		ok("screenshot-pane", map[string]any{"slot": 2, "output": "html"})
		ok("pane-state", map[string]any{"slot": 2})
		ok("watch-pane", map[string]any{"slot": 2, "triggers": "idle:1", "timeout": 3})

		var listed []slotListing
		c.callToolJSON(t, "list-slots", map[string]any{}, &listed)
		if len(listed) != 1 || !listed[0].Window {
			t.Errorf("list-slots answered %+v, want the window slot", listed)
		}
		entries := closedEntries(t, c, map[string]any{"slot": 2})
		if len(entries) != 1 || entries[0]["action"] != actionKilled {
			t.Errorf("close-pane answered %v, want slot 2 killed", entries)
		}
		if got := w.windows(t); !reflect.DeepEqual(got, before) {
			t.Errorf("after close-pane the windows are %v, want %v", got, before)
		}
	})
}

// ---- Listing and closing ----

// TestWindowSlotListedAndClosed: list-slots reports each slot's kind, and
// close-pane closes a window slot and its window, alone or with "all".
func TestWindowSlotListedAndClosed(t *testing.T) {
	eachWorld(t, func(t *testing.T, w windowWorld) {
		c := w.client()
		before := w.windows(t)
		c.callToolJSON(t, "open-pane", map[string]any{"slot": 1}, &map[string]any{})
		win, _ := openWindowSlot(t, w, map[string]any{"slot": 2, "window": true})
		c.callToolJSON(t, "open-pane", map[string]any{"slot": 3, "isolated": true}, &map[string]any{})

		var listed []slotListing
		c.callToolJSON(t, "list-slots", map[string]any{}, &listed)
		kinds := make([][3]any, 0, len(listed))
		for _, l := range listed {
			kinds = append(kinds, [3]any{l.Slot, l.Isolated, l.Window})
		}
		want := [][3]any{{1, false, false}, {2, false, true}, {3, true, false}}
		if !reflect.DeepEqual(kinds, want) {
			t.Errorf("list-slots gives (slot, isolated, window) %v, want %v", kinds, want)
		}

		entries := closedEntries(t, c, map[string]any{"slot": 2})
		if len(entries) != 1 || entries[0]["slot"] != float64(2) || entries[0]["action"] != actionKilled {
			t.Errorf("close-pane {slot:2} answered %v, want [{slot:2, action:killed}]", entries)
		}
		if w.exists(t, win) {
			t.Errorf("the window slot's window is still there after close-pane")
		}

		win, _ = openWindowSlot(t, w, map[string]any{"slot": 2, "window": true})
		all := closedEntries(t, c, map[string]any{"slot": "all"})
		var slots []float64
		for _, e := range all {
			if e["action"] != actionKilled {
				t.Errorf("close-pane all answered %v for one entry", e)
			}
			slots = append(slots, e["slot"].(float64))
		}
		slices.Sort(slots)
		if !reflect.DeepEqual(slots, []float64{1, 2, 3}) {
			t.Errorf("close-pane all closed slots %v, want [1 2 3]: %v", slots, all)
		}
		if w.exists(t, win) {
			t.Errorf("the window slot's window is still there after close-pane all")
		}
		if got := w.windows(t); !reflect.DeepEqual(got, before) {
			t.Errorf("after close-pane all the windows are %v, want %v", got, before)
		}
		if got := slotNumbers(t, c); len(got) != 0 {
			t.Errorf("after close-pane all list-slots answers %v", got)
		}
	})
}

// TestWindowSlotCloseKeepsUserPane: closing a window slot closes its pane and
// nothing else. A pane the user split into its window survives, and so does
// the window.
func TestWindowSlotCloseKeepsUserPane(t *testing.T) {
	eachWorld(t, func(t *testing.T, w windowWorld) {
		win, _ := openWindowSlot(t, w, map[string]any{"slot": 2, "window": true})
		ours := windowPane(t, w, win)
		users := w.userSplit(t, win)

		entries := closedEntries(t, w.client(), map[string]any{"slot": 2})
		if len(entries) != 1 || entries[0]["action"] != actionKilled {
			t.Errorf("close-pane answered %v, want slot 2 killed", entries)
		}
		if w.paneAlive(t, ours) {
			t.Errorf("the window slot's pane is still there")
		}
		if !w.paneAlive(t, users) {
			t.Fatalf("the user's pane in the window slot's window was closed")
		}
		if !w.exists(t, win) || !slices.Contains(w.panesIn(t, win), users) {
			t.Errorf("the window holding the user's pane was closed")
		}
	})
}

// TestHerdrCloseNeverClosesTabWithPanes: closing a window slot closes its
// pane only, never its tab. A pane the user opens in that tab after the slot
// was opened is left with its tab.
func TestHerdrCloseNeverClosesTabWithPanes(t *testing.T) {
	w := newHerdrWorld(t)
	win, _ := openWindowSlot(t, w, map[string]any{"slot": 2, "window": true})
	ours := windowPane(t, w, win)
	users := w.userSplit(t, win)

	closedEntries(t, w.c, map[string]any{"slot": 2})
	if w.paneAlive(t, ours) {
		t.Errorf("the window slot's pane is still there")
	}
	if !w.paneAlive(t, users) {
		t.Fatalf("the user's pane was closed with the window slot")
	}
	if _, ok := w.tabGet(t, win); !ok {
		t.Errorf("the tab holding the user's pane was closed")
	}
}

// ---- Titles ----

// TestWindowSlotTitle: a window slot's window is named agent:N, with a label
// or the command a tool starts there after a middle dot. Labels and commands
// are cleaned up the same way, a label too long is refused, and a window the
// user has split is not renamed.
func TestWindowSlotTitle(t *testing.T) {
	eachWorld(t, func(t *testing.T, w windowWorld) {
		c := w.client()
		nameIs := func(win, want, after string) {
			t.Helper()
			if got := w.name(t, win); got != want {
				t.Errorf("after %s the window is named %q, want %q", after, got, want)
			}
		}

		two, _ := openWindowSlot(t, w, map[string]any{"slot": 2, "window": true})
		nameIs(two, "agent:2", "open-pane {slot:2, window:true}")
		three, _ := openWindowSlot(t, w, map[string]any{"slot": 3, "window": true, "label": "ci"})
		nameIs(three, "agent:3 · ci", `open-pane with label "ci"`)

		var reused openedPane
		c.callToolJSON(t, "open-pane", map[string]any{"slot": 2, "label": "build"}, &reused)
		if reused.created() {
			t.Fatalf("open-pane with a label on slot 2 opened a new pane: %+v", reused)
		}
		nameIs(two, "agent:2 · build", "a label on the existing slot")

		c.callToolJSON(t, "start-and-watch", map[string]any{
			"slot": 2, "command": "FOO=bar  echo   title-sw", "pattern": "title-sw", "timeout": 15,
		}, &map[string]any{})
		nameIs(two, "agent:2 · echo title-sw", "start-and-watch")

		long := "echo 0123456789012345678901234567890123456789"
		c.callToolJSON(t, "execute-command", map[string]any{"slot": 3, "command": long}, &map[string]any{})
		nameIs(three, "agent:3 · echo 012345678901234567890123456…", "execute-command with a long command")

		c.callToolJSON(t, "open-pane", map[string]any{"slot": 3, "label": "line one\nline two"}, &map[string]any{})
		nameIs(three, "agent:3 · line one", "a two-line label")
		c.callToolJSON(t, "open-pane", map[string]any{"slot": 3, "label": "tab\there\x07bell"}, &map[string]any{})
		nameIs(three, "agent:3 · tab here bell", "a label with control characters")

		res := callTool(t, c, "open-pane", map[string]any{"slot": 3, "label": strings.Repeat("y", 41)})
		if !res.IsError || res.text(t, "open-pane") != labelTooLongText {
			t.Errorf("a 41-character label answered %v, want %q", res, labelTooLongText)
		}
		nameIs(three, "agent:3 · tab here bell", "a refused label")

		w.userSplit(t, two)
		c.callToolJSON(t, "start-and-watch", map[string]any{
			"slot": 2, "command": "echo after-split", "pattern": "after-split", "timeout": 15,
		}, &map[string]any{})
		nameIs(two, "agent:2 · echo title-sw", "start-and-watch in a window the user split")

		if tw, isTmux := w.(*tmuxWorld); isTmux {
			c.callToolJSON(t, "open-pane", map[string]any{"slot": 1, "label": "web"}, &map[string]any{})
			one := slotPaneID(t, tw.self, 1)
			if got := tmuxExec(t, "display-message", "-p", "-t", one, "#{pane_title}"); got != "agent · web" {
				t.Errorf("the beside slot's pane title is %q, want %q", got, "agent · web")
			}
		}
	})
}

// shortTempDir is a fresh directory with a short path, so a title naming a
// file in it stays under the title's length limits.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir := fmt.Sprintf("/tmp/t%05x", time.Now().UnixNano()&0xfffff)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("create %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// TestTitleIsLiteral: tmux expands window names and pane titles as formats,
// so a title holding #(…) would run a shell command and #{…} would show tmux's
// value. Every title is shown exactly as written instead: a window slot's
// label, a command title, and a beside slot's label.
func TestTitleIsLiteral(t *testing.T) {
	w := newTmuxWorld(t)
	c := w.c
	dir := shortTempDir(t)
	settle := func() { time.Sleep(1500 * time.Millisecond) }

	label := "#(touch " + filepath.Join(dir, "l") + ") #{pane_id}"
	win, _ := openWindowSlot(t, w, map[string]any{"slot": 2, "window": true, "label": label})
	settle()
	if got := w.name(t, win); got != windowTitle(2, label) {
		t.Errorf("the window is named %q, want it literally %q", got, windowTitle(2, label))
	}
	if _, err := os.Stat(filepath.Join(dir, "l")); err == nil {
		t.Errorf("a window slot's label ran a shell command")
	}

	command := "echo '#(touch " + filepath.Join(dir, "c") + ")'"
	c.callToolJSON(t, "start-and-watch", map[string]any{
		"slot": 2, "command": command, "pattern": "touch", "timeout": 15,
	}, &map[string]any{})
	settle()
	if got, want := w.name(t, win), windowTitle(2, titleText(command, commandTitleMax)); got != want {
		t.Errorf("after start-and-watch the window is named %q, want it literally %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "c")); err == nil {
		t.Errorf("a command title ran a shell command")
	}

	beside := "#(touch " + filepath.Join(dir, "b") + ") #x"
	c.callToolJSON(t, "open-pane", map[string]any{"slot": 1, "label": beside}, &map[string]any{})
	settle()
	one := slotPaneID(t, w.self, 1)
	if got := tmuxExec(t, "display-message", "-p", "-t", one, "#{pane_title}"); got != besideTitle(1, beside) {
		t.Errorf("the beside slot's pane title is %q, want it literally %q", got, besideTitle(1, beside))
	}
	if _, err := os.Stat(filepath.Join(dir, "b")); err == nil {
		t.Errorf("a beside slot's label ran a shell command")
	}

	// The tools only ever open a window under its bare "agent:N" name, so the
	// title new-window is handed is checked at the port.
	t.Run("new-window", func(t *testing.T) {
		sl, self := slotFixture(t)
		ctx := context.Background()
		title := "agent:9 · #(touch " + filepath.Join(dir, "n") + ") #{pane_id}"
		pane, err := sl.b.OpenWindow(ctx, sl.sessionIn(self), title)
		if err != nil {
			t.Fatalf("open a window: %v", err)
		}
		t.Cleanup(func() { _ = sl.b.Close(context.Background(), pane) })
		settle()
		if got := tmuxExec(t, "display-message", "-p", "-t", pane.target(), "#{window_name}"); got != title {
			t.Errorf("the new window is named %q, want it literally %q", got, title)
		}
		if _, err := os.Stat(filepath.Join(dir, "n")); err == nil {
			t.Errorf("a new window's name ran a shell command")
		}
	})
}

// ---- The grid ----

// TestGridIgnoresWindowSlots: a window slot is no member of the agent's grid.
// The grid over two beside slots is applied with a window slot open, and the
// window slot's window is left as it was.
func TestGridIgnoresWindowSlots(t *testing.T) {
	eachWorld(t, func(t *testing.T, w windowWorld) {
		c := w.client()
		c.callToolJSON(t, "open-pane", map[string]any{"slot": 1, "layout": "agent-grid"}, &map[string]any{})
		c.callToolJSON(t, "open-pane", map[string]any{"slot": 2}, &map[string]any{})
		win, res := openWindowSlot(t, w, map[string]any{"slot": 3, "window": true})
		if res["layout"] != "agent-grid" || res["layoutApplied"] != true {
			t.Errorf("opening a window slot in grid mode answered %v, want layout agent-grid, applied", res)
		}
		pane := windowPane(t, w, win)

		var again openedPane
		c.callToolJSON(t, "open-pane", map[string]any{"slot": 1}, &again)
		if again.Layout != "agent-grid" || !again.LayoutApplied {
			t.Errorf("the grid over beside slots 1 and 2, with window slot 3 open, answered %+v; want it applied", again)
		}
		if got := len(w.agentWindowPanes(t)); got != 3 {
			t.Errorf("the agent's window holds %d panes, want the agent and two beside slots", got)
		}
		if panes := w.panesIn(t, win); len(panes) != 1 || panes[0] != pane {
			t.Errorf("the window slot's window now holds %v, want only %s", panes, pane)
		}
		if got := w.name(t, win); got != "agent:3" {
			t.Errorf("the window slot's window is named %q, want agent:3", got)
		}
	})
}

// ---- herdr ----

// TestHerdrWindowSlotIsATabInTheAgentsWorkspace pins how a window slot is
// opened under herdr: a tab of the agent's workspace, not focused, labelled.
func TestHerdrWindowSlotIsATabInTheAgentsWorkspace(t *testing.T) {
	w := newHerdrWorld(t)
	win, _ := openWindowSlot(t, w, map[string]any{"slot": 2, "window": true})
	tab, ok := w.tabGet(t, win)
	if !ok || tab.Label != "agent:2" || tab.PaneCount != 1 {
		t.Errorf("the window slot's tab is %+v (found %v), want label agent:2 with one pane", tab, ok)
	}
	var get struct {
		Result struct {
			Pane herdrPane `json:"pane"`
		} `json:"result"`
	}
	w.h.cli(t, &get, "pane", "get", windowPane(t, w, win))
	if get.Result.Pane.WorkspaceID != w.h.workspace {
		t.Errorf("the window slot's tab is in workspace %s, want the agent's %s", get.Result.Pane.WorkspaceID, w.h.workspace)
	}
}

// keep exec imported for the helpers above that shell out through tmuxExec.
var _ = exec.Command
