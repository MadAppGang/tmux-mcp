package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A start-and-watch command that prints and then exits the slot's shell keeps
// what it printed: the exit hook's snapshot holds it after the pane is gone.
func TestStartAndWatchExitKeepsOutput(t *testing.T) {
	for _, shell := range []string{"zsh", "bash", "fish"} {
		t.Run("tmux/"+shell, func(t *testing.T) { startAndWatchExitKeepsOutput(t, qaTmuxWorld(t, shell)) })
	}
	for _, shell := range []string{"zsh", "fish"} {
		t.Run("herdr/"+shell, func(t *testing.T) { startAndWatchExitKeepsOutput(t, qaHerdrWorld(t, shell)) })
	}
}

func startAndWatchExitKeepsOutput(t *testing.T, w qaWorld) {
	qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo warm"})
	sw := watch(t, w.c, "start-and-watch", map[string]any{"slot": 2, "command": "echo sw-kept; exit 7", "timeout": 20})
	requireShellEnded(t, sw, 7)
	if qaLines(sw.Output) == nil || qaLines(sw.Output)[0] != "sw-kept" {
		t.Errorf("start-and-watch echo sw-kept; exit 7 returned output %q, want the printed line", sw.Output)
	}
}

// fish reports a command that ended its shell as such, the same as zsh and
// bash, with exit and with a bare exit after another command.
func TestFishExitCarriesShellExitedNote(t *testing.T) {
	t.Run("tmux", func(t *testing.T) { fishExitNote(t, qaTmuxWorld(t, "fish")) })
	t.Run("herdr", func(t *testing.T) { fishExitNote(t, qaHerdrWorld(t, "fish")) })
}

func fishExitNote(t *testing.T, w qaWorld) {
	r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo fish-bye; exit 4"})
	if code, _ := r.num("exitCode"); code != 4 || !containsString(r.Notes, shellExitedNote) {
		t.Errorf("exit 4 in fish: exitCode %v, notes %q, want 4 and the shell-exited note", r.Body["exitCode"], r.Notes)
	}
	if !strings.Contains(r.str("output"), "fish-bye") {
		t.Errorf("echo fish-bye; exit 4 returned output %q", r.str("output"))
	}
	qaExec(t, w.c, map[string]any{"slot": 3, "command": "false"})
	r = qaExec(t, w.c, map[string]any{"slot": 3, "command": "exit"})
	if code, _ := r.num("exitCode"); code != 1 || !containsString(r.Notes, shellExitedNote) {
		t.Errorf("a bare exit after false in fish: exitCode %v, notes %q, want 1 and the shell-exited note",
			r.Body["exitCode"], r.Notes)
	}
	// A command that does not exit is reported at the prompt after it, once.
	r = qaExec(t, w.c, map[string]any{"slot": 4, "command": "sh -c 'exit 9'"})
	if code, _ := r.num("exitCode"); code != 9 || containsString(r.Notes, shellExitedNote) {
		t.Errorf("sh -c 'exit 9' in fish: exitCode %v, notes %q, want 9 and no shell-exited note",
			r.Body["exitCode"], r.Notes)
	}
}

// A command sent while the slot's previous command still runs types nothing
// and answers busy, on both tools; once that command is interrupted the slot
// takes commands again.
func TestCommandIntoRunningSlotIsBusy(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "sleep 60", "timeoutSeconds": 2})
		if !r.boolean("timedOut") {
			t.Fatalf("sleep 60 with a 2 s timeout did not time out: %s", r.Text)
		}
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"execute-command", map[string]any{"slot": 2, "command": "echo busy-exec-probe", "timeoutSeconds": 10}},
			{"start-and-watch", map[string]any{"slot": 2, "command": "echo busy-watch-probe", "timeout": 10}},
		} {
			res := qaCall(t, w.c, tc.tool, tc.args)
			if !res.IsError {
				t.Errorf("%s into a slot still running sleep succeeded: %s", tc.tool, res.Text)
				continue
			}
			if !strings.Contains(res.Text, errSlotRunning.Error()) {
				t.Errorf("%s answered %q, want the busy error %q", tc.tool, res.Text, errSlotRunning.Error())
			}
			qaNoBackendWords(t, tc.tool+" busy error", res.Text)
		}
		screen, _ := qaWaitScreen(t, w.c, 2, time.Second, func(string) bool { return true })
		for _, typed := range []string{"busy-exec-probe", "busy-watch-probe", "tmux-mcp-"} {
			if strings.Contains(screen, typed) {
				t.Errorf("the slot shows %q after a refused call: %q", typed, screen)
			}
		}
		qaCall(t, w.c, "send-keys", map[string]any{"slot": 2, "keys": "C-c", "literal": false})
		var after qaResult
		deadline := time.Now().Add(10 * time.Second)
		for {
			after = qaCall(t, w.c, "execute-command", map[string]any{"slot": 2, "command": "echo free-again"})
			if !after.IsError || time.Now().After(deadline) {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if after.IsError || strings.TrimSpace(after.str("output")) != "free-again" {
			t.Errorf("after C-c the slot did not take a command: %s %v (isError %v)", after.Text, after.Notes, after.IsError)
		}
	})
}

// A program the agent started with send-keys, not through a command tool,
// takes text from start-and-watch and execute-command as its input, typed as
// it is: neither call is refused, and no wrapper reaches it.
func TestTextIntoProgramStartedByHandIsTyped(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		qaExec(t, w.c, map[string]any{"slot": 2, "command": "echo warm"})
		qaCall(t, w.c, "send-keys", map[string]any{"slot": 2, "keys": "cat", "enter": true})
		deadline := time.Now().Add(10 * time.Second)
		for {
			res := callTool(t, w.c, "list-slots", map[string]any{})
			if strings.Contains(res.text(t, "list-slots"), `"cat"`) || time.Now().After(deadline) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}

		sw := qaCall(t, w.c, "start-and-watch", map[string]any{"slot": 2, "command": "typed-into-cat",
			"pattern": "typed-into-cat", "timeout": 5})
		if sw.IsError {
			t.Fatalf("start-and-watch into cat was refused: %s", sw.Text)
		}
		r := qaCall(t, w.c, "execute-command", map[string]any{"slot": 2, "command": "exec-into-cat", "timeoutSeconds": 10})
		if r.IsError || r.Body == nil {
			t.Fatalf("execute-command into cat was refused: %s %v", r.Text, r.Notes)
		}
		if !strings.Contains(r.str("output"), "exec-into-cat") {
			t.Errorf("execute-command into cat returned output %q, want cat's copy of the line", r.str("output"))
		}
		if code, _ := r.num("exitCode"); code != -1 || !containsString(r.Notes, programTypedNote) {
			t.Errorf("execute-command into cat: exitCode %v, notes %q, want -1 and the typed-into-a-program note",
				r.Body["exitCode"], r.Notes)
		}
		screen, _ := qaWaitScreen(t, w.c, 2, time.Second, func(string) bool { return true })
		for _, want := range []string{"typed-into-cat", "exec-into-cat"} {
			if strings.Count(screen, want) < 2 {
				t.Errorf("the slot does not show %q typed and copied by cat: %q", want, screen)
			}
		}
		if strings.Contains(screen, "tmux-mcp-") {
			t.Errorf("a wrapper reached cat: %q", screen)
		}
		qaCall(t, w.c, "send-keys", map[string]any{"slot": 2, "keys": "C-c", "literal": false})
	})
}

func TestSlotRunningIsBusy(t *testing.T) {
	if !errors.Is(errSlotRunning, errSlotBusy) {
		t.Errorf("errSlotRunning does not match errSlotBusy")
	}
	qaNoBackendWords(t, "errSlotRunning", errSlotRunning.Error())
}

// Every variable with HERDR in its name is dropped from isolated panes,
// whatever its prefix.
func TestIsolatedDroppedAnyHerdrName(t *testing.T) {
	for name, want := range map[string]bool{
		"HERDR_ENV": true, "HERDR_PANE_ID": true, "_HERDR_CONT_OWNER": true, "MY_HERDR_THING": true,
		"TMUX": true, "TMUX_PANE": true, "TMUX_TMPDIR": false, "HOME": false, "PATH": false,
	} {
		if got := isolatedDropped(name); got != want {
			t.Errorf("isolatedDropped(%q) = %v, want %v", name, got, want)
		}
	}
	got := isolatedDroppedNames([]string{"_HERDR_CONT_OWNER=/x/herdr.sock|w9:p9", "HOME=/h"},
		[]string{"-HERDR_ENV", "TMUX=/s,1,0", "PATH=/bin"})
	want := []string{"HERDR_ENV", "TMUX", "_HERDR_CONT_OWNER"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("isolatedDroppedNames = %q, want %q", got, want)
	}
}

// An isolated slot started by a server whose environment holds a variable
// with HERDR inside its name, not at its start, carries no such variable.
func TestIsolatedSlotDropsInnerHerdrNames(t *testing.T) {
	qaStopIsolatedServer(t)
	c := startMCPClient(t, []string{
		"_HERDR_CONT_OWNER=/nonexistent/herdr.sock|w9:p9", "HERDR_ENV=1",
	}, "--backend=tmux")
	r := qaExec(t, c, map[string]any{"slot": 4, "isolated": true, "command": "env | grep HERDR | sort"})
	for _, line := range qaLines(r.str("output")) {
		if line != "" {
			t.Errorf("the isolated slot carries %s", line)
		}
	}
	qaStopIsolatedServer(t)
}

// Output longer than the window: execute-command and start-and-watch return
// the last 1000 lines, totalLines counts all of them while the command line
// is in the history, and the page at earlierOffset ends on the line just
// above the first one returned.
func TestLongOutputWindowTouchesEarlierPage(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		check := func(what string, lines []string, total *int, hasEarlier bool, off *int) {
			t.Helper()
			if len(lines) != 1000 || lines[0] != "501" || lines[999] != "1500" {
				t.Errorf("%s returned %d lines, want 501..1500", what, len(lines))
			}
			if total == nil || *total != 1500 {
				t.Errorf("%s totalLines is %v, want 1500", what, total)
			}
			if !hasEarlier || off == nil {
				t.Fatalf("%s hasEarlier %v earlierOffset %v, want true and an offset", what, hasEarlier, off)
			}
			p := qaCapture(t, w.c, map[string]any{"slot": 2, "offset": *off, "lines": 2})
			if len(p.lines) != 2 || p.lines[0] != "499" || p.lines[1] != "500" {
				t.Errorf("%s: the page at earlierOffset %d is %q, want 499 and 500", what, *off, p.lines)
			}
		}
		r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "seq 1 1500", "timeoutSeconds": 30})
		var total, off *int
		if n, ok := r.num("totalLines"); ok {
			total = &n
		}
		if n, ok := r.num("earlierOffset"); ok {
			off = &n
		}
		check("execute-command", qaLines(r.str("output")), total, r.boolean("hasEarlier"), off)

		sw := watch(t, w.c, "start-and-watch", map[string]any{"slot": 2, "command": "seq 1 1500", "timeout": 30})
		check("start-and-watch", qaLines(sw.Output), sw.TotalLines, sw.HasEarlier, sw.EarlierOffset)

		// Exactly 1000 lines fit: nothing lies above them.
		r = qaExec(t, w.c, map[string]any{"slot": 2, "command": "seq 1 1000", "timeoutSeconds": 30})
		lines := qaLines(r.str("output"))
		if n, _ := r.num("totalLines"); len(lines) != 1000 || lines[0] != "1" || n != 1000 || r.boolean("hasEarlier") {
			t.Errorf("seq 1 1000 returned %d lines from %q, totalLines %v, hasEarlier %v; want all 1000 and nothing earlier",
				len(lines), lines[0], r.Body["totalLines"], r.Body["hasEarlier"])
		}
	})
}

// TestWrappedLongOutputKeepsLast1000Lines: a command that takes the wrapper
// path has the same output window as one the prompt hook reports. The slot
// runs bash under a default-command, which gets no prompt hook, so
// execute-command types the wrapper there; the screen shows it. The result
// keeps the last 1000 lines, counts them all, and names the offset whose page
// is the lines just above.
//
// REGRESSION: on the wrapper path execute-command returned the whole output, with no totalLines, hasEarlier or earlierOffset
func TestWrappedLongOutputKeepsLast1000Lines(t *testing.T) {
	bash, err := lookBash()
	if err != nil {
		t.Skip(err)
	}
	useDefaultCommand(t, "exec "+bash+" --norc --noprofile")
	c, _ := agentPaneFixture(t)

	qaExec(t, c, map[string]any{"slot": 2, "command": "true"})
	if screen := qaCapture(t, c, map[string]any{"slot": 2}); !strings.Contains(strings.Join(screen.lines, "\n"), "tmux-mcp-") {
		t.Fatalf("slot 2 does not show the wrapper, so the command did not take the wrapper path: %q", screen.lines)
	}

	r := qaExec(t, c, map[string]any{"slot": 2, "command": "seq 1 1500", "timeoutSeconds": 30})
	lines := qaLines(r.str("output"))
	if len(lines) != 1000 || lines[0] != "501" || lines[999] != "1500" {
		t.Errorf("seq 1 1500 returned %d lines, want 501..1500", len(lines))
	}
	if n, ok := r.num("totalLines"); !ok || n != 1500 {
		t.Errorf("totalLines is %v, want 1500", r.Body["totalLines"])
	}
	off, ok := r.num("earlierOffset")
	if !r.boolean("hasEarlier") || !ok || off <= 0 {
		t.Fatalf("hasEarlier %v earlierOffset %v, want true and a positive offset", r.Body["hasEarlier"], r.Body["earlierOffset"])
	}
	if want := fmt.Sprintf("earlier lines: capture-pane offset=%d", off); !containsString(r.Notes, want) {
		t.Errorf("notes are %q, want %q", r.Notes, want)
	}
	p := qaCapture(t, c, map[string]any{"slot": 2, "offset": off, "lines": 2})
	if len(p.lines) != 2 || p.lines[0] != "499" || p.lines[1] != "500" {
		t.Errorf("the page at earlierOffset %d is %q, want 499 and 500", off, p.lines)
	}

	// Exactly 1000 lines fit: nothing lies above them.
	r = qaExec(t, c, map[string]any{"slot": 2, "command": "seq 1 1000", "timeoutSeconds": 30})
	lines = qaLines(r.str("output"))
	if n, _ := r.num("totalLines"); len(lines) != 1000 || lines[0] != "1" || n != 1000 || r.boolean("hasEarlier") {
		t.Errorf("seq 1 1000 returned %d lines, totalLines %v, hasEarlier %v; want all 1000 and nothing earlier",
			len(lines), r.Body["totalLines"], r.Body["hasEarlier"])
	}
}

// rowFilled is what marks a row of a typed line the line editor drew itself
// as continuing on the next row.
func TestRowFilled(t *testing.T) {
	for _, tc := range []struct {
		row   string
		width int
		want  bool
	}{
		{strings.Repeat("a", 10), 10, true},
		{strings.Repeat("a", 9), 10, false},
		{strings.Repeat("a", 9) + " ", 10, false},
		{strings.Repeat("é", 10), 10, true},
		{"", 0, false},
	} {
		if got := rowFilled(tc.row, tc.width); got != tc.want {
			t.Errorf("rowFilled(%q, %d) = %v, want %v", tc.row, tc.width, got, tc.want)
		}
	}
}

// commandIndex takes the command line closest to the output, and the first
// line only at the top of the history when nothing was above the prompt.
func TestCommandIndex(t *testing.T) {
	before := []string{"old", "% "}
	lines := []string{"old", "% seq 3", "1", "old", "% seq 3", "1"}
	if k, ok := commandIndex(before, lines, "seq 3", false); !ok || k != 4 {
		t.Errorf("commandIndex = %d, %v, want 4, true", k, ok)
	}
	if _, ok := commandIndex([]string{"% "}, []string{"% seq 3", "1"}, "seq 3", false); ok {
		t.Errorf("a first line not at the top of the history was taken for the command line")
	}
	if k, ok := commandIndex([]string{"% "}, []string{"% seq 3", "1"}, "seq 3", true); !ok || k != 0 {
		t.Errorf("commandIndex at the top = %d, %v, want 0, true", k, ok)
	}
}
