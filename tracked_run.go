package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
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
// status, the same time execute-command gives it. A pane that looks gone is
// given it too: the exit hook of a shell that was killed writes after its pane
// is gone.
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
// was replaced by another command's before it returned.
const replacedDetail = "another command was started in the slot"

// Details of an exit event without a code. A status that was written and holds
// no number proves the end. No status at all, with the shell seen at its prompt,
// does not: a command that reads a line under a prompt like it looks the same,
// so the detail says only what was seen.
const (
	unreadableDetail     = "the command ended; its exit code could not be read"
	promptNoStatusDetail = "the shell is at its prompt; the command's exit code could not be read"
	goneDetail           = "the pane is gone" // no command is tracked there
	goneNoStatusDetail   = goneDetail + "; the command's exit code could not be read"
)

// timeoutNoStatusDetail is added to a timeout's detail when the shell reads
// input and the command has no status, so the timeout is not taken for a long
// command.
const timeoutNoStatusDetail = "; the command's exit status is missing or unreadable, " +
	"so it may have ended or may be waiting for input"

// timeoutNoAnswerDetail is added to a timeout's detail when the last look at the
// pane got no answer.
const timeoutNoAnswerDetail = "; the terminal multiplexer did not answer"

// exitedDetail is the detail of an exit event whose command left code.
func exitedDetail(code int) string { return fmt.Sprintf("the command exited with code %d", code) }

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

	// start is the bottom of the pane just before the command was typed, and
	// the line that was typed. A recorded run has none.
	start *watchStart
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

// forbidden reports whether a file is there and its mode forbids reading it.
// Any other failure to open it says nothing about the file.
func forbidden(path string) bool {
	if _, err := os.Lstat(path); err != nil {
		return false
	}
	f, err := os.Open(path)
	if err == nil {
		f.Close()
	}
	return errors.Is(err, fs.ErrPermission)
}

// runTracker holds the record of each slot, keyed by slot number. A slot number
// survives a pane being renamed or moved, which a pane handle does not. Its
// mutex is its own: a watch reads records while another call holds slotMu.
type runTracker struct {
	mu   sync.Mutex
	runs map[int]*trackedRun
	gen  uint64
	// latest is the gen of the newest record each slot has had.
	latest map[int]uint64
}

func newRunTracker() *runTracker {
	return &runTracker{runs: map[int]*trackedRun{}, latest: map[int]uint64{}}
}

// current is the slot's record, or nil.
func (t *runTracker) current(slot int) *trackedRun {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.runs[slot]
}

// install makes dir the slot's record, dropping the one it replaces.
func (t *runTracker) install(slot int, dir string, start *watchStart) *trackedRun {
	return t.installRun(slot, &trackedRun{dir: dir, start: start})
}

// installHooked makes a hooked command the slot's record.
func (t *runTracker) installHooked(slot int, hs *hookSlot, token string, start *watchStart) *trackedRun {
	return t.installRun(slot, &trackedRun{hook: hs, token: token, start: start})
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
	t.runs[slot], t.latest[slot] = r, r.gen
	t.mu.Unlock()
	removeRun(old)
	return r
}

// replaced reports whether another command's record was installed in the slot
// after r, also when that one is gone by now.
func (t *runTracker) replaced(slot int, r *trackedRun) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.latest[slot] > r.gen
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

	// backSince is since when every look at the pane has shown its shell back
	// at the prompt the command was typed at.
	backSince time.Time
	// gone is set when the watch ended because the pane was gone.
	gone bool
	// ended is set when the exit trigger fired on the command's code, with the
	// shell in front.
	ended bool
	// noCode is set when the exit trigger fired without a code.
	noCode bool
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

// status is the status of the watched command.
//
// A file that is there and may not be opened is this command's when the
// wrapper wrote it, since the run directory was made for it: its status is
// written, and unreadable. The hook's directory serves every command in the
// slot, and a file there that cannot be opened does not show whose it is, so
// it counts as no status. This holds for a watch only: elsewhere such a file
// does not free the slot.
func (w *runWatch) status() (int, exitRead) {
	code, st := w.snap.status()
	if st == exitPending && w.snap.dir != "" && forbidden(w.snap.statusPath()) {
		return 0, exitUnreadable
	}
	return code, st
}

// shellInForeground reports whether a pane's own shell is its foreground.
func shellInForeground(state *PaneState) bool {
	return state != nil && state.IsAlive && state.PanePID > 0 && state.ForegroundPID == state.PanePID
}

// trackedExit is the exit trigger's half for the tracked command, told of every
// look at the pane, a failed one with a nil state included: whether the trigger
// fires, and its detail. The record must be unchanged and the shell the
// foreground again. The trigger then fires on a status that is written, readable
// or not, and on none at all once the shell has been back at its prompt for
// exitStatusGrace. That is what this watch saw, not a proof of the end, so the
// record stays as it is, and a later watch can still read a code. A recorded
// command has ended without a code once its shell is back at its prompt and its
// status cannot be read, or its shell's history holds no row for it at all.
func (w *runWatch) trackedExit(ctx context.Context, b Backend, pane paneRef, state *PaneState) (detail string, ended bool) {
	if !w.unchanged() {
		return "", false
	}
	if !shellInForeground(state) {
		w.backSince = time.Time{}
		return "", false
	}
	code, st := w.status()
	if rec := w.snap.recorded; rec != nil && st != exitWritten {
		back := backAtPrompt(state)
		if !rec.unrecorded(back) && (st != exitUnreadable || !back) {
			return "", false
		}
		st = exitUnreadable
	}
	if st == exitPending {
		if !w.backForGrace(ctx, b, pane, state) {
			return "", false
		}
		// This read begins after the grace ran out.
		code, st = w.status()
	}
	if st == exitWritten {
		w.ended = true
		return exitedDetail(code), true
	}
	w.noCode = true
	if st == exitUnreadable {
		return unreadableDetail, true
	}
	return promptNoStatusDetail, true
}

// goneExit is the exit trigger's detail for a pane that has been gone for
// exitStatusGrace. The record stays, so a status that is written later can still
// be read.
func (w *runWatch) goneExit() string {
	if !w.unchanged() {
		return goneDetail
	}
	w.gone = true
	if code, st := w.status(); st == exitWritten {
		return exitedDetail(code)
	}
	w.noCode = true
	return goneNoStatusDetail
}

// backForGrace reports whether every look at the pane for exitStatusGrace has
// shown the shell back at the prompt the command was typed at.
//
// The state of the terminal alone does not say so: a `read -s -n 1`, or a line
// editor the command itself runs in the shell, leaves it as a prompt does. So
// the screen has to show the prompt too.
func (w *runWatch) backForGrace(ctx context.Context, b Backend, pane paneRef, state *PaneState) bool {
	back := backAtPrompt(state)
	if w.snap.hook != nil {
		// A hooked command is typed at a line editor, so a shell in a
		// canonical read is still running it.
		back = readPrompt(state) == promptEditing
	}
	if !back || !w.snap.start.promptBack(ctx, b, pane) {
		w.backSince = time.Time{}
		return false
	}
	if w.backSince.IsZero() {
		w.backSince = time.Now()
	}
	return time.Since(w.backSince) >= exitStatusGrace
}

// ---- Whether the screen shows the prompt again ----

// promptBack reads the bottom of the pane and reports whether it ends at the
// shell's prompt again, below the line that was typed.
func (st *watchStart) promptBack(ctx context.Context, b Backend, pane paneRef) bool {
	if st == nil {
		return false
	}
	now, err := b.BottomLines(ctx, pane)
	return err == nil && promptReturned(st.before, now, st.typed)
}

// promptReturned reports whether a read of the pane ends at the prompt typed
// was typed at, below the accepted line. before is the pane read just before
// typing. The cursor is on the prompt's last row, so a blank row there is no
// prompt, whatever the output above it looks like.
//
// The prompt is the last line of before, and also the text in front of typed
// in the accepted line: before is empty, or ends above the prompt, when the
// shell had not drawn it yet.
func promptReturned(before []string, now bottomRead, typed string) bool {
	cmd := strings.TrimSpace(typed)
	lines := dropHookTrace(now.Lines)
	cut := cutOutput(before, now, typed)
	if cmd == "" || len(cut.Lines) == 0 || now.CursorBlank {
		return false
	}
	last := promptText(cut.Lines[len(cut.Lines)-1])
	var prompts []string
	if n := len(before); n > 0 {
		prompts = append(prompts, promptText(before[n-1]))
	}
	at := len(lines) - len(cut.Lines) - 1
	if cut.Cleared || cut.Earlier {
		at = acceptedBelow(before, lines, cmd)
	}
	if at < 0 {
		// The accepted line is not in the read. A pane that ends with the
		// command, or with the end of one too long for a row, shows it typed
		// and not accepted.
		if strings.HasSuffix(last, promptText(cmd)) || strings.HasSuffix(cmd, last) || neverTyped(before, lines, cmd) {
			return false
		}
	} else {
		// The same line again is the command typed again and not accepted.
		if last == promptText(lines[at]) {
			return false
		}
		if n := len(before); n > 0 && neverTyped(before[n-cut.PromptLines:], lines[at:], cmd) {
			return false
		}
		if i := strings.LastIndex(lines[at], cmd); i > 0 {
			prompts = append(prompts, promptText(lines[at][:i]))
		}
	}
	return slices.ContainsFunc(prompts, func(p string) bool { return samePrompt(p, last) })
}

// acceptedBelow finds the accepted line below was, the end of the pane as it was
// before typing, for a prompt that was drawn only after that read. It is -1 when
// there is none.
func acceptedBelow(was, lines []string, cmd string) int {
	end, ok := locateEnd(was, lines)
	if !ok {
		return -1
	}
	i, ok := firstCommandLine(lines[end+1:], cmd)
	if !ok {
		return -1
	}
	return end + 1 + i
}

// neverTyped reports whether lines still begin with was, the end of the pane
// as it was before typing, and no line below holds cmd. The line in was that
// holds cmd is then an earlier command's. A right prompt and the digits may have
// changed: those of a clock do.
func neverTyped(was, lines []string, cmd string) bool {
	n := len(was)
	if n == 0 || n > len(lines) {
		return false
	}
	same := func(a, b string) bool { return equalDigits(promptText(a)) == equalDigits(promptText(b)) }
	holds := func(line string) bool { return strings.Contains(line, cmd) }
	return slices.EqualFunc(was, lines[:n], same) && !slices.ContainsFunc(lines[n:], holds)
}

// promptText is a line without its right prompt, which starts at the first run
// of three spaces, trimmed.
func promptText(line string) string {
	head, _, _ := strings.Cut(strings.TrimSpace(line), "   ")
	return strings.TrimSpace(head)
}

// digitRun matches a number in a prompt: a part of a clock, a counter.
var digitRun = regexp.MustCompile(`[0-9]+`)

// equalDigits is text with every run of digits made the same.
func equalDigits(text string) string { return digitRun.ReplaceAllString(text, "0") }

// fishStatus matches the status fish's own prompt shows before its closing sign
// once a command has failed: "~/dir>" becomes "~/dir [1]>".
var fishStatus = regexp.MustCompile(` \[[^][\s]+\]( [0-9]+)?([>#])$`)

// samePrompt reports whether line shows the prompt was again, whatever its
// numbers are. The prompt may follow output that did not end its line, and may
// show another directory or status than before, so its last word is enough, and
// its first word with it when the last one is only a sign: output ends with a
// sign such as "$" too. A prompt of signs alone has to be the whole line.
func samePrompt(was, line string) bool {
	if was == "" || line == "" {
		return false
	}
	steady := func(s string) string { return equalDigits(fishStatus.ReplaceAllString(s, "$2")) }
	was, line = steady(was), steady(line)
	named := func(s string) bool {
		return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
	}
	if line == was || (named(was) && strings.HasSuffix(line, was)) {
		return true
	}
	a, b := strings.Fields(was), strings.Fields(line)
	first, last := a[0], a[len(a)-1]
	return last == b[len(b)-1] && (named(last) || (first == b[0] && named(first)))
}

// ---- The fields of the result ----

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

// shellReadsInput reports whether the pane's shell waits for input with nothing
// queued: at its prompt, or in a read a command runs in the shell itself, one
// of single keys included.
func shellReadsInput(state *PaneState) bool {
	return backAtPrompt(state) ||
		(shellInForeground(state) && state.InputKnown && state.KeyReading && state.PendingInput == 0)
}

// report is the exitStatus and exitCode a watch returns, whether another
// command's record replaced this one while it ran, and whether the command has no
// status although its shell reads input: it was seen to on every look for
// exitStatusGrace, or on one when the status is already known to be unreadable.
// exitCode is nil unless the status is exited, and no code is ever guessed.
func (w *runWatch) report(ctx context.Context, b Backend, pane paneRef) (status string, exitCode *int, replaced, missing bool) {
	if w == nil || w.snap == nil {
		return exitStatusUnknown, nil, false, false
	}
	graceEnd := time.Now().Add(exitStatusGrace)
	var otherSince time.Time
	reading := true
	for {
		if !w.unchanged() {
			return exitStatusUnknown, nil, w.runs.replaced(w.slot, w.snap), false
		}
		if w.gone || (w.noCode && w.snap.recorded == nil) {
			// The trigger has waited already, and what the pane shows now
			// changes nothing about the command. A history row has had less
			// time than exitStatusGrace, and is waited for below.
			if code, st := w.status(); st == exitWritten {
				return exitStatusExited, &code, false, false
			}
			return exitStatusUnknown, nil, false, false
		}
		state, err := b.Foreground(ctx, pane)
		if err != nil || state == nil || !state.IsAlive {
			// A hooked command that ended its shell, as exit does, left its
			// status in the shell's exit hook. A code the trigger fired on is
			// the command's, whatever became of the pane since.
			if code, st := w.status(); (w.snap.hook != nil || w.ended) && st == exitWritten {
				return exitStatusExited, &code, false, false
			}
			return exitStatusUnknown, nil, false, false
		}
		reading = reading && shellReadsInput(state)
		code, st := w.status()
		shell := shellInForeground(state)
		switch {
		case st == exitWritten && shell:
			return exitStatusExited, &code, false, false
		case st == exitUnreadable:
			return exitStatusUnknown, nil, false, reading
		case st == exitWritten:
			// The status is there but something else holds the terminal: a
			// command typed by hand after the tracked one ended.
			if otherSince.IsZero() {
				otherSince = time.Now()
			} else if time.Since(otherSince) >= foregroundSettle {
				w.runs.dropIf(w.slot, w.snap)
				return exitStatusUnknown, nil, false, false
			}
		case !shell && w.noCode:
			// The trigger saw the command end, so this is another one.
			return exitStatusUnknown, nil, false, false
		case !shell:
			return exitStatusRunning, nil, false, false
		default:
			otherSince = time.Time{}
			if time.Now().After(graceEnd) {
				return exitStatusUnknown, nil, false, reading
			}
		}
		if !sleepCtx(ctx, execPollInterval) {
			return exitStatusUnknown, nil, false, false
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
			rec := s.runs.installHooked(tgt.Slot, hs, token, start)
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
			rec := s.runs.install(tgt.Slot, run.dir, start)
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
