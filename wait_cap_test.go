package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// inProcessTools registers every tool on a server in this process, over a
// tmux slots fixture with slot 1 open, so a test can change package state —
// the wait cap, the capture seam — and call a tool under it.
func inProcessTools(t *testing.T) *server.MCPServer {
	t.Helper()
	sl, _ := slotFixture(t)
	if _, err := sl.resolveHelper(context.Background(), 1, kindUnstated); err != nil {
		t.Fatalf("open slot 1: %v", err)
	}
	srv := server.NewMCPServer("tmux-mcp-test", "0")
	registerAgentTools(srv, sl, nil)
	return srv
}

// callInProcess calls one tool on srv, with a progress token when token is
// not nil, and returns its result.
func callInProcess(ctx context.Context, t *testing.T, srv *server.MCPServer, name string, args map[string]any,
	token mcp.ProgressToken) *mcp.CallToolResult {
	t.Helper()
	tool := srv.GetTool(name)
	if tool == nil {
		t.Fatalf("no tool %s", name)
	}
	var req mcp.CallToolRequest
	req.Params.Name = name
	req.Params.Arguments = args
	if token != nil {
		req.Params.Meta = &mcp.Meta{ProgressToken: token}
	}
	res, err := tool.Handler(ctx, req)
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	return res
}

// resultTexts is every text item of a result, in order.
func resultTexts(res *mcp.CallToolResult) []string {
	var out []string
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			out = append(out, tc.Text)
		}
	}
	return out
}

// watchResultOf decodes a watching tool's first text item.
func watchResultOf(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	texts := resultTexts(res)
	if res.IsError || len(texts) == 0 {
		t.Fatalf("the watch failed: %v", texts)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(texts[0]), &out); err != nil {
		t.Fatalf("decode %q: %v", texts[0], err)
	}
	return out
}

// lowerWaitCap sets the cap for the rest of the test.
func lowerWaitCap(t *testing.T, seconds int) {
	t.Helper()
	saved := maxWaitSeconds
	maxWaitSeconds = seconds
	t.Cleanup(func() { maxWaitSeconds = saved })
}

// TestWaitClamp asks each waiting tool for longer than the cap allows. The
// wait is cut to the cap, and every result says so: the watch result's
// timeout and timeoutClamped with a detail naming both values, and a note on
// execute-command and run-in-repl.
func TestWaitClamp(t *testing.T) {
	srv := inProcessTools(t)
	ctx := context.Background()

	for _, name := range []string{"watch-pane", "start-and-watch", "run-in-repl"} {
		prop, _ := srv.GetTool(name).Tool.InputSchema.Properties["timeout"].(map[string]any)
		if d, _ := prop["description"].(string); !strings.Contains(d, "at most 1500 seconds; a longer value is clamped and the result says so") {
			t.Errorf("%s's timeout description is %q", name, d)
		}
	}
	prop, _ := srv.GetTool("execute-command").Tool.InputSchema.Properties["timeoutSeconds"].(map[string]any)
	if d, _ := prop["description"].(string); !strings.Contains(d, "at most 1500 seconds; a longer value is clamped and the result says so") {
		t.Errorf("execute-command's timeoutSeconds description is %q", d)
	}

	lowerWaitCap(t, 2)
	clampedDetail := "Timed out after 2s (the longest one call can wait; 5 was asked for). Watch the slot again to keep waiting."

	started := time.Now()
	got := watchResultOf(t, callInProcess(ctx, t, srv, "watch-pane",
		map[string]any{"slot": 1, "triggers": "bell", "timeout": 5}, nil))
	if took := time.Since(started); took > 4*time.Second {
		t.Errorf("watch-pane asked for 5s under a 2s cap took %v", took)
	}
	if got["event"] != "timeout" || got["timeout"] != float64(2) || got["timeoutClamped"] != true || got["detail"] != clampedDetail {
		t.Errorf("watch-pane asked for 5s under a 2s cap answered event %v, timeout %v, timeoutClamped %v, detail %q; "+
			"want timeout, 2, true and %q", got["event"], got["timeout"], got["timeoutClamped"], got["detail"], clampedDetail)
	}

	got = watchResultOf(t, callInProcess(ctx, t, srv, "start-and-watch",
		map[string]any{"slot": 1, "command": "sleep 4", "triggers": "bell", "timeout": 5}, nil))
	if got["timeout"] != float64(2) || got["timeoutClamped"] != true || got["detail"] != clampedDetail {
		t.Errorf("start-and-watch asked for 5s under a 2s cap answered timeout %v, timeoutClamped %v, detail %q",
			got["timeout"], got["timeoutClamped"], got["detail"])
	}
	time.Sleep(3 * time.Second)

	got = watchResultOf(t, callInProcess(ctx, t, srv, "watch-pane",
		map[string]any{"slot": 1, "triggers": "bell", "timeout": 1}, nil))
	if got["timeout"] != float64(1) || got["timeoutClamped"] != false || got["detail"] != "Timed out after 1s" {
		t.Errorf("watch-pane asked for 1s answered timeout %v, timeoutClamped %v, detail %q; want 1, false, \"Timed out after 1s\"",
			got["timeout"], got["timeoutClamped"], got["detail"])
	}

	for _, tc := range []struct {
		tool, arg string
		args      map[string]any
	}{
		{"run-in-repl", "timeout", map[string]any{"slot": 1, "input": "echo repl", "promptPattern": "NEVER-MATCHES", "timeout": 5}},
		{"execute-command", "timeoutSeconds", map[string]any{"slot": 1, "command": "sleep 10", "timeoutSeconds": 5}},
	} {
		res := callInProcess(ctx, t, srv, tc.tool, tc.args, nil)
		texts := resultTexts(res)
		want := fmt.Sprintf("%s was clamped to 2 seconds, the longest one call can wait", tc.arg)
		if res.IsError || len(texts) != 2 || texts[1] != want {
			t.Errorf("%s asked for 5s under a 2s cap answered %v, want a second text item exactly %q", tc.tool, texts, want)
		}
	}

	for _, bad := range []any{"soon", 0, -3} {
		res := callInProcess(ctx, t, srv, "watch-pane", map[string]any{"slot": 1, "timeout": bad}, nil)
		if !res.IsError {
			t.Errorf("watch-pane accepted timeout %v", bad)
		}
	}
}

// TestReplDeadlineOnCaptureError keeps every capture failing on a live pane.
// run-in-repl must still return by its deadline.
func TestReplDeadlineOnCaptureError(t *testing.T) {
	srv := inProcessTools(t)
	captureHook = func(context.Context, paneRef) (string, error) { return "", errors.New("capture failed") }
	t.Cleanup(func() { captureHook = nil })

	// The context only bounds a loop that ignores its own deadline, so such a
	// loop fails the elapsed-time check below instead of hanging the suite.
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	started := time.Now()
	res := callInProcess(ctx, t, srv, "run-in-repl",
		map[string]any{"slot": 1, "input": "echo hi", "promptPattern": "NEVER-MATCHES", "timeout": 2}, nil)
	if took := time.Since(started); took > 3*time.Second {
		t.Errorf("run-in-repl with timeout 2 and failing captures returned after %v, want within 3s", took)
	}
	if texts := resultTexts(res); res.IsError || len(texts) == 0 || !strings.Contains(texts[0], "[timeout after 2s]") {
		t.Errorf("run-in-repl answered %v, want the timeout result", texts)
	}
}

// fakeSession is a client session whose notifications a test can read.
type fakeSession struct{ ch chan mcp.JSONRPCNotification }

func (f *fakeSession) Initialize()                                         {}
func (f *fakeSession) Initialized() bool                                   { return true }
func (f *fakeSession) NotificationChannel() chan<- mcp.JSONRPCNotification { return f.ch }
func (f *fakeSession) SessionID() string                                   { return "progress-test" }

// progressFrom drains the progress notifications a session received.
func progressFrom(f *fakeSession) []map[string]any {
	var out []map[string]any
	for {
		select {
		case n := <-f.ch:
			if n.Method == "notifications/progress" {
				out = append(out, n.Params.AdditionalFields)
			}
		default:
			return out
		}
	}
}

// TestProgressNeedsToken watches a slot for three seconds with a mode that
// reports every second. With a progress token every notification carries it;
// without one, none is sent.
func TestProgressNeedsToken(t *testing.T) {
	srv := inProcessTools(t)
	args := map[string]any{"slot": 1, "mode": "quick", "triggers": "bell", "timeout": 3}

	with := &fakeSession{ch: make(chan mcp.JSONRPCNotification, 64)}
	callInProcess(srv.WithContext(context.Background(), with), t, srv, "watch-pane", args, "tok-7")
	got := progressFrom(with)
	if len(got) == 0 {
		t.Fatal("a watch with a progress token sent no progress notifications")
	}
	for _, n := range got {
		if n["progressToken"] != "tok-7" || n["total"] != 3 || n["progress"] == nil || n["message"] == nil {
			t.Errorf("a progress notification is %v, want progressToken tok-7, total 3, progress and message", n)
		}
	}

	without := &fakeSession{ch: make(chan mcp.JSONRPCNotification, 64)}
	callInProcess(srv.WithContext(context.Background(), without), t, srv, "watch-pane", args, nil)
	if got := progressFrom(without); len(got) != 0 {
		t.Errorf("a watch without a progress token sent %d progress notifications: %v", len(got), got)
	}
}
