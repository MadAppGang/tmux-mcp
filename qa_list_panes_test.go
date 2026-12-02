package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// qaPaneEntry is one list-panes entry, kept raw so field presence is visible.
type qaPaneEntry map[string]any

func (e qaPaneEntry) s(key string) string { v, _ := e[key].(string); return v }

// qaListPanes calls list-panes and decodes its entries.
func qaListPanes(t *testing.T, c *mcpClient, args map[string]any) []qaPaneEntry {
	t.Helper()
	r := qaCall(t, c, "list-panes", args)
	if r.IsError {
		t.Fatalf("list-panes failed: %s", r.Text)
	}
	var out []qaPaneEntry
	if err := json.Unmarshal([]byte(r.Text), &out); err != nil {
		t.Fatalf("decode list-panes: %v\n%s", err, r.Text)
	}
	return out
}

// qaPaneWorld is a backend with raw access to its panes: split one for the
// user, type into it, read its foreground, remove it.
type qaPaneWorld struct {
	c      *mcpClient
	self   string
	split  func(t *testing.T) string
	typeIn func(t *testing.T, pane, line string)
	fg     func(t *testing.T, pane string) string // foreground command, "" when gone
	kill   func(t *testing.T, pane string)
	alive  func(t *testing.T, pane string) bool
	other  func(t *testing.T, pane string) *mcpClient
}

func qaTmuxPaneWorld(t *testing.T) qaPaneWorld {
	t.Helper()
	c, self := agentPaneFixture(t)
	// A split pane runs the shell tmux spawns, whichever one that is.
	shell := filepath.Base(tmuxExec(t, "show-options", "-gv", "default-shell"))
	var last = self
	return qaPaneWorld{
		c: c, self: self,
		split: func(t *testing.T) string {
			p := tmuxExec(t, "split-window", "-d", "-h", "-t", last, "-P", "-F", "#{pane_id}")
			last = p
			tmuxExec(t, "select-layout", "-t", self, "tiled")
			waitForForeground(t, p, shell)
			// Let the prompt draw and the line editor start reading.
			time.Sleep(300 * time.Millisecond)
			return p
		},
		typeIn: func(t *testing.T, pane, line string) { tmuxExec(t, "send-keys", "-t", pane, line, "Enter") },
		fg: func(t *testing.T, pane string) string {
			if !paneExists(t, pane) {
				return ""
			}
			return strings.TrimPrefix(tmuxExec(t, "display-message", "-p", "-t", pane, "#{pane_current_command}"), "-")
		},
		kill:  func(t *testing.T, pane string) { tmuxExec(t, "kill-pane", "-t", pane) },
		alive: func(t *testing.T, pane string) bool { return paneExists(t, pane) },
		// Another agent is a server with a different parent process.
		other: func(t *testing.T, pane string) *mcpClient {
			return startMCPClientUnder(t, []string{"TMUX_PANE=" + pane})
		},
	}
}

func qaHerdrPaneWorld(t *testing.T) qaPaneWorld {
	t.Helper()
	h := qaHerdr(t, nil)
	hw := &herdrWorld{h: h}
	c := qaHerdrClient(t, h)
	return qaPaneWorld{
		c: c, self: h.agent,
		split: func(t *testing.T) string { return hw.userSplit(t, h.tab) },
		typeIn: func(t *testing.T, pane, line string) {
			h.cli(t, nil, "pane", "send-text", pane, line)
			h.cli(t, nil, "pane", "send-keys", pane, "Enter")
		},
		fg: func(t *testing.T, pane string) string {
			if !hw.paneAlive(t, pane) {
				return ""
			}
			raw, err := h.herdrRaw("pane", "process-info", "--pane", pane)
			if err != nil {
				return ""
			}
			var out struct {
				Result struct {
					ProcessInfo map[string]any `json:"process_info"`
				} `json:"result"`
			}
			_ = json.Unmarshal(raw, &out)
			pi := out.Result.ProcessInfo
			if pi["shell_pid"] == pi["foreground_process_group_id"] {
				return "shell"
			}
			if name, ok := pi["foreground_command"].(string); ok && name != "" {
				return name
			}
			return "busy"
		},
		kill:  func(t *testing.T, pane string) { h.cli(t, nil, "pane", "close", pane) },
		alive: func(t *testing.T, pane string) bool { return hw.paneAlive(t, pane) },
		other: func(t *testing.T, pane string) *mcpClient {
			return startMCPClientUnder(t, []string{
				"HERDR_ENV=1", "HERDR_PANE_ID=" + pane, "HERDR_TAB_ID=" + h.tab,
				"HERDR_WORKSPACE_ID=" + h.workspace, "HERDR_SESSION=" + h.name, "HERDR_SOCKET_PATH=" + h.socket,
			}, "--backend=herdr")
		},
	}
}

func qaEachPaneWorld(t *testing.T, body func(t *testing.T, w qaPaneWorld)) {
	t.Run("tmux", func(t *testing.T) { body(t, qaTmuxPaneWorld(t)) })
	t.Run("herdr", func(t *testing.T) { body(t, qaHerdrPaneWorld(t)) })
}

// qaAtShell reports whether a pane's foreground, as fg reads it, is its shell
// or nothing because the pane is gone: that is, no command is running.
func qaAtShell(fg string) bool {
	switch fg {
	case "", "shell", "zsh", "bash", "fish":
		return true
	}
	return false
}

// qaWaitBusy waits until a pane runs something other than its shell.
func qaWaitBusy(t *testing.T, w qaPaneWorld, pane string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		fg := w.fg(t, pane)
		if !qaAtShell(fg) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane %s never ran a command in the foreground (foreground %q)", pane, fg)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// qaRefWithScreen returns the entry whose screen shows marker.
func qaRefWithScreen(t *testing.T, entries []qaPaneEntry, marker string) qaPaneEntry {
	t.Helper()
	for _, e := range entries {
		if strings.Contains(qaFlat(e.s("screen")), marker) {
			return e
		}
	}
	var dump []string
	for _, e := range entries {
		dump = append(dump, fmt.Sprintf("%s role=%s state=%s command=%s screen=%q",
			e.s("ref"), e.s("role"), e.s("state"), e.s("command"), e.s("screen")))
	}
	t.Fatalf("no list-panes entry shows %q; entries:\n%s", marker, strings.Join(dump, "\n"))
	return nil
}

var qaRefPattern = regexp.MustCompile(`^p[0-9]+$`)

// qaListPanesShowing calls list-panes until every marker typed during setup is
// on some pane's screen, so a slow prompt cannot hide a pane's marker.
func qaListPanesShowing(t *testing.T, c *mcpClient, u qaUserPanes) []qaPaneEntry {
	t.Helper()
	markers := []string{"SLOT2-", "IDLE-", "BUSY-", "STALE-"}
	deadline := time.Now().Add(8 * time.Second)
	for {
		entries := qaListPanes(t, c, map[string]any{})
		missing := 0
		for _, m := range markers {
			found := false
			for _, e := range entries {
				if strings.Contains(qaFlat(e.s("screen")), m+u.nonce) {
					found = true
				}
			}
			if !found {
				missing++
			}
		}
		if missing == 0 || time.Now().After(deadline) {
			return entries
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// qaUserPanes sets up the window: the agent's slot 2, an idle user pane, a
// busy user pane, a user pane to remove later, and another agent with a slot
// of its own. It returns the panes by role, marked on screen.
type qaUserPanes struct {
	idle, busy, stale, otherAgent string
	nonce                         string
}

func qaSetupWindow(t *testing.T, w qaPaneWorld) qaUserPanes {
	t.Helper()
	u := qaUserPanes{nonce: fmt.Sprint(time.Now().UnixNano() % 1000000)}
	qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo SLOT2-" + u.nonce})
	u.idle = w.split(t)
	w.typeIn(t, u.idle, "echo IDLE-"+u.nonce)
	u.busy = w.split(t)
	w.typeIn(t, u.busy, "echo BUSY-"+u.nonce+"; sleep 300")
	qaWaitBusy(t, w, u.busy)
	u.stale = w.split(t)
	w.typeIn(t, u.stale, "echo STALE-"+u.nonce)
	u.otherAgent = w.split(t)
	other := w.other(t, u.otherAgent)
	r := qaCall(t, other, "open-pane", map[string]any{"slot": 1})
	if r.IsError {
		t.Fatalf("the other agent could not open its slot: %s", r.Text)
	}
	time.Sleep(1500 * time.Millisecond)
	return u
}

// REQ-9: list-panes lists every pane in the window with its ref, role, state,
// command, cwd and screen.
func TestQAListPanesListsTheWholeWindow(t *testing.T) {
	qaEachPaneWorld(t, func(t *testing.T, w qaPaneWorld) {
		u := qaSetupWindow(t, w)
		entries := qaListPanesShowing(t, w.c, u)
		roles := map[string]int{}
		refs := map[string]bool{}
		for _, e := range entries {
			roles[e.s("role")]++
			ref := e.s("ref")
			if !qaRefPattern.MatchString(ref) {
				t.Errorf("entry has ref %q, want pN: %v", ref, e)
			}
			if refs[ref] {
				t.Errorf("ref %s is listed twice", ref)
			}
			refs[ref] = true
			for _, key := range []string{"role", "state", "command", "cwd", "screen"} {
				if _, ok := e[key]; !ok {
					t.Errorf("entry %s has no %s: %v", ref, key, e)
				}
			}
			for k, v := range e {
				if s, ok := v.(string); ok && k != "screen" && k != "cwd" {
					qaNoBackendWords(t, "list-panes field "+k, s, k)
				}
			}
		}
		if roles["self"] != 1 || roles["slot"] != 1 || roles["other-agent-slot"] < 1 || roles["user"] < 4 {
			t.Errorf("roles are %v, want self 1, slot 1, other-agent-slot >= 1, user >= 4 (idle, busy, stale, other agent's own)", roles)
		}
		if len(entries) < 7 {
			t.Errorf("list-panes lists %d panes, want at least 7 (self, slot 2, idle, busy, stale, the other agent's own pane, its slot)", len(entries))
		}

		slot := qaRefWithScreen(t, entries, "SLOT2-"+u.nonce)
		if slot.s("role") != "slot" || slot["slot"] != float64(2) {
			t.Errorf("the agent's slot 2 is listed as %v", slot)
		}
		idle := qaRefWithScreen(t, entries, "IDLE-"+u.nonce)
		if idle.s("role") != "user" || idle.s("state") != "idle" {
			t.Errorf("the idle user pane is listed as role %q state %q", idle.s("role"), idle.s("state"))
		}
		busy := qaRefWithScreen(t, entries, "BUSY-"+u.nonce)
		if busy.s("role") != "user" || busy.s("state") != "running" || busy.s("command") != "sleep" {
			t.Errorf("the busy user pane is listed as role %q state %q command %q, want user running sleep",
				busy.s("role"), busy.s("state"), busy.s("command"))
		}

		noScreen := qaListPanes(t, w.c, map[string]any{"screen": false})
		for _, e := range noScreen {
			if _, ok := e["screen"]; ok {
				t.Errorf("list-panes screen:false still carries a screen for %s", e.s("ref"))
			}
		}
		if len(noScreen) != len(entries) {
			t.Errorf("list-panes screen:false lists %d panes, with screens %d", len(noScreen), len(entries))
		}
	})
}

// REQ-10, REQ-11, REQ-12: borrow lends an idle user pane; self, a busy pane,
// the agent's own slot and another agent's slot are refused; a stale ref is
// refused with the documented text; close gives the pane back untouched.
func TestQABorrowRules(t *testing.T) {
	qaEachPaneWorld(t, func(t *testing.T, w qaPaneWorld) {
		u := qaSetupWindow(t, w)
		entries := qaListPanesShowing(t, w.c, u)
		byRole := func(role string) qaPaneEntry {
			for _, e := range entries {
				if e.s("role") == role {
					return e
				}
			}
			t.Fatalf("no %s pane listed", role)
			return nil
		}

		refusals := map[string]qaPaneEntry{
			"self":             byRole("self"),
			"own slot":         byRole("slot"),
			"other-agent-slot": byRole("other-agent-slot"),
			"busy user pane":   qaRefWithScreen(t, entries, "BUSY-"+u.nonce),
		}
		for what, e := range refusals {
			r := qaCall(t, w.c, "open-pane", map[string]any{"borrow": e.s("ref")})
			if !r.IsError {
				t.Errorf("open-pane borrow %s (%s) succeeded, want a refusal: %s", e.s("ref"), what, r.Text)
			}
			qaNoBackendWords(t, "the borrow refusal for "+what, r.Text)
		}
		if fg := w.fg(t, u.busy); qaAtShell(fg) {
			t.Errorf("the refused busy pane no longer runs its command (foreground %q)", fg)
		}

		stale := qaRefWithScreen(t, entries, "STALE-"+u.nonce)
		w.kill(t, u.stale)
		time.Sleep(500 * time.Millisecond)
		r := qaCall(t, w.c, "open-pane", map[string]any{"borrow": stale.s("ref")})
		want := fmt.Sprintf("pane %s is gone; call list-panes again", stale.s("ref"))
		if !r.IsError || r.Text != want {
			t.Errorf("borrow of a removed pane answered isError=%v %q, want the error %q", r.IsError, r.Text, want)
		}

		idle := qaRefWithScreen(t, entries, "IDLE-"+u.nonce)
		b := qaCall(t, w.c, "open-pane", map[string]any{"borrow": idle.s("ref")})
		if b.IsError || b.Body == nil {
			t.Fatalf("open-pane borrow of an idle user pane failed: %s", b.Text)
		}
		slotNum, ok := b.num("slot")
		if !ok || slotNum < 2 {
			t.Fatalf("the borrow answered slot %v: %s", b.Body["slot"], b.Text)
		}
		if slotNum != 3 {
			t.Errorf("the borrow took slot %d, want 3, the lowest free from 2 (slot 2 is in use)", slotNum)
		}
		listed := listedSlots(t, w.c)[slotNum]
		if listed.Origin != "borrowed" {
			t.Errorf("list-slots shows the borrowed slot with origin %q, want borrowed", listed.Origin)
		}

		e := qaExec(t, w.c, map[string]any{"slot": slotNum, "command": "echo in-borrowed-" + u.nonce})
		if !strings.Contains(e.str("output"), "in-borrowed-"+u.nonce) {
			t.Errorf("execute-command in the borrowed slot returned %q", e.str("output"))
		}

		w.typeIn(t, u.idle, "sleep 300")
		qaWaitBusy(t, w, u.idle)
		closed := qaCall(t, w.c, "close-pane", map[string]any{"slot": slotNum})
		if closed.IsError {
			t.Fatalf("close-pane of the borrowed slot failed: %s", closed.Text)
		}
		time.Sleep(1500 * time.Millisecond)
		if !w.alive(t, u.idle) {
			t.Fatalf("closing the borrowed slot closed the user's pane")
		}
		if fg := w.fg(t, u.idle); qaAtShell(fg) {
			t.Errorf("closing the borrowed slot interrupted its sleep (foreground now %q)", fg)
		}
		if _, still := listedSlots(t, w.c)[slotNum]; still {
			t.Errorf("slot %d is still listed after close-pane", slotNum)
		}
	})
}

// qaFlat joins a screen's rows, so a marker wrapped in a narrow pane still matches.
func qaFlat(screen string) string { return strings.ReplaceAll(screen, "\n", "") }
