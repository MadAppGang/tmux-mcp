package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// qaHerdr starts a private herdr session whose server is stopped by a SIGTERM
// to its own pid when the test ends, before the shared cleanup deletes the
// session. extraEnv goes to the herdr server, e.g. the SHELL its panes run.
func qaHerdr(t *testing.T, extraEnv []string) *herdrSession {
	t.Helper()
	h := startHerdrSessionEnv(t, extraEnv)
	t.Cleanup(func() { qaTermHerdrServer(h.name) })
	return h
}

// qaTermHerdrServer sends SIGTERM to the server process of one private herdr
// session, found by its command line, and waits for it to go.
func qaTermHerdrServer(session string) {
	out, _ := exec.Command("pgrep", "-f", "herdr --session "+session+" server").Output()
	for _, f := range strings.Fields(string(out)) {
		pid, err := strconv.Atoi(f)
		if err != nil || pid <= 1 || pid == os.Getpid() {
			continue
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if syscall.Kill(pid, 0) != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// qaHerdrClient is a server under test that believes it runs in the agent pane
// of a private herdr session.
func qaHerdrClient(t *testing.T, h *herdrSession, extraEnv ...string) *mcpClient {
	t.Helper()
	return startMCPClient(t, append([]string{
		"HERDR_ENV=1",
		"HERDR_PANE_ID=" + h.agent,
		"HERDR_TAB_ID=" + h.tab,
		"HERDR_WORKSPACE_ID=" + h.workspace,
		"HERDR_SESSION=" + h.name,
		"HERDR_SOCKET_PATH=" + h.socket,
	}, extraEnv...), "--backend=herdr")
}

// qaUseTmuxShell makes the private tmux server spawn every new pane with
// shell, and puts the previous default back when the test ends.
func qaUseTmuxShell(t *testing.T, shell string) {
	t.Helper()
	old := tmuxExec(t, "show-options", "-gv", "default-shell")
	tmuxExec(t, "set-option", "-g", "default-shell", shell)
	t.Cleanup(func() { tmuxExec(t, "set-option", "-g", "default-shell", old) })
}

// qaShellPath finds a shell binary or skips the test.
func qaShellPath(t *testing.T, name string) string {
	t.Helper()
	if name == "bash" {
		p, err := lookBash()
		if err != nil {
			t.Skip(err)
		}
		return p
	}
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not installed", name)
	}
	return p
}

// qaResult is one tool result: the JSON body, its notes (the text items after
// the first), the raw first text, and isError.
type qaResult struct {
	Body    map[string]any
	Notes   []string
	Text    string
	IsError bool
	Struct  map[string]any
}

// qaCall calls a tool and splits its answer into body and notes. A first text
// that is not a JSON object leaves Body nil.
func qaCall(t *testing.T, c *mcpClient, tool string, args map[string]any) qaResult {
	t.Helper()
	res := callTool(t, c, tool, args)
	var r qaResult
	r.IsError = res.IsError
	r.Struct = res.StructuredContent
	if len(res.Content) > 0 {
		r.Text = res.Content[0].Text
		for _, item := range res.Content[1:] {
			r.Notes = append(r.Notes, item.Text)
		}
	}
	var body map[string]any
	if json.Unmarshal([]byte(r.Text), &body) == nil {
		r.Body = body
	}
	return r
}

// qaExec runs execute-command and fails the test on an error result.
func qaExec(t *testing.T, c *mcpClient, args map[string]any) qaResult {
	t.Helper()
	if _, ok := args["timeoutSeconds"]; !ok {
		args["timeoutSeconds"] = 20
	}
	r := qaCall(t, c, "execute-command", args)
	if r.IsError || r.Body == nil {
		t.Fatalf("execute-command %v failed: %s %v", args, r.Text, r.Notes)
	}
	return r
}

func (r qaResult) str(key string) string {
	s, _ := r.Body[key].(string)
	return s
}

func (r qaResult) boolean(key string) bool {
	b, _ := r.Body[key].(bool)
	return b
}

// num returns a numeric field and whether it is present and a number.
func (r qaResult) num(key string) (int, bool) {
	v, ok := r.Body[key].(float64)
	return int(v), ok
}

func (r qaResult) has(key string) bool {
	_, ok := r.Body[key]
	return ok
}

// qaLines splits output into lines with trailing spaces trimmed.
func qaLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	return lines
}

// qaBackendWord matches a backend or history-tool name in agent-facing text.
var qaBackendWord = regexp.MustCompile(`(?i)tmux|herdr|atuin`)

// qaNoBackendWords fails when any value or key of a result, or a note, names
// a backend. Paths under the system temp dir and the command's own output are
// left out by the caller.
func qaNoBackendWords(t *testing.T, what string, texts ...string) {
	t.Helper()
	for _, s := range texts {
		if m := qaBackendWord.FindString(s); m != "" {
			t.Errorf("%s names %q, which agent-facing text must not: %q", what, m, s)
		}
	}
}

// qaWaitScreen polls capture-pane until cond holds or the budget runs out,
// and returns the last screen.
func qaWaitScreen(t *testing.T, c *mcpClient, slot int, budget time.Duration, cond func(string) bool) (string, bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	var screen string
	for {
		res := callTool(t, c, "capture-pane", map[string]any{"slot": slot, "lines": 200})
		if !res.IsError && len(res.Content) > 0 {
			screen = res.Content[0].Text
			if cond(screen) {
				return screen, true
			}
		}
		if time.Now().After(deadline) {
			return screen, false
		}
		time.Sleep(200 * time.Millisecond)
	}
}
