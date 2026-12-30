package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// This file is the whole tool surface: thirteen tools, one registration helper,
// and no way to reach the multiplexer except through sl.b.
//
// Every tool addresses a pane by SLOT. There is no paneId anywhere in a schema,
// a response, an error, a notification or an image caption, and a request that
// carries one is refused rather than ignored — see addAgenticTool.

// registerAgentTools registers all thirteen tools. It takes the slots policy and
// nothing else: the raw tmux client is not reachable from here, so a handler
// cannot shell out even by accident.
func registerAgentTools(s *server.MCPServer, sl *slots, emitter *ChannelEmitter) {
	registerSendKeys(s, sl)
	registerRunInREPL(s, sl)
	registerExecuteCommand(s, sl)
	registerStartAndWatch(s, sl, emitter)
	registerWriteToDisplay(s, sl)
	registerOpenPane(s, sl)
	registerCapturePane(s, sl)
	registerScreenshotPane(s, sl)
	registerPaneState(s, sl)
	registerWatchPane(s, sl, emitter)
	registerClosePane(s, sl)
	registerListSlots(s, sl)
	registerListPanes(s, sl)
	registerNotify(s, sl)
}

// addAgenticTool is the ONLY registration path, and that is the mechanism rather
// than a convention.
//
// The id rejection has to run on tools that never resolve a slot. Putting it
// inside the resolver — the obvious place — would miss three of them, and
// close-pane is why that matters: it parses its own slot argument and never
// calls resolveSlot, so an ignored paneId there does not merely type into the
// wrong pane. It defaults to slot 1 and KILLS it, or C-c's and releases it if
// the record says the user opened the pane. list-slots and notify resolve nothing at
// all and would never be covered either.
//
// The rule is "a retired argument in a request is an error, and never ignored",
// and this is the tool where "ignored" is destructive. The wrapper runs BEFORE
// the handler body, so a rejected call cannot create a pane, send a keystroke or
// close anything.
//
// TestOnlyPolicyCodeKnowsOurOwnPane asserts by AST that s.AddTool appears
// nowhere else in the package: a tool registered directly would silently lose
// the check, and nothing about the resulting code would look wrong.
func addAgenticTool(s *server.MCPServer, tool mcp.Tool, h server.ToolHandlerFunc) {
	s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := rejectIdArgs(req); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return h(ctx, req)
	})
}

// ---- Response types that belong to one tool each ----

// closedPane is one entry in close-pane's response. The response is always an
// array, for every form of the call, because one shape is easier to consume than
// two.
type closedPane struct {
	Slot   int    `json:"slot"`
	Action string `json:"action"` // "killed" | "released" | "none" | "error"
	Detail string `json:"detail,omitempty"`
}

// slotListing is one entry in list-slots' response.
//
// Nothing here is omitempty, deliberately: this is the tool an agent reads to
// find out what it has open, and a key that disappears when its value is the
// zero value ("no foreground command", "not alive") is exactly the fact the
// caller was asking about.
type slotListing struct {
	Slot          int    `json:"slot"`
	Isolated      bool   `json:"isolated"`
	Window        bool   `json:"window"`
	Origin        string `json:"origin"` // "created" | "adopted"
	ForegroundCmd string `json:"foregroundCmd"`
	IsAlive       bool   `json:"isAlive"`
}

// sentKeys is send-keys' response: the slot, and what became of the Enter.
type sentKeys struct {
	slotResolution
	Submit string `json:"submit"` // "none" | "sent" | "confirmed" | "unconfirmed"
}

// watchResultToToolResult serialises a WatchResult into a CallToolResult.
func watchResultToToolResult(r *WatchResult) (*mcp.CallToolResult, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal watch result: %w", err)
	}
	res := mcp.NewToolResultText(string(data))
	for _, note := range r.Notes {
		res.Content = append(res.Content, mcp.NewTextContent(note))
	}
	return res, nil
}

// ---- send-keys ----

func registerSendKeys(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("send-keys",
		// The pane comes from this server, never from the user: a shell the user
		// opened is never taken over, however idle it looks. A pane this call
		// opens is not typed into until its shell is reading; literal text typed
		// at a line editor is checked, and the call fails only for a line it can
		// prove was never read. Named keys, and anything sent to a busy pane, go
		// straight through — see sendValidated.
		mcp.WithDescription("Send keystrokes to a helper pane. By default the input is literal "+
			"text. The pane is helper slot 1 unless you name another one — it is CREATED beside "+
			"the agent if it does not exist yet, and it is never the agent's own pane or one the "+
			"user opened. A new pane is not typed into until its shell is ready, and text "+
			"typed at a shell prompt is checked: the call fails only when the shell provably "+
			"never read a line sent without Enter. Key names (literal: false) are always sent "+
			"at once, so C-c reaches a busy pane. The result's submit says what became of the "+
			"Enter: \"none\" when enter was false; \"sent\" when the keys went to something other "+
			"than the pane's shell at its prompt (a REPL, a TUI, ssh, a busy shell) or were key "+
			"names; \"confirmed\" when the shell showed it accepted the line; \"unconfirmed\" when "+
			"it showed nothing either way. unconfirmed is not an error and the line may have run: "+
			"read the slot with capture-pane before sending it again."),
		mcp.WithString("keys",
			mcp.Required(),
			mcp.Description("Keys to send"),
		),
		mcp.WithBoolean("literal",
			mcp.Description("Treat keys as literal text (default true). With literal=false the "+
				"keys are named: Enter, Escape, Tab, Space, BSpace, Up, Down, Left, Right, PageUp, "+
				"PageDown, Home, End, F1-F12, C-<x> for control and M-<x> for meta."),
		),
		mcp.WithBoolean("enter",
			mcp.Description("Append an Enter keystroke after the keys (default false)"),
		),
		slotProperty(),
		isolatedProperty(),
		windowProperty(),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// keys is validated before the pane is resolved, and the order matters:
		// resolution can CREATE a pane, and a call that is going to be rejected
		// for a missing argument must not leave a new split behind.
		keys, err := req.RequireString("keys")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		tgt, err := sl.resolveSlot(ctx, req, paneArgSpec{})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		literal := req.GetBool("literal", true)
		enter := req.GetBool("enter", false)
		submit, err := sl.sendValidated(ctx, tgt.Ref, keys, literal, enter)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to send keys",
				fmt.Errorf("slot %d: %w", tgt.Slot, err)), nil
		}
		res, err := jsonResult(sentKeys{
			slotResolution: slotResolution{Slot: tgt.Slot, Created: creating(tgt.Created)},
			Submit:         submit,
		})
		if err == nil && res != nil && !res.IsError && submit == submitUnconfirmed {
			res.Content = append(res.Content, mcp.NewTextContent(unconfirmedSubmitNote))
		}
		return res, err
	})
}

// ---- run-in-repl ----

func registerRunInREPL(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("run-in-repl",
		mcp.WithDescription("Send input to a running REPL and wait for the prompt to reappear, "+
			"then return the output. Works with Python, Node, psql, bash, etc. With no slot it "+
			"talks to helper slot 1, which is where a REPL started by start-and-watch or "+
			"execute-command is running."),
		mcp.WithString("input",
			mcp.Required(),
			mcp.Description("Command or expression to send to the REPL"),
		),
		mcp.WithString("promptPattern",
			mcp.Required(),
			mcp.Description("Regex matching the REPL prompt (e.g. \">>> \", \"\\\\$ \", \"postgres=#\")"),
		),
		mcp.WithNumber("timeout",
			mcp.Description("Seconds to wait for prompt to reappear (default 10; "+waitDescription()+")"),
		),
		slotProperty(),
		isolatedProperty(),
		windowProperty(),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Every required argument is validated, and the prompt regex compiled,
		// before the pane is resolved: resolution can create a pane, and a call
		// rejected for a bad argument must not leave one behind.
		input, err := req.RequireString("input")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		promptStr, err := req.RequireString("promptPattern")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		timeoutSecs, clamped, err := parseWait(req, "timeout", 10)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		promptRe, err := regexp.Compile(trimPromptSpaces(promptStr))
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid promptPattern %q: %v", promptStr, err)), nil
		}

		tgt, err := sl.resolveSlot(ctx, req, paneArgSpec{})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		pane := tgt.Ref
		res := slotResolution{Slot: tgt.Slot, Created: creating(tgt.Created)}

		// Capture baseline content before sending input.
		baseline, _ := pollCapture(ctx, sl.b, pane)

		// Record the initial foreground command BEFORE sending input
		// so we can detect REPL exit (foreground command change).
		initialState, _ := sl.b.Foreground(ctx, pane)
		initialCmd := ""
		if initialState != nil {
			initialCmd = initialState.ForegroundCmd
		}

		// Send the input with Enter. Into a running REPL this passes straight
		// through; into a shell it is validated like any other typed line.
		if _, err := sl.sendValidated(ctx, pane, input, true, true); err != nil {
			return mcp.NewToolResultErrorFromErr("failed to send input",
				fmt.Errorf("slot %d: %w", tgt.Slot, err)), nil
		}

		// Every return after this point carries the clamp note when the
		// timeout was cut down.
		answer := func(r replResult) (*mcp.CallToolResult, error) {
			out, err := jsonResult(r)
			return withClampNote(out, err, "timeout", clamped)
		}

		deadline := time.Now().Add(time.Duration(timeoutSecs) * time.Second)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()

		var lastNewContent string
		for {
			select {
			case <-ctx.Done():
				return mcp.NewToolResultError("context cancelled waiting for REPL prompt"), nil
			case tick := <-ticker.C:
				// The deadline comes first, before any capture: a capture
				// that keeps failing continues the loop, and must not keep
				// it running past the deadline.
				if tick.After(deadline) {
					return answer(replResult{
						slotResolution: res,
						Output:         fmt.Sprintf("[timeout after %ds]\n%s", timeoutSecs, lastNewContent),
					})
				}
				output, err := pollCapture(ctx, sl.b, pane)
				if err != nil {
					// Pane may have been destroyed — check if process exited.
					paneState, _ := sl.b.Foreground(ctx, pane)
					if paneState != nil && !paneState.IsAlive {
						return answer(replResult{
							slotResolution: res,
							Output:         lastNewContent,
							Exited:         true,
						})
					}
					continue
				}
				// Use diffContent to find lines added after the baseline.
				newContent := diffContent(baseline, output)
				lastNewContent = newContent
				// Match line-by-line from the end.
				contentLines := strings.Split(newContent, "\n")
				for i := len(contentLines) - 1; i >= 0; i-- {
					if promptRe.MatchString(contentLines[i]) {
						// Found the prompt at line i. Return everything before it.
						result := strings.TrimSpace(strings.Join(contentLines[:i], "\n"))
						return answer(replResult{
							slotResolution: res,
							Output:         result,
						})
					}
				}

				// Check if the REPL process has exited.
				paneState, _ := sl.b.Foreground(ctx, pane)
				if paneState != nil {
					if !paneState.IsAlive || (initialCmd != "" && paneState.ForegroundCmd != initialCmd) {
						return answer(replResult{
							slotResolution: res,
							Output:         strings.TrimSpace(newContent),
							Exited:         true,
						})
					}
				}
			}
		}
	})
}

// ---- execute-command ----

func registerExecuteCommand(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("execute-command",
		// This tool used to answer "paneId is required", and that refusal is
		// exactly the incident this design comes from: an agent told it may not
		// run a command without naming a pane goes looking for $TMUX_PANE and
		// starts driving raw tmux. It delivers keystrokes like send-keys does, so
		// it resolves like send-keys does.
		mcp.WithDescription("Run a shell command in a helper pane and wait for it to complete. "+
			"Returns the output and the exit code. The output keeps at most the last 1000 lines; "+
			"when the command printed more, hasEarlier is true and the earlier lines are read with "+
			"capture-pane at offset earlierOffset, a page at a time, each page naming the offset of "+
			"the next. totalLines is the whole output's line count, or null when its start is no "+
			"longer in the pane's history. A slot where a command this server started is still "+
			"running (one that timed out, or one start-and-watch started) gets nothing typed and "+
			"answers that it is busy: wait for that command with watch-pane, or interrupt it with "+
			"send-keys. In a slot running a program started some other way, such as ssh or a REPL, "+
			"the command is typed as that program's input, and there is no exit code. "+
			"With no slot the command runs in helper "+
			"slot 1, a pane beside the agent that is created on first use and reused after that "+
			"— never the agent's own pane or one the user opened."),
		mcp.WithString("command",
			mcp.Required(),
			mcp.Description("Shell command to execute"),
		),
		mcp.WithNumber("timeoutSeconds",
			mcp.Description("Maximum seconds to wait for the command to complete before returning "+
				fmt.Sprintf("with timedOut:true and partial output (default %d; ", maxWaitSeconds)+
				waitDescription()+")"),
		),
		slotProperty(),
		isolatedProperty(),
		windowProperty(),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// command first: resolution can create a pane, and a call that will be
		// rejected for a missing argument must not leave a split behind.
		command, err := req.RequireString("command")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		timeoutSecs, clamped, err := parseWait(req, "timeoutSeconds", maxWaitSeconds)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		// This is the ONE tool that allows isolated with no slot, and the reason
		// is that it is the one tool whose work is over when it returns: a
		// command runs to completion and its output comes back. Nothing is left
		// running, so nothing needs a number to be reached by again.
		tgt, ephemeral, err := sl.resolveSlotOrEphemeral(ctx, req, paneArgSpec{AllowEphemeral: true})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// The timeout is applied after resolution so that it bounds the
		// command, as it always has, rather than the pane creation that may
		// precede it.
		ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSecs)*time.Second)
		defer cancel()

		if ephemeral {
			res, err := runOneShot(ctx, sl, command)
			return withClampNote(res, err, "timeoutSeconds", clamped)
		}

		unlock, err := sl.claimForCommand(ctx, tgt)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to execute command",
				fmt.Errorf("slot %d: %w", tgt.Slot, err)), nil
		}
		defer unlock()
		sl.retitleForCommand(ctx, tgt, command)
		outcome, err := sl.execLocked(ctx, tgt.Ref, command)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to execute command",
				fmt.Errorf("slot %d: %w", tgt.Slot, err)), nil
		}
		res, err := execToolResult(execResult{
			slotResolution: slotResolution{Slot: tgt.Slot, Created: creating(tgt.Created)},
			Output:         outcome.Output,
			ExitCode:       outcome.ExitCode,
			TimedOut:       outcome.TimedOut,
			outputFields:   fieldsOf(outcome.Window),
		}, outcome)
		return withClampNote(res, err, "timeoutSeconds", clamped)
	})
}

// oneShotCleanupTimeout bounds the teardown of an ephemeral pane. It is short
// because it is one kill-pane against a pane we have just been talking to, and
// long enough that a busy machine still gets the command out.
const oneShotCleanupTimeout = 5 * time.Second

// runOneShot opens an invisible pane, runs one command in it, and destroys it —
// all inside this call, and with no registry entry at any point.
//
// The pane is never claimed, and that is deliberate rather than an omission: a
// slot marker is what makes a pane addressable again, and this pane must not be.
// The consequence is that list-slots cannot see it, which is why the leak this
// function could produce is caught by probing the isolated socket directly
// rather than by listing slots.
//
// # The pane is unclaimed, not invisible to teardown
//
// Being unclaimed does not put it out of reach of close-pane({slot:"all"}).
// sweepNamespaceLocked is namespace-scoped, not slot-scoped, precisely so that a
// pane left behind by a process that died before claiming one can still be
// reclaimed — and this pane is indistinguishable from that one while the command
// runs. mcp-go dispatches tool calls onto a worker pool, so a sweep on one worker
// kills an in-flight one-shot on another: the command is interrupted and this
// function reports "failed to execute command" for a command that was fine.
//
// It is a correctness wrinkle rather than a safety defect — the pane is ours
// either way, and tmux does not reuse pane ids within a server's lifetime, so
// the deferred Close cannot reach a stranger's pane. It is left open rather than
// locked shut because the alternatives are worse: holding slotMu across the Exec
// would block every other slot for the length of an arbitrary command, and
// claiming the pane to protect it would make it addressable, which is the one
// property this call must not have. What was fixed is the report — the sweep no
// longer describes this pane as one that "never finished claiming", which
// described a deliberate design as a crash.
//
// waitForShellReady is not optional. OpenIsolated takes no initial command, so
// the command would otherwise be sent into a shell that may still be sourcing
// its rc files — keystrokes delivered then can be dropped outright, which
// produces the worst failure this server can have: a command that looks sent,
// leaves a plausible pane, and never ran.
//
// The close runs on a context DETACHED from the caller's. The likeliest reason
// this handler is unwinding early is that the caller's context expired — a
// timeout is a documented outcome of this tool — and a kill issued on that same
// dead context is a command that does not run, leaving a live shell nobody can
// see, list or reach for the lifetime of the machine.
func runOneShot(ctx context.Context, sl *slots, command string) (*mcp.CallToolResult, error) {
	pane, err := sl.spawning(ctx, sl.b.OpenIsolated)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("failed to open a pane for the command", err), nil
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), oneShotCleanupTimeout)
		defer cancel()
		_ = sl.b.Close(closeCtx, pane)
		sl.forgetPane(pane)
	}()

	if err := sl.waitForShellReady(ctx, pane, newPaneReadyTimeout); err != nil {
		return mcp.NewToolResultErrorFromErr("failed to execute command", err), nil
	}

	outcome, err := sl.execInPane(ctx, pane, command)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("failed to execute command", err), nil
	}
	return execToolResult(oneShotResult{
		Output:     outcome.Output,
		ExitCode:   outcome.ExitCode,
		TimedOut:   outcome.TimedOut,
		TotalLines: outcome.Window.TotalLines,
	}, outcome)
}

// execToolResult is execute-command's result: the JSON every caller reads,
// then a text for each thing the JSON cannot say — the exit status could not
// be read, the pane's shell exited. The JSON keeps its shape; the notes ride
// beside it.
func execToolResult(v any, outcome *execOutcome) (*mcp.CallToolResult, error) {
	res, err := jsonResult(v)
	if err != nil || res == nil || res.IsError {
		return res, err
	}
	if outcome.StatusUnreadable {
		res.Content = append(res.Content, mcp.NewTextContent(statusUnreadableNote))
	}
	if outcome.ShellExited {
		res.Content = append(res.Content, mcp.NewTextContent(shellExitedNote))
	}
	for _, note := range outcome.Notes {
		res.Content = append(res.Content, mcp.NewTextContent(note))
	}
	return res, err
}

// ---- start-and-watch ----

func registerStartAndWatch(s *server.MCPServer, sl *slots, emitter *ChannelEmitter) {
	addAgenticTool(s, mcp.NewTool("start-and-watch",
		mcp.WithDescription("Start a command in a helper pane and monitor its output. Blocks until "+
			"the readiness pattern matches, a trigger fires, or the timeout expires; pattern is "+
			"optional, and with none the watch ends on its triggers (by default when the command "+
			"exits or prints an error). With no slot the command starts in helper slot 1, a "+
			"reusable pane beside the agent in the user's own window — so a dev server started "+
			"here stays visible and can be watched again later. In a slot the server opened, the "+
			"command runs in the slot's shell as if typed there, so cd and export persist and exit "+
			"ends the slot; in a pane the server did not start, or for a multi-line command, it "+
			"may run in a subshell (under fish, in a child fish) instead. The result's output is "+
			"at most the last 1000 lines; totalLines, hasEarlier and earlierOffset say what lies "+
			"above them, as for execute-command. A slot where a command this server started is "+
			"still running gets nothing typed and answers that it is busy, as for "+
			"execute-command. The result's exitStatus is \"exited\" "+
			"with the command's exitCode once it has ended, \"running\" while it runs, and "+
			"\"unknown\" when the server cannot know, for example when the command was typed into "+
			"a program other than the pane's shell; exitCode is null unless exitStatus is "+
			"\"exited\", and it is never a guessed 0. With the event \"exit\", \"unknown\" means that "+
			"the watch is over and no exit code could be read; detail says whether the shell is at "+
			"its prompt, the command ended or the pane is gone. When the status is missing and the "+
			"prompt is not recognised, the watch runs to its timeout, and detail then says that the "+
			"status is missing or unreadable. A terminal multiplexer that does not answer does not "+
			"end the watch; a timeout's detail says so when there was no answer at the end. "+
			"A command that reads a line under a prompt that looks "+
			"like the shell's (the same last word, and the same first word when the last one is "+
			"only a sign) is reported as a shell at its prompt while it still waits; once the read "+
			"is answered, a later watch-pane can still give the command's code. "+
			"exitStatus and exitCode describe the command "+
			"that the latest start-and-watch started in the slot; they say nothing about a command "+
			"the user typed later, or about input sent with send-keys."),
		mcp.WithString("command",
			mcp.Required(),
			mcp.Description("Command to start (e.g. \"npm run dev\")"),
		),
		mcp.WithString("pattern",
			mcp.Description("Optional regex indicating readiness (e.g. \"listening on|ready in|compiled successfully\"). With no pattern the watch ends on its triggers."),
		),
		mcp.WithString("mode",
			mcp.Description("Notification preset: quick (0.5s poll/1s or 10 lines), medium (1s poll/5s or 40 lines), slow (2s poll/30s or 100 lines), line (200ms poll/1 line), bunch (500ms poll/10 lines), screen (1s poll/40 lines). Default: quick"),
			mcp.Enum("quick", "medium", "slow", "line", "bunch", "screen"),
		),
		mcp.WithString("triggers",
			mcp.Description("Additional comma-separated trigger names beyond the readiness pattern. Options: exit, shell, user_input, error, bell, idle:N, pattern:REGEX. Default: \"exit,error\""),
		),
		mcp.WithNumber("timeout",
			mcp.Description("Max seconds to watch before giving up (default 60; "+waitDescription()+")"),
		),
		slotProperty(),
		isolatedProperty(),
		windowProperty(),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		command, err := req.RequireString("command")
		if err != nil {
			return nil, err
		}
		patternStr := req.GetString("pattern", "")

		modeName := req.GetString("mode", "quick")
		triggerSpec := req.GetString("triggers", "exit,error")
		wait, err := parseWatchWait(req, "timeout", 60)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		var re *regexp.Regexp
		if patternStr != "" {
			if re, err = regexp.Compile(patternStr); err != nil {
				return nil, fmt.Errorf("invalid pattern %q: %w", patternStr, err)
			}
		}

		// Resolution failures are reported as tool errors rather than as the
		// bare Go errors the rest of this handler returns, because the message
		// is the whole point: "no window to place a pane in" is an instruction to
		// the agent, and a transport error hides the text behind a -32603.
		tgt, err := sl.resolveSlot(ctx, req, paneArgSpec{})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		pane := tgt.Ref

		mode := resolveMode(modeName)

		// Build the trigger list: the readiness pattern, when there is one, is
		// first.
		var triggers []Trigger
		if re != nil {
			triggers = append(triggers, Trigger{
				Name: "pattern:" + patternStr,
				Check: func(_ context.Context, ms *MonitorState) (bool, string) {
					for _, line := range ms.NewLines {
						if re.MatchString(line) {
							return true, fmt.Sprintf("Ready — matched: %s", strings.TrimSpace(line))
						}
					}
					return false, ""
				},
			})
		}
		// Append additional triggers.
		triggers = append(triggers, parseTriggers(triggerSpec)...)

		// Snapshot the pane BEFORE sending, and hand that baseline to the
		// monitor. If the monitor took its own baseline it would do so after the
		// command had already been sent, and a command that finishes in under a
		// millisecond ("echo done") would have its output captured *into* the
		// baseline — never appearing as new content, never matching the readiness
		// pattern, and reported as a timeout despite having succeeded.
		unlock, err := sl.claimForCommand(ctx, tgt)
		if err != nil {
			// Nothing was typed: an answer for the agent, as execute-command
			// gives it, not a failure of the call.
			return mcp.NewToolResultError(fmt.Sprintf("slot %d: %v", tgt.Slot, err)), nil
		}
		baseline, err := (&watchBackend{Backend: sl.b}).Capture(ctx, pane, 0, false)
		if errors.Is(err, errNoAnswer) {
			unlock()
			return mcp.NewToolResultError(fmt.Sprintf("slot %d: %v, so nothing was typed", tgt.Slot, err)), nil
		}

		sl.retitleForCommand(ctx, tgt, command)
		echoes, start, err := sl.startCommand(ctx, tgt, command)
		unlock()
		if err != nil {
			return nil, fmt.Errorf("failed to send command: slot %d: %w", tgt.Slot, err)
		}

		// Passing the echoes lets the monitor drop the shell's echo of what was
		// typed, which would otherwise be the first line of new output and would
		// be matched by the error and pattern triggers. See dropEcho.
		//
		// This is a CREATING tool, so created is non-nil, and it goes in here
		// rather than being assigned to the result afterwards — see
		// monitorPaneFrom, where Emit fires before this function returns.
		result, err := monitorPaneFrom(ctx, s, sl.b, tgt, creating(tgt.Created), &baseline, echoes, start,
			sl.watchRun(tgt), mode, triggers, wait, emitter)
		if err != nil {
			return nil, err
		}
		return watchResultToToolResult(result)
	})
}

// ---- write-to-display ----

// registerWriteToDisplay writes text a HUMAN reads, which is the one thing that
// makes it different from send-keys: the model never sees what it wrote back.
//
// It resolves like every other keystroke-delivering tool, and it does so for the
// reason execute-command does: an agent told "paneId is required" goes looking
// for the terminal by other means — $TMUX_PANE and raw tmux — which is the
// failure this whole design exists to prevent.
func registerWriteToDisplay(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("write-to-display",
		mcp.WithDescription("Write text to a helper pane as a side-channel coaching display. The "+
			"user sees it in their terminal; the tool returns only the slot it wrote to, so the "+
			"text does not enter the model's context. With no slot the text goes to helper slot 1, "+
			"a pane beside the agent that is created on first use — never the agent's own pane or "+
			"one the user opened."),
		mcp.WithString("text",
			mcp.Required(),
			mcp.Description("Text to display in the pane"),
		),
		mcp.WithBoolean("clear",
			mcp.Description("Clear the pane before writing (default false). On a pane the server created this also wipes whatever is sitting unsubmitted in its line buffer, so each write replaces the last. On a pane the user opened it never does: a half-typed command line belongs to them, so the screen is redrawn around it and successive writes append instead."),
		),
		slotProperty(),
		isolatedProperty(),
		windowProperty(),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// text is validated before the pane is resolved, and the order matters:
		// resolution can CREATE a pane, and a call that is going to be rejected
		// for a missing argument must not leave a new split behind.
		text, err := req.RequireString("text")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		tgt, err := sl.resolveSlot(ctx, req, paneArgSpec{})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		if req.GetBool("clear", false) {
			// The whole target goes in, not the pane. What the clear has to know
			// is whose pane this is, and the only trustworthy answer is the one
			// resolution already read under the lock — see clearForDisplay.
			if err := sl.clearForDisplay(ctx, tgt); err != nil {
				return mcp.NewToolResultErrorFromErr("failed to clear pane", err), nil
			}
		}

		if _, err := sl.sendValidated(ctx, tgt.Ref, text, true, false); err != nil {
			return mcp.NewToolResultErrorFromErr("failed to write to display",
				fmt.Errorf("slot %d: %w", tgt.Slot, err)), nil
		}
		return jsonResult(slotResolution{Slot: tgt.Slot, Created: creating(tgt.Created)})
	})
}

// clearForDisplay blanks a pane before write-to-display writes into it, and
// chooses its method from who owns the line it is about to disturb.
//
// # The hazard
//
// The original clear was C-u (kill line) followed by the `clear` command, and
// the C-u is not optional on a pane we made: write-to-display types literal text
// with no Enter, so the PREVIOUS write is still sitting in the shell's line
// editor, and without the kill it would be concatenated with the word "clear"
// and run as one garbage command.
//
// That was safe while the tool demanded an explicit paneId aimed at a display
// pane the agent had just split off. It stopped being safe the moment a bare
// write-to-display({text, clear:true}) began resolving to slot 1, because slot 1
// could be a pane the USER opened — older versions of this server took idle
// shells over as slots — and the line C-u destroys is then the command they were
// halfway through typing. Nothing outside the shell can see unsubmitted input,
// so the owner recorded for the pane is the only guide.
//
// # Why "skip the C-u but still send clear" is not the answer
//
// It is the obvious repair and it is worse, which is why it is written down
// rather than left to be rediscovered. Measured in a real shell: with
// `echo THE-USERS-HESITATED-COMMAND ` pending and unsubmitted, sending the
// literal word "clear" plus Enter did not clear anything — it appended to their
// line and RAN `echo THE-USERS-HESITATED-COMMAND clear`. Losing someone's typing
// is bad; pressing Enter on a command they deliberately had not submitted, with
// a word glued onto the end of it, is a different and larger category of wrong.
// The Enter is ours, so the consequences are ours.
//
// # What is done instead
//
// On the user's pane, neither key is sent. C-l is the line editor's redraw:
// readline and zle clear the screen and repaint the prompt with the buffer
// intact, executing nothing — verified with a pending `touch <sentinel>`, which
// survived the clear character for character and never ran. If the foreground
// process is not a line editor at all, ^L is a form feed, which is about as
// inert as a keystroke gets — and strictly less eventful than the coaching text
// this function is clearing the way for.
//
// The cost is honest and documented in the `clear` parameter: on the user's pane
// our own previous text also survives, so repeated writes append rather than
// replace. A display that grows is a worse display than one that refreshes, and
// still better than a tool that erases the user's work to look tidy.
//
// # Deciding whose pane it is
//
// The registry is the only thing that knows, and ownerAcquired is the one owner
// kind that means "the user opened this". The question is WHEN that answer is
// read, and this function used to get it wrong.
//
// The answer is carried in, not looked up. resolveSlot resolved this pane under
// slotMu from a registry read taken inside that hold, and paneTarget.Owner is
// that read. Asking again here — one lock-free record read, after the lock was
// released — reopens the exact race the lock exists to close. A concurrent
// close-pane on the same slot runs releaseAcquiredLocked, which wipes all three
// markers and leaves the pane ALIVE, handed back to the user. Land that between
// the resolution and the re-read and this function sees "no record", reads that
// as a pane nobody owns, and sends C-u + `clear` + Enter into a shell the user is
// once again typing in — destroying their line and pressing Enter on it. That is
// the cardinal failure this design exists to prevent, reached through the one
// tool whose entire purpose is to be helpful.
//
// Carrying the locked answer forward is sound, not merely better, because it
// removes the only dangerous direction and leaves harmless ones:
//
//   - Captured "acquired" → C-l, which is safe whatever has happened since. The
//     line editor repaints and executes nothing, and against a pane that has
//     since died the send simply fails.
//   - Captured "agent" → the pane was one this server created, and the only
//     thing a concurrent close-pane does to one of those is KILL it. Release —
//     the path that hands a pane back to the user — runs for acquired records
//     only, so an agent-owned pane never becomes the user's between our two
//     statements. The worst case is keystrokes sent at a pane that is gone,
//     which fails and is reported.
//
// The dangerous direction is only ever "thought it was ours, it is actually
// theirs", and a value read while the slot was held cannot produce it.
//
// # An isolated pane needs no special case, and that is the point
//
// Every isolated pane is ownerAgent — nothing on that socket was opened by a
// user — so the destructive branch is the one it takes, and correctly: there
// is no half-typed command line of
// anyone's to destroy. The rule is stated in terms of OWNERSHIP rather than
// visibility, which is why the invisible case needed no clause of its own.
func (s *slots) clearForDisplay(ctx context.Context, tgt paneTarget) error {
	if !clearKillsTheLine(tgt.Owner) {
		return s.b.SendKeys(ctx, tgt.Ref, "C-l", false, false)
	}
	if err := s.b.SendKeys(ctx, tgt.Ref, "C-u", false, false); err != nil {
		return err
	}
	if err := s.b.SendKeys(ctx, tgt.Ref, "clear", false, true); err != nil {
		return err
	}
	// Brief pause so the clear completes before we write. Only the shell-command
	// path needs it: `clear` is a fork and exec that repaints the pane
	// asynchronously, while C-l is handled by the line editor in the same input
	// stream and cannot be overtaken by what we send next.
	time.Sleep(150 * time.Millisecond)
	return nil
}

// clearKillsTheLine is the whole decision above, as a function of what is known
// about the pane. It is separated from the keystrokes so the rule can be tested
// for what it CHOOSES rather than through a real pane and a real race — see
// TestClearDecisionNeverKillsALineOnEvidenceItDoesNotHave.
//
// The bySlot parameter is gone: every target is resolved by slot now, so the
// branch it distinguished — a pane the caller named, where no record meant "a
// display pane you split off yourself" — is unreachable. What survives is the
// half that matters: destructive only on positive knowledge that this server
// made the pane. Acquired gets the redraw, and so does anything else — an owner
// kind this binary does not recognise, or an empty value some future resolution
// path forgot to fill in. Sending C-l to a pane we own costs a repaint. Sending
// C-u to a pane the user owns costs their work, so the default when we are
// unsure has to be the repaint.
func clearKillsTheLine(owner string) bool { return owner == ownerAgent }

// ---- open-pane ----

func registerOpenPane(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("open-pane",
		// direction and size are gone with paneId. They only ever applied when
		// the caller named the pane to SPLIT, and on the slot path the server
		// decides the placement — beside the agent for slot 1, stacked under it
		// for slot 2, and so on. A caller cannot ask for a layout it is not
		// looking at.
		mcp.WithDescription("Get a pane to work in. A slot is one of three kinds: beside the agent, "+
			"in the window the user is already looking at (the default); in a window of its own "+
			"(window:true: a new window or tab in the user's terminal session, "+
			"named agent:N, without moving the user's focus); or isolated, where nobody can see it "+
			"(isolated:true). With no arguments it returns helper slot 1, creating it if needed; "+
			"slot:2, slot:3 … give further panes. Repeated calls for the same slot return the SAME "+
			"pane (created:false), so a process started there is still there next time; isolated "+
			"and window in the response say which kind it is. label names the slot on screen. "+
			"layout:\"agent-grid\" lays the agent's slots beside it out as a grid and keeps it that "+
			"way after every open and close; the response's layout is the window's mode, and "+
			"layoutApplied:false comes with layoutDetail saying why the grid was not applied. The "+
			"slot still opens either way."),
		slotProperty(),
		isolatedProperty(),
		windowProperty(),
		layoutProperty(),
		labelProperty(),
		mcp.WithString("borrow",
			mcp.Description("A ref from list-panes, such as \"p3\": lend that pane of the user's to this "+
				"agent as a slot (the slot given, or the lowest free from 2). It must be at a shell "+
				"prompt. Nothing is typed into it when it is borrowed, and close-pane gives it back "+
				"without closing or interrupting it."),
		),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if ref := req.GetString("borrow", ""); ref != "" {
			for _, arg := range []string{"isolated", "window", "layout"} {
				if _, ok := req.GetArguments()[arg]; ok {
					return mcp.NewToolResultError(fmt.Sprintf("borrow takes a pane as it is; %s does not apply", arg)), nil
				}
			}
			slot, err := sl.borrowPane(ctx, ref, req.GetInt("slot", 0))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonResult(openedPane{
				slotResolution: slotResolution{Slot: slot, Created: creating(false)},
				Borrowed:       true,
			})
		}
		tgt, outcome, err := sl.resolveSlotWithLayout(ctx, req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(openedPane{
			slotResolution: slotResolution{Slot: tgt.Slot, Created: creating(tgt.Created)},
			Isolated:       tgt.Isolated,
			Window:         tgt.Window,
			Layout:         string(outcome.Mode),
			LayoutApplied:  outcome.Applied,
			LayoutDetail:   outcome.Detail,
		})
	})
}

// trimPromptSpaces drops the spaces at the end of a prompt pattern. The screen
// is read with each line's trailing spaces trimmed, so a prompt such as ">>> "
// never shows its last space, and a pattern that asks for it never matches.
// Spaces before a closing "$" go too. An escaped space is kept, since dropping
// only the space would leave a dangling backslash, and a pattern of spaces
// alone is left as it is.
func trimPromptSpaces(pattern string) string {
	body, anchor := pattern, ""
	if strings.HasSuffix(body, "$") && !strings.HasSuffix(body, `\$`) {
		body, anchor = body[:len(body)-1], "$"
	}
	for strings.HasSuffix(body, " ") && !strings.HasSuffix(body, `\ `) {
		body = body[:len(body)-1]
	}
	if strings.TrimSpace(body) == "" {
		return pattern
	}
	return body + anchor
}

// ---- capture-pane ----

func registerCapturePane(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("capture-pane",
		mcp.WithDescription("Capture terminal text content from a helper pane as plain text. "+
			"Preferred tool for reading command output, logs, and text-based terminal content. Use "+
			"screenshot-pane only when visual rendering (colors, layout, TUI graphics) matters. "+
			"With no slot it reads helper slot 1, the pane this agent runs commands in. Reading a "+
			"slot that has not been opened is an error, not an empty pane."),
		mcp.WithNumber("lines",
			mcp.Description("Without offset: the last N lines of the pane's text, wrapped rows joined "+
				"(at most 1000). With offset: how many rows the page covers (default and most 1000). "+
				"Omit both for the visible screen."),
		),
		mcp.WithNumber("offset",
			mcp.Description("Rows above the pane's last row where the read ends; 0 is the bottom. A read "+
				"that leaves rows above it returns earlierOffset, the offset that reads the rows just "+
				"above. Offset reads are plain text."),
		),
		mcp.WithBoolean("colors",
			mcp.Description("Preserve ANSI color escape sequences (reads without offset)"),
		),
		slotProperty(),
		// No readOnlyHint, deliberately, and this is the one place the reason is
		// written out in full — screenshot-pane, pane-state, watch-pane and
		// list-slots point here.
		//
		// A read does not split the user's window or open a pane, because a
		// missing slot is an error. The annotation still cannot go on, for a
		// smaller and sharper reason. A lookup REPAIRS the registry on its way
		// past, exactly as resolution does: it clears a stale slot marker off this
		// server's own pane (set-option), and duplicate healing can RELEASE a
		// loser under an acquired record, which sends C-c into a pane the user
		// opened.
		//
		// readOnlyHint is a licence for a client to skip confirmation, to
		// prefetch, or to batch. None of those may sit on a call that can
		// interrupt something the user is running, however rare the path.
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		tgt, err := sl.resolveSlot(ctx, req, paneArgSpec{NoCreate: true})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		lines := req.GetInt("lines", 0)
		colors := req.GetBool("colors", false)
		_, paged := req.GetArguments()["offset"]
		offset := req.GetInt("offset", 0)
		if paged && offset < 0 {
			return mcp.NewToolResultError("offset must be 0 or more"), nil
		}
		if paged || (lines > 0 && !colors) {
			return sl.capturePage(ctx, tgt, paged, offset, lines)
		}
		// A full-screen program draws on the alternate screen, which keeps no
		// history. tmux still returns the history of the screen underneath
		// for a read that asks for lines above, so the shell's old output
		// would come back mixed with the program's screen as if both were
		// showing. The program's screen alone is read instead, and the result
		// says why the history is missing.
		alternate := false
		if lines > 0 {
			if on, err := sl.b.AlternateScreen(ctx, tgt.Ref); err == nil && on {
				alternate, lines = true, 0
			}
		}
		content, err := sl.b.Capture(ctx, tgt.Ref, min(lines, pageRowLimit), colors)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to capture pane", err), nil
		}
		// The text body is returned untouched. This is the one tool whose entire
		// contract is "the pane's exact content", so prepending a header would
		// corrupt the answer and break every assertion anyone has written against
		// it. The slot rides alongside in structuredContent, which costs the text
		// nothing, and so does the text itself: a client that shows only
		// structuredContent would otherwise drop the one thing this tool returns.
		// See slotContent.
		res := mcp.NewToolResultText(content)
		res.StructuredContent = slotContent{Slot: tgt.Slot, Content: content}
		if alternate {
			res.Content = append(res.Content, mcp.NewTextContent(fmt.Sprintf(alternateScreenNote, tgt.Slot)))
		}
		return res, nil
	})
}

// captureLockWait is how long a read waits for a call already working in the
// same pane.
const captureLockWait = 3 * time.Second

// pageContent is capture-pane's structuredContent for a read by lines or
// offset: the text, and where it sits among the pane's rows.
type pageContent struct {
	Slot    int    `json:"slot"`
	Content string `json:"content"`
	// Offset is where the read ended, in rows above the pane's last row.
	Offset int `json:"offset"`
	// Rows is how many rows the returned lines cover.
	Rows int `json:"rows"`
	// TotalLines is how many rows the pane holds.
	TotalLines    int  `json:"totalLines"`
	HasEarlier    bool `json:"hasEarlier"`
	EarlierOffset *int `json:"earlierOffset,omitempty"`
	// PartialFirstLine is set when the first line is the end of a longer line
	// that began above the read.
	PartialFirstLine bool `json:"partialFirstLine,omitempty"`
}

// capturePage reads a page by rows (offset given) or the last lines (lines
// alone), under the pane's lock, so no command typed by another call moves
// the rows between the reads one page takes.
func (s *slots) capturePage(ctx context.Context, tgt paneTarget, paged bool, offset, lines int) (*mcp.CallToolResult, error) {
	if on, err := s.b.AlternateScreen(ctx, tgt.Ref); err == nil && on {
		if paged {
			return mcp.NewToolResultError(errOffsetAlternate.Error()), nil
		}
		content, err := s.b.Capture(ctx, tgt.Ref, 0, false)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("failed to capture pane", err), nil
		}
		res := mcp.NewToolResultText(content)
		res.StructuredContent = slotContent{Slot: tgt.Slot, Content: content}
		res.Content = append(res.Content, mcp.NewTextContent(fmt.Sprintf(alternateScreenNote, tgt.Slot)))
		return res, nil
	}
	lockCtx, cancel := context.WithTimeout(ctx, captureLockWait)
	unlock, err := s.locks.lock(lockCtx, tgt.Ref)
	cancel()
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	defer unlock()

	var read captureRead
	if paged {
		if lines <= 0 {
			lines = pageRowLimit
		}
		read, err = readPage(ctx, s.b, tgt.Ref, offset, lines)
	} else {
		read, err = readLastLines(ctx, s.b, tgt.Ref, min(lines, pageRowLimit))
	}
	if err != nil {
		return mcp.NewToolResultErrorFromErr("failed to capture pane", err), nil
	}
	content := strings.Join(read.Lines, "\n")
	pc := pageContent{Slot: tgt.Slot, Content: content, Offset: read.Offset, Rows: read.Rows,
		TotalLines: read.Total, HasEarlier: read.hasEarlier(), PartialFirstLine: read.Partial}
	res := mcp.NewToolResultText(content)
	var notes []string
	if read.Partial {
		notes = append(notes, partialFirstLineNote)
	}
	if pc.HasEarlier {
		next := read.Offset + read.Rows
		pc.EarlierOffset = &next
		notes = append(notes, earlierNote(next))
	}
	if read.Moved {
		notes = append(notes, panePrintedNote)
	}
	for _, n := range notes {
		res.Content = append(res.Content, mcp.NewTextContent(n))
	}
	res.StructuredContent = pc
	return res, nil
}

// alternateScreenNote rides beside a capture that asked for history while the
// slot showed a full-screen program.
const alternateScreenNote = "slot %d is showing a full-screen program on its alternate screen, " +
	"which has no history, so this is the program's screen only; the lines of history asked for " +
	"belong to the shell underneath and were left out"

// ---- screenshot-pane ----

func registerScreenshotPane(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("screenshot-pane",
		mcp.WithDescription("Render a visual PNG screenshot of a helper pane with full ANSI "+
			"colors, styles, and layout via xterm.js. Returns an image the model can see. Use ONLY "+
			"when visual appearance matters (TUI layouts, color-coded output, ANSI art). For "+
			"reading text content, prefer capture-pane instead. With no slot it renders helper "+
			"slot 1. Rendering a slot that has not been opened is an error, not a blank image."),
		mcp.WithString("theme",
			mcp.Description(`Color theme: "dark" (default) or "light"`),
			mcp.Enum("dark", "light"),
		),
		mcp.WithString("output",
			mcp.Description(`Output mode: default returns a PNG image; "browser" opens in system browser; "html" returns raw HTML as text`),
			mcp.Enum("browser", "html"),
		),
		slotProperty(),
		// No readOnlyHint: a lookup repairs the registry on its way past and can
		// send C-c into a pane it releases. See capture-pane for the full reason.
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		tgt, err := sl.resolveSlot(ctx, req, paneArgSpec{NoCreate: true})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		theme := req.GetString("theme", "dark")
		output := req.GetString("output", "")

		// The slot goes in as well as the handle: the image caption names the
		// pane to the model, and the slot is the only name this contract has.
		res, err := handleScreenshotPane(ctx, sl.b, tgt.Ref, tgt.Slot, theme, output)
		if err != nil {
			return res, err
		}
		// html, browser and the PNG fallback answer in text, which goes into
		// structuredContent with the slot; an image goes there as the slot alone,
		// and an error not at all. See textStructured.
		if sc := textStructured(res, tgt.Slot); sc != nil {
			res.StructuredContent = sc
		}
		return res, nil
	})
}

// ---- pane-state ----

func registerPaneState(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("pane-state",
		mcp.WithDescription("Get native OS-level process state for a helper pane. Returns whether "+
			"the foreground process is alive and whether it is waiting for user input (detected "+
			"via OS-level process inspection, not regex). The pids are OS pids. With no slot it "+
			"inspects helper slot 1. Asking about a slot that has not been opened is an error, "+
			"and a slot whose process has exited answers isAlive:false rather than erroring."),
		slotProperty(),
		// No readOnlyHint: see capture-pane.
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		tgt, err := sl.resolveSlot(ctx, req, paneArgSpec{NoCreate: true})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		state, err := sl.b.Foreground(ctx, tgt.Ref)
		if err != nil {
			// The adapter reports a vanished pane as a sentinel rather than a
			// sentence, because it cannot know the slot number and this handler
			// can. That is the whole reason errPaneGone exists.
			if errors.Is(err, errPaneGone) {
				return mcp.NewToolResultError(fmt.Sprintf(
					"slot %d has no live pane; open it with open-pane or by running something in it",
					tgt.Slot)), nil
			}
			return mcp.NewToolResultErrorFromErr("failed to get pane state", err), nil
		}
		return jsonResult(paneStateResult{PaneState: state, slotRef: slotRef{Slot: tgt.Slot}})
	})
}

// ---- watch-pane ----

func registerWatchPane(s *server.MCPServer, sl *slots, emitter *ChannelEmitter) {
	addAgenticTool(s, mcp.NewTool("watch-pane",
		mcp.WithDescription("Monitor a helper pane using smart triggers. Blocks until a trigger "+
			"fires or the timeout expires. With no slot it watches helper slot 1, which is where "+
			"start-and-watch and execute-command run by default. Watching a slot that has not been "+
			"opened is an error: use start-and-watch to open one and watch it in a single call. "+
			"The result's output is at most the last 1000 lines the pane printed while it was "+
			"watched; totalLines, hasEarlier and earlierOffset say what lies above them, and "+
			"capture-pane at offset earlierOffset reads it. "+
			"The result's exitStatus and exitCode are as start-and-watch describes them: they "+
			"describe the command that the latest start-and-watch started in the slot."),
		mcp.WithString("mode",
			mcp.Description("Notification preset: quick (0.5s poll/1s or 10 lines), medium (1s poll/5s or 40 lines), slow (2s poll/30s or 100 lines), line (200ms poll/1 line), bunch (500ms poll/10 lines), screen (1s poll/40 lines). Default: medium"),
			mcp.Enum("quick", "medium", "slow", "line", "bunch", "screen"),
		),
		mcp.WithString("triggers",
			mcp.Description("Comma-separated trigger names. Options: exit, shell, user_input, error, bell, idle:N (N seconds), pattern:REGEX. Default: \"exit,user_input,error\""),
		),
		mcp.WithNumber("timeout",
			mcp.Description("Max seconds to watch before giving up (default 60; "+waitDescription()+")"),
		),
		slotProperty(),
		// No readOnlyHint: see capture-pane.
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		modeName := req.GetString("mode", "medium")
		triggerSpec := req.GetString("triggers", "")
		wait, err := parseWatchWait(req, "timeout", 60)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// A multiplexer that hangs must not hold the call before it has begun
		// to watch, nor the lock that every lookup of a slot takes. The limit is
		// the same whatever the watch's own timeout is.
		findCtx, cancel := lookContext(ctx, lookLimit)
		tgt, err := sl.resolveSlot(findCtx, req, paneArgSpec{NoCreate: true})
		if err != nil && ctx.Err() == nil && findCtx.Err() != nil {
			err = errNoAnswer
		}
		cancel()
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		mode := resolveMode(modeName)
		triggers := parseTriggers(triggerSpec)

		// created is nil: this is a READING tool, and a field that is
		// structurally always false would teach the model that a read might
		// create. The key is absent from the response entirely.
		result, err := monitorPane(ctx, s, sl.b, tgt, mode, triggers, wait, emitter, sl.watchRun(tgt))
		if err != nil {
			return nil, err
		}
		return watchResultToToolResult(result)
	})
}

// ---- close-pane ----

// registerClosePane is the owner-aware inverse of resolveHelper, and the reason
// it can exist at all is that it knows the difference between a pane the server
// made and one the user opened.
//
// A pane WITH a perfectly valid agent-owned record is refused when it is the
// pane this server is running in. A subagent started into an outer agent's split
// inherits exactly such a record, so "the record proves it is mine to close" is
// true and still fatal. That guard lives in closeHelperLocked, where every
// present and future teardown path inherits it; see there for the whole story.
//
// A slot that holds nothing is not an error. "Close slot 2" when slot 2 was
// never opened is a request that has already been satisfied, and answering
// {"action":"none"} lets an agent tear down unconditionally at the end of a task
// without first checking what it opened.
//
// The handler itself only parses. Both forms are executed by closePanes, under
// one slotMu hold, because teardown mutates the state resolution reads.
func registerClosePane(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("close-pane",
		mcp.WithDescription("Close a helper pane the agent is finished with. Panes this server "+
			"created are killed; a pane the user opened is never killed — it is interrupted (C-c) "+
			"and released. With no arguments it closes helper slot 1; slot:\"all\" "+
			"closes every slot this agent session holds, of every kind: beside the agent, in a "+
			"window of its own, and isolated. A window slot's window goes with it unless the user "+
			"opened a pane there too. Closing a slot that was never opened is not an error."),
		closeSlotProperty(),
		mcp.WithDestructiveHintAnnotation(true),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		slot, all, hasSlot, err := parseCloseSlotArg(req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if !hasSlot {
			slot = slotDefault
		}

		// The handler parses and hands over; both forms are performed inside a
		// single slotMu hold in closePanes, because teardown mutates the state
		// resolution reads and a close that ran outside the lock would race a
		// concurrent send-keys into the pane it is destroying.
		entries, err := sl.closePanes(ctx, closeSelector{All: all, Slot: slot})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(entries)
	})
}

// ---- list-slots ----

func registerListSlots(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("list-slots",
		mcp.WithDescription("List the helper slots this agent session has open, with what is "+
			"running in each. origin is \"created\" for a pane this server opened and \"adopted\" "+
			"for a shell of the user's that an earlier version took over, \"borrowed\" for a pane lent with "+
			"open-pane borrow; isolated marks the panes "+
			"nobody can see, window the slots in a window of their own, and a slot with neither is "+
			"beside the agent. Only this session's slots are listed: panes belonging to other "+
			"agents or earlier sessions, and the user's own panes, are not — this is what THIS "+
			"agent has, not what is on screen."),
		// No readOnlyHint, and here the reason is not the one capture-pane gives.
		// Reading the registry is mildly MUTATING by design: it clears a stale
		// slot marker off this server's own pane and heals duplicate claims,
		// which can send C-c into a pane of the user's it is releasing. See
		// listSlotsLocked.
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// list-slots answers for every slot, so a slot argument is a caller
		// belief this tool cannot honour — see rejectPaneArgs.
		if err := rejectPaneArgs(req); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		listings, err := sl.listSlots(ctx)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(listings)
	})
}

// ---- notify ----

func registerNotify(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("notify",
		// The clarification is not decoration. This tool used to be called
		// display-message, which is also the name of a tmux command that is a
		// FORMAT QUERY — the exact command the agent in the incident behind this
		// design shelled out to run, after reading the tool's name and assuming
		// it could answer questions. The rename removes the collision; the
		// sentence stays, because the assumption it corrects is about what the
		// verb suggests, not only about the name.
		mcp.WithDescription("Show a transient notification to the user. This is a one-way "+
			"notification, NOT a query: it cannot tell you anything about panes or slots. To ask "+
			"questions about the terminal use pane-state, list-slots or capture-pane."),
		mcp.WithString("message",
			mcp.Required(),
			mcp.Description("Message to show the user"),
		),
		mcp.WithNumber("duration",
			mcp.Description("How long the message stays up, in seconds (default 3)"),
		),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// The message goes to the user's status line, never to a pane, so a
		// slot argument is a belief this tool cannot honour — see rejectPaneArgs.
		if err := rejectPaneArgs(req); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		message, err := req.RequireString("message")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		durationSecs := req.GetInt("duration", 3)

		if err := sl.b.Notify(ctx, message, time.Duration(durationSecs)*time.Second); err != nil {
			return mcp.NewToolResultErrorFromErr("failed to display message", err), nil
		}
		return mcp.NewToolResultText("Message displayed"), nil
	})
}
