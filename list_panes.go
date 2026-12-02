package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ---- list-panes: every pane in the agent's own window ----
//
// list-slots says what this agent has; list-panes says what is on screen
// around it. Each pane gets a short ref, "p1", "p2", …, that names it for the
// rest of this server's life, so the agent can point at one of the user's panes
// (to borrow it) without ever seeing a multiplexer id.

// paneFacts is what the multiplexer knows about a pane beyond its process.
type paneFacts struct {
	Cwd   string
	Agent string
}

// refEntry is the pane a ref names, with the pid of the process the pane held
// when the ref was handed out: a ref names that process's pane, and a pane
// whose process changed is a different thing to borrow.
type refEntry struct {
	pane paneRef
	pid  int
}

// paneRefs hands out refs. A ref is never reused, and a pane keeps its ref
// while its process stays the same.
type paneRefs struct {
	mu     sync.Mutex
	next   int
	byRef  map[string]refEntry
	byPane map[paneRef]string
}

func newPaneRefs() *paneRefs {
	return &paneRefs{byRef: map[string]refEntry{}, byPane: map[paneRef]string{}}
}

// refFor is the pane's ref, a new one when the pane is new or its process
// changed.
func (r *paneRefs) refFor(pane paneRef, pid int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ref, ok := r.byPane[pane]; ok && r.byRef[ref].pid == pid {
		return ref
	}
	r.next++
	ref := fmt.Sprintf("p%d", r.next)
	r.byRef[ref] = refEntry{pane: pane, pid: pid}
	r.byPane[pane] = ref
	return ref
}

// lookup is the pane a ref names.
func (r *paneRefs) lookup(ref string) (refEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.byRef[ref]
	return e, ok
}

// knownAgents are the coding agents list-panes recognises by their command.
var knownAgents = map[string]bool{
	"claude": true, "codex": true, "gemini": true, "aider": true, "opencode": true,
	"cursor-agent": true, "amp": true, "goose": true, "crush": true, "droid": true, "qwen": true,
}

// interpreter matches the runtimes an agent is often started through, whose
// first argument is then the agent.
var interpreter = regexp.MustCompile(`^(node|bun|deno|python[0-9.]*|sh|bash|zsh)$`)

// agentOf names the agent a command line runs, or "".
func agentOf(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	name := func(s string) string {
		base := filepath.Base(s)
		return strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(base, ".js"), ".mjs"), ".py")
	}
	if a := name(argv[0]); knownAgents[a] {
		return a
	}
	if !interpreter.MatchString(filepath.Base(argv[0])) {
		return ""
	}
	for _, arg := range argv[1:] {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if a := name(arg); knownAgents[a] {
			return a
		}
		// Installed agents run from a package directory named after them.
		for _, part := range strings.Split(filepath.ToSlash(arg), "/") {
			if knownAgents[part] {
				return part
			}
		}
		return ""
	}
	return ""
}

// Pane roles.
const (
	roleSelf           = "self"
	roleSlot           = "slot"
	roleOtherAgentSlot = "other-agent-slot"
	roleUser           = "user"
)

// Pane states.
const (
	stateIdle    = "idle"
	stateRunning = "running"
	stateAgent   = "agent"
)

// listedPane is one pane in list-panes' answer.
type listedPane struct {
	Ref     string `json:"ref"`
	Role    string `json:"role"`
	Slot    int    `json:"slot,omitempty"`
	Kind    string `json:"kind,omitempty"`
	State   string `json:"state"`
	Command string `json:"command"`
	Agent   string `json:"agent,omitempty"`
	Cwd     string `json:"cwd"`
	Screen  string `json:"screen,omitempty"`

	top, left int
}

// errListPanesNoWindow is list-panes without a pane of the agent's own.
var errListPanesNoWindow = errors.New("list-panes needs the agent to run inside a terminal pane")

// kindName is how list-panes names a slot's kind.
func kindName(rec paneRecord) string {
	if rec.Owner == ownerBorrowed {
		return string(paneBorrowed)
	}
	if rec.Kind != "" {
		return string(rec.Kind)
	}
	return string(paneBeside)
}

// paneStateOf reads a pane's process: idle when its own shell is in the
// foreground, agent when the foreground runs a known agent, running
// otherwise. command is the foreground's name.
func paneStateOf(state *PaneState, facts paneFacts) (st, command, agent string) {
	if state == nil {
		return stateRunning, "", facts.Agent
	}
	command = filepath.Base(state.ForegroundCmd)
	agent = facts.Agent
	if agent == "" && state.ForegroundPID > 0 {
		if argv, err := processArgs(state.ForegroundPID); err == nil {
			agent = agentOf(argv)
		}
	}
	switch {
	case agent != "":
		return stateAgent, command, agent
	case state.ForegroundPID == state.PanePID:
		return stateIdle, command, ""
	}
	return stateRunning, command, ""
}

// listPanes lists every pane in the agent's window, top to bottom, then left
// to right.
func (s *slots) listPanes(ctx context.Context, withScreen bool) ([]listedPane, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	self, err := s.b.Self(ctx)
	if errors.Is(err, errNoWindow) || (err == nil && self.empty()) {
		return nil, errListPanesNoWindow
	}
	if err != nil {
		return nil, visibleError(err)
	}
	return s.listPanesAround(ctx, self, withScreen)
}

// listPanesAround is listPanes for a self already read. The caller holds
// slotMu.
func (s *slots) listPanesAround(ctx context.Context, self paneRef, withScreen bool) ([]listedPane, error) {
	sibs, err := s.b.Siblings(ctx, self)
	if err != nil {
		return nil, visibleError(err)
	}
	all, err := s.b.WindowRecords(ctx, self)
	if err != nil {
		return nil, fmt.Errorf("could not read the pane registry: %w", err)
	}
	mine, err := s.b.AgentRecords(ctx, s.sessionIn(self))
	if err != nil {
		return nil, fmt.Errorf("could not read the pane registry: %w", err)
	}
	out := make([]listedPane, 0, len(sibs))
	for _, sib := range sibs {
		state, _ := s.b.Foreground(ctx, sib.Ref)
		facts, _ := s.b.PaneFacts(ctx, sib.Ref)
		pid := 0
		if state != nil {
			pid = state.PanePID
		}
		p := listedPane{Ref: s.refs.refFor(sib.Ref, pid), Cwd: facts.Cwd, top: sib.Y, left: sib.X}
		p.State, p.Command, p.Agent = paneStateOf(state, facts)
		switch rec, owned := all[sib.Ref]; {
		case sib.Ref == self:
			p.Role = roleSelf
		case mine[sib.Ref].Slot > 0:
			p.Role, p.Slot, p.Kind = roleSlot, mine[sib.Ref].Slot, kindName(mine[sib.Ref])
		case owned && rec.Slot > 0:
			p.Role = roleOtherAgentSlot
		default:
			p.Role = roleUser
		}
		if withScreen {
			if text, err := s.b.Capture(ctx, sib.Ref, 0, false); err == nil {
				p.Screen = strings.TrimRight(text, "\n ")
			}
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].top != out[j].top {
			return out[i].top < out[j].top
		}
		return out[i].left < out[j].left
	})
	return out, nil
}

// ---- open-pane borrow ----

// errPaneGone is a ref that no longer names the pane list-panes showed.
func errRefGone(ref string) error {
	return fmt.Errorf("pane %s is gone; call list-panes again", ref)
}

// borrowPane lends one of the user's panes to this session as a slot.
//
// Everything list-panes showed is checked again now, under slotMu: the pane
// is still in the agent's window, still runs the process the ref was handed
// out for, is not this agent's own pane or any agent's slot, and is at its
// shell's prompt with no agent in it. Nothing is typed into it.
//
// slot 0 takes the lowest number from 2 up that this session has free; slot 1
// is the helper every call without a slot reaches, and a lent pane becomes
// that only when asked for by number.
func (s *slots) borrowPane(ctx context.Context, ref string, slot int) (int, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	self, err := s.b.Self(ctx)
	if errors.Is(err, errNoWindow) || (err == nil && self.empty()) {
		return 0, errListPanesNoWindow
	}
	if err != nil {
		return 0, visibleError(err)
	}
	entry, ok := s.refs.lookup(ref)
	if !ok {
		return 0, errRefGone(ref)
	}
	panes, err := s.listPanesAround(ctx, self, false)
	if err != nil {
		return 0, err
	}
	var p *listedPane
	for i := range panes {
		if panes[i].Ref == ref {
			p = &panes[i]
		}
	}
	state, serr := s.b.Foreground(ctx, entry.pane)
	if p == nil || serr != nil || state == nil || state.PanePID != entry.pid {
		return 0, errRefGone(ref)
	}
	switch {
	case p.Role == roleSelf:
		return 0, fmt.Errorf("pane %s is this agent's own pane", ref)
	case p.Role == roleOtherAgentSlot:
		return 0, fmt.Errorf("pane %s belongs to another agent", ref)
	case p.Role == roleSlot:
		return 0, fmt.Errorf("pane %s is already slot %d", ref, p.Slot)
	case p.State == stateAgent:
		return 0, fmt.Errorf("pane %s is running an agent (%s); only a pane at a shell prompt can be borrowed", ref, p.Agent)
	case p.State != stateIdle:
		return 0, fmt.Errorf("pane %s is running %s; borrow it when it is back at a prompt", ref, p.Command)
	}
	mine, err := s.b.AgentRecords(ctx, s.sessionIn(self))
	if err != nil {
		return 0, fmt.Errorf("could not read the pane registry: %w", err)
	}
	taken := map[int]bool{}
	for _, rec := range mine {
		taken[rec.Slot] = true
	}
	if slot > 0 && taken[slot] {
		return 0, fmt.Errorf("slot %d is already open; close it first or borrow into another slot", slot)
	}
	if slot <= 0 {
		for slot = slotDefault + 1; taken[slot]; slot++ {
		}
	}
	if err := s.b.Borrow(ctx, entry.pane, s.sessionIn(self), slot); err != nil {
		return 0, fmt.Errorf("could not mark the pane: %w", err)
	}
	return slot, nil
}

func registerListPanes(s *server.MCPServer, sl *slots) {
	addAgenticTool(s, mcp.NewTool("list-panes",
		mcp.WithDescription("List every pane in this agent's own window or tab: this agent's pane "+
			"(role self), its slots (role slot), other agents' slots (other-agent-slot) and the user's "+
			"panes (user). Each has a ref such as \"p3\" that names it for open-pane borrow, its state "+
			"(idle at a prompt, running a command, or agent), the command in the foreground, the "+
			"agent when one runs there, its working directory and its visible screen."),
		mcp.WithBoolean("screen",
			mcp.Description("Include each pane's visible screen (default true)"),
		),
		// No readOnlyHint: the registry reads behind it are the ones list-slots
		// makes, which can repair records on the way past.
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := rejectPaneArgs(req); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		panes, err := sl.listPanes(ctx, req.GetBool("screen", true))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return jsonResult(panes)
	})
}
