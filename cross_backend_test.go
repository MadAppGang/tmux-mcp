package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// backendSpecific matches what may differ between two multiplexers for the
// same output: a pane id of either, a pane ref, and a timestamp.
var backendSpecific = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`%[0-9]+`), "<pane>"},
	{regexp.MustCompile(`w[0-9]+:p[0-9A-Za-z]+`), "<pane>"},
	{regexp.MustCompile(`"ref":\s*"p[0-9]+"`), `"ref":"<ref>"`},
	{regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+(Z|[+-][0-9:]+)`), "<time>"},
}

// normalized is a tool result with what may differ by multiplexer replaced.
func normalized(raw json.RawMessage) string {
	s := string(raw)
	for _, r := range backendSpecific {
		s = r.re.ReplaceAllString(s, r.with)
	}
	return s
}

// firstDifference shows where two texts part, with some context, and their
// lengths.
func firstDifference(a, b string) string {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	from := max(0, i-120)
	clip := func(s string) string { return s[from:min(len(s), i+120)] }
	return fmt.Sprintf("at byte %d of %d/%d\ntmux:  …%s…\nherdr: …%s…", i, len(a), len(b), clip(a), clip(b))
}

// crossBackendShell writes a home whose login bash draws a fixed prompt and
// prints nothing else, and returns the environment that selects it.
//
// The home is also this process's HOME for the rest of the test: herdr keeps
// its session sockets under it, and the harness's own herdr commands must find
// the session the server under test uses. It is short, because a socket path
// must fit in sun_path.
func crossBackendShell(t *testing.T) (bash string, env []string) {
	t.Helper()
	bash, err := lookBash()
	if err != nil {
		t.Skip(err)
	}
	home, err := os.MkdirTemp("/tmp", "xb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	for _, rc := range []string{".bash_profile", ".bashrc"} {
		if err := os.WriteFile(filepath.Join(home, rc), []byte("PS1='P> '\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return bash, []string{"HOME=" + home, "BASH_SILENCE_DEPRECATION_WARNING=1", "SHELL=" + bash}
}

// TestSameResultsOnBothMultiplexers runs the same execute-command and
// capture-pane calls in a window slot on a private tmux server and on a
// private herdr session, both running the same bash with the same prompt at
// the same size. Every result must be byte-identical once pane ids, refs and
// timestamps are taken out.
//
// The size is whatever herdr gives a new tab; the tmux session is created at
// that size, and `stty size` in both slots proves they match.
func TestSameResultsOnBothMultiplexers(t *testing.T) {
	skipWithoutHerdr(t)
	bash, env := crossBackendShell(t)

	h := startHerdrSessionEnv(t, env)
	hc := startMCPClient(t, append([]string{
		"HERDR_ENV=1",
		"HERDR_PANE_ID=" + h.agent,
		"HERDR_TAB_ID=" + h.tab,
		"HERDR_WORKSPACE_ID=" + h.workspace,
		"HERDR_SESSION=" + h.name,
		"HERDR_SOCKET_PATH=" + h.socket,
	}, env...), "--backend=herdr")

	const slot = 2
	sizeOf := func(c *mcpClient) string {
		out, _ := runExec(t, c, map[string]any{"slot": slot, "window": true, "command": "stty size"})
		return strings.TrimSpace(out.Output)
	}
	herdrSize := sizeOf(hc)
	var rows, cols string
	if f := strings.Fields(herdrSize); len(f) == 2 {
		rows, cols = f[0], f[1]
	} else {
		t.Fatalf("stty size in the herdr slot printed %q", herdrSize)
	}

	oldShell := tmuxExec(t, "show-options", "-gv", "default-shell")
	tmuxExec(t, "set-option", "-g", "default-shell", bash)
	t.Cleanup(func() { tmuxExec(t, "set-option", "-g", "default-shell", oldShell) })
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		tmuxExec(t, "set-environment", "-g", name, value)
		t.Cleanup(func() { tmuxExec(t, "set-environment", "-gu", name) })
	}
	name := uniqueSession(t)
	tmuxExec(t, "new-session", "-d", "-x", cols, "-y", rows, "-s", name)
	t.Cleanup(func() { tmuxExec(t, "kill-session", "-t", name) })
	// From tmux 3.8 a pane's history follows its session's history-limit, so
	// a pane opened in a session at the default keeps 2000 rows whatever it
	// was created with. This session is the test's own; it gets the history
	// a slot is meant to have, so both slots hold the whole run.
	tmuxExec(t, "set-option", "-t", name, "history-limit", "200000")
	self := tmuxExec(t, "display-message", "-p", "-t", name, "#{pane_id}")
	tc := newMCPClientInPane(t, self)
	if tmuxSize := sizeOf(tc); tmuxSize != herdrSize {
		t.Fatalf("the slots differ in size: tmux %q, herdr %q", tmuxSize, herdrSize)
	}
	t.Logf("both slots are %s columns by %s rows", cols, rows)

	same := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		args["slot"] = slot
		if tool == "execute-command" {
			args["timeoutSeconds"] = 30
		}
		fromTmux := normalized(tc.callToolRaw(t, tool, args))
		fromHerdr := normalized(hc.callToolRaw(t, tool, args))
		if fromTmux != fromHerdr {
			t.Errorf("%s %v differs by multiplexer: %s", tool, args, firstDifference(fromTmux, fromHerdr))
		}
		var res callToolResult
		if err := json.Unmarshal([]byte(fromTmux), &res); err != nil {
			t.Fatalf("decode %s: %v", tool, err)
		}
		if res.IsError {
			t.Fatalf("%s %v failed: %s", tool, args, fromTmux)
		}
		if res.StructuredContent != nil {
			return res.StructuredContent
		}
		fields := map[string]any{}
		if err := json.Unmarshal([]byte(res.text(t, tool)), &fields); err != nil {
			t.Fatalf("decode %s text: %v", tool, err)
		}
		return fields
	}

	// A short output, an exit code, a long line that wraps.
	same("execute-command", map[string]any{"command": "printf 'a\\nb\\n'"})
	if sc := same("execute-command", map[string]any{"command": "sh -c 'exit 7'"}); sc["exitCode"] != float64(7) {
		t.Errorf("exit 7 came back as %v", sc["exitCode"])
	}
	same("execute-command", map[string]any{"command": "printf 'W%.0s' $(seq 1 300); echo"})
	same("capture-pane", map[string]any{"lines": 3})

	// More than 1000 lines: the last 1000 come back, with where the rest is.
	sc := same("execute-command", map[string]any{"command": "seq 1 1500"})
	if sc["hasEarlier"] != true || sc["earlierOffset"] == nil {
		t.Errorf("1500 lines: hasEarlier %v, earlierOffset %v; want true and an offset",
			sc["hasEarlier"], sc["earlierOffset"])
	}
	if off, ok := sc["earlierOffset"].(float64); ok {
		same("capture-pane", map[string]any{"offset": int(off)})
	}
	same("capture-pane", map[string]any{"lines": 5})

	// Lines that each wrap over two rows, then pages around the 1000-row
	// boundary: a page that starts inside a wrapped line says so.
	same("execute-command", map[string]any{
		"command": "for i in $(seq 1 600); do printf 'R%04d-%0150d\\n' $i 0; done",
	})
	partial := false
	for _, page := range []map[string]any{
		{"offset": 0}, {"offset": 1}, {"offset": 999}, {"offset": 1000}, {"offset": 1001},
		{"offset": 0, "lines": 999}, {"offset": 3, "lines": 1000},
	} {
		if sc := same("capture-pane", page); sc["partialFirstLine"] == true {
			partial = true
		}
	}
	if !partial {
		t.Errorf("no page started inside a wrapped line; the fixture no longer covers partialFirstLine")
	}
	same("capture-pane", map[string]any{"lines": 4})
}
