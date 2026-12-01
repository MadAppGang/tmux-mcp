package main

import (
	"context"
	"errors"
	"fmt"
	"os"
)

// agentSession is the agent session this server serves, and every visible slot
// belongs to exactly one of them.
//
// A session is the process that started this server, named by its pid AND its
// start value, together with the pane the agent runs in. The plugin launches
// this binary directly, so that process is the agent's own: a reconnect, or a
// restart of this server by the same agent, keeps the same parent and so keeps
// the slots; a new agent in the same pane, an agent started inside a helper
// pane, or a one-shot agent started from a shell, is a different process and
// sees none of them.
//
// The pane alone is not an identity. A pane outlives the agent in it, so a new
// session in a reused pane would inherit the slots of the old one. Nor is the
// pid alone: pids are reused, and a later process that happened to get the
// same number would be handed slots it never opened. The start value is what
// makes the pair unique for the life of the machine.
//
// Isolated slots are not part of this. They live in a namespace keyed by this
// server process (see newNamespaceKey), and end with it.
type agentSession struct {
	pane  paneRef // where the agent runs: the anchor beside slots are stamped with
	pid   int     // the process that started this server
	start string  // that process's start value, raw, at the platform's precision

	// err is why no visible slot can be created for this session: its start
	// value could not be read, or the process had already gone. It is nil for a
	// session that can own slots.
	err error

	// watchParent is set when the session was read from this process's real
	// parent, which can then be checked again before a slot is created.
	watchParent bool
}

// The two refusals a visible creation can meet because the session is not
// known. Each names the way forward: an isolated slot needs no session.
const (
	sessionUnknownText = "cannot identify the agent session that started this server; use isolated: true"
	sessionEndedText   = "the agent session that started this server has ended; restart it"
)

var (
	errSessionUnknown = errors.New(sessionUnknownText)
	errSessionEnded   = errors.New(sessionEndedText)
)

// sessionHook, when set, replaces the parent process this server reads its
// session from: it answers the pid and the start value. It is nil in
// production. It exists so that one test process can play several agent
// sessions in one pane.
var sessionHook func() (pid int, start string, err error)

// identifyAgentSession reads the session once, at startup.
//
// There is no fallback. A start value that cannot be read leaves a session
// that owns nothing and may create no visible slot, rather than one keyed by
// the pid alone, because a pid alone is the identity a later process can be
// handed by accident. Reads and isolated slots are unaffected.
func identifyAgentSession(ctx context.Context, b Backend) agentSession {
	var s agentSession
	if pane, err := b.Self(ctx); err == nil {
		s.pane = pane
	}
	if sessionHook != nil {
		pid, start, err := sessionHook()
		switch {
		case err != nil || start == "":
			s.err = errSessionUnknown
		case pid <= 1:
			s.err = errSessionEnded
		default:
			s.pid, s.start = pid, start
		}
		return s
	}
	pid := os.Getppid()
	if pid <= 1 {
		// Re-parented to init: whatever started this server has already gone.
		s.err = errSessionEnded
		return s
	}
	start, err := processStartValue(pid)
	if err != nil || start == "" {
		s.err = errSessionUnknown
		return s
	}
	s.pid, s.start, s.watchParent = pid, start, true
	return s
}

// mark is the session's key as it is written on a slot: "<pid>.<start value>".
// It is opaque — compared for equality, never parsed — and its format differs
// per platform. A session that cannot own slots has no mark, and an empty mark
// matches nothing.
func (s agentSession) mark() string {
	if s.err != nil || s.pid <= 0 || s.start == "" {
		return ""
	}
	return fmt.Sprintf("%d.%s", s.pid, s.start)
}

// canCreate reports whether a visible slot may be created for this session
// now. A parent that has gone since startup leaves this server orphaned: it
// will exit when its stdin closes, and a slot it opened in the meantime would
// belong to a session nobody can return to.
func (s agentSession) canCreate() error {
	if s.err != nil {
		return s.err
	}
	if s.watchParent && os.Getppid() != s.pid {
		return errSessionEnded
	}
	return nil
}
