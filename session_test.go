package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// playSession makes every slots value built from here on belong to the agent
// session (pid, start), as if a different process had started this server.
// Values built earlier keep the session they read.
func playSession(t *testing.T, pid int, start string) {
	t.Helper()
	sessionHook = func() (int, string, error) { return pid, start, nil }
	t.Cleanup(func() { sessionHook = nil })
}

// herdrSlotsFixture is slotFixture under herdr: policy over a real herdr
// backend whose server runs in the agent pane of a private herdr session.
func herdrSlotsFixture(t *testing.T) (*herdrSession, *herdrBackend) {
	t.Helper()
	h := startHerdrSession(t)
	for _, kv := range h.paneEnv(h.agent) {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	b, err := newHerdrBackend()
	if err != nil {
		t.Fatalf("build the herdr backend: %v", err)
	}
	return h, b
}

// sessionSeesNothingInSamePane is the shared body of the tmux and herdr cases.
func sessionSeesNothingInSamePane(t *testing.T, b Backend) {
	t.Helper()
	ctx := context.Background()
	playSession(t, 4101, "1700000000.000001")
	first := newSlots(b)
	opened, err := first.resolveHelper(ctx, 1, kindUnstated)
	if err != nil {
		t.Fatalf("the first session's slot 1: %v", err)
	}

	playSession(t, 4102, "1700000100.000002")
	second := newSlots(b)
	listed, err := second.listSlots(ctx)
	if err != nil {
		t.Fatalf("list-slots in the second session: %v", err)
	}
	if len(listed) != 0 {
		t.Errorf("a new session in the same pane lists %+v; the slots of the session before it are not its own", listed)
	}
	again, err := second.resolveHelper(ctx, 1, kindUnstated)
	if err != nil {
		t.Fatalf("the second session's slot 1: %v", err)
	}
	if !again.Created || again.Ref == opened.Ref {
		t.Errorf("the second session's slot 1 is %+v; it must be a new pane, not the first session's %v",
			again, opened.Ref)
	}

	// The first session's slot is still its own.
	mine, err := first.resolveHelper(ctx, 1, kindUnstated)
	if err != nil || mine.Created || mine.Ref != opened.Ref {
		t.Errorf("the first session's slot 1 is now %+v (%v), want its own pane %v", mine, err, opened.Ref)
	}
}

// TestNewSessionInSamePaneSeesNothing is an agent that exits and a new one
// started in the same pane: the pane is the same, the session is not, and the
// new session starts with no slots.
//
// REGRESSION: slots were keyed by the agent's pane, so a new agent in a reused pane inherited every slot of the one before it
func TestNewSessionInSamePaneSeesNothing(t *testing.T) {
	sl, _ := slotFixture(t)
	sessionSeesNothingInSamePane(t, sl.b)
}

// TestHerdrNewSessionInSamePaneSeesNothing is the same under herdr, where the
// session lives in the owners file rather than on the pane.
func TestHerdrNewSessionInSamePaneSeesNothing(t *testing.T) {
	_, b := herdrSlotsFixture(t)
	sessionSeesNothingInSamePane(t, b)
}

// TestReconnectKeepsSlots is the same agent starting its server again: the
// parent is the same process, so the session is the same and every slot is
// still there.
func TestReconnectKeepsSlots(t *testing.T) {
	c, self := agentPaneFixture(t)
	one := openSlot(t, c, self, 1)
	openSlot(t, c, self, 2)
	c.close()

	again := newMCPClientInPane(t, self)
	if got := slotNumbers(t, again); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Errorf("after a reconnect the server lists %v, want [1 2]", got)
	}
	var reopened map[string]any
	again.callToolJSON(t, "open-pane", map[string]any{"slot": 1}, &reopened)
	if reopened["created"] != false {
		t.Errorf("open-pane slot 1 after a reconnect answered %v; the slot must still be there", reopened)
	}
	if got := slotPaneID(t, self, 1); got != one {
		t.Errorf("slot 1 is pane %s after a reconnect, want %s", got, one)
	}
}

// TestOldRecordsBelongToNobody is a slot an older server left: witness, owner,
// agent stamp and slot number, but no session. No session can name it as its
// own, so nobody lists, reuses or closes it; the user closes it.
func TestOldRecordsBelongToNobody(t *testing.T) {
	c, self := agentPaneFixture(t)
	old := tmuxExec(t, "split-window", "-d", "-t", self, "-P", "-F", "#{pane_id}")
	for _, kv := range [][2]string{
		{paneOptWitness, old}, {paneOptOwner, ownerAgent}, {paneOptAgent, self}, {paneOptSlot, "1"},
	} {
		tmuxExec(t, "set-option", "-p", "-t", old, kv[0], kv[1])
	}

	if got := slotNumbers(t, c); len(got) != 0 {
		t.Errorf("the server lists %v; a slot an older server left belongs to no session", got)
	}
	if got := closeAll(t, c); len(got) != 0 {
		t.Errorf("close-pane all answered %v; it must not reach a pane no session owns", got)
	}
	if witness, slot := paneMarksOf(t, old); witness != old || slot != "1" {
		t.Errorf("the old slot now carries witness %q and slot %q; it must be left as it was", witness, slot)
	}

	before := panesInWindow(t, self)
	var opened map[string]any
	c.callToolJSON(t, "open-pane", map[string]any{"slot": 1}, &opened)
	if opened["created"] != true || len(panesInWindow(t, self)) != len(before)+1 {
		t.Errorf("open-pane slot 1 answered %v; it must open a new pane, not take the old one", opened)
	}
}

// TestHerdrOldRecordsBelongToNobody is the same under herdr: a registry record
// with no owners entry is what an older server leaves, and it belongs to no
// session, including the one that wrote it.
func TestHerdrOldRecordsBelongToNobody(t *testing.T) {
	_, b := herdrSlotsFixture(t)
	ctx := context.Background()
	playSession(t, 4201, "1700000200.000003")
	sl := newSlots(b)
	opened, err := sl.resolveHelper(ctx, 1, kindUnstated)
	if err != nil {
		t.Fatalf("open slot 1: %v", err)
	}
	if err := os.Remove(b.owners.path); err != nil {
		t.Fatalf("remove the owners file: %v", err)
	}

	listed, err := sl.listSlots(ctx)
	if err != nil {
		t.Fatalf("list-slots: %v", err)
	}
	if len(listed) != 0 {
		t.Errorf("the session lists %+v; a registry record with no owners entry belongs to no session", listed)
	}
	reg, err := b.WindowRecords(ctx, sl.session.pane)
	if err != nil {
		t.Fatalf("read the window: %v", err)
	}
	if rec, ok := reg[opened.Ref]; !ok || rec.Slot != 1 || rec.Session != "" {
		t.Errorf("the old record reads as %+v (present %v); it must still be slot 1, with no session", rec, ok)
	}
	again, err := sl.resolveHelper(ctx, 1, kindUnstated)
	if err != nil || !again.Created || again.Ref == opened.Ref {
		t.Errorf("slot 1 is now %+v (%v); it must be a new pane", again, err)
	}
}

// TestCrashBeforeClaimIsSweepable is a server that died between opening a
// beside pane and claiming it for a slot. The pane carries this session's
// marks and no slot number, and close-pane({slot:"all"}) closes it.
func TestCrashBeforeClaimIsSweepable(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()
	pane, err := sl.b.OpenBeside(ctx, placement{Anchor: self, Axis: splitBeside, SizePercent: 50}, sl.sessionIn(self))
	if err != nil {
		t.Fatalf("open a beside pane: %v", err)
	}

	listed, err := sl.listSlots(ctx)
	if err != nil {
		t.Fatalf("list-slots: %v", err)
	}
	if len(listed) != 0 {
		t.Errorf("list-slots shows %+v; a pane with no slot number is no slot", listed)
	}
	closed, err := sl.closePanes(ctx, closeSelector{All: true})
	if err != nil {
		t.Fatalf("close-pane all: %v", err)
	}
	if len(closed) != 1 || closed[0].Slot != 0 || closed[0].Action != "killed" || closed[0].Detail == "" {
		t.Errorf("close-pane all answered %+v, want one killed entry with slot 0 and a detail", closed)
	}
	if _, ok := recordFor(t, sl, self, pane); ok {
		t.Errorf("the unclaimed pane is still there after close-pane all")
	}

	// The same holds for a window opened and stamped but never claimed.
	win, err := sl.b.OpenWindow(ctx, sl.sessionIn(self), "agent:9")
	if err != nil {
		t.Fatalf("open a window: %v", err)
	}
	listed, err = sl.listSlots(ctx)
	if err != nil {
		t.Fatalf("list-slots: %v", err)
	}
	if len(listed) != 0 {
		t.Errorf("list-slots shows %+v; a window with no slot number is no slot", listed)
	}
	closed, err = sl.closePanes(ctx, closeSelector{All: true})
	if err != nil {
		t.Fatalf("close-pane all: %v", err)
	}
	if len(closed) != 1 || closed[0].Slot != 0 || closed[0].Action != "killed" || closed[0].Detail == "" {
		t.Errorf("close-pane all answered %+v, want one killed entry with slot 0 and a detail", closed)
	}
	if paneExists(t, win.target()) {
		t.Errorf("the unclaimed window's pane is still there after close-pane all")
	}
}

// TestAgentRecordsPropagatesErrors is an owners file that cannot be read. It
// is an error, never "no slots": no slots would send the next call off to open
// a second pane for a slot that already has one.
func TestAgentRecordsPropagatesErrors(t *testing.T) {
	h := startHerdrSession(t)
	c := h.mcpClient(t)
	c.callToolJSON(t, "open-pane", map[string]any{"slot": 1}, &map[string]any{})

	reg, err := herdrRegistryPath(h.socket)
	if err != nil {
		t.Fatalf("name the registry: %v", err)
	}
	if err := os.WriteFile(herdrOwnersPath(reg), []byte("{"), 0o600); err != nil {
		t.Fatalf("corrupt the owners file: %v", err)
	}

	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"list-slots", map[string]any{}},
		{"send-keys", map[string]any{"slot": 1, "keys": "true", "enter": true}},
		{"open-pane", map[string]any{"slot": 1}},
	} {
		var res struct {
			IsError bool `json:"isError"`
		}
		raw := c.callToolRaw(t, call.tool, call.args)
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("decode %s: %v", call.tool, err)
		}
		if !res.IsError {
			t.Errorf("%s answered %s with the owners file unreadable; it must be an error", call.tool, raw)
		}
	}
}

// jsonKeys decodes a JSON object and returns its keys, sorted.
func jsonKeys(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// fileObjects reads a state file and returns its top-level keys and the
// objects in one of its arrays.
func fileObjects(t *testing.T, path, array string) ([]string, []json.RawMessage) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatalf("decode %s: %v", filepath.Base(path), err)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(top[array], &items); err != nil {
		t.Fatalf("decode %s.%s: %v", filepath.Base(path), array, err)
	}
	return jsonKeys(t, data), items
}

// TestHerdrStateFileShapesUnchanged pins the registry and the layout store to
// the shapes earlier versions read and rewrite. Ownership is kept in a file of
// its own, so a server of an earlier version that shares the herdr server
// neither chokes on these files nor drops what this version wrote to them.
func TestHerdrStateFileShapesUnchanged(t *testing.T) {
	h := startHerdrSession(t)
	c := h.mcpClient(t)
	c.callToolJSON(t, "open-pane", map[string]any{"slot": 1, "layout": "agent-grid"}, &map[string]any{})

	reg, err := herdrRegistryPath(h.socket)
	if err != nil {
		t.Fatalf("name the registry: %v", err)
	}
	top, panes := fileObjects(t, reg, "panes")
	if want := []string{"panes", "version"}; !reflect.DeepEqual(top, want) {
		t.Errorf("the registry has keys %v, want %v", top, want)
	}
	if len(panes) == 0 {
		t.Fatalf("the registry has no panes")
	}
	for _, p := range panes {
		if got, want := jsonKeys(t, p), []string{"owner", "pane_id", "slot", "terminal_id"}; !reflect.DeepEqual(got, want) {
			t.Errorf("a registry record has keys %v, want %v", got, want)
		}
	}

	top, agents := fileObjects(t, herdrLayoutPath(reg), "agents")
	if want := []string{"agents", "tabs", "version"}; !reflect.DeepEqual(top, want) {
		t.Errorf("the layout store has keys %v, want %v", top, want)
	}
	for _, a := range agents {
		if got, want := jsonKeys(t, a), []string{"agent_pane_id", "pane_id", "terminal_id"}; !reflect.DeepEqual(got, want) {
			t.Errorf("an agent stamp has keys %v, want %v", got, want)
		}
	}
	_, tabs := fileObjects(t, herdrLayoutPath(reg), "tabs")
	for _, tab := range tabs {
		if got, want := jsonKeys(t, tab), []string{"agent_pane_id", "agent_terminal_id", "layout", "tab_id"}; !reflect.DeepEqual(got, want) {
			t.Errorf("a tab mode has keys %v, want %v", got, want)
		}
	}

	top, owners := fileObjects(t, herdrOwnersPath(reg), "entries")
	if want := []string{"entries", "version"}; !reflect.DeepEqual(top, want) {
		t.Errorf("the owners file has keys %v, want %v", top, want)
	}
	if len(owners) != 1 {
		t.Errorf("the owners file has %d entries, want the one slot", len(owners))
	}
}

// TestHerdrOwnersPruneUsesLockedSnapshot is another server registering a slot
// between the moment a writer could have listed herdr's panes and the moment
// it holds the lock. The writer prunes against a list taken inside the lock,
// so the other server's entry survives.
func TestHerdrOwnersPruneUsesLockedSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.owners.json")
	mine := &herdrOwners{path: path}
	other := &herdrOwners{path: path}
	live := map[string]string{"w1:p1": "term-1"}

	ownersPruneHook = func() {
		ownersPruneHook = nil
		live["w1:p2"] = "term-2"
		err := other.write(nil, func(e []herdrOwner) []herdrOwner {
			return append(e, herdrOwner{PaneID: "w1:p2", TerminalID: "term-2", AgentSession: "9.9", Kind: "beside"})
		})
		if err != nil {
			t.Errorf("the other server's write: %v", err)
		}
	}
	t.Cleanup(func() { ownersPruneHook = nil })

	snapshot := func() (map[string]string, error) {
		out := make(map[string]string, len(live))
		for k, v := range live {
			out[k] = v
		}
		return out, nil
	}
	if err := mine.upsert(snapshot, herdrOwner{PaneID: "w1:p1", TerminalID: "term-1", AgentSession: "1.1", Kind: "beside"}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	entries, err := mine.read()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.PaneID)
	}
	sort.Strings(ids)
	if want := []string{"w1:p1", "w1:p2"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("the owners file holds %v, want %v: the other server's slot was pruned", ids, want)
	}
}

// TestHerdrOwnersRename is the owners half of following a pane herdr renamed
// while it moved it: the entry takes the new id and terminal id and keeps its
// session and kind, and no other entry changes.
func TestHerdrOwnersRename(t *testing.T) {
	o := &herdrOwners{path: filepath.Join(t.TempDir(), "x.owners.json")}
	seed := []herdrOwner{
		{PaneID: "w1:p1", TerminalID: "term-1", AgentSession: "1.1", Kind: "beside"},
		{PaneID: "w1:p2", TerminalID: "term-2", AgentSession: "2.2", Kind: "window"},
	}
	if err := o.write(nil, func([]herdrOwner) []herdrOwner { return append([]herdrOwner(nil), seed...) }); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := o.rename("w1:p1", "w1:p9", "term-9"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := o.rename("w1:p7", "w1:p8", "term-8"); err != nil {
		t.Fatalf("rename of a pane with no entry: %v", err)
	}
	got, err := o.read()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	want := []herdrOwner{
		{PaneID: "w1:p9", TerminalID: "term-9", AgentSession: "1.1", Kind: "beside"},
		seed[1],
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("after the rename the owners file holds %+v, want %+v", got, want)
	}
}

// TestHerdrGridArrangeKeepsOwnership is the agent grid rebuilding the tab,
// which moves every slot pane: each slot is still this session's afterwards,
// reused by number and closed by close-pane all.
func TestHerdrGridArrangeKeepsOwnership(t *testing.T) {
	h := startHerdrSession(t)
	size := gridHerdrSize(t, h, 4)
	c := h.mcpClient(t)
	for slot := 1; slot <= 4; slot++ {
		gridHerdrOutcome(t, gridOpen(t, c, map[string]any{"slot": slot, "layout": "agent-grid"}), size, slot)
		gridHerdrMark(t, c, slot)
	}
	if got := slotNumbers(t, c); !reflect.DeepEqual(got, []int{1, 2, 3, 4}) {
		t.Errorf("after the grid rebuilt the tab the session lists %v, want [1 2 3 4]", got)
	}
	for slot := 1; slot <= 4; slot++ {
		gridHerdrMark(t, c, slot)
	}
	if got := closeAll(t, c); len(got) != 4 {
		t.Errorf("close-pane all answered %v, want the four slots", got)
	}
}

// TestSessionRefusals is a server that could not identify its session, or
// whose session had already ended: it refuses to create a visible slot, names
// the way forward, and still opens isolated ones.
func TestSessionRefusals(t *testing.T) {
	cases := []struct {
		name string
		hook func() (int, string, error)
		want string
	}{
		{"unknown", func() (int, string, error) { return 0, "", errors.New("no start value") }, sessionUnknownText},
		{"ended", func() (int, string, error) { return 1, "1.000000", nil }, sessionEndedText},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sl, _ := slotFixture(t)
			sessionHook = tc.hook
			t.Cleanup(func() { sessionHook = nil })
			s := newSlots(sl.b)
			_, err := s.resolveHelper(context.Background(), 1, kindUnstated)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("a visible slot answered %v, want %q", err, tc.want)
			}
			iso, err := s.resolveHelper(context.Background(), 2, kindIsolated)
			t.Cleanup(func() { _, _ = s.closePanes(context.Background(), closeSelector{All: true}) })
			if err != nil || !iso.Created {
				t.Errorf("an isolated slot answered %+v (%v); it needs no session", iso, err)
			}
		})
	}
}
