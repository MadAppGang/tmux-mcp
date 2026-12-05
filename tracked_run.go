package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ---- Exit status for the command start-and-watch started ----
//
// start-and-watch types one short line at the pane's shell, which sources a
// script the server wrote. The script prints a marker line, runs the command in
// a subshell (fish: a child fish), and writes the command's status to a file.
// The server keeps one record per slot naming the directory those files live
// in, and a watch reads the status from there.
//
// The command keeps the TTY: there is no pipe and no trap. A command that calls
// exit, or fails under errexit, ends the subshell, never the pane's shell.

// runDirRoot is where run directories are made. /tmp rather than $TMPDIR keeps
// the typed line short: $TMPDIR on macOS is about fifty characters on its own.
const runDirRoot = "/tmp"

// runDirPrefix starts every run directory's name, followed by the server's pid
// and a random suffix. The pid lets a later server tell a live run from one
// whose server is gone.
const runDirPrefix = "tmux-mcp-r-"

// markerMax is the longest command text the marker line shows, in runes.
const markerMax = 60

// A shell back at its prompt is given exitStatusGrace to have written a
// status, the same time execute-command gives it.
//
// foregroundSettle is how long a foreground that is not the shell must persist,
// with a status already written, before the status is judged stale. The script
// moves the status into place with mv, and mv is the foreground for the moment
// it runs.
const foregroundSettle = 300 * time.Millisecond

// Values of WatchResult.ExitStatus.
const (
	exitStatusExited  = "exited"
	exitStatusRunning = "running"
	exitStatusUnknown = "unknown"
)

// replacedDetail is added to a watch's detail when the record it started with
// was replaced or dropped before it returned.
const replacedDetail = "another command was started in the slot"

// trackedRun is the record of one command start-and-watch started.
type trackedRun struct {
	dir     string
	started time.Time
	gen     uint64

	// hook and token are set for a command typed as it is into a slot whose
	// prompt hook reports it; dir is then empty.
	hook  *hookSlot
	token string

	// recorded is set for a command typed as it is into a shell whose history
	// reports it; dir is then empty.
	recorded *recordedRun
}

// statusPath is the file the script moves the command's status into.
func (r *trackedRun) statusPath() string { return filepath.Join(r.dir, "status") }

// status reads the command's status: from the prompt hook for a hooked run,
// from the shell's history for a recorded one, from the status file otherwise.
func (r *trackedRun) status() (int, exitRead) {
	if r.recorded != nil {
		return r.recorded.status()
	}
	if r.hook != nil {
		switch code, st := r.hook.readDone(r.token); st {
		case doneWritten, doneExited:
			return code, exitWritten
		case doneUnreadable:
			return 0, exitUnreadable
		}
		return 0, exitPending
	}
	return readExitFile(r.statusPath())
}

// runTracker holds the record of each slot, keyed by slot number. A slot number
// survives a pane being renamed or moved, which a pane handle does not. Its
// mutex is its own: a watch reads records while another call holds slotMu.
type runTracker struct {
	mu   sync.Mutex
	runs map[int]*trackedRun
	gen  uint64
}

func newRunTracker() *runTracker { return &runTracker{runs: map[int]*trackedRun{}} }

// current is the slot's record, or nil.
func (t *runTracker) current(slot int) *trackedRun {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.runs[slot]
}

// install makes dir the slot's record, dropping the one it replaces.
func (t *runTracker) install(slot int, dir string) *trackedRun {
	return t.installRun(slot, &trackedRun{dir: dir})
}

// installHooked makes a hooked command the slot's record.
func (t *runTracker) installHooked(slot int, hs *hookSlot, token string) *trackedRun {
	return t.installRun(slot, &trackedRun{hook: hs, token: token})
}

// installRecorded makes a command the shell's history reports the slot's
// record.
func (t *runTracker) installRecorded(slot int, rec *recordedRun) *trackedRun {
	return t.installRun(slot, &trackedRun{recorded: rec})
}

func (t *runTracker) installRun(slot int, r *trackedRun) *trackedRun {
	t.mu.Lock()
	t.gen++
	r.started, r.gen = time.Now(), t.gen
	old := t.runs[slot]
	t.runs[slot] = r
	t.mu.Unlock()
	removeRun(old)
	return r
}

// drop removes the slot's record and its directory.
func (t *runTracker) drop(slot int) {
	t.mu.Lock()
	old := t.runs[slot]
	delete(t.runs, slot)
	t.mu.Unlock()
	removeRun(old)
}

// dropIf removes the slot's record only while it is still r.
func (t *runTracker) dropIf(slot int, r *trackedRun) {
	t.mu.Lock()
	if t.runs[slot] != r {
		t.mu.Unlock()
		return
	}
	delete(t.runs, slot)
	t.mu.Unlock()
	removeRun(r)
}

// dropAll removes every record and directory.
func (t *runTracker) dropAll() {
	t.mu.Lock()
	old := t.runs
	t.runs = map[int]*trackedRun{}
	t.mu.Unlock()
	for _, r := range old {
		removeRun(r)
	}
}

// noteInput is called before the server sends input to a slot. Input after the
// command ended belongs to something else, so a record whose status exists is
// dropped. A record whose command is still running is kept: the input is for
// that command, a key to a pager or an answer to a prompt.
func (t *runTracker) noteInput(slot int) {
	r := t.current(slot)
	if r == nil {
		return
	}
	if _, st := r.status(); st != exitPending {
		t.dropIf(slot, r)
	}
}

// removeRun deletes a record's directory. A nil record, and a hooked one,
// have none.
func removeRun(r *trackedRun) {
	if r != nil && r.dir != "" {
		_ = os.RemoveAll(r.dir)
	}
}

// ---- The files ----

// preparedRun is a run directory written and ready to be sourced.
type preparedRun struct {
	dir    string
	typed  string // the line typed at the shell
	marker string // the marker line the script prints, without its newline
}

// echoes are the lines the shell shows before the command's own output: the
// typed line and the printed marker.
func (p preparedRun) echoes() []string { return []string{p.typed, p.marker} }

// prepareRun makes the run directory for one command and writes its files: cmd
// (the command verbatim), title (the marker line) and run (the script). The
// directory is 0700 and each file 0600. shell is "fish" or any POSIX shell.
func prepareRun(shell, command string) (preparedRun, error) {
	dir, err := os.MkdirTemp(runDirRoot, fmt.Sprintf("%s%d-", runDirPrefix, os.Getpid()))
	if err != nil {
		return preparedRun{}, fmt.Errorf("create the run directory: %w", err)
	}
	p := preparedRun{dir: dir, marker: markerLine(command)}
	cmd := command
	if !strings.HasSuffix(cmd, "\n") {
		cmd += "\n"
	}
	script, typed := runScript(shell, dir)
	p.typed = typed
	for _, f := range []struct{ name, data string }{
		{"cmd", cmd},
		{"title", p.marker + "\n"},
		{"run", script},
	} {
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.data), 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return preparedRun{}, fmt.Errorf("write the run files: %w", err)
		}
	}
	return p, nil
}

// markerLine is the line the script prints before the command runs: "$ " and
// the command's first line, cut to markerMax runes, with " …" when the command
// was cut or has more lines.
func markerLine(command string) string {
	first, _, multi := strings.Cut(strings.TrimRight(command, "\n"), "\n")
	first = strings.TrimRight(first, "\r")
	cut := false
	if utf8.RuneCountInString(first) > markerMax {
		first = string([]rune(first)[:markerMax])
		cut = true
	}
	if cut || multi {
		first += " …"
	}
	return "$ " + first
}

// runScript is the script for shell and the line that sources it.
//
// The POSIX form sources cmd inside a subshell, so exit and errexit end only
// the subshell and $? after it is the command's own status. errexit is
// suspended in the sourcing shell around the subshell and restored after it,
// so a failing command cannot end the user's shell before the status is
// written; inside the subshell it is on again when the shell had it on. A
// write into a directory that is already gone is silenced. The variables are
// namespaced and unset afterwards.
//
// fish runs cmd in a child fish, so exit ends that child.
func runScript(shell, dir string) (script, typed string) {
	q := func(name string) string { return shellQuote(filepath.Join(dir, name)) }
	if shell == "fish" {
		script = "cat " + q("title") + "\n" +
			"fish " + q("cmd") + "\n" +
			"begin; echo $status > " + q("status.tmp") + "; and command mv -f " + q("status.tmp") + " " + q("status") + "; end 2>/dev/null\n"
		return script, "source " + q("run")
	}
	script = "cat " + q("title") + "\n" +
		"case $- in *e*) __tmux_mcp_e=1; set +e ;; *) __tmux_mcp_e= ;; esac\n" +
		"(\n" +
		"  [ -n \"$__tmux_mcp_e\" ] && set -e\n" +
		"  . " + q("cmd") + "\n" +
		")\n" +
		"__tmux_mcp_s=$?\n" +
		"{ echo \"$__tmux_mcp_s\" > " + q("status.tmp") + " && command mv -f " + q("status.tmp") + " " + q("status") + "; } 2>/dev/null\n" +
		"[ -n \"$__tmux_mcp_e\" ] && set -e\n" +
		"unset __tmux_mcp_e __tmux_mcp_s\n"
	return script, ". " + q("run")
}

// sweepRunDirs removes the run directories of servers that are gone: those
// under runDirRoot named for a pid that is not running, owned by this user. It
// runs once, at startup. There is no age rule, so a long-running command of a
// live server keeps its directory.
func sweepRunDirs() {
	matches, err := filepath.Glob(filepath.Join(runDirRoot, runDirPrefix+"*"))
	if err != nil {
		return
	}
	for _, path := range matches {
		pid, ok := runDirPID(filepath.Base(path))
		if !ok || processIsRunning(pid) {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || !ownedByThisUser(info) {
			continue
		}
		_ = os.RemoveAll(path)
	}
}

// runDirPID reads the pid from a run directory's name, "tmux-mcp-r-<pid>-<x>".
func runDirPID(name string) (int, bool) {
	rest, ok := strings.CutPrefix(name, runDirPrefix)
	if !ok {
		return 0, false
	}
	digits, _, ok := strings.Cut(rest, "-")
	if !ok {
		return 0, false
	}
	pid, err := strconv.Atoi(digits)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// ---- Choosing the wrapper ----

// wrapperFor is the shell the wrapper is spelled for, or "" when the command
// must be typed bare: the pane's shell is not one the wrapper fits, the shell
// is not the foreground process, or it is not at a prompt. A shell in the
// foreground that is still busy is given the readiness wait first.
func (s *slots) wrapperFor(ctx context.Context, pane paneRef) string {
	state, err := s.b.Foreground(ctx, pane)
	if err != nil || state == nil || !state.IsAlive || state.PanePID <= 0 ||
		state.ForegroundPID != state.PanePID {
		return ""
	}
	if readPrompt(state) == promptNotYet {
		if err := s.waitForShellReady(ctx, pane, shellReadyTimeout); err != nil {
			return ""
		}
		state, err = s.b.Foreground(ctx, pane)
		if err != nil || state == nil || state.ForegroundPID != state.PanePID ||
			readPrompt(state) == promptNotYet {
			return ""
		}
	}
	return s.paneShell(ctx, pane)
}

// ---- What a watch reports ----

// runWatch is one watch's view of a slot's record: the record as it was when
// the watch began.
type runWatch struct {
	runs *runTracker
	slot int
	snap *trackedRun
}

// watchRun takes the snapshot a watch on tgt starts with.
func (s *slots) watchRun(tgt paneTarget) *runWatch {
	return &runWatch{runs: s.runs, slot: tgt.Slot, snap: s.runs.current(tgt.Slot)}
}

// unchanged reports whether the slot still holds the record the watch began
// with.
func (w *runWatch) unchanged() bool {
	return w != nil && w.snap != nil && w.runs.current(w.slot) == w.snap
}

// shellInForeground reports whether a pane's own shell is its foreground.
func shellInForeground(state *PaneState) bool {
	return state != nil && state.IsAlive && state.PanePID > 0 && state.ForegroundPID == state.PanePID
}

// trackedExit is the exit trigger's half for the tracked command: the record is
// unchanged, its status holds a number, and the shell is the foreground again.
// A recorded command has ended too, with known false, once its shell is back
// at its prompt and its status cannot be read, or its shell's history holds no
// row for it at all.
func (w *runWatch) trackedExit(state *PaneState) (code int, known, ended bool) {
	if !w.unchanged() || !shellInForeground(state) {
		return 0, false, false
	}
	code, st := w.snap.status()
	if st == exitWritten {
		return code, true, true
	}
	if rec := w.snap.recorded; rec != nil {
		back := backAtPrompt(state)
		if rec.unrecorded(back) || (st == exitUnreadable && back) {
			return 0, false, true
		}
	}
	return 0, false, false
}

// shellExitStatus is the status a hooked command left when it ended the
// slot's shell, as exit does: the shell's exit hook wrote it before the shell
// went, and the pane may already be gone.
func (w *runWatch) shellExitStatus() (int, bool) {
	if !w.unchanged() || w.snap.hook == nil {
		return 0, false
	}
	code, st := w.snap.hook.readDone(w.snap.token)
	return code, st == doneExited
}

// endedShell reports whether the watched command ended the slot's shell.
func (w *runWatch) endedShell() bool {
	_, ok := w.shellExitStatus()
	return ok
}

// shellExitOutput is the output of a hooked command that ended the slot's
// shell, cut from the snapshot the shell's exit hook took while the pane
// still existed, against the bottom of the pane read as the watch began. ok
// is false when there is no snapshot or no start to cut it against.
func (w *runWatch) shellExitOutput(start *watchStart, echoes []string) (outputCut, bool) {
	if start == nil || !w.endedShell() {
		return outputCut{}, false
	}
	snap, ok := w.snap.hook.readSnapshot()
	if !ok {
		return outputCut{}, false
	}
	cut := cutOutput(start.before, snap, start.typed)
	if cut.Cleared {
		return outputCut{}, false
	}
	if !cut.Earlier {
		cut.Lines = dropEcho(cut.Lines, echoes)
	}
	return cut, true
}

// report is the exitStatus and exitCode a watch returns, and whether the
// record was replaced or dropped while it ran. exitCode is nil unless the
// status is exited, and no code is ever guessed.
func (w *runWatch) report(ctx context.Context, b Backend, pane paneRef) (string, *int, bool) {
	if w == nil || w.snap == nil {
		return exitStatusUnknown, nil, false
	}
	graceEnd := time.Now().Add(exitStatusGrace)
	var otherSince time.Time
	for {
		if !w.unchanged() {
			return exitStatusUnknown, nil, true
		}
		state, err := b.Foreground(ctx, pane)
		if err != nil || state == nil || !state.IsAlive {
			// A hooked command that ended its shell, as exit does, left its
			// status in the shell's exit hook.
			if code, st := w.snap.status(); w.snap.hook != nil && st == exitWritten {
				return exitStatusExited, &code, false
			}
			return exitStatusUnknown, nil, false
		}
		code, st := w.snap.status()
		shell := shellInForeground(state)
		switch {
		case st == exitWritten && shell:
			return exitStatusExited, &code, false
		case st == exitUnreadable:
			return exitStatusUnknown, nil, false
		case st == exitWritten:
			// The status is there but something else holds the terminal: a
			// command typed by hand after the tracked one ended.
			if otherSince.IsZero() {
				otherSince = time.Now()
			} else if time.Since(otherSince) >= foregroundSettle {
				w.runs.dropIf(w.slot, w.snap)
				return exitStatusUnknown, nil, false
			}
		case !shell:
			return exitStatusRunning, nil, false
		default:
			otherSince = time.Time{}
			if time.Now().After(graceEnd) {
				return exitStatusUnknown, nil, false
			}
		}
		if !sleepCtx(ctx, execPollInterval) {
			return exitStatusUnknown, nil, false
		}
	}
}

// ---- Starting the command ----

// hookedFor is hookable for a command started in the background: the slot's
// hook slot when the command is typed as it is, and false for every other
// path. Input that does not settle fails with errShellNotReady, and nothing is
// typed. A context with no deadline is given shellReadyTimeout; an earlier
// deadline wins.
func (s *slots) hookedFor(ctx context.Context, pane paneRef, command string) (*hookSlot, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, shellReadyTimeout)
	defer cancel()
	hs, _, route, err := s.hookable(ctx, pane, command)
	if err != nil {
		return nil, false, err
	}
	return hs, route == routeTypedBare, nil
}

// startCommand types command into the slot and returns the echoes the monitor
// drops, and the bottom of the pane read just before the line was typed, which
// the watch's output is cut against.
//
// In a slot whose prompt hook reports commands (see hookable), the command is
// typed as it is, under a fresh token the hook writes its status against, and
// that token is the slot's record. A command that ends the shell, as exit
// does, ends the slot with it, and the shell's exit hook reports its status as
// the shell goes. In a shell the server did not start that records its
// commands (see recordable), the command is typed as it is and its row in the
// history is the record. Every other slot takes startWrapped, which types a
// program in front of the shell, such as ssh or a REPL, the bare command. A
// hooked slot whose input does not settle in time fails with errShellNotReady
// and nothing is typed.
//
// The caller holds the pane's lock (see claimForCommand).
func (s *slots) startCommand(ctx context.Context, tgt paneTarget, command string) ([]string, *watchStart, error) {
	hs, ok, err := s.hookedFor(ctx, tgt.Ref, command)
	if err != nil {
		return nil, nil, err
	}
	if ok {
		if token, err := newToken(); err == nil && hs.arm(token, false) == nil {
			start := readWatchStart(ctx, s.b, tgt.Ref, command)
			rec := s.runs.installHooked(tgt.Slot, hs, token)
			if _, err := s.sendValidated(ctx, tgt.Ref, command, true, true); err != nil {
				hs.disarm()
				s.runs.dropIf(tgt.Slot, rec)
				return nil, nil, err
			}
			return []string{command}, start, nil
		}
	}
	if key, ok := s.recordable(ctx, tgt.Ref, command); ok {
		start := readWatchStart(ctx, s.b, tgt.Ref, command)
		facts, _ := s.b.PaneFacts(ctx, tgt.Ref)
		rec := s.runs.installRecorded(tgt.Slot, &recordedRun{
			history: s.history, key: key, command: command, t0: time.Now(), cwd: facts.Cwd,
		})
		if _, err := s.sendValidated(ctx, tgt.Ref, command, true, true); err != nil {
			s.runs.dropIf(tgt.Slot, rec)
			return nil, nil, err
		}
		return []string{command}, start, nil
	}
	return s.startWrapped(ctx, tgt, command)
}

// startWrapped is the path for a slot with neither the hook nor a history to
// read. At a shell prompt it writes a run directory, makes it the slot's
// record and types the line that sources it; anywhere else it types the bare
// command and drops the slot's record, because the latest start-and-watch then
// started a command whose status nobody can know. A run directory that cannot
// be written is the same as no prompt.
func (s *slots) startWrapped(ctx context.Context, tgt paneTarget, command string) ([]string, *watchStart, error) {
	if shell := s.wrapperFor(ctx, tgt.Ref); shell != "" {
		if run, err := prepareRun(shell, command); err == nil {
			start := readWatchStart(ctx, s.b, tgt.Ref, run.typed)
			rec := s.runs.install(tgt.Slot, run.dir)
			if _, err := s.sendValidated(ctx, tgt.Ref, run.typed, true, true); err != nil {
				s.runs.dropIf(tgt.Slot, rec)
				return nil, nil, err
			}
			return run.echoes(), start, nil
		}
	}
	s.runs.drop(tgt.Slot)
	start := readWatchStart(ctx, s.b, tgt.Ref, command)
	if _, err := s.sendValidated(ctx, tgt.Ref, command, true, true); err != nil {
		return nil, nil, err
	}
	return []string{command}, start, nil
}
