package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acarl005/stripansi"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// NotificationMode controls how often the monitor polls and when it sends
// progress notifications based on time elapsed or new line count.
type NotificationMode struct {
	Name          string
	PollInterval  time.Duration
	TimeThreshold time.Duration // send progress after this much time (0 = disabled)
	LineThreshold int           // send progress after this many new lines (0 = disabled)
}

// modes is the set of built-in notification presets.
var modes = map[string]NotificationMode{
	"quick":  {Name: "quick", PollInterval: 500 * time.Millisecond, TimeThreshold: 1 * time.Second, LineThreshold: 10},
	"medium": {Name: "medium", PollInterval: 1 * time.Second, TimeThreshold: 5 * time.Second, LineThreshold: 40},
	"slow":   {Name: "slow", PollInterval: 2 * time.Second, TimeThreshold: 30 * time.Second, LineThreshold: 100},
	"line":   {Name: "line", PollInterval: 200 * time.Millisecond, TimeThreshold: 0, LineThreshold: 1},
	"bunch":  {Name: "bunch", PollInterval: 500 * time.Millisecond, TimeThreshold: 0, LineThreshold: 10},
	"screen": {Name: "screen", PollInterval: 1 * time.Second, TimeThreshold: 0, LineThreshold: 40},
}

// resolveMode returns the NotificationMode for the given name, defaulting to
// "medium" if the name is empty or unrecognised.
func resolveMode(name string) NotificationMode {
	if name == "" {
		return modes["medium"]
	}
	if m, ok := modes[name]; ok {
		return m
	}
	return modes["medium"]
}

// MonitorState carries the evolving state passed to trigger Check functions.
type MonitorState struct {
	// Target is the RESOLVED slot being monitored: the handle to read, and the
	// slot number every event names. Nothing formats the handle — the progress
	// notification and the channel event name the slot, which is the only pane
	// name this contract has.
	Target paneTarget
	// Baseline content captured at the start of monitoring.
	Baseline string
	// Current full pane content.
	Current string
	// NewContent is the portion of Current that appeared after Baseline.
	NewContent string
	// NewLines is NewContent split by newline (ANSI-stripped).
	NewLines []string
	// AllOutput accumulates all new content seen so far.
	AllOutput strings.Builder
	// NewLineCount is the number of new lines added since the last progress report.
	NewLineCount int
	// LastProgressTime is when we last sent a progress notification.
	LastProgressTime time.Time
	// PaneState is the most recently fetched OS-level process state.
	PaneState *PaneState
	// ShellPID is the pane's own process, as the latest look that showed one
	// gave it; 0 before that.
	ShellPID int
	// GoneSince is since when every read of that state has shown the pane gone;
	// zero when the latest one did not.
	GoneSince time.Time
	// NoAnswer is set when the latest read of that state got no answer from the
	// multiplexer, which says nothing about the pane.
	NoAnswer bool
	// Unseen is set when the latest capture was cut off, so what the pane printed
	// since the one before is not known.
	Unseen bool
	// InitialCmd is the foreground command the first look showed.
	InitialCmd string
	// LastOutputTime is when we last saw new output (for idle detection).
	LastOutputTime time.Time
	// Start is when monitoring began.
	Start time.Time
	// Backend provides multiplexer access.
	Backend Backend
	// Run is the slot's record of the command start-and-watch last started, as
	// it was when monitoring began. It may be nil.
	Run *runWatch
}

// readPane reads the pane's process state for the triggers.
//
// The pane is gone when the multiplexer says that it does not exist. No answer
// is no such news: a server that is out of reach for a while comes back with its
// panes. But a server also ends with its last pane, and then nobody is left to
// answer, so the pane is gone too once its own process is.
func (s *MonitorState) readPane(ctx context.Context) *PaneState {
	state, err := s.Backend.Foreground(ctx, s.Target.Ref)
	s.PaneState = state
	if state != nil && state.PanePID > 0 {
		s.ShellPID = state.PanePID
	}
	if state != nil && s.InitialCmd == "" {
		s.InitialCmd = state.ForegroundCmd
	}
	s.NoAnswer = err != nil && (!errors.Is(err, errPaneGone) || errors.Is(err, errServerGone))
	gone := err != nil && !s.NoAnswer
	if s.NoAnswer && s.ShellPID > 0 {
		gone = !processIsRunning(s.ShellPID)
	}
	if !gone {
		s.GoneSince = time.Time{}
	} else if s.GoneSince.IsZero() {
		s.GoneSince = time.Now()
	}
	return state
}

// Trigger defines a named condition that, when true, terminates monitoring.
type Trigger struct {
	// Name is the event string returned in WatchResult.
	Name string
	// Check returns (fired, detail) where detail is a human-readable explanation.
	Check func(ctx context.Context, s *MonitorState) (bool, string)
}

// parseTriggers converts a comma-separated list of trigger names into Trigger
// slices. Supported names:
//
//	exit         — the tracked command exited, its shell is back at the prompt
//	               with no status, or the pane's process exited or is gone
//	shell        — foreground command reverted to a shell
//	idle:N       — no new output for N seconds
//	user_input   — native OS detection: process waiting for terminal input
//	error        — common error pattern in new output
//	bell         — tmux window bell flag set
//	pattern:X    — custom regex X matches a new output line
func parseTriggers(spec string) []Trigger {
	if spec == "" {
		return defaultTriggers()
	}
	var ts []Trigger
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		t := buildTrigger(part)
		if t != nil {
			ts = append(ts, *t)
		}
	}
	return ts
}

// defaultTriggers returns the default trigger set for watch-pane.
func defaultTriggers() []Trigger {
	var ts []Trigger
	for _, name := range []string{"exit", "user_input", "error"} {
		t := buildTrigger(name)
		if t != nil {
			ts = append(ts, *t)
		}
	}
	return ts
}

// shellNames is the set of commands considered a "shell" for the shell trigger.
var shellNames = map[string]bool{
	"bash": true, "zsh": true, "fish": true, "sh": true, "dash": true,
	"ksh": true, "tcsh": true, "csh": true,
}

// errorRe matches output that looks like a failure.
//
// The case-insensitivity is scoped deliberately. A blanket (?i) over the whole
// pattern makes the bare FAIL alternative match "fail" as a substring anywhere,
// so watching `npm run test:failfast` or a command carrying --fail-fast fires an
// error event against the echoed command line before the command has produced a
// single byte. FAIL stays case-sensitive and word-bounded, which is what it was
// there for: the uppercase FAIL that test runners print (`FAIL src/x.test.ts`,
// `FAIL\tpkg/foo`). Lowercase "failed" is still caught by its own alternative.
var errorRe = regexp.MustCompile(`(?i:error[: ]|fatal|panic|exception|failed)|\bFAIL\b`)

// buildTrigger constructs a Trigger for the given name string.
func buildTrigger(name string) *Trigger {
	switch {
	case name == "exit":
		return &Trigger{
			Name: "exit",
			Check: func(ctx context.Context, s *MonitorState) (bool, string) {
				if s.PaneState == nil || !s.PaneState.IsAlive {
					// A command that ended the slot's shell, as exit does, left
					// its status in the shell's exit hook; the pane may be gone
					// already, and its state unreadable.
					if code, ok := s.Run.shellExitStatus(); ok {
						return true, exitedDetail(code)
					}
				}
				if !s.GoneSince.IsZero() && time.Since(s.GoneSince) >= exitStatusGrace {
					return true, s.Run.goneExit()
				}
				if s.PaneState != nil && !s.PaneState.IsAlive {
					return true, "the pane's process exited"
				}
				detail, ended := s.Run.trackedExit(ctx, s.Backend, s.Target.Ref, s.PaneState)
				return ended, detail
			},
		}

	case name == "shell":
		return &Trigger{
			Name: "shell",
			Check: func(_ context.Context, s *MonitorState) (bool, string) {
				if s.PaneState == nil {
					return false, ""
				}
				cmd := s.PaneState.ForegroundCmd
				if cmd == s.InitialCmd {
					return false, ""
				}
				if shellNames[cmd] {
					return true, fmt.Sprintf("Foreground command returned to shell: %s", cmd)
				}
				return false, ""
			},
		}

	case strings.HasPrefix(name, "idle:"):
		secStr := strings.TrimPrefix(name, "idle:")
		idleSecs, err := strconv.Atoi(secStr)
		if err != nil || idleSecs <= 0 {
			idleSecs = 5
		}
		idleDur := time.Duration(idleSecs) * time.Second
		return &Trigger{
			Name: name,
			Check: func(_ context.Context, s *MonitorState) (bool, string) {
				if s.LastOutputTime.IsZero() || s.Unseen {
					return false, ""
				}
				quiescent := time.Since(s.LastOutputTime)
				if quiescent >= idleDur {
					return true, fmt.Sprintf("No new output for %.0fs", quiescent.Seconds())
				}
				return false, ""
			},
		}

	case name == "user_input":
		return &Trigger{
			Name: "user_input",
			Check: func(_ context.Context, s *MonitorState) (bool, string) {
				if s.PaneState == nil {
					return false, ""
				}
				if s.PaneState.WaitingForInput {
					return true, fmt.Sprintf("Process %q is waiting for user input", s.PaneState.ForegroundCmd)
				}
				return false, ""
			},
		}

	case name == "error":
		return &Trigger{
			Name: "error",
			Check: func(_ context.Context, s *MonitorState) (bool, string) {
				for _, line := range s.NewLines {
					if errorRe.MatchString(line) {
						return true, fmt.Sprintf("Matched error pattern: %s", strings.TrimSpace(line))
					}
				}
				return false, ""
			},
		}

	case name == "bell":
		return &Trigger{
			Name: "bell",
			Check: func(ctx context.Context, s *MonitorState) (bool, string) {
				// A failed read is not a quiet pane, but it is not a reason to
				// abort a watch either: the trigger reports "no bell" and the
				// next poll asks again, which is what this has always done.
				rang, err := s.Backend.Bell(ctx, s.Target.Ref)
				if err != nil || !rang {
					return false, ""
				}
				return true, "terminal bell received"
			},
		}

	case strings.HasPrefix(name, "pattern:"):
		patStr := strings.TrimPrefix(name, "pattern:")
		re, err := regexp.Compile(patStr)
		if err != nil {
			// Invalid regex — skip this trigger.
			return nil
		}
		return &Trigger{
			Name: name,
			Check: func(_ context.Context, s *MonitorState) (bool, string) {
				for _, line := range s.NewLines {
					if re.MatchString(line) {
						return true, fmt.Sprintf("Matched pattern %q: %s", patStr, strings.TrimSpace(line))
					}
				}
				return false, ""
			},
		}
	}
	return nil
}

// WatchResult is the structured result returned by watch-pane and start-and-watch.
//
// One struct serves both tools, and Created being a POINTER is what lets it:
// start-and-watch is a creating tool and always reports created, watch-pane is a
// reading tool and never does. A plain bool would force either a second struct
// or a field that is structurally always false on a read — which would teach the
// model that a read might create.
type WatchResult struct {
	Slot    int     `json:"slot"`
	Created *bool   `json:"created,omitempty"` // creating tools only; nil means "not applicable"
	Event   string  `json:"event"`             // trigger name or "timeout"
	Detail  string  `json:"detail"`            // human-readable explanation
	Elapsed float64 `json:"elapsed"`           // seconds
	Output  string  `json:"output"`            // all new content accumulated

	// ExitStatus and ExitCode describe the command the latest start-and-watch
	// started in the slot: "exited" with its code, "running", or "unknown".
	// ExitCode is null unless ExitStatus is "exited"; a code is never guessed.
	ExitStatus string `json:"exitStatus"`
	ExitCode   *int   `json:"exitCode"`

	// Timeout is the number of seconds this watch was allowed, and
	// TimeoutClamped says the caller asked for more than one call may wait.
	// Both are always present.
	Timeout        int  `json:"timeout"`
	TimeoutClamped bool `json:"timeoutClamped"`

	// The output's window in the pane, as execute-command gives it: output is
	// at most the last bottomRowLimit rows, and these say what lies above.
	outputFields

	PaneState *PaneState `json:"paneState,omitempty"` // final process state

	// Notes go out beside the JSON as text, as execute-command's do.
	Notes []string `json:"-"`
}

// watchStart is the bottom of a pane read as a watch began, which the
// watch's output is cut against when it returns. typed is the line the watch
// typed to start its command, "" for a watch that typed nothing.
type watchStart struct {
	before []string
	typed  string
	// shellPID is the pane's own process, known here because a command can end
	// it before the watch first looks; 0 when it could not be read.
	shellPID int
}

// readWatchStart reads the bottom of a pane for a watch about to begin; nil
// when it cannot be read.
func readWatchStart(ctx context.Context, b Backend, pane paneRef, typed string) *watchStart {
	b = &watchBackend{Backend: b}
	read, err := b.BottomLines(ctx, pane)
	if err != nil {
		return nil
	}
	start := &watchStart{before: read.Lines, typed: typed}
	if state, err := b.Foreground(ctx, pane); err == nil && state != nil {
		start.shellPID = state.PanePID
	}
	return start
}

// watchOutput is what a watch returns as its output: the lines after the
// command line, or after the pane's bottom as the watch began, read from the
// pane now, at most its last bottomRowLimit rows. echoes are dropped from the
// front. When the watch typed a command and the pane ends at the shell's
// prompt again, the prompt's lines are dropped from the end.
//
// It answers false when the start cannot be placed in the pane: a full-screen
// program, a pane that was cleared, or a read that failed. The screen
// differences the watch collected stand then, without a window.
func watchOutput(ctx context.Context, b Backend, pane paneRef, start *watchStart, echoes []string, state *PaneState) (outputCut, bool) {
	if start == nil {
		return outputCut{}, false
	}
	if on, err := b.AlternateScreen(ctx, pane); err != nil || on {
		return outputCut{}, false
	}
	now, err := b.BottomLines(ctx, pane)
	if err != nil {
		return outputCut{}, false
	}
	// A shell back in front draws its prompt a moment after the command's
	// end is known; the read waits for it, so the prompt's rows are counted
	// in the offset it gives.
	atShell := start.typed != "" && shellInForeground(state)
	for settleBy := time.Now().Add(promptSettle); atShell && !endsWithPrompt(start.before, now.Lines) &&
		time.Now().Before(settleBy); {
		if !sleepCtx(ctx, execPollInterval) {
			break
		}
		if again, err := b.BottomLines(ctx, pane); err == nil {
			now = again
		}
	}
	var cut outputCut
	if start.typed != "" {
		cut = cutOutput(start.before, now, start.typed)
	} else {
		cut = cutSince(start.before, now)
	}
	if cut.Cleared {
		return outputCut{}, false
	}
	drop := 0
	if atShell && endsWithPrompt(start.before, cut.Lines) && len(cut.Lines) >= cut.PromptLines {
		drop = cut.PromptLines
		cut.Lines = cut.Lines[:len(cut.Lines)-drop]
	}
	// A start above the read is read again by row, ending above the prompt,
	// so the lines and the offset above them touch.
	cut = exactCut(ctx, b, pane, cut, drop, start.before, start.typed)
	if !cut.Earlier {
		cut.Lines = dropEcho(cut.Lines, echoes)
	}
	return cut, true
}

// endsWithPrompt reports whether lines end with the prompt that ended before:
// the last line starts as before's last line does, up to the first run of
// three spaces, which is where a right prompt starts.
func endsWithPrompt(before, lines []string) bool {
	if len(before) == 0 || len(lines) == 0 {
		return false
	}
	head, _, _ := strings.Cut(before[len(before)-1], "   ")
	head = strings.TrimRight(head, " ")
	return head != "" && strings.HasPrefix(lines[len(lines)-1], head)
}

// dropEcho removes the shell's echo of a command we just typed from the front of
// the new-output lines.
//
// The pane displays the typed command line before the command emits anything, so
// with a correctly-taken baseline that echo is the first new output — and the
// error and pattern triggers would otherwise match against the command text
// itself. Watching `npm run test:failfast` would fire an error event, and
// start-and-watch(command: "npm run dev", pattern: "dev") would report ready
// before the server had started.
//
// (Until the baseline race was fixed, the echo landed inside the baseline by
// accident, so one bug was concealing the other. Fixing only the race would have
// shipped this one.)
//
// The command can be echoed more than once: a plain shell echoes it as it is
// accepted, and a prompt that redraws the accepted command line (powerlevel10k
// does) echoes it a second time. A wrapped command has two echoes of different
// text: the line typed at the shell and the marker line the script prints. All
// of them are contiguous and precede any real output, so drop leading lines for
// as long as each is an echo of any of echoes — and stop at the first line that
// is not, because everything from there on is the command's own output. An
// empty echo matches nothing.
func dropEcho(lines []string, echoes []string) []string {
	for len(lines) > 0 && isAnyEcho(lines[0], echoes) {
		lines = lines[1:]
	}
	return lines
}

// isAnyEcho reports whether line is an echo of one of echoes.
func isAnyEcho(line string, echoes []string) bool {
	for _, e := range echoes {
		if e != "" && isCommandEcho(line, e) {
			return true
		}
	}
	return false
}

// promptSigils are the characters a shell prompt conventionally ends with, just
// before the command the user typed.
const promptSigils = "$%#>❯»›➜λ"

// isCommandEcho reports whether line is the shell echoing back cmd, rather than
// output the command itself produced.
//
// Merely containing the command is not enough to decide, and treating it as
// enough is a bug: a server started with `./serve` that logs "ready: ./serve"
// would have its readiness line deleted as if it were an echo, and the caller
// waiting on that line would time out against a server that started perfectly
// well.
//
// What distinguishes an echo is not the command but what sits in front of it: an
// echo is the command typed at a prompt, so everything preceding it is either
// nothing at all or a prompt, which conventionally ends in one of promptSigils.
// In "ready: ./serve" the command is preceded by "ready:", which is no prompt, so
// the line is output and survives.
//
// Anything trailing the command is ignored, because a prompt may redraw the
// accepted line with decoration after it (a right-aligned clock, for instance).
func isCommandEcho(line, cmd string) bool {
	idx := strings.Index(line, cmd)
	if idx < 0 {
		return false
	}
	prefix := strings.TrimRight(line[:idx], " \t")
	if prefix == "" {
		return true // the bare echo, with no prompt in front of it
	}
	last, _ := utf8.DecodeLastRuneInString(prefix)
	return strings.ContainsRune(promptSigils, last)
}

// watchWait is how long a watch may run, what was asked for, and the token
// progress notifications go out under.
type watchWait struct {
	Seconds   int               // the wait in force
	Clamped   bool              // Requested was above maxWaitSeconds
	Requested int               // what the caller asked for; 0 when it asked for nothing
	Token     mcp.ProgressToken // nil: the caller asked for no progress notifications
	Began     time.Time         // when the wait began; zero: as the monitoring does
}

// end is when the wait is over.
func (w watchWait) end() time.Time { return w.Began.Add(time.Duration(w.Seconds) * time.Second) }

// timedOutDetail is the detail of a timeout event.
func (w watchWait) timedOutDetail() string {
	if w.Clamped {
		return fmt.Sprintf("Timed out after %ds (the longest one call can wait; %d was asked for). "+
			"Watch the slot again to keep waiting.", w.Seconds, w.Requested)
	}
	return fmt.Sprintf("Timed out after %ds", w.Seconds)
}

// captureHook, when set, answers every capture a polling loop makes, in place
// of the backend. It is a test seam, nil in production.
var captureHook func(ctx context.Context, p paneRef) (string, error)

// pollCapture is the visible screen as a polling loop reads it.
func pollCapture(ctx context.Context, b Backend, p paneRef) (string, error) {
	if captureHook != nil {
		return captureHook(ctx, p)
	}
	return b.Capture(ctx, p, 0, false)
}

// monitorPane runs the smart trigger-based monitoring loop, taking its own
// baseline from the pane's current contents. This is the watch-pane entry point:
// no command is being sent, so there is nothing to exclude from the output. run
// is the slot's record as this watch began, so the result can say what became
// of the command start-and-watch last started there.
func monitorPane(
	ctx context.Context,
	s *server.MCPServer,
	b Backend,
	tgt paneTarget,
	mode NotificationMode,
	triggers []Trigger,
	wait watchWait,
	emitter *ChannelEmitter,
	run *runWatch,
) (*WatchResult, error) {
	// created is nil: this is watch-pane's entry point, and watch-pane reads.
	wait.Began = time.Now()
	start := readWatchStart(ctx, &watchBackend{Backend: b, end: wait.end()}, tgt.Ref, "")
	return monitorPaneFrom(ctx, s, b, tgt, nil, nil, nil, start, run, mode, triggers, wait, emitter)
}

// monitorPaneFrom polls at mode.PollInterval, checks all triggers each tick,
// accumulates new output, and sends progress notifications based on the mode's
// thresholds, when the caller asked for them. It returns when a trigger fires,
// the timeout expires, or the context is cancelled.
//
// The deadline is the first thing each tick checks, before any capture, so a
// capture that keeps failing cannot keep the watch alive past it.
//
// baseline, when non-nil, is pane content the caller captured *before* it sent
// its command. Capturing it here instead would be a race: by the time we run,
// the caller has already sent the command, so a fast one ("echo done") can
// finish before the snapshot. Its output then lands inside the baseline, never
// registers as new content, and the readiness pattern never matches — the tool
// reports a timeout for a command that succeeded in under a millisecond.
//
// echoes are the lines the shell shows for that command before its output: the
// command itself, or the typed line and the marker of a wrapped one. They are
// stripped from the trigger input. See dropEcho.
//
// run is the slot's record as the watch began. The exit trigger reads it, and
// every result carries the exitStatus and exitCode it gives; see
// runWatch.report.
//
// It takes the RESOLVED target and the created pointer, not a bare handle, and
// that is a bug this contract would otherwise ship. Emit fires from INSIDE this
// function, at four return paths, and the handlers used to fill the slot in
// after it returned. That was invisible while WatchResult carried a pane id the
// monitor populated itself; with the id gone, every channel notification would
// have announced "slot 0" — the one field the event exists to carry. So the one
// WatchResult construction below, in finish, sets Slot and Created at
// construction, the handlers set nothing afterwards, and there is no window in
// which the struct is incomplete. See TestChannelEventNamesTheSlot.
func monitorPaneFrom(
	ctx context.Context,
	s *server.MCPServer,
	backend Backend,
	tgt paneTarget,
	created *bool,
	baseline *string,
	echoes []string,
	bottom *watchStart,
	run *runWatch,
	mode NotificationMode,
	triggers []Trigger,
	wait watchWait,
	emitter *ChannelEmitter,
) (*WatchResult, error) {
	pane := tgt.Ref
	if wait.Began.IsZero() {
		wait.Began = time.Now()
	}
	start := wait.Began
	timeout := time.Duration(wait.Seconds) * time.Second
	b := &watchBackend{Backend: backend, end: wait.end()}

	// Only surface content newer than the baseline. Prefer the caller's, which
	// predates their command; fall back to capturing one now.
	var base string
	noBase := false
	if baseline != nil {
		base = *baseline
	} else {
		var err error
		base, err = pollCapture(ctx, b, pane)
		noBase = errors.Is(err, errNoAnswer)
	}

	// Fetch initial process state to record the starting command.
	initialState, _ := b.Foreground(ctx, pane)
	initialCmd, shellPID := "", 0
	if initialState != nil {
		initialCmd, shellPID = initialState.ForegroundCmd, initialState.PanePID
	} else if bottom != nil {
		shellPID = bottom.shellPID
	}

	ms := &MonitorState{
		Target:           tgt,
		Baseline:         base,
		InitialCmd:       initialCmd,
		ShellPID:         shellPID,
		LastProgressTime: start,
		LastOutputTime:   start,
		Start:            start,
		Backend:          b,
		Run:              run,
	}

	// finish builds the result, reads the exit status, and emits. Every return
	// below goes through it, so no result leaves without its slot, created and
	// exit status set.
	finish := func(event, detail string, paneState *PaneState) *WatchResult {
		b.startResult()
		status, code, replaced, missing := run.report(ctx, b, pane)
		switch {
		case code != nil && run.noCode:
			// The code came after the trigger had given up on it.
			detail = exitedDetail(*code)
		case missing && event == "timeout":
			detail = strings.TrimSuffix(detail, ".") + timeoutNoStatusDetail
		case ms.NoAnswer && event == "timeout":
			detail = strings.TrimSuffix(detail, ".") + timeoutNoAnswerDetail
		}
		if replaced {
			if detail != "" {
				detail += "; "
			}
			detail += replacedDetail
		}
		result := &WatchResult{
			Slot:           tgt.Slot,
			Created:        created,
			Event:          event,
			Detail:         detail,
			Elapsed:        time.Since(start).Seconds(),
			Output:         ms.AllOutput.String(),
			ExitStatus:     status,
			ExitCode:       code,
			Timeout:        wait.Seconds,
			TimeoutClamped: wait.Clamped,
			PaneState:      paneState,
		}
		if run.endedShell() {
			// The pane is gone with its shell; the exit hook's snapshot holds
			// what the command printed.
			if cut, ok := run.shellExitOutput(bottom, echoes); ok {
				result.Output = cut.text()
				result.outputFields = fieldsOf(cut.window())
				result.Notes = append(result.Notes, cut.notes()...)
			}
			result.Notes = append(result.Notes, shellExitedNote)
		} else if cut, ok := watchOutput(ctx, b, pane, bottom, echoes, paneState); ok {
			result.Output = cut.text()
			result.outputFields = fieldsOf(cut.window())
			result.Notes = append(result.Notes, cut.notes()...)
		}
		emitter.Emit(ctx, result)
		return result
	}

	ticker := time.NewTicker(mode.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()

		case <-ticker.C:
			elapsed := time.Since(start)
			if elapsed >= timeout {
				b.startResult()
				paneState := ms.readPane(ctx)
				return finish("timeout", wait.timedOutDetail(), paneState), nil
			}

			// Capture current pane content.
			current, err := pollCapture(ctx, b, pane)
			ms.Unseen = errors.Is(err, errNoAnswer)
			if err != nil {
				// CapturePane fails when the pane has been destroyed (e.g.
				// after shell exit). Still fetch pane state so the "exit"
				// trigger can fire.
				paneState := ms.readPane(ctx)
				for _, trig := range triggers {
					fired, detail := trig.Check(ctx, ms)
					if fired {
						return finish(trig.Name, detail, paneState), nil
					}
				}
				continue
			}
			ms.Current = current
			if noBase {
				// The first look got no answer, so what is on the screen now
				// is what the watch starts from.
				base, noBase = current, false
			}

			// newContent is everything new since the baseline; delta is the part
			// of it that appeared since the previous poll.
			//
			// Everything below keys off delta, not newContent. This is what makes
			// monitoring independent of what the shell prompt does. Keying idle
			// detection off newContent means any command whose output is still on
			// screen looks perpetually active, so idle:N can only ever fire when
			// the whole diff happens to come back empty — which in turn only
			// happens when the prompt keeps changing (a live clock) so the
			// baseline no longer matches the bottom of the screen. Off delta,
			// idle fires whenever the screen simply stops changing, whatever the
			// prompt looks like.
			newContent := diffContent(base, current)
			var delta string
			switch {
			case newContent == ms.NewContent:
				delta = ""
			case strings.HasPrefix(newContent, ms.NewContent):
				delta = newContent[len(ms.NewContent):]
			default:
				// The screen scrolled, so the new diff is not an extension of the
				// previous one; take it whole. A screen diff cannot reconstruct a
				// transcript that has already scrolled off.
				delta = newContent
			}
			ms.NewContent = newContent
			if delta != "" {
				ms.AllOutput.WriteString(delta)
			}

			// Reduce the delta to non-blank lines for the triggers.
			cleanDelta := stripansi.Strip(delta)
			deltaLines := strings.Split(strings.TrimRight(cleanDelta, "\n"), "\n")
			var nonEmpty []string
			for _, l := range deltaLines {
				if strings.TrimSpace(l) != "" {
					nonEmpty = append(nonEmpty, l)
				}
			}
			// Keep the command we typed out of the triggers' view.
			nonEmpty = dropEcho(nonEmpty, echoes)
			ms.NewLines = nonEmpty

			// Track output quiescence for the idle trigger: only genuinely new
			// output since the last poll counts.
			if len(nonEmpty) > 0 {
				ms.LastOutputTime = time.Now()
			}

			// Fetch process state for native triggers.
			paneState := ms.readPane(ctx)

			// Update new-line count since last progress report.
			ms.NewLineCount += len(nonEmpty)

			// Check all triggers.
			for _, trig := range triggers {
				fired, detail := trig.Check(ctx, ms)
				if fired {
					return finish(trig.Name, detail, paneState), nil
				}
			}

			// Determine whether to send a progress notification.
			sinceProgress := time.Since(ms.LastProgressTime)
			shouldNotify := false
			if mode.LineThreshold > 0 && ms.NewLineCount >= mode.LineThreshold {
				shouldNotify = true
			}
			if mode.TimeThreshold > 0 && sinceProgress >= mode.TimeThreshold {
				shouldNotify = true
			}

			if shouldNotify {
				// Progress goes out only under the token the request asked for
				// it with: a notification without one belongs to no request.
				//
				// The message names the SLOT. It used to name the pane id, which
				// is one of the four paths an id escaped through that no response
				// type covers — a progress notification is not a response, and
				// nothing that scanned response structs could ever have seen it.
				if wait.Token != nil {
					_ = s.SendNotificationToClient(ctx, "notifications/progress", map[string]any{
						"progressToken": wait.Token,
						"progress":      int(elapsed.Seconds()),
						"total":         wait.Seconds,
						"message":       fmt.Sprintf("[slot %d +%ds] %d new lines", tgt.Slot, int(elapsed.Seconds()), ms.NewLineCount),
					})
				}
				ms.LastProgressTime = time.Now()
				ms.NewLineCount = 0
			}
		}
	}
}

// diffContent returns the portion of current that comes after the initial
// snapshot. ANSI stripping for matching is done by callers; this function
// preserves raw output.
func diffContent(initial, current string) string {
	if initial == "" {
		return current
	}
	trimmed := strings.TrimRight(initial, "\n")
	// Common case: the screen only grew, so the previous snapshot is still a
	// prefix of the current one and everything past it is new. This has to be
	// tried before LastIndex. When the baseline ends in a prompt that the shell
	// reprints unchanged once a command finishes — any prompt without a live
	// clock in it — that prompt appears twice in current, and LastIndex would
	// anchor on the second one and report the command's own output as nothing
	// new. That is the whole reason an instant command's readiness pattern could
	// never match under a static prompt.
	if after, ok := strings.CutPrefix(current, trimmed); ok {
		return strings.TrimLeft(after, "\n")
	}
	// The screen scrolled, so the baseline is no longer a prefix; the newest
	// content is whatever follows its last occurrence.
	idx := strings.LastIndex(current, trimmed)
	if idx < 0 {
		return current
	}
	return strings.TrimLeft(current[idx+len(trimmed):], "\n")
}
