package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- Exit codes from the shell's own history ----
//
// A shell the server did not start has no prompt hook, so nothing in it
// reports a command's end. When that shell records its commands in Atuin's
// history database, the database does: Atuin writes a row as a command starts,
// with exit and duration -1, and fills both in once the shell is back at its
// prompt. In such a shell the command is typed as it is, its output is read
// from the pane, its end is the shell back at its line editor, and its exit
// code is the row's.
//
// Server-started slots keep the prompt hook; this is only for panes the
// server did not spawn, such as borrowed ones.

// historyGrace is how long after the shell is back at its prompt the row of
// the command may take to be finished, as the server polls for it. Measured
// on a machine at load average 80-136 over 18 cores: median 35-210 ms, at
// most 1.05 s over 300 commands. It is paid only when no row comes.
const historyGrace = 1500 * time.Millisecond

// historyQueryTimeout bounds one read of the database.
const historyQueryTimeout = 2 * time.Second

// sessionStartSlack and sessionStartWindow place a history session in time
// around its shell's start: a session is made while the shell reads its rc,
// so its id's time is at most sessionStartWindow after the shell started; the
// slack covers the two clocks' rounding.
const (
	sessionStartSlack  = time.Second
	sessionStartWindow = 15 * time.Second
)

// historyRecord is one row of the history table.
type historyRecord struct {
	Timestamp int64  `json:"timestamp"`
	Duration  int64  `json:"duration"`
	Exit      int    `json:"exit"`
	Session   string `json:"session"`
	Cwd       string `json:"cwd"`
}

// finished reports whether the row holds the command's end.
func (r historyRecord) finished() bool { return r.Exit != -1 && r.Duration != -1 }

// shellKey is one shell: its pane and its process. A shell started again in
// the same pane is another shell with another history session.
type shellKey struct {
	pane paneRef
	pid  int
}

// shellHistory is what the server knows of the history of the shells it did
// not start: the history session each one writes under, once known, and the
// shells found to record nothing.
type shellHistory struct {
	mu       sync.Mutex
	sessions map[shellKey]string
	silent   map[shellKey]bool

	// tools and query reach the history; tests replace them.
	tools func() bool
	query func(ctx context.Context, db, query string) ([]byte, error)
}

func newShellHistory() *shellHistory {
	return &shellHistory{
		sessions: map[shellKey]string{}, silent: map[shellKey]bool{},
		tools: historyToolsPresent, query: queryHistoryDB,
	}
}

// historyDBPath is the history database: $ATUIN_DB_PATH when it names a
// file, otherwise the most recently written of the places Atuin keeps it;
// "" when there is none.
func historyDBPath() string {
	if p := os.Getenv("ATUIN_DB_PATH"); p != "" {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return p
		}
		return ""
	}
	var places []string
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		places = append(places, filepath.Join(x, "atuin", "history.db"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		places = append(places,
			filepath.Join(home, ".local", "share", "atuin", "history.db"),
			filepath.Join(home, ".atuin", "data", "history.db"))
	}
	best, newest := "", time.Time{}
	for _, p := range places {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.ModTime().After(newest) {
			best, newest = p, info.ModTime()
		}
	}
	return best
}

// sessionStarted is the time a history session was made, read from its id: a
// UUIDv7 written as 32 hex digits, whose first 48 bits are milliseconds since
// the epoch.
func sessionStarted(session string) (time.Time, bool) {
	if len(session) != 32 || session[12] != '7' {
		return time.Time{}, false
	}
	ms, err := strconv.ParseInt(session[:12], 16, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.UnixMilli(ms), true
}

// sqlText quotes s as an SQL string literal.
func sqlText(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// rows runs a query and decodes its rows.
func (h *shellHistory) rows(ctx context.Context, db, query string) ([]historyRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, historyQueryTimeout)
	defer cancel()
	out, err := h.query(ctx, db, query)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(out)) == "" {
		return nil, nil
	}
	var recs []historyRecord
	if err := json.Unmarshal(out, &recs); err != nil {
		return nil, err
	}
	return recs, nil
}

// session is the history session a shell writes under, "" when not known.
func (h *shellHistory) session(key shellKey) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[key]
}

func (h *shellHistory) learn(key shellKey, session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessions[key] = session
}

// markSilent remembers a shell that ran a command and recorded nothing, so
// its later commands take the wrapper.
func (h *shellHistory) markSilent(key shellKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.silent[key] = true
}

// recording reports whether a shell records its commands in the history.
//
// The history session is made inside the shell, as its rc runs, so it cannot
// be read from outside; its id holds the time it was made, though. A shell
// counts as recording when its session is known, or when the history has rows
// since the shell started whose session was made just after it started. When
// exactly one session fits, it is the shell's. A shell that has run nothing
// since it started has no rows, and does not count until it has.
func (h *shellHistory) recording(ctx context.Context, key shellKey) bool {
	h.mu.Lock()
	silent := h.silent[key]
	_, known := h.sessions[key]
	h.mu.Unlock()
	if silent || !h.tools() {
		return false
	}
	db := historyDBPath()
	if db == "" {
		return false
	}
	if known {
		return true
	}
	started, err := processStartTime(key.pid)
	if err != nil {
		return false
	}
	from := started.Add(-sessionStartSlack)
	recs, err := h.rows(ctx, db, fmt.Sprintf(
		"select distinct session from history where timestamp >= %d and deleted_at is null",
		from.UnixNano()))
	if err != nil {
		return false
	}
	var near []string
	for _, r := range recs {
		if t, ok := sessionStarted(r.Session); ok && !t.Before(from) && t.Before(started.Add(sessionStartWindow)) {
			near = append(near, r.Session)
		}
	}
	if len(near) == 1 {
		h.learn(key, near[0])
	}
	return len(near) > 0
}

// historyMatch is what the history says of a command.
type historyMatch int

const (
	matchNone      historyMatch = iota // no row for it in the shell's history yet
	matchRunning                       // its row is there, not yet finished
	matchFinished                      // its row holds its exit code
	matchAmbiguous                     // more than one row could be its
	matchUnread                        // the history could not be read
)

// lookup finds the row of command, typed into the shell at t0 in cwd.
//
// A row is the command's when its text is the command, it was written at or
// after t0, and it belongs to the shell's session. When the session is not
// known, or the known one has no such row, the one row with the command's
// text after t0 in the shell's working directory is taken, and its session
// becomes the shell's; more than one is ambiguous. rows is how many rows hold
// the command after t0 in any session.
func (h *shellHistory) lookup(ctx context.Context, key shellKey, command string, t0 time.Time, cwd string) (code int, m historyMatch, rows int) {
	db := historyDBPath()
	if db == "" {
		return 0, matchUnread, 0
	}
	recs, err := h.rows(ctx, db, fmt.Sprintf(
		"select timestamp, duration, exit, session, cwd from history "+
			"where command in (%s, %s) and timestamp >= %d and deleted_at is null order by timestamp",
		sqlText(command), sqlText(strings.TrimSpace(command)), t0.UnixNano()))
	if err != nil {
		return 0, matchUnread, 0
	}
	pick := func(keep func(historyRecord) bool) []historyRecord {
		var out []historyRecord
		for _, r := range recs {
			if keep(r) {
				out = append(out, r)
			}
		}
		return out
	}
	learned := false
	var found []historyRecord
	if session := h.session(key); session != "" {
		found = pick(func(r historyRecord) bool { return r.Session == session })
	}
	if len(found) == 0 {
		found = pick(func(r historyRecord) bool { return cwd == "" || r.Cwd == cwd })
		learned = true
	}
	switch {
	case len(found) == 0:
		return 0, matchNone, len(recs)
	case len(found) > 1:
		return 0, matchAmbiguous, len(recs)
	case !found[0].finished():
		return 0, matchRunning, len(recs)
	}
	if learned {
		h.learn(key, found[0].Session)
	}
	return found[0].Exit, matchFinished, len(recs)
}

// ---- Choosing and running ----

// recordable reports whether a command can be typed as it is into a pane the
// server did not start a shell in, with the shell's history reporting its
// exit code: the pane has no prompt hook, its own shell is at its line editor
// with nothing queued, that shell records its commands, and the command is one
// line that parses.
func (s *slots) recordable(ctx context.Context, pane paneRef, command string) (shellKey, bool) {
	if s.history == nil || s.integ.slotFor(pane) != nil || !typedBareSafe(command) {
		return shellKey{}, false
	}
	state, err := s.b.Foreground(ctx, pane)
	if err != nil || state == nil || !state.IsAlive || state.PanePID <= 0 ||
		state.ForegroundPID != state.PanePID {
		return shellKey{}, false
	}
	if !state.InputKnown || !state.LineEditing || state.PendingInput != 0 {
		return shellKey{}, false
	}
	shell := s.paneShell(ctx, pane)
	if shell != "zsh" && shell != "bash" && shell != "fish" {
		return shellKey{}, false
	}
	key := shellKey{pane: pane, pid: state.PanePID}
	if !s.history.recording(ctx, key) || !shellParses(ctx, shell, shell, command) {
		return shellKey{}, false
	}
	return key, true
}

// execRecorded types the command as it is into a shell that records it, and
// waits for the shell to come back to its line editor.
//
// Before typing, it reads the bottom of the pane, which the output is cut
// against afterwards, and the shell's working directory, which places the
// command's row. Once the shell is back at its editor, the row is read until
// it is finished, for at most historyGrace. A row that is not there or not
// finished by then, or more rows than one that could be the command's, leave
// the exit status unknown. A shell that wrote no row at all for the command
// takes the wrapper from then on.
func (s *slots) execRecorded(ctx context.Context, pane paneRef, key shellKey, command string) (*execOutcome, error) {
	before, err := s.b.BottomLines(ctx, pane)
	if err != nil {
		return nil, fmt.Errorf("read the pane: %w", err)
	}
	facts, _ := s.b.PaneFacts(ctx, pane)
	t0 := time.Now()
	sub, err := s.sendValidated(ctx, pane, command, true, true)
	if err != nil {
		return nil, fmt.Errorf("send command: %w", err)
	}
	started := sub == submitConfirmed

	startBy := t0.Add(execStartTimeout)
	var editingSince time.Time
	for {
		if ctx.Err() != nil {
			return s.recordedTimedOut(ctx, pane, before.Lines, command), nil
		}
		state, err := s.b.Foreground(ctx, pane)
		if shellGone(state, err) {
			return &execOutcome{ExitCode: -1, ShellExited: true, StatusUnreadable: true}, nil
		}
		editing := err == nil && state != nil && state.ForegroundPID == state.PanePID &&
			state.InputKnown && state.LineEditing && state.PendingInput == 0
		if !editing {
			editingSince = time.Time{}
			if err == nil && state != nil && (state.ForegroundPID != state.PanePID ||
				(state.InputKnown && !state.LineEditing && state.PendingInput == 0)) {
				started = true
			}
		} else {
			if editingSince.IsZero() {
				editingSince = time.Now()
			}
			if !started {
				started = s.commandAccepted(ctx, pane, before.Lines, command)
			}
			// waited is taken before the read, so the read that ends the
			// wait began after the grace ran out.
			waited := time.Since(editingSince)
			code, m, rows := s.history.lookup(ctx, key, command, t0, facts.Cwd)
			switch {
			case m == matchFinished:
				return s.recordedOutcome(ctx, pane, before.Lines, command, code), nil
			case m == matchAmbiguous, (started || rows > 0) && waited >= historyGrace:
				if m == matchNone && rows == 0 {
					s.history.markSilent(key)
				}
				outcome := s.recordedOutcome(ctx, pane, before.Lines, command, -1)
				outcome.StatusUnreadable = true
				return outcome, nil
			case !started && rows == 0 && time.Now().After(startBy) && waited >= promptSettle:
				return nil, errNotStarted
			}
		}
		if !sleepCtx(ctx, execPollInterval) {
			return s.recordedTimedOut(ctx, pane, before.Lines, command), nil
		}
	}
}

// recordedTimedOut is hookedTimedOut for a command the shell's history
// reports, which leaves the command recorded as still running until the
// shell is in front again (see earlierCommandRunning).
func (s *slots) recordedTimedOut(ctx context.Context, pane paneRef, before []string, command string) *execOutcome {
	s.locks.leftRunning(pane, func() bool { return true })
	return s.hookedTimedOut(ctx, pane, before, command)
}

// commandAccepted reports whether the pane shows the command line with a line
// after it: the shell took the line and has moved on, whether or not the
// command printed anything.
func (s *slots) commandAccepted(ctx context.Context, pane paneRef, before []string, command string) bool {
	now, err := s.b.BottomLines(ctx, pane)
	if err != nil {
		return false
	}
	i, _, found := locateCommand(before, now.Lines, command)
	return found && i < len(now.Lines)-1
}

// recordedOutcome is the output of a command that ended in a shell without
// the prompt hook, cut from a read taken now: the lines after the command
// line, without the prompt drawn after them.
func (s *slots) recordedOutcome(ctx context.Context, pane paneRef, before []string, command string, code int) *execOutcome {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookedReadTimeout)
	defer cancel()
	now, err := s.b.BottomLines(readCtx, pane)
	if err != nil {
		return &execOutcome{ExitCode: code}
	}
	cut := cutOutput(before, now, command)
	drop := 0
	if endsWithPrompt(before, cut.Lines) && len(cut.Lines) >= cut.PromptLines {
		drop = cut.PromptLines
		cut.Lines = cut.Lines[:len(cut.Lines)-drop]
	}
	cut = s.exactCutNow(readCtx, pane, cut, drop, before, command)
	return &execOutcome{Output: cut.text(), ExitCode: code, Notes: cut.notes(), Window: cut.window()}
}

// recordedRun is a command start-and-watch typed into a shell that records
// it: where to look for its row, and what the reads so far found.
type recordedRun struct {
	history *shellHistory
	key     shellKey
	command string
	t0      time.Time
	cwd     string

	mu        sync.Mutex
	read      bool      // a read of the history succeeded
	rows      int       // rows the latest read found for the command, in any session
	backSince time.Time // since when the shell has been back at its prompt
}

// status is the command's exit code once its row is finished. More rows than
// one that could be its is an unreadable status.
func (r *recordedRun) status() (int, exitRead) {
	ctx, cancel := context.WithTimeout(context.Background(), historyQueryTimeout)
	defer cancel()
	code, m, rows := r.history.lookup(ctx, r.key, r.command, r.t0, r.cwd)
	if m != matchUnread {
		r.mu.Lock()
		r.read, r.rows = true, rows
		r.mu.Unlock()
	}
	switch m {
	case matchFinished:
		return code, exitWritten
	case matchAmbiguous:
		return 0, exitUnreadable
	}
	return 0, exitPending
}

// unrecorded is told, on every look at the pane, whether the shell is back at
// its prompt. It reports a shell that has been back for historyGrace while
// its history holds no row at all for the command: the shell records nothing
// after all, and takes the wrapper from then on.
func (r *recordedRun) unrecorded(atPrompt bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !atPrompt {
		r.backSince = time.Time{}
		return false
	}
	if r.backSince.IsZero() {
		r.backSince = time.Now()
	}
	if r.read && r.rows == 0 && time.Since(r.backSince) >= historyGrace {
		r.history.markSilent(r.key)
		return true
	}
	return false
}
