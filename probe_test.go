package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests in this file pin what the multiplexers and the platform actually
// do, for the behaviour the slot code is built on. Each one is the evidence
// for an assumption; when a new herdr or tmux release changes an answer, the
// test that fails names the assumption that no longer holds.

// herdrRaw runs one herdr command against a test session and returns its raw
// answer and error, for the probes that expect herdr to refuse.
func (h *herdrSession) herdrRaw(args ...string) ([]byte, error) {
	return exec.Command("herdr", append([]string{"--session", h.name}, args...)...).CombinedOutput()
}

// tabCreated is the part of herdr's `tab create` answer the probes read.
type tabCreated struct {
	Result struct {
		Type     string `json:"type"`
		RootPane struct {
			PaneID      string `json:"pane_id"`
			TabID       string `json:"tab_id"`
			TerminalID  string `json:"terminal_id"`
			WorkspaceID string `json:"workspace_id"`
		} `json:"root_pane"`
		Tab struct {
			TabID     string `json:"tab_id"`
			Label     string `json:"label"`
			PaneCount int    `json:"pane_count"`
		} `json:"tab"`
	} `json:"result"`
}

// createTab opens a tab in the session's workspace without focusing it.
func (h *herdrSession) createTab(t *testing.T, label string) tabCreated {
	t.Helper()
	var out tabCreated
	h.cli(t, &out, "tab", "create", "--workspace", h.workspace, "--label", label)
	return out
}

// TestHerdrTabCreateAnswerShape: `tab create` names the new tab's root pane,
// with its terminal id, so a window slot's pane is known from the answer alone
// with no second lookup.
func TestHerdrTabCreateAnswerShape(t *testing.T) {
	h := startHerdrSession(t)
	out := h.createTab(t, "probe")
	root := out.Result.RootPane
	if out.Result.Type != "tab_created" {
		t.Errorf("tab create answered type %q, want tab_created", out.Result.Type)
	}
	if root.PaneID == "" || root.TerminalID == "" || root.TabID == "" || root.WorkspaceID != h.workspace {
		t.Errorf("tab create's root pane is %+v; want a pane id, terminal id, tab id and this workspace", root)
	}
	if out.Result.Tab.TabID != root.TabID || out.Result.Tab.Label != "probe" || out.Result.Tab.PaneCount != 1 {
		t.Errorf("tab create's tab is %+v; want the root pane's tab, labelled, with one pane", out.Result.Tab)
	}
}

// TestHerdrTabRenameGetAndPaneList: a tab is renamed in place; `tab get` gives
// its label and pane count but no pane list; `pane list` gives every pane with
// its tab and terminal id, which is how a tab's panes are found.
func TestHerdrTabRenameGetAndPaneList(t *testing.T) {
	h := startHerdrSession(t)
	created := h.createTab(t, "before")
	tab := created.Result.RootPane.TabID

	var renamed struct {
		Result struct {
			Type string `json:"type"`
			Tab  struct {
				TabID string `json:"tab_id"`
				Label string `json:"label"`
			} `json:"tab"`
		} `json:"result"`
	}
	h.cli(t, &renamed, "tab", "rename", tab, "after")
	if renamed.Result.Type != "tab_info" || renamed.Result.Tab.TabID != tab || renamed.Result.Tab.Label != "after" {
		t.Errorf("tab rename answered %+v; want tab_info with the new label", renamed)
	}

	var got struct {
		Result struct {
			Tab map[string]json.RawMessage `json:"tab"`
		} `json:"result"`
	}
	h.cli(t, &got, "tab", "get", tab)
	if string(got.Result.Tab["label"]) != `"after"` || string(got.Result.Tab["pane_count"]) != "1" {
		t.Errorf("tab get answered %v; want the new label and one pane", got.Result.Tab)
	}
	if _, ok := got.Result.Tab["panes"]; ok {
		t.Errorf("tab get now lists the tab's panes; pane list is no longer the only way to find them")
	}

	var list struct {
		Result struct {
			Panes []struct {
				PaneID      string `json:"pane_id"`
				TabID       string `json:"tab_id"`
				WorkspaceID string `json:"workspace_id"`
				TerminalID  string `json:"terminal_id"`
			} `json:"panes"`
		} `json:"result"`
	}
	h.cli(t, &list, "pane", "list")
	found := false
	for _, p := range list.Result.Panes {
		if p.PaneID == created.Result.RootPane.PaneID {
			found = p.TabID == tab && p.TerminalID == created.Result.RootPane.TerminalID && p.WorkspaceID == h.workspace
		}
	}
	if !found {
		t.Errorf("pane list does not give the new tab's pane with its tab and terminal id: %+v", list.Result.Panes)
	}
}

// TestHerdrCursorNotExposed: herdr has no read of a pane's cursor. There is no
// layout read source, and the pane layout carries no cursor. Anything that
// needs the cursor under herdr must do without it.
func TestHerdrCursorNotExposed(t *testing.T) {
	h := startHerdrSession(t)
	out, err := h.herdrRaw("pane", "read", h.agent, "--source", "layout")
	if err == nil || !strings.Contains(string(out), "invalid read source") {
		t.Errorf("pane read --source layout answered %q (%v); herdr may now expose a layout read", out, err)
	}
	raw, err := h.herdrRaw("pane", "layout", "--pane", h.agent)
	if err != nil {
		t.Fatalf("pane layout: %v\n%s", err, raw)
	}
	if strings.Contains(string(raw), "cursor") {
		t.Errorf("pane layout now mentions a cursor: %s", raw)
	}
}

// TestHerdrClosingSolePaneOfTab: closing the only pane of a tab closes the
// tab, so closing a window slot's pane leaves no empty tab behind.
func TestHerdrClosingSolePaneOfTab(t *testing.T) {
	h := startHerdrSession(t)
	created := h.createTab(t, "sole")
	h.cli(t, nil, "pane", "close", created.Result.RootPane.PaneID)

	deadline := time.Now().Add(5 * time.Second)
	for {
		out, err := h.herdrRaw("tab", "get", created.Result.RootPane.TabID)
		if err != nil && strings.Contains(string(out), "tab_not_found") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the tab is still there after its only pane closed: %s (%v)", out, err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// So closing a window slot is closing its pane: after close-pane no tab
	// the server opened is left in the workspace.
	w := &herdrWorld{h: h, c: h.mcpClient(t)}
	before := w.windows(t)
	win, _ := openWindowSlot(t, w, map[string]any{"slot": 2, "window": true})
	w.c.callToolJSON(t, "close-pane", map[string]any{"slot": 2}, &[]map[string]any{})
	if w.exists(t, win) {
		t.Errorf("the window slot's tab %s is still there after close-pane", win)
	}
	if after := w.windows(t); !slices.Equal(after, before) {
		t.Errorf("the workspace holds tabs %v after close-pane, want %v as before the window slot", after, before)
	}
}

// TestHerdrPaneMoveKeepsID: moving a pane into another tab of the same
// workspace keeps its pane id and terminal id, and moving a tab's only pane
// out closes that tab and says so.
func TestHerdrPaneMoveKeepsID(t *testing.T) {
	h := startHerdrSession(t)
	created := h.createTab(t, "mover")
	pane := created.Result.RootPane

	var moved struct {
		Result struct {
			MoveResult struct {
				Changed     bool   `json:"changed"`
				ClosedTabID string `json:"closed_tab_id"`
				Pane        struct {
					PaneID     string `json:"pane_id"`
					TabID      string `json:"tab_id"`
					TerminalID string `json:"terminal_id"`
				} `json:"pane"`
			} `json:"move_result"`
		} `json:"result"`
	}
	h.cli(t, &moved, "pane", "move", pane.PaneID, "--tab", h.tab, "--split", "right", "--target-pane", h.agent, "--no-focus")
	got := moved.Result.MoveResult
	if !got.Changed || got.Pane.PaneID != pane.PaneID || got.Pane.TerminalID != pane.TerminalID || got.Pane.TabID != h.tab {
		t.Errorf("pane move answered %+v; want the same pane and terminal id, now in the agent's tab", got)
	}
	if got.ClosedTabID != pane.TabID {
		t.Errorf("pane move reported closed tab %q, want the emptied tab %q", got.ClosedTabID, pane.TabID)
	}
}

// TestTmuxNewWindowTargets: new-window will not take a pane as its target, and
// a session-and-index target with -a puts the window right after the agent's
// own, while -d leaves the active window where it was.
func TestTmuxNewWindowTargets(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	name := uniqueSession(t)
	tmuxExec(t, "new-session", "-d", "-x", "120", "-y", "40", "-s", name)
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", name).Run() })
	tmuxExec(t, "new-window", "-d", "-t", name)
	agent := tmuxExec(t, "display-message", "-p", "-t", name+":0", "#{pane_id}")

	if out, err := exec.Command("tmux", "new-window", "-a", "-d", "-t", agent).CombinedOutput(); err == nil ||
		!strings.Contains(string(out), "can't specify pane here") {
		t.Errorf("new-window -t <pane> answered %q (%v); tmux may now accept a pane target", out, err)
	}

	where := tmuxExec(t, "display-message", "-p", "-t", agent, "#{session_id}:#{window_index}")
	active := tmuxExec(t, "display-message", "-p", "-t", name, "#{window_id}")
	idx := tmuxExec(t, "new-window", "-a", "-d", "-t", where, "-P", "-F", "#{window_index}")
	agentIdx := tmuxExec(t, "display-message", "-p", "-t", agent, "#{window_index}")
	if idx != "1" || agentIdx != "0" {
		t.Errorf("the new window is at index %s with the agent's at %s; want it right after the agent's", idx, agentIdx)
	}
	if now := tmuxExec(t, "display-message", "-p", "-t", name, "#{window_id}"); now != active {
		t.Errorf("new-window -d changed the active window from %s to %s", active, now)
	}
}

// TestTmuxNewWindowNameDisablesAutomaticRename: a window created with -n keeps
// that name while a command runs in it, because -n turns automatic-rename off
// for the window.
func TestTmuxNewWindowNameDisablesAutomaticRename(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	name := uniqueSession(t)
	tmuxExec(t, "new-session", "-d", "-x", "120", "-y", "40", "-s", name)
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", name).Run() })
	win := tmuxExec(t, "new-window", "-d", "-n", "slot-name", "-t", name, "-P", "-F", "#{window_id}", "sleep 30")
	if auto := tmuxExec(t, "display-message", "-p", "-t", win, "#{automatic-rename}"); auto != "0" {
		t.Errorf("automatic-rename is %q in a window created with -n, want 0", auto)
	}
	time.Sleep(1500 * time.Millisecond)
	if got := tmuxExec(t, "display-message", "-p", "-t", win, "#{window_name}"); got != "slot-name" {
		t.Errorf("the window is named %q while a command runs, want slot-name", got)
	}
}

// TestProcessStartValue: the start value is a fixed-format string, the same
// on every read of one process, different for another process, and an error
// for a process that does not exist.
func TestProcessStartValue(t *testing.T) {
	pattern := map[string]string{"darwin": `^[0-9]+\.[0-9]{6}$`, "linux": `^[0-9]+$`}[runtime.GOOS]
	if pattern == "" {
		if _, err := processStartValue(os.Getpid()); err == nil {
			t.Errorf("processStartValue works on %s; pin its format here", runtime.GOOS)
		}
		t.Skipf("no start value on %s", runtime.GOOS)
	}
	self, err := processStartValue(os.Getpid())
	if err != nil {
		t.Fatalf("this process's start value: %v", err)
	}
	if !regexp.MustCompile(pattern).MatchString(self) {
		t.Errorf("start value %q does not match %s", self, pattern)
	}
	if again, err := processStartValue(os.Getpid()); err != nil || again != self {
		t.Errorf("a second read gave %q (%v), want %q", again, err, self)
	}

	time.Sleep(20 * time.Millisecond)
	child := exec.Command("sleep", "5")
	if err := child.Start(); err != nil {
		t.Fatalf("start a child: %v", err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	if other, err := processStartValue(child.Process.Pid); err != nil || other == self {
		t.Errorf("a child started later has start value %q (%v); it must differ from this process's %q", other, err, self)
	}

	if v, err := processStartValue(1 << 30); err == nil {
		t.Errorf("a pid that does not exist has start value %q; want an error", v)
	}
}
