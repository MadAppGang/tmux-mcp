package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// qaShellExitedNote is the note a result carries when the command ended the
// slot's shell.
const qaShellExitedNote = "the pane's shell exited when the command ended, so the pane is gone; the next call into this slot opens a new one"

// REQ-4: commands run in the slot's own shell: cd and export persist from
// one call to the next, through execute-command and start-and-watch.
func TestQAPersistentShellState(t *testing.T) {
	qaEachWorld(t, func(t *testing.T, w qaWorld) {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		qaExec(t, w.c, map[string]any{"slot": 2, "command": "cd " + dir})
		r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "pwd"})
		got := strings.TrimSpace(r.str("output"))
		if resolved, err := filepath.EvalSymlinks(got); err == nil {
			got = resolved
		}
		if got != dir {
			t.Errorf("after cd %s the next call's pwd is %q", dir, r.str("output"))
		}

		qaExec(t, w.c, map[string]any{"slot": 2, "command": "export QA_PERSIST=kept-value"})
		r = qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo $QA_PERSIST"})
		if strings.TrimSpace(r.str("output")) != "kept-value" {
			t.Errorf("after export QA_PERSIST=kept-value the next call sees %q", r.str("output"))
		}

		sub := filepath.Join(dir, "sub")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		sw := watch(t, w.c, "start-and-watch", map[string]any{"slot": 2, "command": "cd sub", "timeout": 20})
		if sw.ExitStatus != "exited" || sw.code() != "0" {
			t.Errorf("start-and-watch cd sub: exitStatus %q exitCode %s", sw.ExitStatus, sw.code())
		}
		r = qaExec(t, w.c, map[string]any{"slot": 2, "command": "pwd"})
		got = strings.TrimSpace(r.str("output"))
		if resolved, err := filepath.EvalSymlinks(got); err == nil {
			got = resolved
		}
		if got != sub {
			t.Errorf("after start-and-watch cd sub the next call's pwd is %q, want %q", r.str("output"), sub)
		}
	})
}

// REQ-4: exit ends the slot, the result carries the shell-exited note and the
// exit code, and the next call opens a new pane.
func TestQAExitEndsTheSlot(t *testing.T) {
	qaEachWorld(t, func(t *testing.T, w qaWorld) {
		qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo warm"})
		r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "exit 5"})
		if code, _ := r.num("exitCode"); code != 5 {
			t.Errorf("exit 5 returned exitCode %v, want 5: %s", r.Body["exitCode"], r.Text)
		}
		if !containsString(r.Notes, qaShellExitedNote) {
			t.Errorf("exit 5 carries notes %q, want the shell-exited note", r.Notes)
		}
		next := qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo reopened"})
		if next.Body["created"] != true {
			t.Errorf("the call after exit reported created %v, want a new pane", next.Body["created"])
		}
		if strings.TrimSpace(next.str("output")) != "reopened" {
			t.Errorf("the call after exit returned %q", next.str("output"))
		}
	})
}

// REQ-4: a command that prints and then exits the shell still returns what it
// printed, and a bare exit keeps the status of the command before it.
func TestQAExitKeepsOutputAndStatus(t *testing.T) {
	qaEachWorld(t, func(t *testing.T, w qaWorld) {
		r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo goodbye-text; exit 3"})
		if code, _ := r.num("exitCode"); code != 3 {
			t.Errorf("echo; exit 3 returned exitCode %v, want 3", r.Body["exitCode"])
		}
		if !strings.Contains(r.str("output"), "goodbye-text") {
			t.Errorf("echo goodbye-text; exit 3 returned output %q, want the printed line", r.str("output"))
		}

		qaExec(t, w.c, map[string]any{"slot": 3, "command": "true"})
		r = qaExec(t, w.c, map[string]any{"slot": 3, "command": "exit"})
		if code, _ := r.num("exitCode"); code != 0 {
			t.Errorf("a bare exit after true returned exitCode %v, want 0, the status of the command before it",
				r.Body["exitCode"])
		}
		if !containsString(r.Notes, qaShellExitedNote) {
			t.Errorf("a bare exit carries notes %q, want the shell-exited note", r.Notes)
		}
	})
}
