package main

import (
	"strings"
	"testing"
	"time"
)

// qaWorld is one backend as these tests drive it: a server under test and
// the shell its spawned panes run.
type qaWorld struct {
	name string
	c    *mcpClient
}

// qaTmuxWorld is a server in a private tmux agent pane whose new panes run
// shell.
func qaTmuxWorld(t *testing.T, shell string) qaWorld {
	t.Helper()
	qaUseTmuxShell(t, qaShellPath(t, shell))
	c, _ := agentPaneFixture(t)
	return qaWorld{name: "tmux/" + shell, c: c}
}

// qaHerdrWorld is a server in a private herdr session whose panes run shell.
func qaHerdrWorld(t *testing.T, shell string) qaWorld {
	t.Helper()
	path := qaShellPath(t, shell)
	h := qaHerdr(t, []string{"SHELL=" + path})
	c := qaHerdrClient(t, h, "SHELL="+path)
	return qaWorld{name: "herdr/" + shell, c: c}
}

// qaEachWorld runs body on tmux with zsh, bash and fish, and on herdr with
// zsh and bash.
func qaEachWorld(t *testing.T, body func(t *testing.T, w qaWorld)) {
	for _, shell := range []string{"zsh", "bash", "fish"} {
		t.Run("tmux/"+shell, func(t *testing.T) { body(t, qaTmuxWorld(t, shell)) })
	}
	for _, shell := range []string{"zsh", "bash"} {
		t.Run("herdr/"+shell, func(t *testing.T) { body(t, qaHerdrWorld(t, shell)) })
	}
}

// REQ-2: execute-command returns the command's own exit code.
func TestQAExitCodesFromServerSpawnedSlots(t *testing.T) {
	qaEachWorld(t, func(t *testing.T, w qaWorld) {
		for _, tc := range []struct {
			command string
			code    int
			output  string
		}{
			{"true", 0, ""},
			{"false", 1, ""},
			{"sh -c 'exit 42'", 42, ""},
			{"echo exit-code-probe", 0, "exit-code-probe"},
		} {
			r := qaExec(t, w.c, map[string]any{"slot": 2, "command": tc.command})
			code, ok := r.num("exitCode")
			if !ok || code != tc.code {
				t.Errorf("%q returned exitCode %v, want %d: %s", tc.command, r.Body["exitCode"], tc.code, r.Text)
			}
			if r.boolean("timedOut") {
				t.Errorf("%q timed out: %s", tc.command, r.Text)
			}
			if tc.output != "" && strings.TrimSpace(r.str("output")) != tc.output {
				t.Errorf("%q returned output %q, want %q", tc.command, r.str("output"), tc.output)
			}
		}
	})
}

// REQ-2, REQ-3: start-and-watch reports exited with the code, and running
// with no code while the command still runs.
func TestQAStartAndWatchExitStatus(t *testing.T) {
	for _, mk := range []struct {
		name string
		make func(t *testing.T) qaWorld
	}{
		{"tmux/zsh", func(t *testing.T) qaWorld { return qaTmuxWorld(t, "zsh") }},
		{"tmux/bash", func(t *testing.T) qaWorld { return qaTmuxWorld(t, "bash") }},
		{"herdr/zsh", func(t *testing.T) qaWorld { return qaHerdrWorld(t, "zsh") }},
	} {
		t.Run(mk.name, func(t *testing.T) {
			w := mk.make(t)
			for _, code := range []int{0, 1, 42} {
				cmd := "sh -c 'exit " + itoa(code) + "'"
				got := watch(t, w.c, "start-and-watch", map[string]any{"slot": 2, "command": cmd, "timeout": 20})
				if got.ExitStatus != "exited" || got.code() != itoa(code) {
					t.Errorf("%q: exitStatus %q exitCode %s, want exited and %d (event %q detail %q)",
						cmd, got.ExitStatus, got.code(), code, got.Event, got.Detail)
				}
			}

			running := watch(t, w.c, "start-and-watch", map[string]any{
				"slot": 2, "command": "sleep 4", "timeout": 1,
			})
			if running.ExitStatus != "running" {
				t.Errorf("a command still running reported exitStatus %q, want running", running.ExitStatus)
			}
			if running.code() != "null" && running.code() != "absent" {
				t.Errorf("a command still running reported exitCode %s, want none", running.code())
			}

			later := watch(t, w.c, "watch-pane", map[string]any{"slot": 2, "timeout": 15, "triggers": "exit"})
			if later.ExitStatus != "exited" || later.code() != "0" {
				t.Errorf("after sleep 4 ended, watch-pane reported exitStatus %q exitCode %s, want exited and 0",
					later.ExitStatus, later.code())
			}
		})
	}
}

// REQ-2: an execute-command timeout says timedOut and gives no real exit
// code; the slot then works with the bare typed line once the command ended.
func TestQAExecuteCommandTimeout(t *testing.T) {
	for _, mk := range []struct {
		name string
		make func(t *testing.T) qaWorld
	}{
		{"tmux/zsh", func(t *testing.T) qaWorld { return qaTmuxWorld(t, "zsh") }},
		{"herdr/zsh", func(t *testing.T) qaWorld { return qaHerdrWorld(t, "zsh") }},
	} {
		t.Run(mk.name, func(t *testing.T) {
			w := mk.make(t)
			qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo warm"})
			r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo started; sleep 3", "timeoutSeconds": 1})
			if !r.boolean("timedOut") {
				t.Fatalf("a 3 s command with a 1 s timeout did not time out: %s", r.Text)
			}
			if code, ok := r.num("exitCode"); ok && code != -1 {
				t.Errorf("a timed-out command reported exitCode %d, which is not the no-code value -1", code)
			}
			if !strings.Contains(r.str("output"), "started") {
				t.Errorf("a timed-out command's output %q lacks what it printed so far", r.str("output"))
			}

			// Let the command end, then the next command runs normally.
			time.Sleep(3 * time.Second)
			marker := "after-timeout-ok"
			next := qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo " + marker})
			if code, _ := next.num("exitCode"); code != 0 || strings.TrimSpace(next.str("output")) != marker {
				t.Errorf("the command after a timeout returned exit %v output %q", next.Body["exitCode"], next.str("output"))
			}
			screen := captureOf(t, w.c, map[string]any{"slot": 2, "lines": 200})
			for _, trace := range bareCmdWrapperTraces {
				if strings.Contains(screen, trace) {
					t.Errorf("after a timeout the slot shows %q: the next command was not typed bare\n%s", trace, screen)
					break
				}
			}
		})
	}
}

// REQ-2: timeoutClamped keeps its meaning: a wait longer than the cap is
// clamped and the result says so; a wait within it is not.
func TestQATimeoutClamped(t *testing.T) {
	c, _ := agentPaneFixture(t)
	r := qaCall(t, c, "start-and-watch", map[string]any{"slot": 2, "command": "true", "timeout": 5000})
	if r.IsError {
		t.Fatalf("start-and-watch failed: %s", r.Text)
	}
	if r.Body["timeoutClamped"] != true {
		t.Errorf("start-and-watch with timeout 5000 reported timeoutClamped %v, want true: %s", r.Body["timeoutClamped"], r.Text)
	}
	if v, _ := r.num("timeout"); v != 1500 {
		t.Errorf("start-and-watch with timeout 5000 reported timeout %v, want 1500", r.Body["timeout"])
	}
	r = qaCall(t, c, "start-and-watch", map[string]any{"slot": 2, "command": "true", "timeout": 20})
	if r.Body["timeoutClamped"] != false {
		t.Errorf("start-and-watch with timeout 20 reported timeoutClamped %v, want false", r.Body["timeoutClamped"])
	}

	e := qaExec(t, c, map[string]any{"slot": 2, "command": "true", "timeoutSeconds": 5000})
	clampNote := false
	for _, n := range e.Notes {
		if strings.Contains(n, "clamped") && strings.Contains(n, "1500") {
			clampNote = true
		}
	}
	if !clampNote && e.Body["timeoutClamped"] != true {
		t.Errorf("execute-command with timeoutSeconds 5000 says nothing about the clamp: %s %q", e.Text, e.Notes)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
