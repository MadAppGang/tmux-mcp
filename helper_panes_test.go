package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- Fixture ----

// slotFixture builds the situation every slot test needs: a real tmux window
// that the client believes it is running inside.
//
// The session is created with raw tmux rather than through the client because
// the server's own pane has to exist *before* anything resolves against it —
// that is the production shape, where tmux starts the pane and the agent starts
// the server inside it. TMUX_PANE is injected with t.Setenv rather than
// os.Setenv so it is restored when the test ends: isolateTmux clears the
// variable for the whole suite precisely so a developer running the tests from
// inside their own tmux does not have a client latch onto their real pane, and a
// leaked value would hand the next test that pane.
//
// The window is deliberately large. At tmux's default 80x24 a chain of 50%
// splits runs out of rows after three panes, and a placement test would then be
// measuring tmux's minimum-size clamping rather than the placement rules.
// It returns the policy layer rather than the tmux client, because policy is
// what these tests exercise; the backend underneath is reachable as sl.b for the
// handful of assertions that read or write a mark directly.
func slotFixture(t *testing.T) (*slots, paneRef) {
	t.Helper()
	if testing.Short() {
		t.Skip("requires tmux")
	}
	name := uniqueSession(t)
	tmuxExec(t, "new-session", "-d", "-x", "200", "-y", "50", "-s", name)
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", name).Run() })

	self := tmuxExec(t, "display-message", "-p", "-t", name, "#{pane_id}")
	t.Setenv("TMUX_PANE", self)
	return newSlots(newTmuxBackend(newTmuxClient())), newPaneRef(self)
}

// paneSize returns a pane's width and height in cells, which is how a test sees
// that a pane was NOT split: tmux takes the room for a new pane out of its
// anchor, so an anchor's size before and after is the only direct evidence of
// which pane was chosen.
// recordFor reads one pane's registry record out of the window registry.
//
// It exists because Backend has no single-pane read any more: the one it had
// served the explicit-paneId path, and when that path went the method had no
// caller left in the product. A port method kept alive by tests is a port method
// that invites a policy caller, so the tests do the lookup themselves — through
// Records, which applies the same witness rule, so a record this helper returns
// is a record resolution would also have believed.
func recordFor(t *testing.T, sl *slots, self, pane paneRef) (paneRecord, bool) {
	t.Helper()
	reg, err := sl.b.WindowRecords(context.Background(), self)
	if err != nil {
		t.Fatalf("read the pane registry: %v", err)
	}
	rec, ok := reg[pane]
	return rec, ok
}

func paneSize(t *testing.T, pane paneRef) (width, height int) {
	t.Helper()
	return paneCells(t, pane, "#{pane_width}\t#{pane_height}")
}

// paneOrigin returns a pane's top-left cell, used to prove which pane a split
// was carved out of.
func paneOrigin(t *testing.T, pane paneRef) (left, top int) {
	t.Helper()
	return paneCells(t, pane, "#{pane_left}\t#{pane_top}")
}

// paneCells reads a pair of integer cell coordinates from a tmux format string.
//
// Both callers want the same thing — ask tmux for two numbers about one pane,
// fail the test if it answers with anything else — and differ only in which two
// numbers. Keeping the named wrappers means the tests still read as paneSize and
// paneOrigin rather than as format strings, while the parsing that would
// otherwise be copied between them exists once.
func paneCells(t *testing.T, pane paneRef, format string) (int, int) {
	t.Helper()
	out := tmuxExec(t, "display-message", "-p", "-t", pane.target(), format)
	parts := strings.Split(out, "\t")
	if len(parts) != 2 {
		t.Fatalf("pane %s answered %q for format %q, want two tab-separated numbers",
			pane.target(), out, format)
	}
	first, _ := strconv.Atoi(parts[0])
	second, _ := strconv.Atoi(parts[1])
	return first, second
}

// ---- Resolution ----

// TestResolveSlotIsIdempotent is the property that makes slots worth having: the
// agent asks for "slot 1" over and over across a session and keeps landing in
// the same pane, so a dev server started by one call is still there for the
// next. A resolver that created a pane per call would be a slower split-pane
// with a friendlier name.
func TestResolveSlotIsIdempotent(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()

	tgt1, err := sl.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("first resolveHelper: %v", err)
	}
	first, slot, created, owner := tgt1.Ref, tgt1.Slot, tgt1.Created, tgt1.Owner
	if first == self {
		t.Fatalf("resolveHelper returned the server's own pane %s", first)
	}
	if slot != slotDefault {
		t.Errorf("first resolveHelper reported slot %d, want %d", slot, slotDefault)
	}
	if !created {
		t.Error("first resolveHelper should have reported created=true — the window had no helper")
	}
	// The owner comes back because a pane we made is the one kind of pane whose
	// line buffer may be destroyed; see clearForDisplay. A resolution that
	// reported nothing here would push that decision back onto a second,
	// lock-free registry read, which is the race this field exists to close.
	if owner != ownerAgent {
		t.Errorf("a pane this server split reported owner %q, want %q", owner, ownerAgent)
	}

	tgt2, err := sl.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("second resolveHelper: %v", err)
	}
	second, slot, created, owner := tgt2.Ref, tgt2.Slot, tgt2.Created, tgt2.Owner
	if second != first {
		t.Errorf("second resolveHelper returned %s, want the same pane %s", second, first)
	}
	if slot != slotDefault {
		t.Errorf("second resolveHelper reported slot %d, want %d", slot, slotDefault)
	}
	if created {
		t.Error("second resolveHelper reported created=true for a pane it reused")
	}
	// The reuse path reads its owner out of the registry record it chose from,
	// rather than assuming: a slot can hold a pane the previous call adopted.
	if owner != ownerAgent {
		t.Errorf("the reuse path reported owner %q for a pane this server split, want %q",
			owner, ownerAgent)
	}

	if title := tmuxExec(t, "display-message", "-p", "-t", first.target(), "#{pane_title}"); title != "agent" {
		t.Errorf("helper pane title is %q, want \"agent\" — the label is how the user tells our panes apart", title)
	}
}

// TestResolveSlotAfterKillCreatesAgain covers what created is actually for. The
// user closes the helper pane, taking the agent's process with it; the next
// resolution has to hand back a fresh pane AND say so, because "created" is the
// only signal the agent gets that the dev server it is still reporting on died
// some time ago.
func TestResolveSlotAfterKillCreatesAgain(t *testing.T) {
	sl, _ := slotFixture(t)
	ctx := context.Background()

	tgt3, err := sl.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("first resolveHelper: %v", err)
	}
	first, _, _, _ := tgt3.Ref, tgt3.Slot, tgt3.Created, tgt3.Owner
	if err := sl.b.Close(ctx, first); err != nil {
		t.Fatalf("kill helper pane: %v", err)
	}

	tgt4, err := sl.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("second resolveHelper: %v", err)
	}
	second, _, created, _ := tgt4.Ref, tgt4.Slot, tgt4.Created, tgt4.Owner
	if second == first {
		t.Fatalf("resolveHelper returned the killed pane %s", second)
	}
	if !created {
		t.Error("resolveHelper must report created=true after the slot's pane was killed")
	}
}

// TestSlotPlacement pins the placement table for the two slots an agent actually
// uses. The geometry assertion is the interesting half: slot 2 must be carved
// out of the slot-1 pane, not out of the agent's own pane, so the helpers stack
// in one column instead of squeezing the pane the user is reading the
// conversation in. Sharing slot 1's left edge while starting lower down is what
// "split out of slot 1, vertically" looks like from the outside.
func TestSlotPlacement(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()

	tgt5, err := sl.resolveHelper(ctx, 1, kindUnstated)
	if err != nil {
		t.Fatalf("resolve slot 1: %v", err)
	}
	one, _, _, _ := tgt5.Ref, tgt5.Slot, tgt5.Created, tgt5.Owner
	tgt6, err := sl.resolveHelper(ctx, 2, kindUnstated)
	if err != nil {
		t.Fatalf("resolve slot 2: %v", err)
	}
	two, slot, _, _ := tgt6.Ref, tgt6.Slot, tgt6.Created, tgt6.Owner
	if slot != 2 {
		t.Errorf("slot 2 resolution reported slot %d", slot)
	}
	if two == one {
		t.Fatalf("slots 1 and 2 resolved to the same pane %s", two)
	}
	if two == self {
		t.Fatalf("slot 2 resolved to the server's own pane %s", two)
	}

	selfLeft, _ := paneOrigin(t, self)
	oneLeft, oneTop := paneOrigin(t, one)
	twoLeft, twoTop := paneOrigin(t, two)

	if oneLeft == selfLeft {
		t.Errorf("slot 1 starts at column %d, same as the agent's pane — it should sit beside it", oneLeft)
	}
	if twoLeft != oneLeft {
		t.Errorf("slot 2 starts at column %d, want %d (slot 1's column) — it must be split out of slot 1", twoLeft, oneLeft)
	}
	if twoTop <= oneTop {
		t.Errorf("slot 2 starts at row %d, want below slot 1's row %d", twoTop, oneTop)
	}

	if title := tmuxExec(t, "display-message", "-p", "-t", two.target(), "#{pane_title}"); title != "agent:2" {
		t.Errorf("slot 2 pane title is %q, want \"agent:2\"", title)
	}
}

// TestSlotTwoNeverSplitsAnAdoptedPane is the placement table's owner rule.
//
// Slot 2 is normally carved out of the slot-1 pane, so the two helpers stack in
// a column. An older version of this server could ADOPT one of the user's
// shells as slot 1 and mark it ownerAcquired, and windows still carry such
// records. That pane is the user's real estate: halving it rearranges a layout
// they built by hand. So a slot-1 holder that is not agent-owned is not an
// anchor, and slot 2 goes where slot 1 would have gone — right of the agent.
//
// The legacy record is written by hand, because nothing in this server writes
// one any more. The geometry of the user's pane is the assertion, asked of tmux
// rather than of the registry, and where slot 2 lands is checked too, so a
// placement that avoided the user's pane by putting the helper somewhere absurd
// is not read as success.
func TestSlotTwoNeverSplitsAnAdoptedPane(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()

	// The user's own pane, made with raw tmux and carrying a legacy acquired
	// slot-1 record.
	usersPane := newPaneRef(tmuxExec(t, "split-window", "-d", "-t", self.target(), "-P", "-F", "#{pane_id}"))
	waitForClientPaneIdle(t, sl.b, usersPane)
	if err := sl.b.Claim(ctx, usersPane, ownerAcquired, slotDefault); err != nil {
		t.Fatalf("write the legacy acquired mark: %v", err)
	}
	beforeW, beforeH := paneSize(t, usersPane)

	tgt, err := sl.resolveHelper(ctx, 2, kindUnstated)
	if err != nil {
		t.Fatalf("resolve slot 2: %v", err)
	}
	if tgt.Slot != 2 {
		t.Errorf("slot 2 resolution reported slot %d", tgt.Slot)
	}
	two := tgt.Ref
	if two == usersPane || two == self {
		t.Fatalf("slot 2 resolved to %s, which is the user's pane or the agent's own", two.target())
	}

	if afterW, afterH := paneSize(t, usersPane); afterW != beforeW || afterH != beforeH {
		t.Errorf("the user's pane %s went from %dx%d to %dx%d when slot 2 was opened: it was "+
			"split in half to make room. A pane the user opened is never an anchor",
			usersPane.target(), beforeW, beforeH, afterW, afterH)
	}

	// With no agent-made slot 1 to split, slot 2 takes slot 1's place: beside the
	// agent's own pane, on its top row.
	selfLeft, selfTop := paneOrigin(t, self)
	twoLeft, twoTop := paneOrigin(t, two)
	if twoLeft <= selfLeft || twoTop != selfTop {
		t.Errorf("slot 2 landed at column %d row %d; with no agent-made slot 1 it belongs right of "+
			"the agent's own pane at column %d row %d", twoLeft, twoTop, selfLeft, selfTop)
	}
}

// TestNumberedSlotsAreIndependent is what remains of the isolation guarantee now
// that slot:"new" is gone. A caller that wants a pane nobody else will type into
// names a number nobody else is using — so the property that has to hold is that
// each number resolves to its own pane and carries that number back, rather than
// collapsing onto the default one.
//
// The registry round-trip at the end is the load-bearing part. A pane that came
// back for slot 3 but does not carry @mcp_slot=3 would be re-created on the very
// next call, and the caller's process would vanish with no error anywhere.
func TestNumberedSlotsAreIndependent(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()

	seen := map[paneRef]int{}
	for _, want := range []int{1, 2, 3} {
		tgt9, err := sl.resolveHelper(ctx, want, kindUnstated)
		if err != nil {
			t.Fatalf("resolve slot %d: %v", want, err)
		}
		pane, slot, created, _ := tgt9.Ref, tgt9.Slot, tgt9.Created, tgt9.Owner
		if slot != want {
			t.Errorf("resolve slot %d reported slot %d", want, slot)
		}
		if !created {
			t.Errorf("slot %d already existed in a fresh fixture", want)
		}
		if prev, dup := seen[pane]; dup {
			t.Fatalf("slot %d returned pane %s, already handed out for slot %d", want, pane.target(), prev)
		}
		seen[pane] = want

		if rec, found := recordFor(t, sl, self, pane); !found || rec.Slot != want {
			t.Errorf("pane %s does not carry slot %d back (found=%v rec=%+v)",
				pane.target(), want, found, rec)
		}
	}
}

// TestResolveHelperNeverReturnsSelf is Invariant R at its sharpest point.
//
// A server whose own pane was created by an outer agent's split-pane call
// inherits a pane carrying a valid witness and owner "agent" — and, if that
// outer agent used a slot, a slot marker too. Nested agents are ordinary: it is
// what a subagent launched into a split looks like. Without the self-exclusion
// clause the inner server finds itself in its own registry, calls that "the
// helper pane", and every send-keys after that types into the agent's own
// session. Nothing about that failure is visible from outside the process.
func TestResolveHelperNeverReturnsSelf(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()

	// The inherited claim: exactly what an outer agent's slot-1 pane looks like.
	if err := sl.b.Claim(ctx, self, ownerAgent, slotDefault); err != nil {
		t.Fatalf("mark self as a slot-1 pane: %v", err)
	}
	if rec, found := recordFor(t, sl, self, self); !found || rec.Slot != slotDefault {
		t.Fatalf("fixture is not exercising the case: self carries no slot-1 record (found=%v rec=%+v)", found, rec)
	}

	tgt10, err := sl.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("resolveHelper: %v", err)
	}
	pane, _, created, _ := tgt10.Ref, tgt10.Slot, tgt10.Created, tgt10.Owner
	if pane == self {
		t.Fatalf("resolveHelper returned the server's own pane %s — the agent would type into its own session",
			pane.target())
	}
	if !created {
		t.Error("with self excluded there was no candidate left, so the pane must be reported as created")
	}

	// The marker is left as it is. It is the outer agent's slot, and that agent
	// still lists, reuses and closes it; this session does not own it, so it
	// neither takes it nor erases it.
	rec, found := recordFor(t, sl, self, self)
	if !found || rec.Slot != slotDefault {
		t.Errorf("self now reads as %+v (found=%v); the outer agent's slot-1 marker must be left alone", rec, found)
	}
}

// TestSlotWitnessSurvivesSessionScopedLeak is the sibling of
// TestOwnershipSurvivesSessionScopedOptionLeak, for the option that is more
// dangerous.
//
// tmux user options inherit down the scope chain when interpolated in a
// pane-context format string, so a set-option that forgets -p lands at session
// scope and resolves for EVERY pane in the user's session. For @mcp_owner that
// used to mean every pane looked reusable. For @mcp_slot it is worse: every pane
// in the session would answer to slot 1, so the very next resolution would hand
// the agent one of the user's shells and call it the helper pane — and, unlike
// reuse, resolution's whole purpose is to be typed into.
//
// The witness is what makes that impossible: a record counts only when
// @mcp_pane equals the pane's own ID, and one option value can equal only one
// pane's ID.
func TestSlotWitnessSurvivesSessionScopedLeak(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	sl := newSlots(newTmuxBackend(newTmuxClient()))
	ctx := context.Background()

	name := uniqueSession(t)
	tmuxExec(t, "new-session", "-d", "-x", "200", "-y", "50", "-s", name)
	defer exec.Command("tmux", "kill-session", "-t", name).Run() //nolint:errcheck

	windowID := tmuxExec(t, "display-message", "-p", "-t", name, "#{window_id}")
	self := newPaneRef(tmuxExec(t, "display-message", "-p", "-t", name, "#{pane_id}"))
	tmuxExec(t, "split-window", "-d", "-t", windowID)
	tmuxExec(t, "split-window", "-d", "-t", windowID)
	t.Setenv("TMUX_PANE", self.target())

	// The slip: session scope, because -p was omitted. Both options leak, and
	// still no witness exists anywhere.
	tmuxExec(t, "set-option", "-t", name, paneOptOwner, ownerAgent)
	tmuxExec(t, "set-option", "-t", name, paneOptSlot, "1")

	leaked := tmuxExec(t, "list-panes", "-t", windowID, "-F", "#{"+paneOptSlot+"}")
	if got := strings.Count(leaked, "1"); got != 3 {
		t.Fatalf("fixture is not exercising the leak: %d of 3 panes see the session-scoped slot", got)
	}

	reg, err := sl.b.WindowRecords(ctx, self)
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	if len(reg) != 0 {
		t.Fatalf("a session-scoped @mcp_slot produced %d registry records; the witness must reject all of them", len(reg))
	}

	holder, found, err := sl.lookupSlot(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("lookupSlot: %v", err)
	}
	if found {
		t.Fatalf("slot 1 resolved to pane %s off a leaked option — that is one of the user's shells",
			holder.Record.Ref.target())
	}
}

// ---- Reclaim, and never adopt ----

// waitForClientPaneIdle polls the client directly, for the tests that have no
// MCP server to ask.
func waitForClientPaneIdle(t *testing.T, b Backend, pane paneRef) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if state, err := b.Foreground(context.Background(), pane); err == nil && paneIsReadyShell(state) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("pane %s did not settle at an idle shell prompt within 5s", pane.target())
}

// TestReadyPredicate pins what "ready to read input" means, from the facts a
// backend reports. The shell in the foreground is necessary and not enough: a
// shell sourcing its rc is in the foreground with its own pid and is not
// reading, and that is the state in which typed keys were thrown away.
func TestReadyPredicate(t *testing.T) {
	prompt := PaneState{PanePID: 10, ForegroundPID: 10, ForegroundCmd: "zsh", IsAlive: true,
		InputKnown: true, LineEditing: true}
	with := func(edit func(*PaneState)) *PaneState {
		s := prompt
		edit(&s)
		return &s
	}
	cases := []struct {
		name  string
		state *PaneState
		want  bool
	}{
		{"an idle prompt whose line editor is reading", &prompt, true},
		{"the same shell while its rc runs (canonical mode)", with(func(s *PaneState) { s.LineEditing = false }), false},
		{"typed bytes still queued", with(func(s *PaneState) { s.PendingInput = 17 }), false},
		{"the tty probe did not answer", with(func(s *PaneState) { s.InputKnown = false }), false},
		{"vim in the foreground (non-canonical, not the shell)", with(func(s *PaneState) {
			s.ForegroundPID, s.ForegroundCmd = 11, "vim"
		}), false},
		{"sleep in the foreground", with(func(s *PaneState) {
			s.ForegroundPID, s.ForegroundCmd, s.LineEditing = 12, "sleep", false
		}), false},
		{"a dead pane", with(func(s *PaneState) { s.IsAlive = false }), false},
		{"dash, which has no line editor, at its prompt", with(func(s *PaneState) {
			s.ForegroundCmd, s.LineEditing = "dash", false
		}), true},
		{"a login zsh", with(func(s *PaneState) { s.ForegroundCmd = "-zsh" }), true},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := paneIsReadyShell(tc.state); got != tc.want {
			t.Errorf("%s: paneIsReadyShell = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestIdleUnmarkedPaneIsNeverAdopted is the never-adopt rule at the policy
// layer, where adoption used to live.
//
// The user already has an idle shell open beside the agent. It carries no mark
// of ours, so it is the user's: resolution must open a new pane, and must leave
// the user's pane without a record. TestUnmarkedIdleUserShellIsNeverAdopted
// covers the same rule through the tool surface.
func TestIdleUnmarkedPaneIsNeverAdopted(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()

	usersPane := newPaneRef(tmuxExec(t, "split-window", "-d", "-t", self.target(), "-P", "-F", "#{pane_id}"))
	waitForClientPaneIdle(t, sl.b, usersPane)

	tgt, err := sl.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("resolveHelper: %v", err)
	}
	if tgt.Ref == usersPane {
		t.Fatalf("resolveHelper adopted the user's idle pane %s", usersPane.target())
	}
	if !tgt.Created || tgt.Owner != ownerAgent {
		t.Errorf("slot 1 came back created=%v owner=%q, want a new pane of ours", tgt.Created, tgt.Owner)
	}
	if rec, found := recordFor(t, sl, self, usersPane); found {
		t.Errorf("the user's pane was marked anyway: %+v", rec)
	}
}

// failingClaimOnce is a real Backend whose first Claim writes only the prefix a
// failed slot write leaves — witness and owner, no slot — and reports failure.
type failingClaimOnce struct {
	Backend
	failed bool
}

func (f *failingClaimOnce) Claim(ctx context.Context, p paneRef, owner string, slot int) error {
	if !f.failed {
		f.failed = true
		_ = f.Backend.Claim(ctx, p, owner, 0)
		return errors.New("injected: the slot write failed")
	}
	return f.Backend.Claim(ctx, p, owner, slot)
}

// failingSetSlot is a real Backend that cannot write a slot marker.
type failingSetSlot struct{ Backend }

func (failingSetSlot) SetSlot(context.Context, paneRef, int) error {
	return errors.New("injected: the slot write failed")
}

// TestFailedSlotWriteDoesNotStrandAPane covers the pane a create opens when
// its slot write fails.
//
// The pane exists and no slot points at it. Kept, it would be a dead end:
// reuse matches on the slot number, so every later request would open one more
// pane beside it. The create closes it and reports the failure, and the window
// does not grow.
//
// A pane of this session that lost its slot some other way is reclaimed by the
// next resolution. The last part is reclaim's own failure: a candidate whose
// slot write fails is skipped rather than handed back, because a pane returned
// without its slot would be found by nothing on the next call, and its record
// is left as it was.
func TestFailedSlotWriteDoesNotStrandAPane(t *testing.T) {
	_, self := slotFixture(t)
	ctx := context.Background()
	window := tmuxExec(t, "display-message", "-p", "-t", self.target(), "#{window_id}")
	real := newTmuxBackend(newTmuxClient())
	sl := newSlots(&failingClaimOnce{Backend: real})

	if _, err := sl.resolveHelper(ctx, slotDefault, kindUnstated); err == nil {
		t.Fatal("a create whose slot write failed reported success")
	}
	if got := len(panesInWindow(t, window)); got != 1 {
		t.Fatalf("the window holds %d panes after the failed create, want only the agent's", got)
	}

	first, err := sl.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil || !first.Created {
		t.Fatalf("second resolveHelper: %+v %v", first, err)
	}
	if err := real.SetSlot(ctx, first.Ref, 0); err != nil {
		t.Fatalf("unslot the helper: %v", err)
	}
	second, err := sl.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("third resolveHelper: %v", err)
	}
	if second.Ref != first.Ref {
		t.Errorf("the resolution opened %s instead of reclaiming this session's unslotted pane %s",
			second.Ref.target(), first.Ref.target())
	}
	if got := len(panesInWindow(t, window)); got != 2 {
		t.Errorf("the window holds %d panes, want 2 (the agent's and one helper)", got)
	}
	if rec, _ := recordFor(t, sl, self, first.Ref); rec.Slot != slotDefault {
		t.Errorf("the reclaimed pane carries slot %d, want %d", rec.Slot, slotDefault)
	}

	// Reclaim whose own slot write fails: the candidate is skipped.
	if err := real.SetSlot(ctx, first.Ref, 0); err != nil {
		t.Fatalf("unslot the helper again: %v", err)
	}
	broken := newSlots(failingSetSlot{Backend: real})
	third, err := broken.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("third resolveHelper: %v", err)
	}
	if third.Ref == first.Ref {
		t.Error("reclaim returned a pane whose slot write failed; no later call could find it")
	}
	if rec, found := recordFor(t, sl, self, first.Ref); !found || rec.Slot != 0 || rec.Owner != ownerAgent {
		t.Errorf("the skipped candidate's record changed: found=%v rec=%+v", found, rec)
	}
}

// TestReclaimRejectsPaneRunningCat is the idleness half of the reclaim
// predicate, on a pane that carries exactly the mark a reclaimable pane carries.
//
// A pane running `cat` is alive and looks calm, and on macOS it even reports
// waitingForInput=true. What distinguishes it is that the foreground process is
// not the shell. Reclaiming it would send the agent's command into cat's stdin,
// where it would be echoed and never run.
func TestReclaimRejectsPaneRunningCat(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()

	busy := newPaneRef(tmuxExec(t, "split-window", "-d", "-t", self.target(), "-P", "-F", "#{pane_id}"))
	waitForClientPaneIdle(t, sl.b, busy)
	if err := sl.b.Claim(ctx, busy, ownerAgent, 0); err != nil {
		t.Fatalf("mark the pane as an unslotted agent pane: %v", err)
	}
	tmuxExec(t, "send-keys", "-t", busy.target(), "cat", "Enter")

	deadline := time.Now().Add(5 * time.Second)
	for {
		state, err := sl.b.Foreground(ctx, busy)
		if err == nil && !paneIsIdleShell(state) {
			if paneIsReadyShell(state) {
				t.Fatal("a pane running cat reads as a ready shell")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane %s never picked up the cat process", busy.target())
		}
		time.Sleep(50 * time.Millisecond)
	}

	tgt, err := sl.resolveHelper(ctx, slotDefault, kindUnstated)
	if err != nil {
		t.Fatalf("resolveHelper: %v", err)
	}
	if tgt.Ref == busy {
		t.Fatalf("resolveHelper reclaimed the busy pane %s", busy.target())
	}
	if rec, _ := recordFor(t, sl, self, busy); rec.Slot != 0 {
		t.Errorf("the busy pane was given slot %d anyway", rec.Slot)
	}
}

// TestReclaimRejectsForeignUID is the uid guard at the level it actually lives.
//
// The case it defends against — a pane whose own process is another user's shell
// (`exec sudo -i`, an exec'd su, a namespace with a different uid) — cannot be
// built in a test without sudo. pid 1 is the same shape of fact: a live process
// owned by root, present on both platforms, needing no privileges to point at.
// If the guard would accept pid 1 it would type into a root shell.
func TestReclaimRejectsForeignUID(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root, so pid 1 is the same user and proves nothing")
	}
	if sameUIDAsAgent(&PaneState{PanePID: 1, ForegroundPID: 1, IsAlive: true}) {
		t.Error("sameUIDAsAgent accepted pid 1, which is root — the guard is not comparing uids")
	}
	if sameUIDAsAgent(nil) {
		t.Error("sameUIDAsAgent accepted a nil state; every failure to probe must be a no")
	}
	// The positive half, so the test cannot pass by the function always saying no.
	if !sameUIDAsAgent(&PaneState{PanePID: os.Getpid(), ForegroundPID: os.Getpid(), IsAlive: true}) {
		t.Error("sameUIDAsAgent rejected this very process, which is by definition the same user")
	}
}

// TestAcquiredDuplicatesAreLeftAlone is two of the USER's panes, both under a
// legacy acquired record for slot 1: the state a duplicate-slot race between
// two older servers leaves behind.
//
// An acquired record says nothing about which agent session wrote it, so it
// belongs to no session. No lookup finds it, no healing touches it, and both
// panes keep their marks and their label until the user closes them. Healing
// one of them would be acting on a pane this session never owned.
func TestAcquiredDuplicatesAreLeftAlone(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()

	first := newPaneRef(tmuxExec(t, "split-window", "-d", "-t", self.target(), "-P", "-F", "#{pane_id}"))
	second := newPaneRef(tmuxExec(t, "split-window", "-d", "-t", self.target(), "-P", "-F", "#{pane_id}"))
	waitForClientPaneIdle(t, sl.b, first)
	waitForClientPaneIdle(t, sl.b, second)
	for _, pane := range []paneRef{first, second} {
		if err := sl.b.Claim(ctx, pane, ownerAcquired, slotDefault); err != nil {
			t.Fatalf("mark %s as an acquired slot-1 pane: %v", pane.target(), err)
		}
		if err := sl.b.SetTitle(ctx, pane, helperTitle(slotDefault)); err != nil {
			t.Fatalf("title %s: %v", pane.target(), err)
		}
	}

	if holder, found, err := sl.lookupSlot(ctx, slotDefault, kindUnstated); err != nil || found {
		t.Fatalf("lookupSlot found %+v (found=%v, err=%v); an acquired record is no session's", holder, found, err)
	}
	for _, pane := range []paneRef{first, second} {
		if !paneExists(t, pane.target()) {
			t.Fatalf("%s is gone; a pane no session owns is never closed", pane.target())
		}
		for opt, want := range map[string]string{
			paneOptWitness: pane.target(), paneOptOwner: ownerAcquired, paneOptSlot: "1",
		} {
			if got := tmuxExec(t, "display-message", "-t", pane.target(), "-p", "#{"+opt+"}"); got != want {
				t.Errorf("%s on %s is %q, want %q left as it was", opt, pane.target(), got, want)
			}
		}
	}
}

// ---- Invariant S ----

// TestOnlyPolicyCodeKnowsOurOwnPane enforces the rule that keeps the bare
// send-keys({keys}) default safe, by parsing the package rather than by trusting
// review.
//
// The rule: knowing which pane this server runs in is permitted only where that
// pane is used as a split ANCHOR, or as something to EXCLUDE. It is never
// permitted where keystrokes are delivered. selfPane is an input to placement —
// the pane we split — and never an output of resolution — the pane we type into
// — and a pane produced by splitting is, by construction, not the pane that was
// split.
//
// Only a permitted SET is asserted, and nothing is required to be in it. The
// design (§5.3 step 1) reads the self pane at the top of resolveHelper, while
// the implementation reaches it wherever the answer is needed once per call;
// both are the same rule, and a rewrite that moved the call between them was
// previously RED for no reason anyone could defend. So every function named here
// is a place the spec already allows to ask the question, and which of them
// happens to ask it this month is an implementation detail, not a safety
// property.
//
// What may never appear here is a handler that types. A future send-keys that
// reaches for Backend.Self, or for os.Getenv("TMUX_PANE") directly to dodge this
// test, fails the build's test step — which is the only way a rule like this
// survives nine handlers and a year of edits, because the failure it prevents is
// invisible from outside the process: the agent's own transcript fills with its
// own keystrokes, and there is nothing left to read the diagnosis from.
//
// The one thing still required is that SOMETHING asks. A package where nothing
// resolves its own pane cannot be excluding it either, and this test would then
// be passing over a resolver that no longer knows what to leave out.
//
// # The second rule: who may run a command at all
//
// The same walk answers a wider question, because it is the same kind of
// question and the same parse. Only the adapter files may talk to a
// multiplexer, and os/exec is the only way to talk to one, so an import of
// os/exec anywhere else in the package is either a second multiplexer call site
// or the start of one.
//
// screenshot.go is the one exception and it is not a tmux exception: it runs
// headless Chrome to render a PNG, and `open`/`xdg-open` to show one. Those are
// not multiplexer access, which is why the permitted set below carries a reason
// per file rather than a bare list — a future entry has to justify itself in
// the same sentence.
//
// The rule matters more than a tidiness rule would, because the id policy must
// never see is a tmux id: a file that can run tmux can read one, and every leak
// this design guards against starts there.

// adapterFiles are the Backend implementations: the only files that run a
// multiplexer and the only files that may turn a handle back into an id.
var adapterFiles = map[string]bool{"backend_tmux.go": true, "backend_herdr.go": true}

// selfEnvVars are the variables that name this server's own pane, one per
// multiplexer. Reading either directly is asking which pane this server runs in.
var selfEnvVars = map[string]bool{`"TMUX_PANE"`: true, `"HERDR_PANE_ID"`: true}

// audit is what one walk of the package found. Every field is a question the
// test asks of the source rather than of a running server, because all four
// rules below are about code that does not exist yet: the handler somebody adds
// next year, not the ones here today.
type audit struct {
	selfCallers    map[string]string // function name → the reason it is permitted to ask, or ""
	execImporters  map[string]bool   // file → imports os/exec
	targetCallers  []string          // "file.function calls target()" — outside the adapter
	addToolCallers map[string]string // "file.function" → outside addAgenticTool

	sawSelfDecl   bool // Backend.Self is declared somewhere
	sawTargetCall bool // the adapter itself turns a handle back into an id
	sawAddTool    bool // addAgenticTool itself registers a tool
}

func newAudit() *audit {
	return &audit{
		selfCallers:    map[string]string{},
		execImporters:  map[string]bool{},
		addToolCallers: map[string]string{},
	}
}

// inspect walks one parsed file and records every violation-shaped fact in it.
//
// It takes the file NAME rather than reading it from the fset so the same
// function can be run over a source string that pretends to be an ordinary
// policy file — which is how the controls below prove the analyzer detects
// anything at all.
func (a *audit) inspect(name string, file *ast.File) {
	adapter := adapterFiles[name]

	for _, imp := range file.Imports {
		if imp.Path.Value == `"os/exec"` {
			a.execImporters[name] = true
		}
	}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fn.Name.Name == "Self" {
			a.sawSelfDecl = true
			continue // the accessor itself is where os.Getenv belongs
		}
		where := name + "." + fn.Name.Name
		ast.Inspect(fn, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			// newPaneRef is the constructor half of the same rule: it turns an id
			// INTO a handle, so a policy file that calls it has an id in hand.
			if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "newPaneRef" {
				if adapter {
					a.sawTargetCall = true
				} else {
					a.targetCallers = append(a.targetCallers, where+" calls newPaneRef")
				}
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Self":
				a.selfCallers[fn.Name.Name] = name
			case "target":
				if adapter {
					a.sawTargetCall = true
				} else {
					a.targetCallers = append(a.targetCallers, where+" calls target()")
				}
			case "AddTool":
				if fn.Name.Name == "addAgenticTool" {
					a.sawAddTool = true
				} else {
					a.addToolCallers[where] = "AddTool"
				}
			case "Getenv":
				// os.Getenv("TMUX_PANE") or os.Getenv("HERDR_PANE_ID") is the same
				// knowledge by another route, and reading it directly would bypass
				// both this test and the single accessor it protects.
				if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == "os" && len(call.Args) == 1 {
					if lit, ok := call.Args[0].(*ast.BasicLit); ok && selfEnvVars[lit.Value] {
						a.selfCallers[fn.Name.Name] = name
					}
				}
			}
			return true
		})
	}
}

// TestOnlyPolicyCodeKnowsOurOwnPane enforces the four rules that keep a pane id
// out of policy code and out of the model's context, by parsing the package
// rather than by trusting review.
//
// # Rule 1: who may ask which pane this server runs in
//
// Knowing that is permitted only where the pane is used as a split ANCHOR, or as
// something to EXCLUDE. It is never permitted where keystrokes are delivered.
// The self pane is an input to placement — the pane we split — and never an
// output of resolution — the pane we type into — and a pane produced by
// splitting is, by construction, not the pane that was split.
//
// Only a permitted SET is asserted, and nothing is required to be in it: every
// function named there is a place the design already allows to ask, and which of
// them happens to ask this month is an implementation detail. What may never
// appear is a handler that types. A future send-keys that reaches for
// Backend.Self, or for os.Getenv("TMUX_PANE") or os.Getenv("HERDR_PANE_ID")
// directly to dodge this test, fails
// the build's test step — which is the only way a rule like this survives a year
// of edits, because the failure it prevents is invisible from outside the
// process: the agent's own transcript fills with its own keystrokes, and there
// is nothing left to read the diagnosis from.
//
// # Rule 2: who may run a command at all
//
// Only the adapter files — backend_tmux.go and backend_herdr.go — may talk to a
// multiplexer, and os/exec is the only way to talk to one, so an import of
// os/exec anywhere else is either a second multiplexer call site or the start of
// one. screenshot.go is the one exception and it is not a multiplexer exception:
// it runs headless Chrome to render a PNG, and `open`/`xdg-open` to show one.
//
// # Rule 3: who may turn a handle back into an id
//
// paneRef.String() prints "<pane>", so an id cannot leak through a format verb —
// but that redaction is only as good as the rule that the real id is reachable
// from the adapters. target() and newPaneRef are that place, and this clause is
// what keeps it one: the ten call sites outside the adapter that existed before
// this contract all fed a PaneID field on a response type, and every one of them
// vanished when those fields did. A new one appearing is a new leak, and it
// would look perfectly ordinary in review.
//
// # Rule 4: every tool is registered through the rejection wrapper
//
// addAgenticTool wraps each handler in rejectIdArgs, and a tool registered with
// a direct s.AddTool would silently lose the check. close-pane is why that
// matters: it never resolves a slot, so an ignored paneId there does not type
// into the wrong pane — it defaults to slot 1 and KILLS it.
//
// # The controls
//
// Each rule is proven against a VIOLATING FIXTURE, parsed from a source string
// in this test. A presence check ("the permitted functions exist") proves only
// that declarations exist; running the analyzer over code that breaks all four
// rules proves it can see a violation at all. Without that, a walker reading the
// wrong AST node passes silently, which is the exact failure this test exists to
// prevent elsewhere.
func TestOnlyPolicyCodeKnowsOurOwnPane(t *testing.T) {
	permitted := map[string]string{
		"resolveHelperLocked": "resolution starts from the pane it must not return",
		"lookupSlot":          "the same, for the lookup close-pane and the reading tools perform",
		"closePanes":          "teardown, which must not close the pane the request arrived through",
		"listSlots":           "the registry read is scoped to the window this server's pane is in",
		"listPanes":           "the window listed is the one this server's pane is in, and that pane is labelled self",
		"borrowPane":          "the pane to lend must not be this server's own, which is refused by name",
		"detectionEnv":        "startup detection, which reads the claim in order to verify it and addresses no pane",
		"identifyAgentSession": "the agent session read once at startup; its pane is the stamp a beside slot " +
			"carries, never a pane anything is typed into",
	}

	permittedExecImporters := map[string]string{
		"backend_tmux.go":  "the tmux adapter; every tmux call in the package is here",
		"backend_herdr.go": "the herdr adapter; every herdr call in the package is here",
		"screenshot.go":    "headless Chrome and open/xdg-open, which are rendering, not multiplexer access",
	}

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob package files: %v", err)
	}
	fset := token.NewFileSet()
	got := newAudit()

	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		got.inspect(path, file)
	}

	// ---- Rule 1 ----
	if !got.sawSelfDecl {
		t.Fatal("Self is not declared in this package — the test is looking for the wrong symbol")
	}
	for name := range got.selfCallers {
		if _, ok := permitted[name]; !ok {
			t.Errorf("%s asks which pane this server runs in, and is not permitted to: "+
				"Backend.Self may be used only as a split anchor or as something to exclude, never "+
				"as a pane to deliver keystrokes to (permitted: %v)", name, permittedNames(permitted))
		}
	}
	if len(got.selfCallers) == 0 {
		t.Errorf("nothing in this package asks which pane this server runs in, so nothing can be "+
			"excluding it either — resolution has stopped knowing what not to hand back, and this "+
			"test is guarding an empty set (permitted callers: %v)", permittedNames(permitted))
	}

	// ---- Rule 2 ----
	for path := range got.execImporters {
		if _, ok := permittedExecImporters[path]; !ok {
			t.Errorf("%s imports os/exec, and only %v may: a file that can run a command can run "+
				"tmux, and a second tmux call site is how a raw pane id gets back into policy "+
				"code", path, permittedNames(permittedExecImporters))
		}
	}
	for adapter := range adapterFiles {
		if !got.execImporters[adapter] {
			t.Errorf("%s does not import os/exec, so it is not the file running its multiplexer any "+
				"more — whichever file now is, this test is no longer looking at it", adapter)
		}
	}

	// ---- Rule 3 ----
	for _, where := range got.targetCallers {
		t.Errorf("%s, outside the adapter files: the real pane id must be reachable from the "+
			"adapters only, or paneRef's redacting String() is a convention again and the next "+
			"response field reintroduces the leak this release removed", where)
	}
	if !got.sawTargetCall {
		t.Error("no adapter file turns a handle back into an id, so they are no longer the " +
			"adapters — this clause is watching the wrong files and would pass over a leak anywhere else")
	}

	// ---- Rule 4 ----
	for where := range got.addToolCallers {
		t.Errorf("%s registers a tool directly with s.AddTool: every tool must go through "+
			"addAgenticTool, which is where a request carrying paneId is refused. A tool registered "+
			"here silently accepts one — and on close-pane an ignored paneId defaults to slot 1 and "+
			"kills it", where)
	}
	if !got.sawAddTool {
		t.Error("addAgenticTool does not call s.AddTool, so it is not the registration path any " +
			"more and this clause is guarding nothing")
	}

	// ---- The controls: a fixture that breaks all four rules must be caught ----
	const violation = `package main

import "os/exec"

func typesIntoAPane(p paneRef, s *server) {
	_ = os.Getenv("TMUX_PANE")
	_ = exec.Command("tmux", "send-keys", "-t", p.target())
	s.AddTool(tool, handler)
	_ = newPaneRef("%3")
}

func readsHerdrPane() {
	_ = os.Getenv("HERDR_PANE_ID")
}
`
	fixture, err := parser.ParseFile(fset, "fixture.go", violation, 0)
	if err != nil {
		t.Fatalf("parse the violating fixture: %v", err)
	}
	control := newAudit()
	control.inspect("fixture.go", fixture)

	if _, ok := control.selfCallers["typesIntoAPane"]; !ok {
		t.Error("the analyzer did not see os.Getenv(\"TMUX_PANE\") in the fixture, so rule 1 is " +
			"being enforced by a walk that finds nothing")
	}
	if _, ok := control.selfCallers["readsHerdrPane"]; !ok {
		t.Error("the analyzer did not see os.Getenv(\"HERDR_PANE_ID\") in the fixture, so rule 1 " +
			"is blind to the herdr backend's own pane")
	}
	if !control.execImporters["fixture.go"] {
		t.Error("the analyzer did not see the os/exec import in the fixture, so rule 2 is " +
			"being enforced by a walk that finds nothing")
	}
	if len(control.targetCallers) != 2 {
		t.Errorf("the analyzer flagged %d of the fixture's 2 id conversions (%v); rule 3 is being "+
			"enforced by a walk that cannot see them", len(control.targetCallers), control.targetCallers)
	}
	if _, ok := control.addToolCallers["fixture.go.typesIntoAPane"]; !ok {
		t.Error("the analyzer did not see the direct s.AddTool call in the fixture, so rule 4 is " +
			"being enforced by a walk that finds nothing")
	}
}

// ---- Lock discipline ----

// withinDeadline runs work in its own goroutine and fails the test if it has not
// finished in time, rather than letting it hang.
//
// Everything below it exists to catch a deadlock, and a deadlock is not a failing
// test — it is a test that never returns. Left unbounded it holds the package's
// whole run until `go test` fires its own watchdog many minutes later, and what
// arrives then is a panic with a goroutine dump for every test in the binary,
// timed out as a suite rather than reported as one broken invariant. The budget
// is clipped to whatever the run's own -timeout leaves so the failure is always
// ours, with a message that says which phase stopped.
//
// work must not call t.Fatal: it runs off the test goroutine, where Fatal stops
// only that goroutine and leaves the test to pass. Everything below therefore
// collects its results over channels and asserts them here, after the wait.
func withinDeadline(t *testing.T, phase string, budget time.Duration, work func()) {
	t.Helper()
	if deadline, ok := t.Deadline(); ok {
		if left := time.Until(deadline) - 5*time.Second; left < budget {
			budget = left
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		work()
	}()
	select {
	case <-done:
	case <-time.After(budget):
		t.Fatalf("%s did not finish within %s — slot resolution is deadlocked. slotMu is a "+
			"sync.Mutex and is not reentrant, so a second Lock() anywhere under a lock hold "+
			"parks the caller forever: in production that is a tool call that never returns, "+
			"an mcp-go worker gone from the pool of five, and no error anywhere", phase, budget)
	}
}

// TestConcurrentSlotResolutionNeitherDuplicatesNorHangs is the lock, tested
// through what a user would see rather than through the shape of the code.
//
// Two failures share one cause and neither announces itself. mcp-go's stdio
// server dispatches tool calls onto a worker pool (5 by default,
// server/stdio.go), so "resolve slot 1" can genuinely run twice at once: without
// the mutex both calls find the slot empty and both create a pane, and the user
// watches two identical empty splits appear beside the agent. With a mutex taken
// twice on one path — a ...Locked helper that reaches for the lock-taking
// resolveHelper, an extracted lock holder that forgets it is already inside one —
// the call parks forever instead, which reads to the agent as a request that
// never came back.
//
// The teardown goroutine is here because teardown is the path where the second
// lock is easiest to reintroduce: closePanes takes slotMu once and then calls a
// chain of ...Locked helpers whose names are the only thing marking them, and
// both halves look correct alone — a resolver that locks is right, and a teardown
// that locks is right.
//
// This deliberately asserts the RULE and not the mechanism. Its predecessor
// parsed the package for `slotMu.Lock` and followed calls by function name, which
// could see neither `fn := t.resolveHelper; fn(ctx, slot)` — the exact shape of
// the deadlock it existed to prevent — nor any correct refactor: a withSlotLock
// helper, singleflight, a serialised worker pool would each have failed it while
// changing nothing a caller could observe. Run this under -race.
func TestConcurrentSlotResolutionNeitherDuplicatesNorHangs(t *testing.T) {
	sl, self := slotFixture(t)
	ctx := context.Background()
	window := tmuxExec(t, "display-message", "-p", "-t", self.target(), "#{window_id}")

	type resolution struct {
		asked, got int
		pane       paneRef
		created    bool
		err        error
	}

	// Phase 1: the same slot from several callers at once, and three slots at
	// once, with no teardown in the way — so "one pane per slot" is a fact about
	// the resolver rather than a race with something destroying panes.
	const callersPerSlot = 4
	slots := []int{1, 2, 3}

	first := make(chan resolution, len(slots)*callersPerSlot)
	var wg sync.WaitGroup
	release := make(chan struct{})
	for _, slot := range slots {
		for i := 0; i < callersPerSlot; i++ {
			wg.Add(1)
			go func(slot int) {
				defer wg.Done()
				<-release // so they arrive together rather than in start order
				tgt14, err := sl.resolveHelper(ctx, slot, kindUnstated)
				pane, got, created, _ := tgt14.Ref, tgt14.Slot, tgt14.Created, tgt14.Owner
				first <- resolution{asked: slot, got: got, pane: pane, created: created, err: err}
			}(slot)
		}
	}
	withinDeadline(t, "concurrent resolution", 90*time.Second, func() {
		close(release)
		wg.Wait()
	})
	close(first)

	panesFor := map[int]map[paneRef]bool{}
	createdFor := map[int]int{}
	for r := range first {
		if r.err != nil {
			// Reported rather than fatal, so the accounting below still runs: an
			// unsynchronised resolver fails several ways at once — duplicate panes
			// AND, once the window is full of them, splits that have nowhere to go —
			// and seeing both is what identifies the cause.
			t.Errorf("concurrent resolveHelper(%d): %v", r.asked, r.err)
			continue
		}
		if r.got != r.asked {
			t.Errorf("a caller asking for slot %d was answered for slot %d", r.asked, r.got)
		}
		if r.pane == self {
			t.Fatalf("slot %d resolved to the server's own pane %s under concurrency",
				r.asked, r.pane.target())
		}
		if panesFor[r.asked] == nil {
			panesFor[r.asked] = map[paneRef]bool{}
		}
		panesFor[r.asked][r.pane] = true
		if r.created {
			createdFor[r.asked]++
		}
	}

	seen := map[paneRef]int{}
	for _, slot := range slots {
		if n := len(panesFor[slot]); n != 1 {
			t.Errorf("%d callers of slot %d were handed %d different panes (%v); a slot is the "+
				"promise that a process started there is still there next time, and %d concurrent "+
				"callers must land in ONE pane", callersPerSlot, slot, n, panesFor[slot], callersPerSlot)
		}
		if createdFor[slot] != 1 {
			t.Errorf("slot %d reported created=true %d times; exactly one caller may create the "+
				"pane, and every other must be told it is reusing one — created is the signal that "+
				"the process left there is gone", slot, createdFor[slot])
		}
		for pane := range panesFor[slot] {
			if other, dup := seen[pane]; dup {
				t.Errorf("slot %d and slot %d both resolved to pane %s", other, slot, pane.target())
			}
			seen[pane] = slot
		}
	}

	// The window itself is the user-visible half: one pane per slot plus the
	// agent's own, and nothing extra. A resolver that created a pane it then threw
	// away would satisfy every assertion above and still leave the user tidying up.
	if got := len(strings.Split(tmuxExec(t, "list-panes", "-t", window, "-F", "#{pane_id}"), "\n")); got != len(slots)+1 {
		t.Errorf("the window holds %d panes after %d concurrent resolutions of %d slots, want %d "+
			"(the agent's own pane plus one per slot) — the extras are duplicate splits nobody asked for",
			got, len(slots)*callersPerSlot, len(slots), len(slots)+1)
	}

	// Phase 2: teardown concurrent with resolution, which is the ordering the lock
	// was moved into closePanes for. Nothing here can assert which pane wins — a
	// resolver that runs after the sweep correctly creates a new one — so what is
	// asserted is that every call RETURNS, that none of them is handed the agent's
	// own pane, and that the registry is left coherent rather than with two live
	// panes answering to one slot.
	closeErr := make(chan error, 1)
	second := make(chan resolution, 8)
	var wg2 sync.WaitGroup
	release2 := make(chan struct{})
	wg2.Add(1)
	go func() {
		defer wg2.Done()
		<-release2
		_, err := sl.closePanes(ctx, closeSelector{All: true})
		closeErr <- err
	}()
	for _, slot := range []int{1, 2} {
		for i := 0; i < 4; i++ {
			wg2.Add(1)
			go func(slot int) {
				defer wg2.Done()
				<-release2
				tgt15, err := sl.resolveHelper(ctx, slot, kindUnstated)
				pane, got, created, _ := tgt15.Ref, tgt15.Slot, tgt15.Created, tgt15.Owner
				second <- resolution{asked: slot, got: got, pane: pane, created: created, err: err}
			}(slot)
		}
	}
	withinDeadline(t, "teardown racing resolution", 90*time.Second, func() {
		close(release2)
		wg2.Wait()
	})
	close(second)
	close(closeErr)

	if err := <-closeErr; err != nil {
		t.Errorf("close-pane({slot:\"all\"}) concurrent with resolution: %v", err)
	}
	for r := range second {
		if r.err != nil {
			t.Errorf("resolveHelper(%d) concurrent with teardown: %v", r.asked, r.err)
		}
		if r.pane == self {
			t.Fatalf("slot %d resolved to the server's own pane %s while teardown ran",
				r.asked, r.pane.target())
		}
	}

	reg, err := sl.b.WindowRecords(ctx, self)
	if err != nil {
		t.Fatalf("read the registry back: %v", err)
	}
	holders := map[int][]string{}
	for _, rec := range reg {
		if rec.Slot == 0 || rec.Dead {
			continue
		}
		holders[rec.Slot] = append(holders[rec.Slot], rec.Ref.target())
		if rec.Ref == self {
			t.Errorf("the agent's own pane %s came out of the storm carrying slot %d",
				self.target(), rec.Slot)
		}
	}
	for slot, panes := range holders {
		if len(panes) > 1 {
			t.Errorf("slot %d is claimed by %v after teardown raced resolution; the next call would "+
				"heal one of them away, which means one caller's process is about to become "+
				"unreachable", slot, panes)
		}
	}
}

func permittedNames(permitted map[string]string) []string {
	names := make([]string, 0, len(permitted))
	for name := range permitted {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
