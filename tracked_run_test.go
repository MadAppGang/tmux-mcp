package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestDropEchoOfAWrappedCommand: both echoes of a wrapped command, the typed
// line and the printed marker, are dropped, and the output after them stays.
func TestDropEchoOfAWrappedCommand(t *testing.T) {
	echoes := []string{". '/tmp/tmux-mcp-r-1-2/run'", "$ echo started"}
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "the typed line at a prompt and the marker go",
			in:   []string{"% . '/tmp/tmux-mcp-r-1-2/run'", "$ echo started", "started"},
			want: []string{"started"},
		},
		{
			name: "a line after the output that repeats an echo stays",
			in:   []string{"$ echo started", "started", "$ echo started"},
			want: []string{"started", "$ echo started"},
		},
		{
			name: "an empty echo matches nothing",
			in:   []string{"anything"},
			want: []string{"anything"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := echoes
			if strings.HasPrefix(tc.name, "an empty") {
				e = []string{""}
			}
			if got := dropEcho(tc.in, e); !slices.Equal(got, tc.want) {
				t.Errorf("dropEcho(%q, %q) = %q, want %q", tc.in, e, got, tc.want)
			}
		})
	}
}

// TestMarkerLine: the marker is the first line, cut at 60 runes, and marked
// when cut or when more lines follow.
func TestMarkerLine(t *testing.T) {
	long := strings.Repeat("é", 61)
	for _, tc := range []struct{ in, want string }{
		{"npm run dev", "$ npm run dev"},
		{"echo a\necho b", "$ echo a …"},
		{long, "$ " + strings.Repeat("é", 60) + " …"},
		{strings.Repeat("x", 60), "$ " + strings.Repeat("x", 60)},
		{"echo a\n", "$ echo a"},
	} {
		if got := markerLine(tc.in); got != tc.want {
			t.Errorf("markerLine(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestRunScriptText pins both scripts and both typed lines, with a directory
// whose name needs quoting.
func TestRunScriptText(t *testing.T) {
	dir := "/tmp/it's"
	posix, typed := runScript("bash", dir)
	wantPosix := `cat '/tmp/it'\''s/title'
case $- in *e*) __tmux_mcp_e=1; set +e ;; *) __tmux_mcp_e= ;; esac
(
  [ -n "$__tmux_mcp_e" ] && set -e
  . '/tmp/it'\''s/cmd'
)
__tmux_mcp_s=$?
{ echo "$__tmux_mcp_s" > '/tmp/it'\''s/status.tmp' && command mv -f '/tmp/it'\''s/status.tmp' '/tmp/it'\''s/status'; } 2>/dev/null
[ -n "$__tmux_mcp_e" ] && set -e
unset __tmux_mcp_e __tmux_mcp_s
`
	if posix != wantPosix {
		t.Errorf("POSIX script:\n%s\nwant:\n%s", posix, wantPosix)
	}
	if typed != `. '/tmp/it'\''s/run'` {
		t.Errorf("POSIX typed line %q", typed)
	}
	fish, typed := runScript("fish", dir)
	wantFish := `cat '/tmp/it'\''s/title'
fish '/tmp/it'\''s/cmd'
begin; echo $status > '/tmp/it'\''s/status.tmp'; and command mv -f '/tmp/it'\''s/status.tmp' '/tmp/it'\''s/status'; end 2>/dev/null
`
	if fish != wantFish {
		t.Errorf("fish script:\n%s\nwant:\n%s", fish, wantFish)
	}
	if typed != `source '/tmp/it'\''s/run'` {
		t.Errorf("fish typed line %q", typed)
	}
}

// TestPrepareRunFiles: the directory is private, the command is written as it
// was given, and the typed line is short.
func TestPrepareRunFiles(t *testing.T) {
	command := `echo "don't" # $HOME`
	run, err := prepareRun("zsh", command)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run.dir) })

	if !strings.HasPrefix(filepath.Base(run.dir), fmt.Sprintf("%s%d-", runDirPrefix, os.Getpid())) {
		t.Errorf("run directory %s is not named for this process", run.dir)
	}
	info, err := os.Stat(run.dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("run directory mode %v (%v), want 0700", info.Mode().Perm(), err)
	}
	for _, name := range []string{"cmd", "title", "run"} {
		info, err := os.Stat(filepath.Join(run.dir, name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v (%v), want 0600", name, info.Mode().Perm(), err)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(run.dir, "cmd")); string(data) != command+"\n" {
		t.Errorf("cmd holds %q, want the command verbatim", data)
	}
	if data, _ := os.ReadFile(filepath.Join(run.dir, "title")); string(data) != "$ "+command+"\n" {
		t.Errorf("title holds %q", data)
	}
	if len(run.typed) > 62 {
		t.Errorf("the typed line %q is %d characters, longer than 62", run.typed, len(run.typed))
	}
	if !slices.Equal(run.echoes(), []string{run.typed, "$ " + command}) {
		t.Errorf("echoes %q", run.echoes())
	}
}

// TestRunTrackerInput: input while the command runs keeps the record; input
// after it ended drops the record and its directory.
func TestRunTrackerInput(t *testing.T) {
	tr := newRunTracker()
	dir := t.TempDir()
	rec := tr.install(4, dir, nil)
	tr.noteInput(4)
	if tr.current(4) != rec {
		t.Fatal("input to a running command dropped its record")
	}
	if err := os.WriteFile(rec.statusPath(), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tr.noteInput(4)
	if tr.current(4) != nil {
		t.Fatal("input after the command ended kept its record")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the dropped record's directory is still there (%v)", err)
	}

	next := tr.install(4, t.TempDir(), nil)
	again := tr.install(4, t.TempDir(), nil)
	if again.gen <= next.gen {
		t.Errorf("a replacing record has gen %d, not above %d", again.gen, next.gen)
	}
	if _, err := os.Stat(next.dir); !os.IsNotExist(err) {
		t.Errorf("the replaced record's directory is still there (%v)", err)
	}
}

// TestSweepRunDirs: the startup sweep removes the directory of a server that
// is gone and keeps one of a live server.
func TestSweepRunDirs(t *testing.T) {
	dead := filepath.Join(runDirRoot, fmt.Sprintf("%s%d-sweeptest", runDirPrefix, exitedPID(t)))
	live := filepath.Join(runDirRoot, fmt.Sprintf("%s%d-sweeptest", runDirPrefix, os.Getpid()))
	for _, d := range []string{dead, live} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
	}
	sweepRunDirs()
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Errorf("the directory of a dead server survived the sweep (%v)", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Errorf("the directory of a live server was removed: %v", err)
	}
}

// TestWatchResultExitFields: exitStatus and exitCode are always present, and
// exitCode is a number only when the status is exited.
func TestWatchResultExitFields(t *testing.T) {
	code := 3
	for _, tc := range []struct {
		r    WatchResult
		want string
	}{
		{WatchResult{Slot: 1, Event: "exit", ExitStatus: exitStatusExited, ExitCode: &code}, "3"},
		{WatchResult{Slot: 1, Event: "timeout", ExitStatus: exitStatusRunning}, "null"},
		{WatchResult{Slot: 1, Event: "timeout", ExitStatus: exitStatusUnknown}, "null"},
	} {
		data, err := json.Marshal(tc.r)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		if string(fields["exitStatus"]) != `"`+tc.r.ExitStatus+`"` || string(fields["exitCode"]) != tc.want {
			t.Errorf("%s: exitStatus %s, exitCode %s, want %q and %s", data, fields["exitStatus"],
				fields["exitCode"], tc.r.ExitStatus, tc.want)
		}
	}
}

// screenOf is a read of a whole pane that shows lines.
func screenOf(lines ...string) bottomRead { return bottomRead{Lines: lines, Rows: len(lines)} }

// TestPromptReturned: the pane ends at the shell's prompt again, below the
// typed line. A command that was typed and not accepted, one that was never
// typed and one that still runs all leave another picture.
func TestPromptReturned(t *testing.T) {
	const wrapper = ". '/tmp/r/run'"
	for _, tc := range []struct {
		name   string
		before []string
		typed  string
		now    bottomRead
		want   bool
	}{
		{"output, then the prompt", []string{"u@h dir %"}, "ls", screenOf("u@h dir % ls", "a", "u@h dir %"), true},
		{"no output", []string{"u@h dir %"}, "true", screenOf("u@h dir % true", "u@h dir %"), true},
		{"another directory", []string{"u@h dir %"}, "cd /", screenOf("u@h dir % cd /", "u@h / %"), true},
		{"a prompt of one sign", []string{"$"}, "ls", screenOf("$ ls", "a", "$"), true},
		{"output that did not end its line", []string{"u@h %"}, "x", screenOf("u@h % x", "abcu@h %"), true},
		{"a pane that was blank before typing", nil, "ls", screenOf("u@h dir % ls", "a", "u@h dir %"), true},
		{"the prompt was not drawn yet before typing", []string{"p> true"}, "ls", screenOf("p> true", "p> ls", "p>"), true},
		{"a clock on the right", []string{"u@h %      10:00:01"}, "ls", screenOf("u@h % ls      10:00:01", "u@h %      10:00:02"), true},
		{"a clock on the left", []string{"[10:00:01] jack %"}, "ls", screenOf("[10:00:01] jack % ls", "[10:00:07] jack %"), true},
		{"a counter", []string{"9 jack %"}, "ls", screenOf("9 jack % ls", "10 jack %"), true},
		{"a prompt that ends with the command", []string{"box:"}, ":", screenOf("box: :", "box:"), true},
		{"a screen the command cleared", []string{"a", "u@h %"}, "clear", screenOf("u@h %"), true},
		{"the same command as the line above", []string{"u@h % true", "u@h %"}, "true",
			screenOf("u@h % true", "u@h % true", "u@h %"), true},
		{"the same command as the line above, a clock on the right",
			[]string{"u@h % true      10:00:00", "u@h %      10:00:01"}, "true",
			screenOf("u@h % true      10:00:00", "u@h % true      10:00:02", "u@h %      10:00:02"), true},
		{"the same command as the line above, scrolled", []string{"x", "u@h % true", "u@h %"}, "true",
			screenOf("u@h % true", "u@h % true", "u@h %"), true},

		{"never typed", []string{"a", "u@h dir %"}, "ls", screenOf("a", "u@h dir %"), false},
		{"never typed, the same command just above", []string{"u@h % true", "u@h %"}, "true",
			screenOf("u@h % true", "u@h %"), false},
		{"never typed, the command in the output above", []string{"u@h % cat f", "ls", "u@h %"}, "ls",
			screenOf("u@h % cat f", "ls", "u@h %"), false},
		{"never typed, the same command just above, a clock on the right",
			[]string{"u@h % true      10:00:00", "u@h %      10:00:01"}, "true",
			screenOf("u@h % true      10:00:00", "u@h %      10:00:09"), false},
		{"never typed, a clock on the left", []string{"a", "[10:00:01] jack %"}, "ls", screenOf("a", "[10:00:07] jack %"), false},
		{"never typed, the prompt was not drawn yet", []string{"p> true"}, "true", screenOf("p> true", "p>"), false},

		{"typed, not accepted", []string{"a", "u@h %"}, "ls", screenOf("a", "u@h % ls"), false},
		{"typed, not accepted, screen cleared", []string{"a", "u@h $"}, "echo hi", screenOf("u@h $echo hi"), false},
		{"typed, not accepted, screen cleared, a run of spaces in the command",
			[]string{"a", "b", "c", "u@h %"}, "echo a    b", screenOf("u@h % echo a    b"), false},
		{"typed, not accepted, wrapped onto a second line", []string{"a", "u@h %"}, "echo one two three",
			screenOf("a", "u@h % echo one", "two three"), false},

		{"typed, not accepted, the prompt was not drawn yet, the same command above", []string{"p> true"}, "true",
			screenOf("p> true", "p> true"), false},

		{"running, nothing printed", []string{"u@h %"}, "x", screenOf("u@h % x"), false},
		{"running, a question", []string{"u@h %"}, "x", screenOf("u@h % x", "Your name:"), false},
		{"running, a question that starts as the prompt does", []string{"[work] ~/repo $"}, "x",
			screenOf("[work] ~/repo $ x", "[work] Enter name:"), false},
		{"running, a silent read below output like the prompt", []string{"review$"}, "x",
			bottomRead{Lines: []string{"review$ x", "review$"}, Rows: 3, CursorBlank: true}, false},
		{"running, output starts with the prompt's sign", []string{"$"}, "x", screenOf("$ x", "$ 5"), false},
		{"running, output ends with the prompt's sign", []string{"u@h %"}, "x", screenOf("u@h % x", "100 %"), false},
		{"running, the wrapper's marker under a prompt of one sign", []string{"$"}, wrapper,
			screenOf("$ "+wrapper, "$ sleep 30"), false},

		// The limits: a new prompt is not known, and a read under the shell's
		// own prompt looks like the shell.
		{"a wholly new prompt", []string{"u@h %"}, "x", screenOf("u@h % x", "new>"), false},
		{"a read under the same prompt", []string{"box$"}, "read -e -p 'box$ ' x",
			screenOf("box$ read -e -p 'box$ ' x", "box$"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := promptReturned(tc.before, tc.now, tc.typed); got != tc.want {
				t.Errorf("promptReturned(%q, %q, %q) = %v, want %v", tc.before, tc.now.Lines, tc.typed, got, tc.want)
			}
		})
	}
}

// TestSamePrompt: a prompt is known by its whole text, whatever its digits are,
// or by its last word, with the first one when the last is only a sign.
func TestSamePrompt(t *testing.T) {
	for _, tc := range []struct {
		was, line string
		want      bool
	}{
		{"u@h dir %", "u@h dir %", true},
		{"u@h dir %", "u@h other %", true},
		{"dir box$", "other box$", true},
		{"u@h %", "outu@h %", true},
		{"$", "$", true},
		{"❯", "❯", true},
		{"u@h ~/dir>", "u@h ~/dir [1]>", true},
		{"u@h ~/dir [SIGINT]>", "u@h ~/dir>", true},
		{"u@h ~/dir>", "u@h ~/dir [0|1] 1>", true},
		{"u@h ~/dir>", "u@h Pick [1]>", false},
		{"jack@host ~/repo %", "jack@host /tmp %", true},
		{"[10:00:01] jack %", "[10:00:07] jack %", true},
		{"9 jack %", "10 jack %", true},
		{"[10:00:01] jack %", "out[10:00:07] jack %", true},
		{"[work] ~/repo $", "[work] Enter name:", false},
		{"jack ~/p$", "jack password:", false},
		{"jack ~/repo %", "100 %", false},
		{"$", "5 $", false},
		{"$", "$ 5", false},
		{"➜ dir ✗", "➜ other ✗", false},
		{"u@h %", "new>", false},
		{"", "u@h %", false},
		{"u@h %", "", false},
	} {
		if got := samePrompt(tc.was, tc.line); got != tc.want {
			t.Errorf("samePrompt(%q, %q) = %v, want %v", tc.was, tc.line, got, tc.want)
		}
	}
}

// TestNeverTyped: a pane that still shows what it did, with the command on no
// line below, never got the command.
func TestNeverTyped(t *testing.T) {
	was := []string{"% true      10:00:00", "%      10:00:01"}
	for _, tc := range []struct {
		name  string
		was   []string
		lines []string
		want  bool
	}{
		{"unchanged", was, was, true},
		{"only the clock on the right moved", was, []string{"% true      10:00:00", "%      10:00:09"}, true},
		{"only a clock on the left moved", []string{"[10:00:01] %"}, []string{"[10:00:07] %"}, true},
		{"a notice below, without the command", was, append(slices.Clone(was), "[1] done"), true},
		{"the command below", was, append(slices.Clone(was), "% true"), false},
		{"the command on the prompt's line", was, []string{"% true      10:00:00", "% true"}, false},
		{"fewer lines", was, was[1:], false},
		{"nothing was there before", nil, was, false},
	} {
		if got := neverTyped(tc.was, tc.lines, "true"); got != tc.want {
			t.Errorf("%s: neverTyped = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// armedRun makes a hooked command, armed in a directory of its own, the record
// of slot.
func armedRun(t *testing.T, tr *runTracker, slot int, hs *hookSlot, start *watchStart) *trackedRun {
	t.Helper()
	token, err := newToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := hs.arm(token, false); err != nil {
		t.Fatal(err)
	}
	return tr.installHooked(slot, hs, token, start)
}

// writeDone writes the hook's status file.
func writeDone(t *testing.T, hs *hookSlot, text string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(hs.dir, "done")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// TestTrackedRunStatus: what stands in place of a status says whether it was
// written. A file that may not be opened proves it only in a run directory,
// which belongs to one command.
func TestTrackedRunStatus(t *testing.T) {
	const own = "TOKEN"
	for _, tc := range []struct {
		name string
		text string
		mode os.FileMode
		hook exitRead
		file exitRead
	}{
		{"a number", own + " 3\n", 0o600, exitWritten, exitUnreadable},
		{"no number", own + " abc\n", 0o600, exitUnreadable, exitUnreadable},
		{"another command's", strings.Repeat("0", 32) + " 3\n", 0o600, exitPending, exitUnreadable},
		{"a line still being written", own + " 3", 0o600, exitPending, exitPending},
		{"may not be opened", own + " 3\n", 0, exitPending, exitUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == 0 {
				skipAsRoot(t)
			}
			tr := newRunTracker()
			hs := &hookSlot{dir: t.TempDir(), shell: "zsh"}
			hooked := armedRun(t, tr, 1, hs, nil)
			if _, st := hooked.status(); st != exitPending {
				t.Fatalf("with no file, a hooked run's status is %v, want pending", st)
			}
			writeDone(t, hs, strings.ReplaceAll(tc.text, own, hooked.token), tc.mode)
			if _, st := (&runWatch{snap: hooked}).status(); st != tc.hook {
				t.Errorf("a hooked run's status is %v, want %v", st, tc.hook)
			}

			wrapped := tr.install(2, t.TempDir(), nil)
			if _, st := wrapped.status(); st != exitPending {
				t.Fatalf("with no file, a wrapped run's status is %v, want pending", st)
			}
			if err := os.WriteFile(wrapped.statusPath(), []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(wrapped.statusPath(), tc.mode); err != nil {
				t.Fatal(err)
			}
			if _, st := (&runWatch{snap: wrapped}).status(); st != tc.file {
				t.Errorf("a wrapped run's status is %v, want %v", st, tc.file)
			}
		})
	}
}

// fakePane is a pane that answers a watch from two functions of its own.
type fakePane struct {
	Backend
	foreground func() (*PaneState, error)
	lines      []string
}

func (p fakePane) Foreground(context.Context, paneRef) (*PaneState, error) { return p.foreground() }
func (p fakePane) Capture(context.Context, paneRef, int, bool) (string, error) {
	return strings.Join(p.lines, "\n"), nil
}
func (p fakePane) BottomLines(context.Context, paneRef) (bottomRead, error) {
	return screenOf(p.lines...), nil
}
func (p fakePane) Self(context.Context) (paneRef, error)                  { return paneRef{}, errNoWindow }
func (p fakePane) AlternateScreen(context.Context, paneRef) (bool, error) { return false, nil }

// editingState is a shell at its line editor; change alters a copy of it.
func editingState(change func(*PaneState)) func() (*PaneState, error) {
	return func() (*PaneState, error) {
		st := &PaneState{PanePID: 42, ForegroundPID: 42, ForegroundCmd: "zsh", IsAlive: true, InputKnown: true, LineEditing: true}
		if change != nil {
			change(st)
		}
		return st, nil
	}
}

// jobState is a shell with a job in the foreground.
var jobState = editingState(func(st *PaneState) {
	st.ForegroundPID, st.ForegroundCmd, st.LineEditing = 43, "sleep", false
})

// watchFake watches slot 1 of tr on a fake pane, with the exit trigger alone.
func watchFake(t *testing.T, b Backend, tr *runTracker, wait watchWait) *WatchResult {
	t.Helper()
	tgt := paneTarget{Ref: newPaneRef("%9"), Slot: 1}
	base := ""
	r, err := monitorPaneFrom(context.Background(), nil, b, tgt, nil, &base, nil, nil,
		(&slots{runs: tr}).watchRun(tgt), modes["line"], parseTriggers("exit"), wait, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// checkResult compares what a watch says about its command. code is "null" or
// a number.
func checkResult(t *testing.T, r *WatchResult, event, detail, status, code string) {
	t.Helper()
	got := "null"
	if r.ExitCode != nil {
		got = fmt.Sprint(*r.ExitCode)
	}
	if r.Event != event || r.Detail != detail || r.ExitStatus != status || got != code {
		t.Errorf("event %q, detail %q, exitStatus %q, exitCode %s\nwant  %q, %q, %q, %s",
			r.Event, r.Detail, r.ExitStatus, got, event, detail, status, code)
	}
}

// lookState is a pane whose shell is the process pid, with a job in front.
func lookState(pid int) *PaneState {
	return &PaneState{PanePID: pid, ForegroundPID: pid + 1, ForegroundCmd: "sleep", IsAlive: true}
}

// endedPID is the id of a process that has ended.
func endedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// TestWatchOutage: a multiplexer that does not answer says nothing about the
// pane. The watch goes on, and gives the code when the pane is back. When there
// was no answer up to the end, the timeout says so.
func TestWatchOutage(t *testing.T) {
	t.Parallel()
	for name, failure := range map[string]error{
		"no server": errServerGone,
		"refused":   errors.New(multiplexerRefused),
	} {
		for _, route := range []string{"hooked", "wrapped"} {
			t.Run(name+"/"+route, func(t *testing.T) {
				t.Parallel()
				tr := newRunTracker()
				hs := &hookSlot{dir: t.TempDir(), shell: "zsh"}
				finish := func() {}
				if route == "hooked" {
					rec := armedRun(t, tr, 1, hs, nil)
					finish = func() { writeDone(t, hs, rec.token+" 3\n", 0o600) }
				} else {
					rec := tr.install(1, t.TempDir(), nil)
					finish = func() {
						if err := os.WriteFile(rec.statusPath(), []byte("3\n"), 0o600); err != nil {
							t.Error(err)
						}
					}
				}

				looked := false
				toTheEnd := fakePane{foreground: func() (*PaneState, error) {
					if !looked {
						looked = true
						return lookState(os.Getpid()), nil
					}
					return nil, failure
				}}
				checkResult(t, watchFake(t, toTheEnd, tr, watchWait{Seconds: 4}),
					"timeout", "Timed out after 4s; the terminal multiplexer did not answer", exitStatusUnknown, "null")

				start, finished := time.Now(), false
				outage := fakePane{foreground: func() (*PaneState, error) {
					switch at := time.Since(start); {
					case at > 500*time.Millisecond && at < exitStatusGrace+1500*time.Millisecond:
						return nil, failure
					case at < exitStatusGrace+2*time.Second:
						return lookState(os.Getpid()), nil
					}
					if !finished {
						finished = true
						finish()
					}
					return editingState(nil)()
				}}
				checkResult(t, watchFake(t, outage, tr, watchWait{Seconds: 10}),
					"exit", exitedDetail(3), exitStatusExited, "3")
			})
		}
	}
}

// TestWatchPaneThatIsGone: an answer that the pane does not exist, on every look
// for exitStatusGrace, ends the watch. So does no answer at all when the pane's
// shell, known from an earlier look, is no longer a process.
func TestWatchPaneThatIsGone(t *testing.T) {
	t.Parallel()
	missing := func() (*PaneState, error) { return nil, errPaneGone }
	shellEnded := func(t *testing.T) func() (*PaneState, error) {
		pid, looked := endedPID(t), false
		return func() (*PaneState, error) {
			if !looked {
				looked = true
				return lookState(pid), nil
			}
			return nil, errServerGone
		}
	}
	for _, tc := range []struct {
		name    string
		tracked bool
		look    func() (*PaneState, error)
		detail  string
	}{
		{"no such pane", true, missing, goneNoStatusDetail},
		{"no such pane, no tracked command", false, missing, "the pane is gone"},
		{"no answer, the shell ended", true, shellEnded(t), goneNoStatusDetail},
		{"no answer, the shell ended, no tracked command", false, shellEnded(t), "the pane is gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := newRunTracker()
			if tc.tracked {
				armedRun(t, tr, 1, &hookSlot{dir: t.TempDir(), shell: "zsh"}, nil)
			}
			r := watchFake(t, fakePane{foreground: tc.look}, tr, watchWait{Seconds: 10})
			checkResult(t, r, "exit", tc.detail, exitStatusUnknown, "null")
			if r.Elapsed < exitStatusGrace.Seconds() {
				t.Errorf("the watch ended after %.1fs, before the grace was over", r.Elapsed)
			}
		})
	}
	t.Run("missing for a moment", func(t *testing.T) {
		t.Parallel()
		tr := newRunTracker()
		armedRun(t, tr, 1, &hookSlot{dir: t.TempDir(), shell: "zsh"}, nil)
		start := time.Now()
		brief := fakePane{foreground: func() (*PaneState, error) {
			if time.Since(start) < exitStatusGrace-500*time.Millisecond {
				return missing()
			}
			return jobState()
		}}
		checkResult(t, watchFake(t, brief, tr, watchWait{Seconds: 3}),
			"timeout", "Timed out after 3s", exitStatusRunning, "null")
	})
}

// TestRecordDroppedDuringTheWatch: a record that is only dropped was not
// replaced by another command's, and the detail names no other command.
func TestRecordDroppedDuringTheWatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, tr *runTracker)
		detail string
	}{
		{"dropped", func(_ *testing.T, tr *runTracker) { tr.drop(1) }, "Timed out after 1s"},
		{"replaced", func(t *testing.T, tr *runTracker) { tr.install(1, t.TempDir(), nil) },
			"Timed out after 1s; " + replacedDetail},
		{"replaced, then dropped", func(t *testing.T, tr *runTracker) { tr.install(1, t.TempDir(), nil); tr.drop(1) },
			"Timed out after 1s; " + replacedDetail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := newRunTracker()
			armedRun(t, tr, 1, &hookSlot{dir: t.TempDir(), shell: "zsh"}, nil)
			looks := 0
			pane := fakePane{foreground: func() (*PaneState, error) {
				if looks++; looks == 2 {
					tc.change(t, tr)
				}
				return jobState()
			}}
			checkResult(t, watchFake(t, pane, tr, watchWait{Seconds: 1}), "timeout", tc.detail, exitStatusUnknown, "null")
		})
	}
}

// TestForbiddenStatusKeepsTheSlotBusy: a status file that may not be opened ends
// a watch, but does not free the slot for a command while another program holds
// the terminal.
func TestForbiddenStatusKeepsTheSlotBusy(t *testing.T) {
	skipAsRoot(t)
	sl := newSlots(fakePane{foreground: jobState})
	rec := sl.runs.install(1, t.TempDir(), nil)
	if err := os.WriteFile(rec.statusPath(), []byte("0\n"), 0); err != nil {
		t.Fatal(err)
	}
	sl.runs.noteInput(1)
	if !sl.earlierCommandRunning(context.Background(), paneTarget{Ref: newPaneRef("%9"), Slot: 1}) {
		t.Error("the slot takes a command, want it busy")
	}
}

// typedPane is a pane whose shell shows its prompt again below a command, and
// the bottom of the pane as it was before that command was typed.
func typedPane(foreground func() (*PaneState, error)) (fakePane, *watchStart) {
	return fakePane{foreground: foreground, lines: []string{"jack % x", "jack %"}},
		&watchStart{before: []string{"jack %"}, typed: "x"}
}

// TestLaterWatchGivesTheCode: a watch that found the shell at its prompt and no
// status concludes nothing about the command. Input keeps the record, and a
// later watch gives the code that has come since. The first watch waits one
// grace, not two.
func TestLaterWatchGivesTheCode(t *testing.T) {
	t.Parallel()
	pane, start := typedPane(editingState(nil))
	tr := newRunTracker()
	hs := &hookSlot{dir: t.TempDir(), shell: "zsh"}
	rec := armedRun(t, tr, 1, hs, start)
	r := watchFake(t, pane, tr, watchWait{Seconds: 10})
	checkResult(t, r, "exit", promptNoStatusDetail, exitStatusUnknown, "null")
	if limit := (exitStatusGrace + 1500*time.Millisecond).Seconds(); r.Elapsed > limit {
		t.Errorf("the watch took %.1fs, want at most %.1fs", r.Elapsed, limit)
	}

	tr.noteInput(1)
	writeDone(t, hs, rec.token+" 3\n", 0o600)
	checkResult(t, watchFake(t, pane, tr, watchWait{Seconds: 3}), "exit", exitedDetail(3), exitStatusExited, "3")
}

// TestFailedLookRestartsTheGrace: while the pane cannot be read, nobody sees the
// shell at its prompt, so that time does not count. A status that comes within
// the grace after it is still taken.
func TestFailedLookRestartsTheGrace(t *testing.T) {
	t.Parallel()
	tr := newRunTracker()
	hs := &hookSlot{dir: t.TempDir(), shell: "zsh"}
	begin := time.Now()
	var rec *trackedRun
	written := false
	pane, start := typedPane(func() (*PaneState, error) {
		switch at := time.Since(begin); {
		case at > time.Second && at < 2500*time.Millisecond:
			return nil, errors.New("no answer")
		case at > 3500*time.Millisecond && !written:
			written = true
			writeDone(t, hs, rec.token+" 3\n", 0o600)
		}
		return editingState(nil)()
	})
	rec = armedRun(t, tr, 1, hs, start)
	checkResult(t, watchFake(t, pane, tr, watchWait{Seconds: 10}), "exit", exitedDetail(3), exitStatusExited, "3")
}

// TestReportAfterTheTrigger: a watch that ended without a code, or on a pane
// that is gone, reads the status once more and asks nothing of the pane.
func TestReportAfterTheTrigger(t *testing.T) {
	pane := fakePane{foreground: func() (*PaneState, error) {
		t.Error("the pane was asked")
		return nil, errPaneGone
	}}
	for _, tc := range []struct {
		name string
		w    runWatch
	}{
		{"at the prompt", runWatch{noCode: true}},
		{"pane gone", runWatch{gone: true, noCode: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := newRunTracker()
			hs := &hookSlot{dir: t.TempDir(), shell: "zsh"}
			w := tc.w
			w.runs, w.slot, w.snap = tr, 1, armedRun(t, tr, 1, hs, nil)
			if status, code, _, _ := w.report(context.Background(), pane, newPaneRef("%9")); status != exitStatusUnknown || code != nil {
				t.Errorf("with no status: %q, %v, want unknown and no code", status, code)
			}
			writeDone(t, hs, w.snap.token+" 3\n", 0o600)
			if status, code, _, _ := w.report(context.Background(), pane, newPaneRef("%9")); status != exitStatusExited || code == nil || *code != 3 {
				t.Errorf("with a status: %q, %v, want exited and 3", status, code)
			}
		})
	}
}

// TestTimeoutDetailWithoutStatus: a timeout says that the status is missing
// only when the shell read input for the whole grace. A shell that computes, a
// job in front of it and a terminal that cannot be probed are plain timeouts.
func TestTimeoutDetailWithoutStatus(t *testing.T) {
	t.Parallel()
	const plain = "Timed out after 1s"
	clamped := watchWait{Seconds: 1, Clamped: true, Requested: 9}
	for _, tc := range []struct {
		name   string
		state  func() func() (*PaneState, error)
		wait   watchWait
		detail string
		status string
	}{
		{name: "line editing", detail: plain + timeoutNoStatusDetail,
			state: func() func() (*PaneState, error) { return editingState(nil) }},
		{name: "line editing, clamped", wait: clamped,
			detail: strings.TrimSuffix(clamped.timedOutDetail(), ".") + timeoutNoStatusDetail,
			state:  func() func() (*PaneState, error) { return editingState(nil) }},
		{name: "a read of single keys", detail: plain + timeoutNoStatusDetail,
			state: func() func() (*PaneState, error) {
				return editingState(func(st *PaneState) { st.LineEditing, st.KeyReading = false, true })
			}},
		{name: "a read of a line", detail: plain + timeoutNoStatusDetail,
			state: func() func() (*PaneState, error) {
				return editingState(func(st *PaneState) { st.LineEditing, st.ReadingTTY = false, true })
			}},
		{name: "input queued", detail: plain,
			state: func() func() (*PaneState, error) { return editingState(func(st *PaneState) { st.PendingInput = 1 }) }},
		{name: "the shell computes", detail: plain,
			state: func() func() (*PaneState, error) { return editingState(func(st *PaneState) { st.LineEditing = false }) }},
		{name: "the shell computes, then reads", detail: plain,
			state: func() func() (*PaneState, error) {
				start := time.Now()
				return func() (*PaneState, error) {
					return editingState(func(st *PaneState) { st.LineEditing = time.Since(start) > 2*time.Second })()
				}
			}},
		{name: "no probe", detail: plain,
			state: func() func() (*PaneState, error) {
				return editingState(func(st *PaneState) { st.InputKnown, st.LineEditing = false, false })
			}},
		{name: "a job in front", detail: plain, status: exitStatusRunning,
			state: func() func() (*PaneState, error) { return jobState }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := newRunTracker()
			armedRun(t, tr, 1, &hookSlot{dir: t.TempDir(), shell: "zsh"}, nil)
			if tc.wait.Seconds == 0 {
				tc.wait.Seconds = 1
			}
			if tc.status == "" {
				tc.status = exitStatusUnknown
			}
			checkResult(t, watchFake(t, fakePane{foreground: tc.state()}, tr, tc.wait), "timeout", tc.detail, tc.status, "null")
		})
	}
}

// TestRecordedRunLateRow: a history row that comes after the exit trigger gave
// up on it still gives its code, and the detail names the code too.
func TestRecordedRunLateRow(t *testing.T) {
	key := shellKey{pane: newPaneRef("%9"), pid: 42}
	h := fakeHistory(t, nil, nil)
	h.sessions[key] = "s"
	var first time.Time
	h.query = func(context.Context, string, string) ([]byte, error) {
		if first.IsZero() {
			first = time.Now()
		}
		rows := []historyRecord{}
		if time.Since(first) >= historyGrace+600*time.Millisecond {
			rows = append(rows, historyRecord{Timestamp: 1, Duration: 5, Exit: 7, Session: "s"})
		}
		return json.Marshal(rows)
	}
	tr := newRunTracker()
	tr.installRecorded(1, &recordedRun{history: h, key: key, command: "make thing", t0: time.Unix(0, 0)})
	checkResult(t, watchFake(t, fakePane{foreground: editingState(nil)}, tr, watchWait{Seconds: 10}),
		"exit", exitedDetail(7), exitStatusExited, "7")
}

// TestOldWatchBesideNewerCommand: a watch whose command lost its status goes on
// while a newer command starts in the slot, before, around and after the moment
// it gives up. The newer command still reports its own code. The watch does not
// hold the pane's lock, so the race detector has something to see here.
func TestOldWatchBesideNewerCommand(t *testing.T) {
	qaUseTmuxShell(t, qaShellPath(t, "zsh"))
	for _, after := range []time.Duration{time.Second, 2200 * time.Millisecond, 3500 * time.Millisecond} {
		t.Run(after.String(), func(t *testing.T) {
			sl, _, pane, hs, _ := hookedSlot(t)
			ctx := context.Background()
			tgt := paneTarget{Ref: pane, Slot: 1}
			start := func(command string) func(seconds int) *WatchResult {
				echoes, bottom, err := sl.startCommand(ctx, tgt, command)
				if err != nil {
					t.Fatal(err)
				}
				run := sl.watchRun(tgt)
				return func(seconds int) *WatchResult {
					base := ""
					r, err := monitorPaneFrom(ctx, nil, sl.b, tgt, nil, &base, echoes, bottom, run, modes["line"],
						parseTriggers("exit"), watchWait{Seconds: seconds}, nil)
					if err != nil {
						t.Error(err)
						return &WatchResult{}
					}
					return r
				}
			}

			// The first command takes the prompt hook away until the second
			// starts, so it leaves no status.
			old := start("precmd_functions=()")
			if _, ok := hs.armedToken(); !ok {
				t.Skip("the command was not typed under the prompt hook")
			}
			first := make(chan *WatchResult, 1)
			go func() { first <- old(8) }()
			time.Sleep(after)
			next := start("precmd_functions=(_tmux_mcp_precmd); sh -c 'sleep 3; exit 6'")
			checkResult(t, next(20), "exit", exitedDetail(6), exitStatusExited, "6")

			r := <-first
			if r.ExitStatus != exitStatusUnknown || r.ExitCode != nil {
				t.Errorf("the old watch says exitStatus %q, exitCode %v, want unknown and none", r.ExitStatus, r.ExitCode)
			}
			switch r.Detail {
			case promptNoStatusDetail, promptNoStatusDetail + "; " + replacedDetail, "Timed out after 8s; " + replacedDetail:
			default:
				t.Errorf("the old watch ended with event %q, detail %q", r.Event, r.Detail)
			}
		})
	}
}
