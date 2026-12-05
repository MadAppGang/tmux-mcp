package main

import (
	"context"
	"fmt"
	"time"
)

// hookedReadTimeout bounds a read of the pane made after the caller's context
// has ended, for the output of a command that timed out.
const hookedReadTimeout = 2 * time.Second

// hookRoute is the path hookable chooses for a command.
type hookRoute int

const (
	// routeTypedBare: the command is typed as it is and the hook reports it.
	routeTypedBare hookRoute = iota
	// routeNotHooked: the pane was not spawned with the hook, or its own shell
	// is not the one in front.
	routeNotHooked
	// routeNotBare: the command is not one line that parses, so it cannot be
	// typed as it is.
	routeNotBare
	// routeHookMissing: the shell's hook never installed itself.
	routeHookMissing
	// routeEditorOff: the shell reads input in canonical mode, with its line
	// editor off or a `read` waiting.
	routeEditorOff
)

// canonicalSettle is how long every sample of a shell must show a canonical
// prompt read before its line editor counts as switched off. A shell at its
// editor can read as canonical for a moment while it redraws, so one sample
// is not enough.
const canonicalSettle = 150 * time.Millisecond

// hookable chooses how a command goes into a pane: typed as it is, with the
// prompt hook reporting its end, or through the wrapper.
//
// A command is typed as it is when the pane was spawned with the hook, its own
// shell is at its line editor with nothing queued, the hook of that very shell
// has installed itself, and the command is one line that parses. A pane
// spawned without the hook, or with another program or shell in front, gets
// routeNotHooked.
//
// The input state is sampled again and again until it settles, inside the
// call's deadline: right after a prompt is drawn a sample can show bytes
// still queued, a probe that did not answer, or a moment out of the editor.
// Three cases keep the wrapper: a hook that is not installed
// (routeHookMissing), a shell reading in canonical mode (routeEditorOff, see
// below), and a command that cannot be typed bare (routeNotBare). A probe
// that answers on no sample for opaqueBudget says nothing about the input
// either way, so the pane takes the path of a slot without the hook
// (routeNotHooked); one sample that answers starts that count again. A state
// that has not settled when the deadline comes fails with errShellNotReady,
// and nothing is typed.
//
// A canonical read never counts as the line editor, so a command is never
// typed bare into one. A shell that reads in canonical mode on every sample
// for canonicalSettle, or that was started without its editor, gets
// routeEditorOff: the wrapper, which a shell with its editor off runs as its
// next line. A shell waiting in a canonical `read` looks the same from
// outside, and its read takes the wrapper as input, which is why the note for
// this route names both. A canonical read shorter than canonicalSettle is a
// shell redrawing on its way back to the editor, and is sampled again.
func (s *slots) hookable(ctx context.Context, pane paneRef, command string) (*hookSlot, int, hookRoute, error) {
	hs := s.integ.slotFor(pane)
	if hs == nil {
		return nil, 0, routeNotHooked, nil
	}
	if !typedBareSafe(command) {
		return nil, 0, routeNotBare, nil
	}
	var canonicalSince, opaqueSince time.Time
	for {
		state, err := s.b.Foreground(ctx, pane)
		if err != nil && ctx.Err() != nil {
			// The deadline, not the pane, ended the sample.
			return nil, 0, routeNotHooked, errShellNotReady
		}
		if err != nil || state == nil || !state.IsAlive || state.PanePID <= 0 ||
			state.ForegroundPID != state.PanePID {
			return nil, 0, routeNotHooked, nil
		}
		if state.InputKnown && state.LineEditing && state.PendingInput == 0 {
			if !hs.awaitReady(ctx, state.PanePID) {
				if ctx.Err() != nil {
					return nil, 0, routeNotHooked, errShellNotReady
				}
				return nil, 0, routeHookMissing, nil
			}
			if !syntaxOK(ctx, hs, command) {
				if ctx.Err() != nil {
					return nil, 0, routeNotHooked, errShellNotReady
				}
				return nil, 0, routeNotBare, nil
			}
			return hs, state.PanePID, routeTypedBare, nil
		}
		if state.InputKnown {
			opaqueSince = time.Time{}
		} else if opaqueSince.IsZero() {
			opaqueSince = time.Now()
		} else if time.Since(opaqueSince) >= opaqueBudget {
			return nil, 0, routeNotHooked, nil
		}
		canonical := state.InputKnown && !state.LineEditing && state.PendingInput == 0 &&
			(state.ReadingTTY || state.EditorOff)
		switch {
		case canonical && state.EditorOff:
			return nil, 0, routeEditorOff, nil
		case canonical:
			if canonicalSince.IsZero() {
				canonicalSince = time.Now()
			} else if time.Since(canonicalSince) >= canonicalSettle {
				return nil, 0, routeEditorOff, nil
			}
		default:
			canonicalSince = time.Time{}
		}
		if !sleepCtx(ctx, execPollInterval) {
			return nil, 0, routeNotHooked, errShellNotReady
		}
	}
}

// execHooked types the command as it is and waits for the prompt hook to
// report it.
//
// Before typing, it reads the bottom of the pane: that read is what
// locateCommand finds the command line by afterwards. Then it arms a fresh
// token and types the command. The hook writes the command's status under
// that token, after a snapshot of the pane, before the next prompt is drawn.
//
// While it waits, a shell that is not at its line editor is running the
// command. A shell back at its editor with no status is one of three things:
// a command that never started (Enter did not submit it), a line the shell
// took as incomplete, or a hook that did not run. The first is reported as
// not started and is not typed again; the second is interrupted with C-c,
// which ends only that incomplete line, and reported as not started; the
// third returns what the pane shows, with the status unknown, and the pane
// takes the wrapper path from then on.
func (s *slots) execHooked(ctx context.Context, pane paneRef, hs *hookSlot, pid int, command string) (*execOutcome, error) {
	before, err := s.b.BottomLines(ctx, pane)
	if err != nil {
		return nil, fmt.Errorf("read the pane: %w", err)
	}
	// A mark that cannot be read leaves the lost rows uncounted.
	mark, _ := s.b.HistoryMark(ctx, pane)
	lost := func(o *execOutcome) *execOutcome { return s.noteLostOutput(ctx, pane, mark, o) }
	token, err := newToken()
	if err != nil {
		return nil, fmt.Errorf("arm the command: %w", err)
	}
	if err := hs.arm(token, true); err != nil {
		return nil, fmt.Errorf("arm the command: %w", err)
	}
	// The hook writes a status under the token only at the prompt after an
	// accepted line, so a status is proof the line was submitted.
	reported := func() bool { _, st := hs.readDone(token); return st != donePending }
	sub, err := s.sendValidatedOr(ctx, pane, command, true, true, reported)
	if err != nil {
		hs.disarm()
		return nil, fmt.Errorf("send command: %w", err)
	}
	started := sub == submitConfirmed

	startBy := time.Now().Add(execStartTimeout)
	var editingSince time.Time
	for {
		if ctx.Err() != nil {
			return lost(s.hookedTimedOut(ctx, pane, before.Lines, command)), nil
		}
		switch code, st := hs.readDone(token); st {
		case doneWritten:
			hs.disarm()
			return lost(s.hookedFinished(ctx, pane, hs, before.Lines, command, code)), nil
		case doneExited:
			return hookedShellExited(hs, before.Lines, command, token), nil
		case doneUnreadable:
			hs.disarm()
			outcome := lost(s.hookedFinished(ctx, pane, hs, before.Lines, command, -1))
			outcome.StatusUnreadable = true
			return outcome, nil
		}
		state, err := s.b.Foreground(ctx, pane)
		if shellGone(state, err) {
			return hookedShellExited(hs, before.Lines, command, token), nil
		}
		editing := err == nil && state != nil && state.ForegroundPID == state.PanePID &&
			state.InputKnown && state.LineEditing && state.PendingInput == 0
		if !editing {
			editingSince = time.Time{}
			if err == nil && state != nil && (state.ForegroundPID != state.PanePID ||
				(state.InputKnown && !state.LineEditing)) {
				started = true
			}
		} else {
			if editingSince.IsZero() {
				editingSince = time.Now()
			}
			waited := time.Since(editingSince)
			if started && waited >= exitStatusGrace {
				return s.hookedNoStatus(ctx, pane, hs, pid, before.Lines, command)
			}
			if !started && time.Now().After(startBy) && waited >= promptSettle {
				hs.disarm()
				if s.interruptContinuation(ctx, pane) {
					return nil, errIncompleteLine
				}
				return nil, errNotStarted
			}
		}
		if !sleepCtx(ctx, execPollInterval) {
			return lost(s.hookedTimedOut(ctx, pane, before.Lines, command)), nil
		}
	}
}

// noteLostOutput adds the note that the start of a command's output is gone
// when the output began above what the result holds and the pane's history
// no longer holds its command line (see exactCut). The count comes from the
// history marks taken before the command was typed and now; where the
// multiplexer does not count, the note has no count.
func (s *slots) noteLostOutput(ctx context.Context, pane paneRef, from historyMark, o *execOutcome) *execOutcome {
	if o == nil || !o.Window.HasEarlier || o.Window.TotalLines != nil {
		return o
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookedReadTimeout)
	defer cancel()
	if to, err := s.b.HistoryMark(readCtx, pane); err == nil {
		if n, ok := lostRows(from, to); ok {
			if n > 0 {
				o.Notes = append(o.Notes, lostNote(n))
			}
			return o
		}
	}
	if o.Window.startGone {
		o.Notes = append(o.Notes, lostNote(-1))
	}
	return o
}

// errIncompleteLine is a command the shell took as an incomplete line. The
// line was interrupted, so nothing of it ran.
var errIncompleteLine = fmt.Errorf("%w; the shell took the line as incomplete, and it was interrupted, "+
	"so nothing of it ran", errNotStarted)

// interruptContinuation sends C-c when the pane's last line is a continuation
// prompt, which ends the incomplete line the command left and nothing else.
func (s *slots) interruptContinuation(ctx context.Context, pane paneRef) bool {
	now, err := s.b.BottomLines(ctx, pane)
	if err != nil || len(now.Lines) == 0 {
		return false
	}
	if !continuationPrompt.MatchString(now.Lines[len(now.Lines)-1]) {
		return false
	}
	_ = s.b.SendKeys(ctx, pane, "C-c", false, false)
	return true
}

// hookedNoStatus handles a started command whose shell is back at its editor
// with no status: an incomplete line, or a hook that did not run.
func (s *slots) hookedNoStatus(
	ctx context.Context, pane paneRef, hs *hookSlot, pid int, before []string, command string,
) (*execOutcome, error) {
	hs.disarm()
	if s.interruptContinuation(ctx, pane) {
		return nil, errIncompleteLine
	}
	hs.forgetReady(pid)
	outcome := s.approximateOutcome(ctx, pane, before, command)
	outcome.ExitCode = -1
	outcome.StatusUnreadable = true
	return outcome, nil
}

// hookedFinished builds the outcome of a command the hook reported, from the
// hook's snapshot.
//
// The snapshot is taken in the prompt hook, so it holds no prompt and nothing
// that later prompt hooks print. It is checked against a read taken now: the
// snapshot's last line must be in the bottom of the pane, followed by no more
// lines than a prompt takes. When it is not, the multiplexer had not drawn
// all of the output when the hook read it, and the output is cut from the
// read taken now instead, with a note that its end is approximate.
func (s *slots) hookedFinished(
	ctx context.Context, pane paneRef, hs *hookSlot, before []string, command string, code int,
) *execOutcome {
	snap, ok := hs.readSnapshot()
	if !ok || len(snap.Lines) == 0 {
		outcome := s.approximateOutcome(ctx, pane, before, command)
		outcome.ExitCode = code
		return outcome
	}
	cut := cutOutput(before, snap, command)
	below := 0
	if fresh, err := s.b.BottomLines(ctx, pane); err == nil {
		// The hook reports before the shell draws its prompt. An output that
		// began above the snapshot is read again by row, ending above the
		// prompt, so the prompt's rows are counted once it is drawn.
		for settleBy := time.Now().Add(promptSettle); cut.Earlier && !endsWithPrompt(before, fresh.Lines) &&
			time.Now().Before(settleBy); {
			if !sleepCtx(ctx, execPollInterval) {
				break
			}
			if again, err := s.b.BottomLines(ctx, pane); err == nil {
				fresh = again
			}
		}
		n, ok := snapshotCurrent(dropHookTrace(snap.Lines), fresh.Lines)
		if !ok {
			outcome := s.approximateOutcome(ctx, pane, before, command)
			outcome.ExitCode = code
			return outcome
		}
		below = n
	}
	// The prompt drawn since the snapshot is the lines below its last line.
	cut = s.exactCutNow(ctx, pane, cut, below, before, command)
	return &execOutcome{Output: cut.text(), ExitCode: code, Notes: cut.notes(), Window: cut.window()}
}

// snapshotCurrent reports whether a snapshot's last line is in a later read of
// the pane, followed by at most a prompt's worth of lines, and how many lines
// follow it.
func snapshotCurrent(snap, fresh []string) (below int, ok bool) {
	if len(snap) == 0 {
		return 0, false
	}
	last := snap[len(snap)-1]
	for i := len(fresh) - 1; i >= 0 && i >= len(fresh)-1-maxPromptLines; i-- {
		if fresh[i] == last {
			return len(fresh) - 1 - i, true
		}
	}
	return 0, false
}

// approximateOutcome cuts the output from a read taken now, after the command
// ended, and drops the prompt lines at its end: as many as the prompt took
// before the command was typed. Lines that other prompt hooks printed stay,
// so its end is approximate, and it says so.
func (s *slots) approximateOutcome(ctx context.Context, pane paneRef, before []string, command string) *execOutcome {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookedReadTimeout)
	defer cancel()
	now, err := s.b.BottomLines(readCtx, pane)
	if err != nil {
		return &execOutcome{Notes: []string{approximateEndNote}}
	}
	cut := cutOutput(before, now, command)
	drop := min(cut.PromptLines, len(cut.Lines))
	cut.Lines = cut.Lines[:len(cut.Lines)-drop]
	cut = s.exactCutNow(readCtx, pane, cut, drop, before, command)
	return &execOutcome{Output: cut.text(), Notes: append(cut.notes(), approximateEndNote), Window: cut.window()}
}

// hookedTimedOut is the outcome of a command still running when the caller's
// time ran out: what it has printed so far, from a read taken now. No prompt
// has been drawn, so the read ends with the output. armed stays, so the hook
// reports the command when it ends, and the next command in the pane arms a
// new token.
func (s *slots) hookedTimedOut(ctx context.Context, pane paneRef, before []string, command string) *execOutcome {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookedReadTimeout)
	defer cancel()
	now, err := s.b.BottomLines(readCtx, pane)
	if err != nil {
		return &execOutcome{ExitCode: -1, TimedOut: true}
	}
	cut := s.exactCutNow(readCtx, pane, cutOutput(before, now, command), 0, before, command)
	return &execOutcome{Output: cut.text(), ExitCode: -1, TimedOut: true, Notes: cut.notes(), Window: cut.window()}
}

// exactCutNow is exactCut on a read that does not outlive the caller's
// deadline by more than hookedReadTimeout.
func (s *slots) exactCutNow(
	ctx context.Context, pane paneRef, cut outputCut, endOffset int, before []string, command string,
) outputCut {
	if !cut.Earlier {
		return cut
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookedReadTimeout)
	defer cancel()
	return exactCut(readCtx, s.b, pane, cut, endOffset, before, command)
}

// hookedShellExited is the outcome when the pane's shell exited with the
// command, as `exit 3` makes it do. The shell's exit hook reports the status
// and takes the snapshot while the pane still exists; without them the status
// is unreadable.
func hookedShellExited(hs *hookSlot, before []string, command, token string) *execOutcome {
	outcome := &execOutcome{ExitCode: -1, ShellExited: true}
	if snap, ok := hs.readSnapshot(); ok {
		cut := cutOutput(before, snap, command)
		outcome.Output, outcome.Notes, outcome.Window = cut.text(), cut.notes(), cut.window()
	}
	switch code, st := hs.readDone(token); st {
	case doneWritten, doneExited:
		outcome.ExitCode = code
	default:
		outcome.StatusUnreadable = true
	}
	return outcome
}
