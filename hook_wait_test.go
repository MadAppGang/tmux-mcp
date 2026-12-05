package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// wantHookMissingNote is the note a command carries when it ran through the
// wrapper because the slot's shell hook never installed.
const wantHookMissingNote = "the slot's shell hook is not installed, so the command ran inside a wrapper the pane shows; " +
	"check that the shell's startup files do not replace the prompt hook"

// wantEditorOffNote is the note a command carries when it ran through the wrapper
// because the slot's shell reads its prompt with the line editor switched off.
const wantEditorOffNote = "the slot's shell is reading input with its line editor off, or with a read waiting, " +
	"so the command ran inside a wrapper the pane shows; " +
	"switch the line editor back on to have commands typed as they are"

// inputDoctor wraps a real backend and, once armed, doctors the input state
// of the samples taken right after the readiness gate has passed.
//
// The gate passes on two consecutive samples at the line editor taken while
// waiting for the shell to be ready. From the sample after those two, the
// doctor rewrites the next samples of the pane with mutate: count of them,
// or every one when count is negative, and only within window of the first
// doctored sample when window is set. Every other sample passes through.
type inputDoctor struct {
	Backend

	mu       sync.Mutex
	pane     paneRef
	armed    bool
	streak   int
	firing   bool
	since    time.Time
	left     int
	window   time.Duration
	mutate   func(*PaneState)
	doctored int
}

// arm sets the doctor on pane for the next exec call.
func (d *inputDoctor) arm(pane paneRef, count int, window time.Duration, mutate func(*PaneState)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pane, d.armed, d.streak, d.firing = pane, true, 0, false
	d.left, d.window, d.mutate, d.doctored = count, window, mutate, 0
}

// doctoredCount is how many samples the doctor has rewritten since arm.
func (d *inputDoctor) doctoredCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.doctored
}

// inReadinessGate reports whether the current call came from the wait for
// the shell to become ready.
func inReadinessGate() bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".(*slots).waitForShellReady") {
			return true
		}
		if !more {
			return false
		}
	}
}

// atLineEditor reports whether a sample shows the pane's own shell at its
// line editor with nothing queued.
func atLineEditor(st *PaneState) bool {
	return st != nil && st.IsAlive && st.PanePID > 0 && st.ForegroundPID == st.PanePID &&
		st.InputKnown && st.LineEditing && st.PendingInput == 0
}

func (d *inputDoctor) Foreground(ctx context.Context, p paneRef) (*PaneState, error) {
	st, err := d.Backend.Foreground(ctx, p)
	if err != nil || st == nil {
		return st, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.armed || p != d.pane {
		return st, err
	}
	if !d.firing {
		if inReadinessGate() && atLineEditor(st) {
			d.streak++
			if d.streak >= readyStreak {
				d.firing = true
			}
		} else {
			d.streak = 0
		}
		return st, err
	}
	if d.left == 0 {
		return st, err
	}
	now := time.Now()
	if d.since.IsZero() || d.doctored == 0 {
		d.since = now
	}
	if d.window > 0 && now.Sub(d.since) > d.window {
		return st, err
	}
	if d.left > 0 {
		d.left--
	}
	d.doctored++
	doctored := *st
	d.mutate(&doctored)
	return &doctored, err
}

// transientKinds are the input states a single sample can show right after
// the shell reached its line editor.
var transientKinds = []struct {
	name   string
	mutate func(*PaneState)
}{
	{"input queued", func(s *PaneState) { s.PendingInput = 3 }},
	{"input unknown", func(s *PaneState) { s.InputKnown, s.LineEditing = false, false }},
	{"not line editing", func(s *PaneState) { s.LineEditing = false }},
}

// canonicalSample is a sample of the shell reading its prompt in canonical
// mode, as it does with its line editor switched off.
func canonicalSample(s *PaneState) {
	s.InputKnown, s.LineEditing, s.ReadingTTY, s.PendingInput = true, false, true, 0
}

// hookedSlot opens slot 1 in a fresh session with a doctor in front of the
// backend, and waits until the slot's shell hook has installed itself. It
// returns the slots, the doctor, the slot's pane, its hook slot and its
// shell's pid.
func hookedSlot(t *testing.T) (*slots, *inputDoctor, paneRef, *hookSlot, int) {
	t.Helper()
	if testing.Short() {
		t.Skip("requires tmux")
	}
	name := uniqueSession(t)
	tmuxExec(t, "new-session", "-d", "-x", "200", "-y", "50", "-s", name)
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", name).Run() })
	t.Setenv("TMUX_PANE", tmuxExec(t, "display-message", "-p", "-t", name, "#{pane_id}"))

	doc := &inputDoctor{Backend: newTmuxBackend(newTmuxClient())}
	sl := newSlots(doc)
	ctx := context.Background()
	tgt, err := sl.resolveHelper(ctx, 1, kindUnstated)
	if err != nil {
		t.Fatalf("open slot 1: %v", err)
	}
	hs := sl.integ.slotFor(tgt.Ref)
	if hs == nil {
		t.Skip("the slot was spawned without shell integration")
	}
	var pid int
	deadline := time.Now().Add(10 * time.Second)
	for {
		if st, err := doc.Backend.Foreground(ctx, tgt.Ref); err == nil && st != nil && st.PanePID > 0 {
			pid = st.PanePID
			if _, err := os.Stat(hs.readyPath(pid)); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot's shell hook never installed (shell %q)", hs.shell)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return sl, doc, tgt.Ref, hs, pid
}

// paneText is the slot's screen and its scrollback.
func paneText(t *testing.T, sl *slots, pane paneRef) string {
	t.Helper()
	text, err := sl.b.Capture(context.Background(), pane, 200, false)
	if err != nil {
		t.Fatalf("capture the slot: %v", err)
	}
	return text
}

// expectBare checks a command ran typed as it is: the output and exit code
// are its own and the pane shows no wrapper.
func expectBare(t *testing.T, sl *slots, pane paneRef, out *execOutcome, err error, want string) {
	t.Helper()
	if err != nil {
		t.Fatalf("the command failed: %v\npane:\n%s", err, paneText(t, sl, pane))
	}
	if strings.TrimSpace(out.Output) != want || out.ExitCode != 0 {
		t.Errorf("the command returned %q, exit %d; want %q, exit 0", out.Output, out.ExitCode, want)
	}
	if screen := paneText(t, sl, pane); strings.Contains(screen, "tmux-mcp-") {
		t.Errorf("the pane shows the wrapper, not the bare command:\n%s", screen)
	}
}

// expectWrapped checks a command ran inside the wrapper and worked, and that
// its notes carry note.
func expectWrapped(t *testing.T, sl *slots, pane paneRef, out *execOutcome, err error, want, note string) {
	t.Helper()
	if err != nil {
		t.Fatalf("the command failed: %v\npane:\n%s", err, paneText(t, sl, pane))
	}
	if strings.TrimSpace(out.Output) != want || out.ExitCode != 0 {
		t.Errorf("the command returned %q, exit %d; want %q, exit 0", out.Output, out.ExitCode, want)
	}
	if screen := paneText(t, sl, pane); !strings.Contains(screen, "tmux-mcp-") {
		t.Errorf("the pane does not show the wrapper:\n%s", screen)
	}
	if !slices.Contains(out.Notes, note) {
		t.Errorf("the notes are %q; want them to include %q", out.Notes, note)
	}
}

// TestHookedSlotWaitsOutATransientInputSample runs a command in a hooked slot
// whose input state reads wrong for one to three samples right after the
// shell reached its line editor. The call waits those samples out and types
// the command bare, and the hook reports it.
func TestHookedSlotWaitsOutATransientInputSample(t *testing.T) {
	for _, kind := range transientKinds {
		for n := 1; n <= 3; n++ {
			t.Run(kind.name+"/"+string(rune('0'+n)), func(t *testing.T) {
				sl, doc, pane, _, _ := hookedSlot(t)
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				doc.arm(pane, n, 0, kind.mutate)
				out, err := sl.execInPane(ctx, pane, "echo transient-ok")
				if doc.doctoredCount() == 0 {
					t.Fatal("no sample after the readiness gate was doctored")
				}
				expectBare(t, sl, pane, out, err, "transient-ok")
			})
		}
	}
}

// TestHookedSlotTypesNothingWhenInputNeverSettles runs a command in a hooked
// slot whose input state reads wrong from the moment the shell reached its
// line editor until the call's deadline. The call fails as not ready and
// types nothing. A probe that never answers is given a deadline shorter than
// opaqueBudget, past which the wrapper is used instead.
func TestHookedSlotTypesNothingWhenInputNeverSettles(t *testing.T) {
	for _, kind := range transientKinds {
		t.Run(kind.name, func(t *testing.T) {
			sl, doc, pane, _, _ := hookedSlot(t)
			deadline := 4 * time.Second
			if kind.name == "input unknown" {
				deadline = 2 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			doc.arm(pane, -1, 0, kind.mutate)
			_, err := sl.execInPane(ctx, pane, "echo never-settles")
			if !errors.Is(err, errShellNotReady) {
				t.Errorf("the call returned %v; want an error wrapping %q", err, errShellNotReady)
			}
			screen := paneText(t, sl, pane)
			if strings.Contains(screen, "never-settles") || strings.Contains(screen, "tmux-mcp-") {
				t.Errorf("the pane shows a typed command:\n%s", screen)
			}
		})
	}
}

// TestProbeThatNeverAnswersTakesTheWrapper runs a command in a hooked slot
// whose tty probe does not answer on any sample after the readiness gate. Past
// opaqueBudget the command runs inside the wrapper, as it does in a slot
// without the hook, and the result carries no note.
func TestProbeThatNeverAnswersTakesTheWrapper(t *testing.T) {
	sl, doc, pane, _, _ := hookedSlot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	doc.arm(pane, -1, 0, func(s *PaneState) { s.InputKnown, s.LineEditing = false, false })
	out, err := sl.execInPane(ctx, pane, "echo opaque-ok")
	if err != nil {
		t.Fatalf("the command failed: %v\npane:\n%s", err, paneText(t, sl, pane))
	}
	if strings.TrimSpace(out.Output) != "opaque-ok" || out.ExitCode != 0 {
		t.Errorf("the command returned %q, exit %d; want \"opaque-ok\", exit 0", out.Output, out.ExitCode)
	}
	if screen := paneText(t, sl, pane); !strings.Contains(screen, "tmux-mcp-") {
		t.Errorf("the pane does not show the wrapper:\n%s", screen)
	}
	if len(out.Notes) != 0 {
		t.Errorf("the notes are %q; want none", out.Notes)
	}
}

// TestHookNotInstalledTakesTheWrapperWithANote runs a command in a slot whose
// shell hook did not install. The command runs inside the wrapper, and the
// result says why.
func TestHookNotInstalledTakesTheWrapperWithANote(t *testing.T) {
	sl, _, pane, hs, pid := hookedSlot(t)
	hs.forgetReady(pid)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := sl.execInPane(ctx, pane, "echo unhooked-ok")
	expectWrapped(t, sl, pane, out, err, "unhooked-ok", wantHookMissingNote)
}

// TestCommandThatCannotBeTypedBareTakesTheWrapper runs a command of two lines
// in a hooked slot. It cannot be typed as it is, so it runs inside the
// wrapper and works.
func TestCommandThatCannotBeTypedBareTakesTheWrapper(t *testing.T) {
	sl, _, pane, _, _ := hookedSlot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := sl.execInPane(ctx, pane, "echo a\necho b")
	if err != nil {
		t.Fatalf("the command failed: %v", err)
	}
	if strings.TrimSpace(out.Output) != "a\nb" || out.ExitCode != 0 {
		t.Errorf("the command returned %q, exit %d; want \"a\\nb\", exit 0", out.Output, out.ExitCode)
	}
	if screen := paneText(t, sl, pane); !strings.Contains(screen, "tmux-mcp-") {
		t.Errorf("the pane does not show the wrapper:\n%s", screen)
	}
}

// TestCanonicalFlipThatRecoversTypesBare runs a command in a hooked slot whose
// shell reads as canonical for a moment right after it reached its line
// editor, and back at the editor well inside the settle window. The command
// is typed bare.
func TestCanonicalFlipThatRecoversTypesBare(t *testing.T) {
	sl, doc, pane, _, _ := hookedSlot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	doc.arm(pane, -1, 60*time.Millisecond, canonicalSample)
	out, err := sl.execInPane(ctx, pane, "echo flip-ok")
	if doc.doctoredCount() == 0 {
		t.Fatal("no sample after the readiness gate was doctored")
	}
	expectBare(t, sl, pane, out, err, "flip-ok")
}

// TestShellWithItsEditorOffTakesTheWrapperWithANote runs a command in a hooked
// slot whose shell reads canonical on every sample after the readiness gate.
// The command runs inside the wrapper, and the result says why.
func TestShellWithItsEditorOffTakesTheWrapperWithANote(t *testing.T) {
	sl, doc, pane, _, _ := hookedSlot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	doc.arm(pane, -1, 0, canonicalSample)
	out, err := sl.execInPane(ctx, pane, "echo editor-off-ok")
	expectWrapped(t, sl, pane, out, err, "editor-off-ok", wantEditorOffNote)
}

// TestStartedCommandTypesNothingWhenInputNeverSettles starts a command in the
// background in a hooked slot whose input state reads wrong from the moment
// the shell reached its line editor until the call's deadline. The start
// fails as not ready and types nothing, neither the command nor the wrapper.
//
// Starting a command does not wait for the shell itself, so the test waits
// first: the doctor fires only after that wait has seen the line editor.
func TestStartedCommandTypesNothingWhenInputNeverSettles(t *testing.T) {
	for _, kind := range transientKinds {
		t.Run(kind.name, func(t *testing.T) {
			sl, doc, pane, _, _ := hookedSlot(t)
			// Shorter than opaqueBudget, past which a probe that never
			// answers takes the wrapper instead.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			doc.arm(pane, -1, 0, kind.mutate)
			if err := sl.waitForShellReady(ctx, pane, shellReadyTimeout); err != nil {
				t.Fatalf("the shell never became ready: %v", err)
			}
			_, _, err := sl.startCommand(ctx, paneTarget{Ref: pane, Slot: 1}, "echo never-started")
			if !errors.Is(err, errShellNotReady) {
				t.Errorf("the start returned %v; want an error wrapping %q", err, errShellNotReady)
			}
			if doc.doctoredCount() == 0 {
				t.Fatal("no sample after the readiness gate was doctored")
			}
			screen := paneText(t, sl, pane)
			if strings.Contains(screen, "never-started") || strings.Contains(screen, "tmux-mcp-") {
				t.Errorf("the pane shows a typed command:\n%s", screen)
			}
		})
	}
}
