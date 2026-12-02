package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// REQ-13: run-in-repl with the prompt ">>> " works in python3 on both
// backends: the trailing space in the pattern does not make it time out.
func TestQARunInReplPythonPrompt(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		sw := qaCall(t, w.c, "start-and-watch", map[string]any{
			"slot": 2, "command": "python3 -q", "pattern": ">>>", "timeout": 20,
		})
		if sw.IsError {
			t.Fatalf("start-and-watch python3 failed: %s", sw.Text)
		}
		started := time.Now()
		r := qaCall(t, w.c, "run-in-repl", map[string]any{
			"slot": 2, "input": "print(6*7)", "promptPattern": ">>> ", "timeout": 10,
		})
		took := time.Since(started)
		if r.IsError {
			t.Fatalf("run-in-repl failed: %s %q", r.Text, r.Notes)
		}
		all := r.Text + strings.Join(r.Notes, "\n")
		if !strings.Contains(all, "42") {
			t.Errorf("run-in-repl print(6*7) did not return 42: %s", all)
		}
		if strings.Contains(all, `"timedOut": true`) || strings.Contains(all, `"timedOut":true`) || took > 8*time.Second {
			t.Errorf("run-in-repl with prompt \">>> \" timed out (took %v): %s", took, all)
		}
		_ = qaCall(t, w.c, "send-keys", map[string]any{"slot": 2, "keys": "exit()", "enter": true})
	})
}

// qaStopIsolatedServer stops the private isolated server, if one runs, by a
// SIGTERM to its pid, so the next isolated slot starts it afresh from the
// server under test's environment.
func qaStopIsolatedServer(t *testing.T) {
	t.Helper()
	sock := fmt.Sprintf("%s/tmux-%d/mcp-headless", os.Getenv("TMUX_TMPDIR"), os.Getuid())
	if !strings.HasPrefix(sock, "/tmp/") && !strings.HasPrefix(sock, "/private/tmp/") {
		t.Fatalf("refusing to touch an isolated server outside the suite's private dir: %s", sock)
	}
	out, err := exec.Command("tmux", "-S", sock, "display-message", "-p", "#{pid}").Output()
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && syscall.Kill(pid, 0) == nil {
		time.Sleep(50 * time.Millisecond)
	}
}

// qaEnvOf runs env in an isolated slot and returns its variables by name.
func qaEnvOf(t *testing.T, c *mcpClient, slot int) map[string]string {
	t.Helper()
	r := qaExec(t, c, map[string]any{"slot": slot, "isolated": true, "command": "env | grep -E '^(HERDR|TMUX)' | sort"})
	vars := map[string]string{}
	for _, line := range qaLines(r.str("output")) {
		if k, v, ok := strings.Cut(line, "="); ok {
			vars[k] = v
		}
	}
	return vars
}

// REQ-14: an isolated slot carries no HERDR_* variable and not the outer
// TMUX of the agent's own server, whichever server under test started the
// isolated server; its own TMUX and TMUX_PANE are fine.
func TestQAIsolatedSlotEnvironment(t *testing.T) {
	t.Run("started from a herdr agent", func(t *testing.T) {
		qaStopIsolatedServer(t)
		h := qaHerdr(t, nil)
		c := qaHerdrClient(t, h)
		vars := qaEnvOf(t, c, 4)
		for k := range vars {
			if strings.HasPrefix(k, "HERDR_") {
				t.Errorf("the isolated slot carries %s=%s", k, vars[k])
			}
		}
		if v := vars["TMUX"]; v != "" && !strings.Contains(v, "mcp-headless") {
			t.Errorf("the isolated slot's TMUX is %q, which is not its own server", v)
		}
		if vars["TMUX_PANE"] == "" {
			t.Logf("the isolated slot has no TMUX_PANE of its own")
		}
	})

	t.Run("started from a tmux agent with herdr variables in its environment", func(t *testing.T) {
		qaStopIsolatedServer(t)
		name := uniqueSession(t)
		tmuxExec(t, "new-session", "-d", "-x", "200", "-y", "50", "-s", name)
		t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", name).Run() })
		self := tmuxExec(t, "display-message", "-p", "-t", name, "#{pane_id}")
		outer := tmuxExec(t, "display-message", "-p", "-t", name, "#{socket_path},#{pid},0")
		c := startMCPClient(t, []string{
			"TMUX_PANE=" + self, "TMUX=" + outer,
			"HERDR_ENV=1", "HERDR_PANE_ID=w9:p9", "HERDR_SOCKET_PATH=/nonexistent/herdr.sock",
		}, "--backend=tmux")
		vars := qaEnvOf(t, c, 4)
		for k := range vars {
			if strings.HasPrefix(k, "HERDR_") {
				t.Errorf("the isolated slot carries %s=%s", k, vars[k])
			}
		}
		if v := vars["TMUX"]; v == outer || strings.HasPrefix(v, strings.Split(outer, ",")[0]+",") {
			t.Errorf("the isolated slot carries the agent's outer TMUX %q", v)
		}
	})
}
