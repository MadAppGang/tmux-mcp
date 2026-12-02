package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// qaContractCall is one step of the cross-backend script.
type qaContractCall struct {
	tool string
	args map[string]any
}

// qaContractScript is the same sequence of calls run on both backends.
var qaContractScript = []qaContractCall{
	{"execute-command", map[string]any{"slot": 2, "command": "echo one", "timeoutSeconds": 20}},
	{"execute-command", map[string]any{"slot": 2, "command": "false", "timeoutSeconds": 20}},
	{"execute-command", map[string]any{"slot": 2, "command": "seq 1 1200", "timeoutSeconds": 30}},
	{"capture-pane", map[string]any{"slot": 2, "lines": 3}},
	{"capture-pane", map[string]any{"slot": 2, "offset": 1001, "lines": 3}},
	{"start-and-watch", map[string]any{"slot": 2, "command": "sleep 3", "timeout": 1}},
	{"watch-pane", map[string]any{"slot": 2, "timeout": 15, "triggers": "exit"}},
	{"execute-command", map[string]any{"slot": 2, "command": "sleep 3", "timeoutSeconds": 1}},
	{"watch-pane", map[string]any{"slot": 2, "timeout": 15, "triggers": "exit"}},
	{"list-slots", map[string]any{}},
	{"list-panes", map[string]any{"screen": false}},
	{"open-pane", map[string]any{"borrow": "p99"}},
	{"capture-pane", map[string]any{"slot": 9}},
	{"pane-state", map[string]any{"slot": 9}},
	{"open-pane", map[string]any{"isolated": true}},
	{"execute-command", map[string]any{"slot": 2, "command": "echo bye; exit 4", "timeoutSeconds": 20}},
}

// qaContractValueKeys are fields whose values, not only their presence, must
// match on both backends for the same calls.
var qaContractValueKeys = []string{
	"exitCode", "exitStatus", "timedOut", "hasEarlier", "earlierOffset", "totalLines",
	"timeoutClamped", "created", "event", "slot", "partialFirstLine", "rows", "offset",
}

// qaContentKeys hold pane text, which may name anything the pane printed.
var qaContentKeys = map[string]bool{"output": true, "screen": true, "content": true, "cwd": true}

// qaShape is what one call answered, reduced to what must match.
type qaShape struct {
	isError bool
	keys    []string
	values  map[string]any
	notes   []string
	errText string
}

func qaShapeOf(t *testing.T, r qaResult) qaShape {
	t.Helper()
	s := qaShape{isError: r.IsError, notes: r.Notes, values: map[string]any{}}
	if r.IsError {
		s.errText = r.Text
		return s
	}
	var body any
	if err := json.Unmarshal([]byte(r.Text), &body); err != nil {
		s.keys = []string{"<text>"}
		return s
	}
	switch b := body.(type) {
	case map[string]any:
		for k := range b {
			s.keys = append(s.keys, k)
		}
		for _, k := range qaContractValueKeys {
			if v, ok := b[k]; ok {
				s.values[k] = v
			}
		}
	case []any:
		for i, item := range b {
			if m, ok := item.(map[string]any); ok {
				var ks []string
				for k := range m {
					ks = append(ks, k)
				}
				sort.Strings(ks)
				role, _ := m["role"].(string)
				s.keys = append(s.keys, fmt.Sprintf("%s:%s", role, strings.Join(ks, ",")))
				_ = i
			}
		}
	}
	for k, v := range r.Struct {
		if !qaContentKeys[k] {
			s.values["structured."+k] = v
		}
	}
	sort.Strings(s.keys)
	return s
}

// qaScanNoBackend fails on any key, value, note or error naming a backend,
// leaving out pane text.
func qaScanNoBackend(t *testing.T, where string, r qaResult) {
	t.Helper()
	qaNoBackendWords(t, where+" notes", r.Notes...)
	if r.IsError {
		qaNoBackendWords(t, where+" error", r.Text)
		return
	}
	var body any
	if json.Unmarshal([]byte(r.Text), &body) != nil {
		return
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, vv := range x {
				qaNoBackendWords(t, where+" key", k)
				if qaContentKeys[k] {
					continue
				}
				walk(path+"."+k, vv)
			}
		case []any:
			for i, vv := range x {
				walk(fmt.Sprintf("%s[%d]", path, i), vv)
			}
		case string:
			qaNoBackendWords(t, where+" "+path, x)
		}
	}
	walk("", body)
}

// REQ-15, REQ-16: the same calls on both backends give the same field sets,
// the same notes, the same errors and the same values for the fields that
// describe the run; nothing agent-facing names a backend.
func TestQAOneContractOnBothBackends(t *testing.T) {
	run := func(t *testing.T, w qaWorld) []qaShape {
		var shapes []qaShape
		for i, step := range qaContractScript {
			args := map[string]any{}
			for k, v := range step.args {
				args[k] = v
			}
			r := qaCall(t, w.c, step.tool, args)
			qaScanNoBackend(t, fmt.Sprintf("%s step %d %s", w.name, i, step.tool), r)
			shapes = append(shapes, qaShapeOf(t, r))
		}
		return shapes
	}
	var tm, hd []qaShape
	tmPassed := t.Run("tmux", func(t *testing.T) { tm = run(t, qaTmuxWorld(t, "zsh")) })
	hdPassed := t.Run("herdr", func(t *testing.T) { hd = run(t, qaHerdrWorld(t, "zsh")) })
	if !tmPassed || !hdPassed {
		// The failed subtest has reported why; there is nothing to compare.
		return
	}
	if len(tm) != len(qaContractScript) || len(hd) != len(qaContractScript) {
		// A subtest that passed without running the whole script was skipped:
		// its shell or backend is missing here, so the two cannot be compared.
		t.Skipf("comparing needs both backends to run the script (tmux %d, herdr %d of %d steps)",
			len(tm), len(hd), len(qaContractScript))
	}
	for i, step := range qaContractScript {
		a, b := tm[i], hd[i]
		where := fmt.Sprintf("step %d %s %v", i, step.tool, step.args)
		if a.isError != b.isError {
			t.Errorf("%s: isError tmux=%v herdr=%v (%q / %q)", where, a.isError, b.isError, a.errText, b.errText)
			continue
		}
		if a.errText != b.errText {
			t.Errorf("%s: error texts differ\ntmux:  %q\nherdr: %q", where, a.errText, b.errText)
		}
		if !reflect.DeepEqual(a.keys, b.keys) {
			t.Errorf("%s: field sets differ\ntmux:  %v\nherdr: %v", where, a.keys, b.keys)
		}
		if !reflect.DeepEqual(a.notes, b.notes) {
			t.Errorf("%s: notes differ\ntmux:  %q\nherdr: %q", where, a.notes, b.notes)
		}
		for k, av := range a.values {
			if bv, ok := b.values[k]; !ok || !reflect.DeepEqual(av, bv) {
				t.Errorf("%s: %s is %v on tmux and %v on herdr", where, k, av, b.values[k])
			}
		}
		for k, bv := range b.values {
			if _, ok := a.values[k]; !ok {
				t.Errorf("%s: %s is %v on herdr and absent on tmux", where, k, bv)
			}
		}
	}
}

// REQ-16: no tool or argument description names a backend or a history tool.
func TestQADescriptionsNameNoBackend(t *testing.T) {
	c := newMCPClient(t)
	raw := c.call(t, "tools/list", map[string]any{})
	var list struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Properties map[string]struct {
					Description string `json:"description"`
				} `json:"properties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
		qaNoBackendWords(t, tool.Name+" description", tool.Description)
		for arg, p := range tool.InputSchema.Properties {
			qaNoBackendWords(t, tool.Name+"."+arg+" description", p.Description)
		}
	}
	want := []string{"capture-pane", "close-pane", "execute-command", "list-panes", "list-slots", "notify",
		"open-pane", "pane-state", "run-in-repl", "screenshot-pane", "send-keys", "start-and-watch",
		"watch-pane", "write-to-display"}
	if len(list.Tools) != len(want) {
		t.Errorf("tools/list has %d tools, want %d", len(list.Tools), len(want))
	}
	for _, n := range want {
		if !names[n] {
			t.Errorf("tools/list lacks %s", n)
		}
	}
}
