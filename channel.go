package main

import (
	"context"
	"fmt"

	"github.com/mark3labs/mcp-go/server"
)

// channelInstructions is injected as server instructions when channel mode is enabled.
const channelInstructions = `This terminal server is running in channel mode.

You will receive proactive notifications for helper-pane events via
notifications/claude/channel. Each notification includes:
  - content: human-readable event summary (plain string)
  - meta.slot: the helper slot where the event occurred
  - meta.event: event type (exit, error, user_input, shell, idle:N,
                            bell, pattern:<regex>, timeout)
  - meta.detail: explanation of what triggered the event
  - meta.exitStatus: exited, running or unknown, for the command the latest
                    start-and-watch started in the slot
  - meta.exitCode: the exit code, present only when it is known: the
                  command's, or that of a pane whose process exited
  - meta.isAlive: whether the process is still running

When you receive a channel notification:
1. Identify which slot and what event occurred.
2. For exit events: check the exit code; 0 = success, non-zero = failure.
3. For error events: the output matched an error pattern; read the slot.
4. For user_input events: a process is waiting for stdin; decide whether to
   send input via send-keys or kill the process.
5. For timeout events: your watch-pane call expired; consider re-watching
   or capturing the slot directly.

Every tool addresses a pane by its slot number, so meta.slot is what you pass
back to capture-pane, send-keys or close-pane. Use capture-pane or watch-pane
to get current output when needed.`

// ChannelEmitter sends channel notifications to the connected Claude Code client.
// When disabled, all methods are no-ops so callers need no conditional logic.
type ChannelEmitter struct {
	enabled bool
	s       *server.MCPServer
}

// newChannelEmitter creates an emitter. When channelMode is false the
// returned emitter's Emit method is always a no-op.
func newChannelEmitter(channelMode bool, s *server.MCPServer) *ChannelEmitter {
	return &ChannelEmitter{enabled: channelMode, s: s}
}

// Emit sends a notifications/claude/channel notification for the given result.
// Safe to call on a nil or disabled emitter.
func (e *ChannelEmitter) Emit(ctx context.Context, result *WatchResult) {
	if e == nil || !e.enabled {
		return
	}
	params := map[string]any{
		"content": channelText(result),
		"meta":    channelMeta(result),
	}
	_ = e.s.SendNotificationToClient(ctx, "notifications/claude/channel", params)
}

// channelText returns the human-readable content string for a channel
// notification.
//
// It names the SLOT. This line used to read "tmux pane %3: …", and it is one of
// the four paths a pane id escaped through that no response type covers: a
// notification body is not a response struct, so nothing that marshalled
// response types could see it.
//
// A code is named only when it is known: the tracked command's own, or the
// status of a pane whose process has exited.
func channelText(r *WatchResult) string {
	if r.Event == "exit" {
		if r.ExitCode != nil {
			return fmt.Sprintf("slot %d: %s — command exited (code %d). %s",
				r.Slot, r.Event, *r.ExitCode, r.Detail)
		}
		if r.PaneState != nil && !r.PaneState.IsAlive {
			return fmt.Sprintf("slot %d: %s — process exited (code %d). %s",
				r.Slot, r.Event, r.PaneState.ExitCode, r.Detail)
		}
	}
	return fmt.Sprintf("slot %d: %s — %s", r.Slot, r.Event, r.Detail)
}

// channelMeta returns the structured meta object for a channel notification.
// All values are strings as required by the Claude Code channel spec.
func channelMeta(r *WatchResult) map[string]any {
	m := map[string]any{
		"slot":        fmt.Sprintf("%d", r.Slot),
		"event":       r.Event,
		"detail":      r.Detail,
		"elapsedSecs": fmt.Sprintf("%.2f", r.Elapsed),
	}
	if r.ExitStatus != "" {
		m["exitStatus"] = r.ExitStatus
	}
	if r.PaneState != nil {
		m["isAlive"] = fmt.Sprintf("%v", r.PaneState.IsAlive)
	}
	// exitCode is present only when it is known, never as a guessed 0.
	switch {
	case r.ExitCode != nil:
		m["exitCode"] = fmt.Sprintf("%d", *r.ExitCode)
	case r.PaneState != nil && !r.PaneState.IsAlive:
		m["exitCode"] = fmt.Sprintf("%d", r.PaneState.ExitCode)
	}
	return m
}
