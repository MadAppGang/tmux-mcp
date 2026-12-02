package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// userPaneRunning splits a pane of the "user's" beside self and leaves cmd
// running in it in the foreground ("" leaves the shell at its prompt).
func userPaneRunning(t *testing.T, sl *slots, self paneRef, cmd string) paneRef {
	t.Helper()
	pane := newPaneRef(tmuxExec(t, "split-window", "-d", "-t", self.target(), "-P", "-F", "#{pane_id}"))
	waitForClientPaneIdle(t, sl.b, pane)
	if cmd != "" {
		tmuxExec(t, "send-keys", "-t", pane.target(), cmd, "Enter")
		waitForeground(t, sl.b, pane, "sleep")
	}
	return pane
}

func waitForeground(t *testing.T, b Backend, pane paneRef, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := b.Foreground(context.Background(), pane)
		if err == nil && st != nil && st.ForegroundCmd == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never had %s in the foreground (state %+v, err %v)", pane.target(), want, st, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stillRunning requires the pane to exist with sleep still in the foreground:
// nothing killed it and no C-c reached it.
func stillRunning(t *testing.T, b Backend, pane paneRef, what string) {
	t.Helper()
	if !paneExists(t, pane.target()) {
		t.Fatalf("%s: the borrowed pane was closed", what)
	}
	st, err := b.Foreground(context.Background(), pane)
	if err != nil || st == nil || st.ForegroundCmd != "sleep" {
		t.Fatalf("%s: the borrowed pane's command was interrupted (state %+v, err %v)", what, st, err)
	}
}

// TestBorrowedDuplicateIsReleasedNotInterrupted is two panes lent to this
// session as the same slot, the state two racing borrows leave. Healing keeps
// the oldest; the other is a pane of the user's, so it loses its marks and
// nothing else: it is not closed, and the command running in it gets no C-c.
//
// Its negative control is TestAcquiredDuplicatesAreLeftAlone's neighbour
// below: an agent-owned loser in the same position is closed by close-pane.
func TestBorrowedDuplicateIsReleasedNotInterrupted(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()
	older := userPaneRunning(t, sl, self, "")
	newer := userPaneRunning(t, sl, self, "sleep 300")
	for _, p := range []paneRef{older, newer} {
		if err := sl.b.Borrow(ctx, p, sl.sessionIn(self), 2); err != nil {
			t.Fatalf("borrow %s: %v", p.target(), err)
		}
	}
	holder, found, err := sl.lookupSlot(ctx, 2, kindUnstated)
	if err != nil || !found {
		t.Fatalf("lookupSlot(2) found=%v err=%v", found, err)
	}
	if holder.Record.Ref != older {
		t.Errorf("slot 2 resolved to %s, want the older pane %s", holder.Record.Ref.target(), older.target())
	}
	stillRunning(t, sl.b, newer, "duplicate retirement")
	if got := tmuxExec(t, "display-message", "-t", newer.target(), "-p", "#{"+paneOptOwner+"}"); got != "" {
		t.Errorf("the retired borrowed pane still carries owner %q", got)
	}
}

// TestBorrowedPaneSurvivesCloseAll: close-pane slot:"all" kills the panes the
// agent opened and gives a lent pane back untouched. The agent-owned slot
// beside it is the negative control: the same sweep does close that one, so a
// sweep that closed nothing could not pass.
func TestBorrowedPaneSurvivesCloseAll(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()
	lent := userPaneRunning(t, sl, self, "sleep 300")
	if err := sl.b.Borrow(ctx, lent, sl.sessionIn(self), 2); err != nil {
		t.Fatalf("borrow: %v", err)
	}
	opened, err := sl.resolveHelper(ctx, 3, kindUnstated)
	if err != nil {
		t.Fatalf("open slot 3: %v", err)
	}
	closed, err := sl.closePanes(ctx, closeSelector{All: true})
	if err != nil {
		t.Fatalf("close all: %v", err)
	}
	actions := map[int]string{}
	for _, c := range closed {
		actions[c.Slot] = c.Action
	}
	if actions[2] != actionReleased || actions[3] != actionKilled {
		t.Errorf("close all: actions %v, want slot 2 released and slot 3 killed", actions)
	}
	stillRunning(t, sl.b, lent, "close all")
	if paneExists(t, opened.Ref.target()) {
		t.Errorf("the agent's own slot 3 survived close all; the sweep closed nothing")
	}
}

// TestHerdrBorrowAndGiveBack lends an idle herdr pane, starts a command in it
// the user's way and closes the slot: the pane stays, its command keeps
// running, and it is the user's again.
func TestHerdrBorrowAndGiveBack(t *testing.T) {
	h := startHerdrSession(t)
	var split struct {
		Result struct {
			Pane struct {
				PaneID string `json:"pane_id"`
			} `json:"pane"`
		} `json:"result"`
	}
	h.cli(t, &split, "pane", "split", h.agent, "--direction", "right", "--no-focus")
	users := split.Result.Pane.PaneID
	h.waitIdleShell(t, users)
	c := h.mcpClient(t)

	var panes []listedPane
	if err := json.Unmarshal([]byte(c.callToolText(t, "list-panes", map[string]any{})), &panes); err != nil {
		t.Fatal(err)
	}
	ref := ""
	for _, p := range panes {
		if p.Role == roleUser && p.State == stateIdle {
			ref = p.Ref
		}
	}
	if ref == "" {
		t.Fatalf("no idle user pane listed: %+v", panes)
	}
	var opened map[string]any
	c.callToolJSON(t, "open-pane", map[string]any{"borrow": ref}, &opened)
	if opened["borrowed"] != true {
		t.Fatalf("borrow answered %v", opened)
	}
	h.cli(t, nil, "pane", "send-text", users, "sleep 300")
	h.cli(t, nil, "pane", "send-keys", users, "Enter")
	time.Sleep(700 * time.Millisecond)

	var closed []map[string]any
	c.callToolJSON(t, "close-pane", map[string]any{"slot": opened["slot"]}, &closed)
	if len(closed) != 1 || closed[0]["action"] != actionReleased {
		t.Fatalf("close-pane answered %v, want released", closed)
	}
	if _, ok := h.layout(t)[users]; !ok {
		t.Fatal("close-pane closed the borrowed herdr pane")
	}
	panes = nil
	if err := json.Unmarshal([]byte(c.callToolText(t, "list-panes", map[string]any{"screen": false})), &panes); err != nil {
		t.Fatal(err)
	}
	for _, p := range panes {
		if p.Ref == ref && (p.Role != roleUser || p.Command != "sleep") {
			t.Errorf("after close the pane is %+v, want the user's, still running sleep", p)
		}
	}
}

// TestListPanesAndBorrow drives the two tools end to end: the listing's roles,
// a borrow and what it is refused.
func TestListPanesAndBorrow(t *testing.T) {
	c, self := agentPaneFixture(t)
	c.callToolJSON(t, "execute-command", map[string]any{"slot": 3, "command": "true"}, &map[string]any{})
	idle := tmuxExec(t, "split-window", "-d", "-t", self, "-P", "-F", "#{pane_id}")
	busy := tmuxExec(t, "split-window", "-d", "-t", self, "-P", "-F", "#{pane_id}")
	waitForPaneIdle(t, idle)
	waitForPaneIdle(t, busy)
	tmuxExec(t, "send-keys", "-t", busy, "sleep 300", "Enter")
	time.Sleep(500 * time.Millisecond)

	list := func() []listedPane {
		var panes []listedPane
		raw := c.callToolText(t, "list-panes", map[string]any{"screen": false})
		if err := json.Unmarshal([]byte(raw), &panes); err != nil {
			t.Fatalf("list-panes: %v\n%s", err, raw)
		}
		return panes
	}
	panes := list()
	byRole := map[string][]listedPane{}
	for _, p := range panes {
		byRole[p.Role] = append(byRole[p.Role], p)
		if strings.Contains(p.Ref, "%") || !strings.HasPrefix(p.Ref, "p") {
			t.Errorf("ref %q is not a pN ref", p.Ref)
		}
	}
	if len(byRole[roleSelf]) != 1 || len(byRole[roleSlot]) != 1 || len(byRole[roleUser]) != 2 {
		t.Fatalf("roles %+v, want one self, one slot, two user panes", panes)
	}
	if s := byRole[roleSlot][0]; s.Slot != 3 || s.Kind != "beside" {
		t.Errorf("slot entry %+v, want slot 3 beside", s)
	}
	var idleRef, busyRef string
	for _, p := range byRole[roleUser] {
		switch p.State {
		case stateIdle:
			idleRef = p.Ref
		case stateRunning:
			busyRef = p.Ref
			if p.Command != "sleep" {
				t.Errorf("busy pane command %q, want sleep", p.Command)
			}
		}
	}
	if idleRef == "" || busyRef == "" {
		t.Fatalf("user panes %+v, want one idle and one running", byRole[roleUser])
	}

	refuse := func(args map[string]any, want string) {
		t.Helper()
		res := callTool(t, c, "open-pane", args)
		if !res.IsError || !strings.Contains(res.text(t, "open-pane"), want) {
			t.Errorf("open-pane %v = %q, want an error containing %q", args, res.text(t, "open-pane"), want)
		}
	}
	refuse(map[string]any{"borrow": byRole[roleSelf][0].Ref}, "this agent's own pane")
	refuse(map[string]any{"borrow": byRole[roleSlot][0].Ref}, "is already slot 3")
	refuse(map[string]any{"borrow": busyRef}, "is running sleep")
	refuse(map[string]any{"borrow": "p999"}, "pane p999 is gone; call list-panes again")

	var opened map[string]any
	c.callToolJSON(t, "open-pane", map[string]any{"borrow": idleRef}, &opened)
	if opened["slot"] != float64(2) || opened["borrowed"] != true {
		t.Fatalf("borrow answered %v, want slot 2 borrowed", opened)
	}
	var slotsList []map[string]any
	c.callToolJSON(t, "list-slots", map[string]any{}, &slotsList)
	var origin any
	for _, e := range slotsList {
		if e["slot"] == float64(2) {
			origin = e["origin"]
		}
	}
	if origin != originBorrowed {
		t.Errorf("list-slots origin for the lent slot = %v, want %q", origin, originBorrowed)
	}
	refuse(map[string]any{"borrow": idleRef}, "is already slot 2")

	// close-pane gives it back with no keys and leaves it open.
	before := tmuxExec(t, "capture-pane", "-p", "-t", idle)
	var closedRes []map[string]any
	c.callToolJSON(t, "close-pane", map[string]any{"slot": 2}, &closedRes)
	if !paneExists(t, idle) {
		t.Fatal("close-pane closed the borrowed pane")
	}
	if after := tmuxExec(t, "capture-pane", "-p", "-t", idle); after != before {
		t.Errorf("close-pane typed into the borrowed pane:\nbefore %q\nafter  %q", before, after)
	}
	for _, p := range list() {
		if p.Ref == idleRef && p.Role != roleUser {
			t.Errorf("after close the pane is %q, want user", p.Role)
		}
	}
}
