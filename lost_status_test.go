package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests watch commands whose exit status never reaches the server: the
// file that carries it is absent, forbidden or senseless, or the shell that
// writes it is gone. The exit trigger ends such a watch and says what is known.
// Beside them stand the runs that must not be taken for one: a late status, a
// long command, a command that waits for input.

// The details a watch gives when a command left no status that can be read.
const (
	atPromptDetail  = "the shell is at its prompt; the command's exit code could not be read"
	endedDetail     = "the command ended; its exit code could not be read"
	paneGoneDetail  = "the pane is gone; the command's exit code could not be read"
	noStatusTimeout = "; the command's exit status is missing or unreadable, " +
		"so it may have ended or may be waiting for input"
)

const (
	// lostTimeout is the timeout, in seconds, of a watch that has to end on
	// its own, and lostWithin is how soon it has to. A call takes a few seconds
	// more than the command, and up to ten more on a loaded machine, where the
	// server waits for the shell before it types.
	lostTimeout = 30
	lostWithin  = 20 * time.Second
	// lostPatience bounds every wait for something that is sure to come.
	lostPatience = 30 * time.Second
)

// lostSlot is one slot of a server of its own, with the shell and the way of
// reporting a status that a test asked for.
type lostSlot struct {
	c       *mcpClient
	n       int // the slot's number
	shell   string
	hookDir string // where the prompt hook writes; "" in a wrapped slot
	ran     string // a file the command makes, which proves that it ran
	lose    string // a script that takes a hooked command's status away
}

// lostNumbers holds the slot numbers that are free. Every server these tests
// start is a child of the test process and so belongs to the same agent
// session, which shares its slots. Tests that run at the same time each need a
// number of their own. The size also bounds how many run at once.
var lostNumbers = func() chan int {
	const size = 8
	free := make(chan int, size)
	for n := 1; n <= size; n++ {
		free <- n
	}
	return free
}()

// takeLostNumber takes a slot number for as long as the test runs. It is called
// before the test's tmux session is made, so the number is given back after the
// session, and the slot in it, are gone.
func takeLostNumber(t *testing.T) int {
	t.Helper()
	n := <-lostNumbers
	t.Cleanup(func() { lostNumbers <- n })
	return n
}

// lostSpawn is held while a slot is spawned under a changed tmux option. The
// option is global and is read only as the pane starts, so tests that run in
// parallel can each have a shell of their own.
var lostSpawn sync.Mutex

// spawnUnder opens slot n while the global tmux option holds value.
func spawnUnder(t *testing.T, c *mcpClient, n int, option, value string) {
	t.Helper()
	lostSpawn.Lock()
	defer lostSpawn.Unlock()
	old := tmuxExec(t, "show-options", "-gv", option)
	defer tmuxExec(t, "set-option", "-g", option, old)
	tmuxExec(t, "set-option", "-g", option, value)
	c.callToolJSON(t, "open-pane", map[string]any{"slot": n, "window": true}, &map[string]any{})
}

// hookedLostSlot opens a tmux slot whose shell reports through the prompt hook.
func hookedLostSlot(t *testing.T, shell string) lostSlot {
	t.Helper()
	path := qaShellPath(t, shell)
	n := takeLostNumber(t)
	c, _ := agentPaneFixture(t)
	spawnUnder(t, c, n, "default-shell", path)
	return readyLostSlot(t, c, n, shell, "window")
}

// readyLostSlot runs a first command in a hooked slot, so that the hook is
// known to be installed, and finds the hook's directory. where is the argument
// that says where the slot is: window or isolated.
func readyLostSlot(t *testing.T, c *mcpClient, n int, shell, where string) lostSlot {
	t.Helper()
	// A new shell on a loaded machine can drop the first keys, which the
	// server reports as an error.
	for deadline := time.Now().Add(lostPatience); ; time.Sleep(200 * time.Millisecond) {
		r := qaCall(t, c, "execute-command", map[string]any{"slot": n, "command": "true", where: true})
		if !r.IsError {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot never took its first command: %s", r.Text)
		}
	}
	dirs, err := filepath.Glob(filepath.Join(integrationRoot(), fmt.Sprintf("s-%d-*", c.cmd.Process.Pid)))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("the server has hook directories %v (%v), want one", dirs, err)
	}
	t.Cleanup(func() { _ = os.Chmod(dirs[0], 0o700) })

	tmp := t.TempDir()
	s := lostSlot{c: c, n: n, shell: shell, hookDir: dirs[0], ran: filepath.Join(tmp, "ran"), lose: filepath.Join(tmp, "lose")}
	if err := os.WriteFile(s.lose, []byte(s.expand(loseScripts[shell])), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

// loseScripts take the status of the command that sources them away again, once
// the prompt hook has written it. They add a prompt hook after the server's,
// which moves the file to {ran}. Until then the umask keeps the file from being
// read, so no watch can catch the status in between.
var loseScripts = map[string]string{
	"zsh": `lose() { if [ -e {dir}/done ] && [ ! -e {ran} ]; then mv {dir}/done {ran}; umask 022; fi; }
precmd_functions+=(lose)
umask 777
`,
	"bash": `lose() { if [ -e {dir}/done ] && [ ! -e {ran} ]; then mv {dir}/done {ran}; umask 022; fi; }
PROMPT_COMMAND="$PROMPT_COMMAND; lose"
umask 777
`,
	"fish": `function lose --on-event fish_prompt
  if [ -e {dir}/done ]; and [ ! -e {ran} ]
    mv {dir}/done {ran}
    umask 022
  end
end
umask 777
`,
}

// wrappedLostSlot opens a tmux slot whose shell runs under a default-command.
// Such a shell gets no prompt hook, so the server types its wrapper there.
// before is run ahead of the shell, by whatever shell tmux uses.
func wrappedLostSlot(t *testing.T, shell, ran, before string) lostSlot {
	t.Helper()
	command := ""
	for _, sh := range watchedShells(t) {
		if sh.name == shell {
			command = sh.command
		}
	}
	if command == "" {
		t.Skipf("%s is not installed", shell)
	}
	n := takeLostNumber(t)
	c, _ := agentPaneFixture(t)
	t.Cleanup(func() {
		for _, dir := range runDirs(t, c) {
			_ = os.Chmod(dir, 0o700)
			_ = os.RemoveAll(dir)
		}
	})
	spawnUnder(t, c, n, "default-command", before+command)
	if screen, ok := qaWaitScreen(t, c, n, lostPatience, func(s string) bool { return strings.TrimSpace(s) != "" }); !ok {
		t.Fatalf("the slot's shell never drew a prompt: %q", screen)
	}
	return lostSlot{c: c, n: n, shell: shell, ran: ran}
}

// removingMv puts an mv in front of the shell's own that takes the status away
// again right after the wrapper has moved it into place, to the file ran. The
// shell is not in the foreground while it runs, so no watch reads the status in
// between; the pause outlasts a look at the pane that began before it did.
func removingMv(t *testing.T, ran string) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
for to; do :; done
case $to in
*/status) ;;
*) exec /bin/mv "$@" ;;
esac
sleep 0.5
/bin/mv "$@"
[ -e ` + shellQuote(ran) + ` ] || /bin/mv "$to" ` + shellQuote(ran) + `
`
	if err := os.WriteFile(filepath.Join(dir, "mv"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return "export PATH=" + shellQuote(dir+":"+os.Getenv("PATH")) + "; "
}

// expand fills in the paths a command names: {dir} is the directory of its
// status file, {ran} the file that proves it ran, {lose} the script above.
func (s lostSlot) expand(command string) string {
	dir := s.hookDir
	switch {
	case dir != "":
	case s.shell == "fish":
		dir = "(dirname (status filename))"
	default:
		// The wrapper sources the command from its run directory.
		dir = "${BASH_SOURCE%/*}"
	}
	return strings.NewReplacer("{dir}", dir, "{ran}", s.ran, "{lose}", s.lose).Replace(command)
}

// tryStart calls start-and-watch once. The error is the one the call itself
// failed with, as when the command could not be typed.
func (s lostSlot) tryStart(t *testing.T, args map[string]any) (res callToolResult, err error) {
	t.Helper()
	_, p := s.c.send("tools/call", map[string]any{"name": "start-and-watch", "arguments": args})
	select {
	case raw := <-p.result:
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("unmarshal start-and-watch result: %v\nraw: %s", err, raw)
		}
	case err = <-p.errCh:
	case <-time.After(120 * time.Second):
		t.Fatal("start-and-watch timed out")
	}
	return res, err
}

// start runs start-and-watch with the exit trigger alone and returns its result
// and how long the call took. It fails when the server did not take the path to
// a status that the slot was made for.
func (s lostSlot) start(t *testing.T, command string, timeout int) (watchJSON, time.Duration) {
	t.Helper()
	args := map[string]any{"slot": s.n, "command": s.expand(command), "timeout": timeout, "triggers": "exit"}
	began := time.Now()
	res, err := s.tryStart(t, args)
	// A shell on a loaded machine can be too slow to read the keys. Nothing ran
	// then, and what was typed is taken off the line before the next try.
	for deadline := began.Add(lostPatience); err != nil &&
		strings.Contains(err.Error(), errInputNotTaken.Error()) && time.Now().Before(deadline); {
		t.Logf("typed again: %v", err)
		s.c.callToolJSON(t, "send-keys", map[string]any{"slot": s.n, "keys": "C-u", "literal": false}, &map[string]any{})
		began = time.Now()
		res, err = s.tryStart(t, args)
	}
	took := time.Since(began)
	if err != nil {
		t.Fatalf("start-and-watch %v failed: %v", args, err)
	}
	if res.IsError {
		t.Fatalf("start-and-watch %v failed: %s", args, res.text(t, "start-and-watch"))
	}
	w := decodeWatch(t, "start-and-watch", res)
	want := 0
	if s.hookDir == "" {
		want = 1
	}
	if dirs := runDirs(t, s.c); len(dirs) != want {
		t.Fatalf("the server has run directories %v, want %d", dirs, want)
	}
	return w, took
}

// send types keys into the slot.
func (s lostSlot) send(t *testing.T, keys string, enter bool) {
	t.Helper()
	s.c.callToolJSON(t, "send-keys", map[string]any{"slot": s.n, "keys": keys, "enter": enter}, &map[string]any{})
}

// statusLeft says what stands in place of the command's status: "absent",
// "forbidden", or the last word of the file.
func (s lostSlot) statusLeft(t *testing.T) string {
	t.Helper()
	path := filepath.Join(s.hookDir, "done")
	if s.hookDir == "" {
		path = filepath.Join(runDirs(t, s.c)[0], "status")
	}
	if _, err := os.Lstat(path); err != nil {
		return "absent"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "forbidden"
	}
	return lastWord(string(data))
}

func lastWord(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[len(f)-1]
}

// requireRan asserts that the command got as far as making its file.
func (s lostSlot) requireRan(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(s.ran); err != nil {
		t.Fatalf("the command did not run, so its status was not lost: %v", err)
	}
}

// requireTakenAway asserts that the command's status was written, as 0, before
// it was moved out of the server's sight.
func (s lostSlot) requireTakenAway(t *testing.T) {
	t.Helper()
	if err := os.Chmod(s.ran, 0o600); err != nil {
		t.Fatalf("no status was written, so none was taken away: %v", err)
	}
	data, err := os.ReadFile(s.ran)
	if err != nil || lastWord(string(data)) != "0" {
		t.Fatalf("the status that was taken away reads %q (%v), want 0 at its end", data, err)
	}
}

// checkLost asserts that a watch ended through the exit trigger, long before
// its timeout, with no code and with detail. It does not stop the test.
func checkLost(t *testing.T, w watchJSON, took time.Duration, detail string) {
	t.Helper()
	if w.Event != "exit" || w.Detail != detail || w.ExitStatus != "unknown" || w.code() != "null" {
		t.Errorf("event %q, detail %q, exitStatus %q, exitCode %s after %.1fs\nwant  \"exit\", detail %q, \"unknown\", null",
			w.Event, w.Detail, w.ExitStatus, w.code(), took.Seconds(), detail)
	}
	if took > lostWithin {
		t.Errorf("the call returned after %.1fs of a %ds timeout, want at most %v", took.Seconds(), lostTimeout, lostWithin)
	}
}

// requireTimedOut asserts that a watch ran to its timeout, with exactly detail.
func requireTimedOut(t *testing.T, w watchJSON, detail string) {
	t.Helper()
	if w.Event != "timeout" || w.Detail != detail || w.code() != "null" {
		t.Fatalf("event %q, detail %q, exitCode %s\nwant  \"timeout\", detail %q, null", w.Event, w.Detail, w.code(), detail)
	}
}

// skipAsRoot skips a case that a file mode makes: root is not bound by one.
func skipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("file modes do not bind root")
	}
}

// lostCase is a command whose status is lost while its shell stays.
type lostCase struct {
	name    string
	shells  []string
	command string
	left    string // what statusLeft says afterwards
	detail  string
	modes   bool // the case is made by a file mode
}

// TestLostStatusHooked: in a slot whose prompt hook reports the status, the
// watch ends when the shell is back and no status can be read. A file that may
// not be opened does not show which command it is for, so it says no more than
// an absent one. One that names this command proves its end.
func TestLostStatusHooked(t *testing.T) {
	t.Parallel()
	for _, tc := range []lostCase{
		{
			name: "absent", shells: []string{"zsh", "bash", "fish"}, modes: true,
			command: "chmod 500 {dir}; touch {ran}", left: "absent", detail: atPromptDetail,
		},
		{
			name: "deleted", shells: []string{"zsh", "bash", "fish"},
			command: ". {lose}", left: "absent", detail: atPromptDetail,
		},
		{
			name: "mode 000", shells: []string{"zsh", "bash", "fish"}, modes: true,
			command: "touch {ran}; umask 777", left: "forbidden", detail: atPromptDetail,
		},
		{
			// The file is put in place complete and write-protected, so the
			// hook cannot replace it with the real status.
			name: "not a number", shells: []string{"zsh", "bash", "fish"}, modes: true,
			command: "read t f < {dir}/armed; echo $t abc > {dir}/new; chmod 400 {dir}/new; touch {ran}; mv {dir}/new {dir}/done",
			left:    "abc", detail: endedDetail,
		},
	} {
		for _, shell := range tc.shells {
			t.Run(shell+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				if tc.modes {
					skipAsRoot(t)
				}
				s := hookedLostSlot(t, shell)
				w, took := s.start(t, tc.command, lostTimeout)
				s.requireRan(t)
				if left := s.statusLeft(t); left != tc.left {
					t.Fatalf("the status file is %q, want %q", left, tc.left)
				}
				if tc.name == "deleted" {
					s.requireTakenAway(t)
				}
				checkLost(t, w, took, tc.detail)
			})
		}
	}
}

// TestLostStatusWrapped: the same with the server's wrapper, which writes into
// a directory made for this one command. Any file there is this command's, so
// one that may not be opened proves the end too. fish has a wrapper of its own,
// and dash shows no line editor at its prompt.
func TestLostStatusWrapped(t *testing.T) {
	t.Parallel()
	for _, tc := range []lostCase{
		{
			name: "absent", shells: []string{"bash", "fish"}, modes: true,
			command: "chmod 500 {dir}; touch {ran}", left: "absent", detail: atPromptDetail,
		},
		{
			name: "deleted", shells: []string{"bash", "fish", "dash"},
			command: "true", left: "absent", detail: atPromptDetail,
		},
		{
			name: "mode 000", shells: []string{"bash"}, modes: true,
			command: "touch {ran}", left: "forbidden", detail: endedDetail,
		},
		{
			name: "not a number", shells: []string{"bash"}, modes: true,
			command: "echo abc > {dir}/status; chmod 500 {dir}; touch {ran}", left: "abc", detail: endedDetail,
		},
	} {
		for _, shell := range tc.shells {
			t.Run(shell+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				if tc.modes {
					skipAsRoot(t)
				}
				ran, before := filepath.Join(t.TempDir(), "ran"), ""
				switch tc.name {
				case "deleted":
					before = removingMv(t, ran)
				case "mode 000":
					before = "umask 777; "
				}
				s := wrappedLostSlot(t, shell, ran, before)
				w, took := s.start(t, tc.command, lostTimeout)
				s.requireRan(t)
				if left := s.statusLeft(t); left != tc.left {
					t.Fatalf("the status file is %q, want %q", left, tc.left)
				}
				if tc.name == "deleted" {
					s.requireTakenAway(t)
				}
				checkLost(t, w, took, tc.detail)
			})
		}
	}
}

// TestLostStatusPaneGone: a command that replaces the slot's shell, or kills
// it, takes the pane along, and no hook is left to write a status.
func TestLostStatusPaneGone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, command string }{
		{"zsh/exec", "touch {ran}; exec sleep 1"},
		{"fish/exec", "touch {ran}; exec sleep 1"},
		{"zsh/kill", "touch {ran}; kill -9 $$"},
		{"bash/kill", "touch {ran}; kill -9 $$"},
		{"fish/kill", "touch {ran}; kill -9 $fish_pid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			shell, _, _ := strings.Cut(tc.name, "/")
			s := hookedLostSlot(t, shell)
			w, took := s.start(t, tc.command, lostTimeout)
			s.requireRan(t)
			checkLost(t, w, took, paneGoneDetail)
		})
	}
}

// TestLostStatusHerdr: a lost status ends the watch on herdr as it does on tmux.
func TestLostStatusHerdr(t *testing.T) {
	t.Parallel()
	s := readyLostSlot(t, qaHerdrWorld(t, "zsh").c, takeLostNumber(t), "zsh", "window")
	w, took := s.start(t, ". {lose}", lostTimeout)
	s.requireTakenAway(t)
	checkLost(t, w, took, atPromptDetail)
}

// TestLostStatusAfterLoss: a loss concerns the command it befell and no other. A
// second watch looks again and gives the same answer, and the next command in
// the slot reports its own code.
func TestLostStatusAfterLoss(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, s lostSlot, command string) {
		w, took := s.start(t, command, lostTimeout)
		s.requireTakenAway(t)
		checkLost(t, w, took, atPromptDetail)

		began := time.Now()
		w = watch(t, s.c, "watch-pane", map[string]any{"slot": s.n, "timeout": lostTimeout, "triggers": "exit"})
		checkLost(t, w, time.Since(began), atPromptDetail)

		// The path to the next status is the server's choice.
		requireExited(t, watch(t, s.c, "start-and-watch", map[string]any{
			"slot": s.n, "command": "sh -c 'exit 5'", "timeout": lostTimeout, "triggers": "exit",
		}), 5)
	}
	t.Run("hooked", func(t *testing.T) {
		t.Parallel()
		check(t, hookedLostSlot(t, "zsh"), ". {lose}")
	})
	t.Run("wrapped", func(t *testing.T) {
		t.Parallel()
		ran := filepath.Join(t.TempDir(), "ran")
		check(t, wrappedLostSlot(t, "bash", ran, removingMv(t, ran)), "true")
	})
}

// TestLostStatusNewPrompt states a limit: a command that leaves no status and
// changes the prompt completely is not seen to end. Without a status only the
// prompt the command was typed at tells a shell that is back from a command
// that reads a line, and that prompt never returns. The watch runs to its
// timeout, and its detail says that the status is missing.
func TestLostStatusNewPrompt(t *testing.T) {
	t.Parallel()
	const timeout = 10
	s := hookedLostSlot(t, "zsh")
	w, _ := s.start(t, ". {lose}; PROMPT='new> '", timeout)
	s.requireTakenAway(t)
	requireUnknown(t, w)
	requireTimedOut(t, w, fmt.Sprintf("Timed out after %ds", timeout)+noStatusTimeout)
}

// TestLostStatusClockPrompt: a prompt with a clock on its left is the shell's
// prompt again, whatever the clock shows by then.
func TestLostStatusClockPrompt(t *testing.T) {
	t.Parallel()
	s := hookedLostSlot(t, "zsh")
	qaExec(t, s.c, map[string]any{"slot": s.n, "command": "PROMPT='[%D{%H:%M:%S}] jack %# '"})
	// The pause makes the clock show another second.
	w, took := s.start(t, ". {lose}; sleep 1.1", lostTimeout)
	s.requireTakenAway(t)
	checkLost(t, w, took, atPromptDetail)
}

// TestLostStatusSharedWord: a read whose prompt only starts with the word the
// shell's prompt starts with is not the shell at its prompt. The watch runs to
// its timeout while the read waits, and a later one gives the command's code.
func TestLostStatusSharedWord(t *testing.T) {
	t.Parallel()
	const timeout = 6
	s := hookedLostSlot(t, "bash")
	qaExec(t, s.c, map[string]any{"slot": s.n, "command": "PS1='[work] ~/repo $ '"})
	w, _ := s.start(t, "read -e -p '[work] Enter name: ' x; touch {ran}; sh -c 'exit 3'", timeout)
	s.answerRead(t)
	requireUnknown(t, w)
	requireTimedOut(t, w, fmt.Sprintf("Timed out after %ds", timeout)+noStatusTimeout)
	requireExited(t, s.watchAgain(t), 3)
}

// answerRead asserts that a command waits in a read, and gives it a line. The
// command makes its file once the read returns.
func (s lostSlot) answerRead(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(s.ran); err == nil {
		t.Fatal("the read returned without input, so it was not waiting")
	}
	s.send(t, "answer", true)
	if !waitForFile(s.ran, lostPatience) {
		t.Fatal("the read did not take the line it was sent, so it was not waiting")
	}
}

// watchAgain watches the slot with the exit trigger alone.
func (s lostSlot) watchAgain(t *testing.T) watchJSON {
	t.Helper()
	return watch(t, s.c, "watch-pane", map[string]any{"slot": s.n, "timeout": lostTimeout, "triggers": "exit"})
}

// TestLostStatusSamePrompt states a limit: a command that reads a line in the
// slot's own shell, under a prompt that looks like the shell's, is reported as a
// shell at its prompt while it still waits. bash runs the same line editor for
// both, in the same process and with the same terminal modes, and the last line
// of the screen is the same text, so nothing that can be seen tells the two
// apart. The detail therefore does not say that the command ended, and once the
// read is answered, a later watch gives the command's own code.
func TestLostStatusSamePrompt(t *testing.T) {
	t.Parallel()
	s := hookedLostSlot(t, "bash")
	qaExec(t, s.c, map[string]any{"slot": s.n, "command": "PS1='box$ '"})
	w, took := s.start(t, "read -e -p 'box$ ' x; touch {ran}; sh -c 'sleep 3; exit 3'", lostTimeout)
	s.answerRead(t)
	checkLost(t, w, took, atPromptDetail)
	requireExited(t, s.watchAgain(t), 3)
}

// TestLostStatusCode: a status that does arrive is reported as the code it is,
// also when the command ends the shell, and when it is written a second after
// the shell is back.
func TestLostStatusCode(t *testing.T) {
	t.Parallel()
	hooked := func(shell string) func(*testing.T) lostSlot {
		return func(t *testing.T) lostSlot { return hookedLostSlot(t, shell) }
	}
	wrapped := func(shell string) func(*testing.T) lostSlot {
		return func(t *testing.T) lostSlot {
			return wrappedLostSlot(t, shell, filepath.Join(t.TempDir(), "ran"), "")
		}
	}
	for _, tc := range []struct {
		name    string
		open    func(*testing.T) lostSlot
		command string
		ended   bool // the command ends the slot's shell
		modes   bool
	}{
		{name: "zsh/code", open: hooked("zsh"), command: "sh -c 'exit 3'"},
		{name: "bash/code", open: hooked("bash"), command: "sh -c 'exit 3'"},
		{name: "fish/code", open: hooked("fish"), command: "sh -c 'exit 3'"},
		{name: "bash/wrapped", open: wrapped("bash"), command: "sh -c 'exit 3'"},
		{name: "fish/wrapped", open: wrapped("fish"), command: "sh -c 'exit 3'"},
		{name: "zsh/exit", open: hooked("zsh"), command: "exit 3", ended: true},
		{name: "bash/exit", open: hooked("bash"), command: "exit 3", ended: true},
		{name: "fish/exit", open: hooked("fish"), command: "exit 3", ended: true},
		{
			name: "zsh/late", open: hooked("zsh"), modes: true,
			command: "read t f < {dir}/armed; echo $t 3 > {dir}/late; chmod 500 {dir}; " +
				"(sleep 1; chmod 700 {dir}; mv {dir}/late {dir}/done) &",
		},
		{
			name: "bash/late wrapped", open: wrapped("bash"), modes: true,
			command: "cd {dir}; echo 3 > late; chmod 500 .; " +
				"(sleep 1; chmod 700 .; mv late status) >/dev/null 2>&1 &",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.modes {
				skipAsRoot(t)
			}
			w, _ := tc.open(t).start(t, tc.command, lostTimeout)
			if tc.ended {
				requireShellEnded(t, w, 3)
				return
			}
			requireExited(t, w, 3)
		})
	}
}

// TestLostStatusRunning: a command that outlasts the watch, as a job in the
// foreground or as a loop in the shell itself, is a plain timeout. Its status is
// not missing, it is not due yet, and the detail says nothing about one.
func TestLostStatusRunning(t *testing.T) {
	t.Parallel()
	const timeout = 4
	// The jobs and the loops end with the test, which removes the file they
	// look for.
	const job = "sh -c 'while [ -e {ran} ]; do sleep 1; done'"
	for _, tc := range []struct {
		name, command string
		wrapped       bool
	}{
		{name: "zsh/job", command: job},
		{name: "bash/job wrapped", command: job, wrapped: true},
		{name: "zsh/loop", command: "while [ -e {ran} ]; do :; done"},
		{name: "bash/loop", command: "while [ -e {ran} ]; do :; done"},
		{name: "fish/loop", command: "while [ -e {ran} ]; end"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			shell, _, _ := strings.Cut(tc.name, "/")
			var s lostSlot
			if tc.wrapped {
				s = wrappedLostSlot(t, shell, filepath.Join(t.TempDir(), "ran"), "")
			} else {
				s = hookedLostSlot(t, shell)
			}
			if err := os.WriteFile(s.ran, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			w, _ := s.start(t, tc.command, timeout)
			requireTimedOut(t, w, fmt.Sprintf("Timed out after %ds", timeout))
			if tc.command == job && w.ExitStatus != "running" {
				t.Errorf("exitStatus %q for a job in the foreground, want running", w.ExitStatus)
			}
		})
	}
}

// TestLostStatusWaitingRead: a read in the slot's own shell leaves the terminal
// as a prompt does. Its prompt is not the shell's, so the watch does not end on
// it, and the timeout says that the command may be waiting for input.
func TestLostStatusWaitingRead(t *testing.T) {
	t.Parallel()
	const timeout = 6
	for _, tc := range []struct {
		shell, command, answer string
		enter                  bool
	}{
		{shell: "bash", command: "read -s -n 1 -p 'Press a key ' x; touch {ran}", answer: "y"},
		{shell: "fish", command: "read -P 'Your name: ' x; touch {ran}", answer: "answer", enter: true},
	} {
		t.Run(tc.shell, func(t *testing.T) {
			t.Parallel()
			s := hookedLostSlot(t, tc.shell)
			w, _ := s.start(t, tc.command, timeout)

			// The read has not returned, and returns once it gets its input.
			if _, err := os.Stat(s.ran); err == nil {
				t.Fatal("the read returned without input, so it was not waiting")
			}
			s.send(t, tc.answer, tc.enter)
			if !waitForFile(s.ran, lostPatience) {
				t.Fatal("the read did not take the input it was sent, so it was not waiting")
			}
			requireUnknown(t, w)
			requireTimedOut(t, w, fmt.Sprintf("Timed out after %ds", timeout)+noStatusTimeout)
		})
	}
}

// TestLostStatusSilentRead: a command that prints the text of the prompt and
// then reads a line with no prompt of its own leaves the cursor on a blank row
// below that text. The shell is not at its prompt, so the watch runs to its
// timeout, and a later one gives the command's code.
func TestLostStatusSilentRead(t *testing.T) {
	t.Parallel()
	const timeout = 6
	s := hookedLostSlot(t, "bash")
	w := s.startSilentRead(t, timeout)
	s.answerRead(t)
	requireUnknown(t, w)
	requireTimedOut(t, w, fmt.Sprintf("Timed out after %ds", timeout)+noStatusTimeout)
	requireExited(t, s.watchAgain(t), 3)
}

// TestLostStatusSilentReadHerdr states a limit: herdr reports no cursor and
// leaves a blank row at the end out of its reads, so there the same read is
// reported as a shell at its prompt. A later watch gives the command's code.
func TestLostStatusSilentReadHerdr(t *testing.T) {
	t.Parallel()
	s := readyLostSlot(t, qaHerdrWorld(t, "bash").c, takeLostNumber(t), "bash", "window")
	began := time.Now()
	w := s.startSilentRead(t, lostTimeout)
	took := time.Since(began)
	s.answerRead(t)
	checkLost(t, w, took, atPromptDetail)
	requireExited(t, s.watchAgain(t), 3)
}

// startSilentRead watches a command that prints the prompt's text, reads a line
// with no prompt, and exits with code 3 some time after it got one.
func (s lostSlot) startSilentRead(t *testing.T, timeout int) watchJSON {
	t.Helper()
	qaExec(t, s.c, map[string]any{"slot": s.n, "command": "PS1='review$ '"})
	w, _ := s.start(t, "echo 'review$'; read -e x; touch {ran}; sh -c 'sleep 3; exit 3'", timeout)
	return w
}

// aloneLostSlot opens an isolated slot on a tmux server of its own, where it is
// the only pane, and returns the server's socket. The path is short because a
// socket's path may be only about 100 bytes long.
func aloneLostSlot(t *testing.T) (lostSlot, string) {
	t.Helper()
	return aloneLostSlotIn(t, "")
}

// aloneLostSlotIn is aloneLostSlot with the socket below a folder of this name.
func aloneLostSlotIn(t *testing.T, folder string) (lostSlot, string) {
	t.Helper()
	path := qaShellPath(t, "zsh")
	n := takeLostNumber(t)
	dir, err := os.MkdirTemp("/tmp", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(dir, folder)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(parent, fmt.Sprintf("tmux-%d", os.Getuid()), headlessSocket)
	t.Cleanup(func() {
		_ = exec.Command("tmux", "-S", socket, "kill-server").Run()
		_ = os.RemoveAll(dir)
	})
	c := startMCPClient(t, []string{"TMUX_TMPDIR=" + parent, "SHELL=" + path})
	return readyLostSlot(t, c, n, "zsh", "isolated"), socket
}

// TestLostStatusOnlyPane: the server of an isolated slot ends with its last
// pane, and nothing is left to say that the pane does not exist. The shell's
// process has ended too, and that ends the watch.
func TestLostStatusOnlyPane(t *testing.T) {
	t.Parallel()
	for name, command := range map[string]string{
		"exec": "touch {ran}; exec sleep 1",
		"kill": "touch {ran}; kill -9 $$",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, socket := aloneLostSlot(t)
			w, took := s.start(t, command, lostTimeout)
			s.requireRan(t)
			if err := exec.Command("tmux", "-S", socket, "list-panes", "-a").Run(); err == nil {
				t.Fatal("the slot's tmux server still runs, so the slot was not its only pane")
			}
			checkLost(t, w, took, paneGoneDetail)
		})
	}
}

// awayFor moves a socket away once the file ran is there, for as long as d, and
// returns a function that waits until it is back.
func awayFor(t *testing.T, socket, ran string, d time.Duration) (back func()) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		if !waitForFile(ran, lostPatience) {
			done <- fmt.Errorf("the command never made %s", ran)
			return
		}
		if err := os.Rename(socket, socket+".away"); err != nil {
			done <- err
			return
		}
		time.Sleep(d)
		done <- os.Rename(socket+".away", socket)
	}()
	return func() {
		t.Helper()
		if err := <-done; err != nil {
			t.Fatalf("the multiplexer was not out of reach as planned: %v", err)
		}
	}
}

// TestLostStatusOutage: while the multiplexer is out of reach the command runs
// on. A watch waits for it to be back and gives the code; one that ends first
// says that there was no answer, and a later one gives the code.
func TestLostStatusOutage(t *testing.T) {
	t.Parallel()
	// The first pause lets the watch begin before the multiplexer is away.
	const command, away = "sleep 1; touch {ran}; sh -c 'sleep 10; exit 3'", 8 * time.Second
	for name, open := range map[string]func(t *testing.T) (lostSlot, string){
		"tmux": aloneLostSlot,
		"herdr": func(t *testing.T) (lostSlot, string) {
			path := qaShellPath(t, "zsh")
			n := takeLostNumber(t)
			h := qaHerdr(t, []string{"SHELL=" + path})
			return readyLostSlot(t, qaHerdrClient(t, h, "SHELL="+path), n, "zsh", "window"), h.socket
		},
	} {
		t.Run(name+"/then back", func(t *testing.T) {
			t.Parallel()
			s, socket := open(t)
			back := awayFor(t, socket, s.ran, away)
			w, _ := s.start(t, command, lostTimeout)
			back()
			requireExited(t, w, 3)
		})
		t.Run(name+"/to the end", func(t *testing.T) {
			t.Parallel()
			const timeout = 4
			s, socket := open(t)
			back := awayFor(t, socket, s.ran, away)
			w, _ := s.start(t, command, timeout)
			back()
			requireUnknown(t, w)
			requireTimedOut(t, w, fmt.Sprintf("Timed out after %ds; the terminal multiplexer did not answer", timeout))
			requireExited(t, s.watchAgain(t), 3)
		})
	}
}

// TestLostStatusSlotClosed: closing a slot ends a watch on it, and the detail
// speaks of the pane alone, not of another command.
func TestLostStatusSlotClosed(t *testing.T) {
	t.Parallel()
	s := hookedLostSlot(t, "zsh")
	closed := make(chan string, 1)
	go func() {
		waitForFile(s.ran, lostPatience)
		if r := qaCall(t, s.c, "close-pane", map[string]any{"slot": s.n}); r.IsError {
			closed <- r.Text
			return
		}
		closed <- ""
	}()
	w, took := s.start(t, "touch {ran}; sleep 60", lostTimeout)
	if text := <-closed; text != "" {
		t.Fatalf("the slot was not closed: %s", text)
	}
	checkLost(t, w, took, "the pane is gone")
}

// TestLostStatusForbiddenIsBusy: a wrapped command's status file that may not be
// opened ends the watch. It leaves the slot as busy as no file does: with a
// program in front, execute-command types nothing.
func TestLostStatusForbiddenIsBusy(t *testing.T) {
	t.Parallel()
	skipAsRoot(t)
	s := wrappedLostSlot(t, "bash", filepath.Join(t.TempDir(), "ran"), "umask 777; ")
	w, took := s.start(t, "touch {ran}", lostTimeout)
	checkLost(t, w, took, endedDetail)
	s.send(t, "clear; printf 'up%s\\n' front; sleep 60", true)
	if screen, ok := qaWaitScreen(t, s.c, s.n, lostPatience, func(s string) bool { return strings.Contains(s, "upfront") }); !ok {
		t.Fatalf("the program never came to the front: %q", screen)
	}
	r := qaCall(t, s.c, "execute-command", map[string]any{"slot": s.n, "command": "echo typed", "timeoutSeconds": 3})
	if !r.IsError || !strings.Contains(r.Text, errSlotRunning.Error()) {
		t.Errorf("execute-command answered %q (error %v), want %q", r.Text, r.IsError, errSlotRunning.Error())
	}
}
