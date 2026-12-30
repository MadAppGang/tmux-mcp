package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests watch a multiplexer that takes a request and does not answer it:
// its server is stopped, so a call neither succeeds nor fails.

// stalledDetail is the detail of a watch of n seconds whose multiplexer did not
// answer at the end.
func stalledDetail(n int) string {
	return fmt.Sprintf("Timed out after %ds; the terminal multiplexer did not answer", n)
}

// stallLate is how much later than its timeout a watch on a stalled multiplexer
// may return.
const stallLate = 4 * time.Second

// ---- A pane whose reads hang ----

// stallingPane is a fakePane whose reads give no answer while stalled says so,
// until the caller gives up on them.
type stallingPane struct {
	fakePane
	stalled func() bool
}

func (p stallingPane) wait(ctx context.Context) error {
	for p.stalled() {
		if !sleepCtx(ctx, 20*time.Millisecond) {
			return ctx.Err()
		}
	}
	return nil
}

func (p stallingPane) Foreground(ctx context.Context, ref paneRef) (*PaneState, error) {
	if err := p.wait(ctx); err != nil {
		return nil, err
	}
	return p.fakePane.Foreground(ctx, ref)
}

func (p stallingPane) Capture(ctx context.Context, ref paneRef, lines int, colors bool) (string, error) {
	if err := p.wait(ctx); err != nil {
		return "", err
	}
	return p.fakePane.Capture(ctx, ref, lines, colors)
}

func (p stallingPane) BottomLines(ctx context.Context, ref paneRef) (bottomRead, error) {
	if err := p.wait(ctx); err != nil {
		return bottomRead{}, err
	}
	return p.fakePane.BottomLines(ctx, ref)
}

func (p stallingPane) AlternateScreen(ctx context.Context, ref paneRef) (bool, error) {
	return false, p.wait(ctx)
}

func (p stallingPane) Bell(ctx context.Context, _ paneRef) (bool, error) { return false, p.wait(ctx) }

// watchStalling watches slot 1 of tr as watch-pane does. A watch that does not
// end is stopped long after its timeout, and fails the test.
func watchStalling(t *testing.T, b Backend, tr *runTracker, triggers string, seconds int) *WatchResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(seconds)*time.Second+15*time.Second)
	defer cancel()
	tgt := paneTarget{Ref: newPaneRef("%9"), Slot: 1}
	began := time.Now()
	r, err := monitorPane(ctx, nil, b, tgt, modes["line"], parseTriggers(triggers),
		watchWait{Seconds: seconds}, nil, (&slots{runs: tr}).watchRun(tgt))
	if err != nil {
		t.Fatalf("a watch of %d s had not ended after %.1fs: %v", seconds, time.Since(began).Seconds(), err)
	}
	if late := time.Since(began) - time.Duration(seconds)*time.Second; late > stallLate {
		t.Errorf("a watch of %d s ended %.1fs after its timeout, want at most %v", seconds, late.Seconds(), stallLate)
	}
	return r
}

// TestStalledMultiplexerTimesOut: a multiplexer that hangs, from the start of a
// watch or later, does not hold the watch past its timeout.
func TestStalledMultiplexerTimesOut(t *testing.T) {
	t.Parallel()
	for _, seconds := range []int{1, 2, 4} {
		for name, after := range map[string]time.Duration{"from the start": 0, "later": 600 * time.Millisecond} {
			t.Run(fmt.Sprintf("%ds/%s", seconds, name), func(t *testing.T) {
				t.Parallel()
				tr := newRunTracker()
				armedRun(t, tr, 1, &hookSlot{dir: t.TempDir(), shell: "zsh"}, nil)
				start := time.Now()
				pane := stallingPane{fakePane{foreground: func() (*PaneState, error) { return lookState(os.Getpid()), nil }},
					func() bool { return time.Since(start) >= after }}
				checkResult(t, watchStalling(t, pane, tr, "exit,bell", seconds),
					"timeout", stalledDetail(seconds), exitStatusUnknown, "null")
			})
		}
	}
}

// TestSlowLookEndsNothing: a look that takes longer than one may is only not an
// answer. No trigger takes what was on the screen before for new output, nor the
// shell in front for one that came back.
func TestSlowLookEndsNothing(t *testing.T) {
	t.Parallel()
	const slow = lookLimit + 1500*time.Millisecond
	for name, tc := range map[string]struct {
		triggers string
		after    time.Duration
	}{
		"exit":                         {"exit", 500 * time.Millisecond},
		"error, slow from the start":   {"exit,error", 0},
		"shell, slow from the start":   {"exit,shell", 0},
		"pattern, slow from the start": {"exit,pattern:old", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tr := newRunTracker()
			hs := &hookSlot{dir: t.TempDir(), shell: "zsh"}
			rec := armedRun(t, tr, 1, hs, nil)
			start, written := time.Now(), false
			pane := stallingPane{
				fakePane{lines: []string{"error: old"}, foreground: func() (*PaneState, error) {
					if time.Since(start) > tc.after+slow+2*time.Second && !written {
						written = true
						writeDone(t, hs, rec.token+" 3\n", 0o600)
					}
					return editingState(nil)()
				}},
				func() bool { at := time.Since(start); return at >= tc.after && at < tc.after+slow },
			}
			checkResult(t, watchStalling(t, pane, tr, tc.triggers, 30), "exit", exitedDetail(3), exitStatusExited, "3")
		})
	}
}

// TestIdleNeedsALook: the time in which a look got no answer is not known to be
// quiet. The idle trigger fires only once the pane was seen again.
func TestIdleNeedsALook(t *testing.T) {
	t.Parallel()
	const until = lookLimit + 2*time.Second
	start := time.Now()
	pane := stallingPane{fakePane{foreground: jobState},
		func() bool { at := time.Since(start); return at >= 500*time.Millisecond && at < until }}
	r := watchStalling(t, pane, newRunTracker(), "idle:3", 30)
	if r.Event != "idle:3" || r.Elapsed < until.Seconds()-0.5 {
		t.Errorf("event %q after %.1fs, want idle:3 after the pane answered again at %v", r.Event, r.Elapsed, until)
	}
}

// TestCodeSurvivesAStall: the exit trigger read the code while the shell was in
// front, and the multiplexer hangs right after. The result has the code its
// detail names.
func TestCodeSurvivesAStall(t *testing.T) {
	t.Parallel()
	tr := newRunTracker()
	rec := tr.install(1, t.TempDir(), nil)
	if err := os.WriteFile(rec.statusPath(), []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	looks := 0
	pane := stallingPane{fakePane{foreground: func() (*PaneState, error) { looks++; return editingState(nil)() }},
		func() bool { return looks >= 3 }}
	checkResult(t, watchStalling(t, pane, tr, "exit", 10), "exit", exitedDetail(3), exitStatusExited, "3")
}

// TestCancelDuringAStall: a caller that goes away ends the watch at once, also
// while a look hangs.
func TestCancelDuringAStall(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	pane := stallingPane{fakePane{foreground: jobState}, func() bool { return true }}
	began := time.Now()
	_, err := monitorPane(ctx, nil, pane, paneTarget{Ref: newPaneRef("%9"), Slot: 1}, modes["line"],
		parseTriggers("exit"), watchWait{Seconds: 30}, nil, (&slots{runs: newRunTracker()}).watchRun(paneTarget{Slot: 1}))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the watch returned %v, want the cancellation", err)
	}
	if took := time.Since(began); took > 1500*time.Millisecond {
		t.Errorf("the watch ended %v after it began, want at once after 0.5 s", took)
	}
}

// ---- A server that is stopped ----

// signalServer sends sig to the multiplexer server with this process id.
func signalServer(t *testing.T, pid int, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(pid, sig); err != nil {
		t.Errorf("signal %v to the server: %v", sig, err)
	}
}

// tmuxServerPID is the process id of the tmux server at socket.
func tmuxServerPID(t *testing.T, socket string) int {
	t.Helper()
	out, err := exec.Command("tmux", "-S", socket, "display-message", "-p", "#{pid}").Output()
	pid, perr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || perr != nil || pid <= 1 {
		t.Fatalf("the server at %s has pid %q (%v)", socket, out, err)
	}
	return pid
}

// herdrServerPID is the process id of the server of a private herdr session.
func herdrServerPID(t *testing.T, h *herdrSession) int {
	t.Helper()
	out, err := exec.Command("pgrep", "-f", "herdr --session "+h.name+" server").Output()
	f := strings.Fields(string(out))
	if err != nil || len(f) == 0 {
		t.Fatalf("no server of herdr session %s (%v)", h.name, err)
	}
	pid, err := strconv.Atoi(f[0])
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// stopServer stops a server the test started, and lets it run again when the
// test ends, before anything else is cleaned up.
func stopServer(t *testing.T, pid int) {
	t.Helper()
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
	signalServer(t, pid, syscall.SIGSTOP)
}

// clientsOf lists the processes a process started that name a multiplexer.
func clientsOf(pid int) []string {
	out, _ := exec.Command("ps", "-A", "-o", "ppid=,pid=,stat=,command=").Output()
	var found []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) > 3 && f[0] == strconv.Itoa(pid) && (strings.Contains(f[3], "tmux") || strings.Contains(f[3], "herdr")) {
			found = append(found, line)
		}
	}
	return found
}

// stallSlots are the slots a test stops the server of: open gives the slot and
// the server's process id.
var stallSlots = map[string]func(t *testing.T) (lostSlot, int){
	"tmux": func(t *testing.T) (lostSlot, int) {
		s, socket := aloneLostSlot(t)
		return s, tmuxServerPID(t, socket)
	},
	"herdr": func(t *testing.T) (lostSlot, int) {
		path := qaShellPath(t, "zsh")
		n := takeLostNumber(t)
		h := qaHerdr(t, []string{"SHELL=" + path})
		return readyLostSlot(t, qaHerdrClient(t, h, "SHELL="+path), n, "zsh", "window"), herdrServerPID(t, h)
	},
}

// stallAfter stops the server once the command made its file, and lets it run
// again d later.
func stallAfter(t *testing.T, s lostSlot, pid int, d time.Duration) {
	t.Helper()
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
	go func() {
		if waitForFile(s.ran, lostPatience) {
			_ = syscall.Kill(pid, syscall.SIGSTOP)
			time.Sleep(d)
			_ = syscall.Kill(pid, syscall.SIGCONT)
		}
	}()
}

// TestWatchOnStoppedServer: a watch on a server that hangs ends at its own
// timeout and says that there was no answer. One whose server goes on in time
// gives the command's code.
func TestWatchOnStoppedServer(t *testing.T) {
	t.Parallel()
	for name, open := range stallSlots {
		t.Run(name+"/to the end", func(t *testing.T) {
			t.Parallel()
			const timeout = 4
			s, pid := open(t)
			stallAfter(t, s, pid, 12*time.Second)
			w, took := s.start(t, "sleep 1; touch {ran}; sh -c 'sleep 14; exit 3'", timeout)
			t.Logf("a watch of %d s returned after %.2fs", timeout, took.Seconds())
			if left := clientsOf(s.c.cmd.Process.Pid); len(left) > 0 {
				t.Errorf("the watch left client processes:\n%s", strings.Join(left, "\n"))
			}
			if late := took - timeout*time.Second; late > stallLate {
				t.Errorf("a watch of %d s ended %.1fs after its timeout, want at most %v", timeout, late.Seconds(), stallLate)
			}
			requireUnknown(t, w)
			requireTimedOut(t, w, stalledDetail(timeout))
			_ = syscall.Kill(pid, syscall.SIGCONT)
			requireExited(t, s.watchAgain(t), 3)
		})
		t.Run(name+"/then on", func(t *testing.T) {
			t.Parallel()
			s, pid := open(t)
			stallAfter(t, s, pid, lookLimit+2*time.Second)
			w, _ := s.start(t, "sleep 1; touch {ran}; sh -c 'sleep 14; exit 3'", lostTimeout)
			requireExited(t, w, 3)
		})
	}
}

// TestWatchPaneOnHangingServer: watch-pane on a server that hangs before it can
// find the slot fails within the limit of one look, however long its own timeout
// is, and says why. The lookup's lock is free then: the next call is as fast
// while the server still hangs, and finds the slot once it runs again.
func TestWatchPaneOnHangingServer(t *testing.T) {
	t.Parallel()
	for name, open := range stallSlots {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, pid := open(t)
			stopServer(t, pid)
			for _, call := range []string{"first", "next"} {
				began := time.Now()
				res := callTool(t, s.c, "watch-pane", map[string]any{"slot": s.n, "timeout": 30})
				took := time.Since(began)
				t.Logf("the %s watch-pane of 30 s returned after %.2fs", call, took.Seconds())
				if text := res.text(t, "watch-pane"); !res.IsError || text != errNoAnswer.Error() {
					t.Errorf("the %s watch-pane answered %q (error %v), want %q", call, text, res.IsError, errNoAnswer)
				}
				if took > lookLimit+stallLate {
					t.Errorf("the %s watch-pane returned after %.1fs, want at most %v", call, took.Seconds(), lookLimit+stallLate)
				}
			}
			signalServer(t, pid, syscall.SIGCONT)
			began := time.Now()
			w := watch(t, s.c, "watch-pane", map[string]any{"slot": s.n, "timeout": 1, "triggers": "pattern:never"})
			t.Logf("with the server running, a watch-pane of 1 s returned after %.2fs", time.Since(began).Seconds())
			requireTimedOut(t, w, "Timed out after 1s")
		})
	}
}

// TestShortWatch: a watch of one or two seconds on a healthy multiplexer gives
// the code of a command that ends within it.
func TestShortWatch(t *testing.T) {
	t.Parallel()
	s := hookedLostSlot(t, "zsh")
	for _, timeout := range []int{1, 2} {
		w, _ := s.start(t, "sh -c 'exit 3'", timeout)
		if w.ExitStatus != "exited" || w.code() != "3" || strings.Contains(w.Detail, "did not answer") {
			t.Errorf("a watch of %d s: event %q, detail %q, exitStatus %q, exitCode %s, want exited and 3",
				timeout, w.Event, w.Detail, w.ExitStatus, w.code())
		}
	}
}

// TestCutOffLookLeavesNothing: a look at a stopped tmux server ends by itself,
// and neither its client process nor a goroutine that reads from it is left.
func TestCutOffLookLeavesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	dir, err := os.MkdirTemp("/tmp", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("TMUX_TMPDIR", dir)
	socket := filepath.Join(dir, fmt.Sprintf("tmux-%d", os.Getuid()), headlessSocket)
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	if out, err := exec.Command("tmux", append(socketArgs(headlessSocket), "new-session", "-d", "sleep 60")...).CombinedOutput(); err != nil {
		t.Fatalf("start a private server: %v: %s", err, out)
	}
	tmux := newTmuxBackend(newTmuxClient())
	stopServer(t, tmuxServerPID(t, socket))

	pane := newPaneRef(headlessPrefix + "%0")
	b := &watchBackend{Backend: tmux, end: time.Now().Add(700 * time.Millisecond)}
	began := time.Now()
	state, err := b.Foreground(context.Background(), pane)
	if !errors.Is(err, errNoAnswer) || state != nil {
		t.Errorf("the look gave %v, %v, want no state and no answer", state, err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("the look took %v, want about a second", took)
	}

	// The caller goes away while a look hangs.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	began = time.Now()
	_, err = monitorPane(ctx, nil, b.Backend, paneTarget{Ref: pane, Slot: 1}, modes["line"], parseTriggers("exit"),
		watchWait{Seconds: 30}, nil, (&slots{runs: newRunTracker()}).watchRun(paneTarget{Slot: 1}))
	if took := time.Since(began); !errors.Is(err, context.Canceled) || took > 2*time.Second {
		t.Errorf("a cancelled watch returned %v after %v, want the cancellation at once", err, took)
	}
	if left := clientsOf(os.Getpid()); len(left) > 0 {
		t.Errorf("the look left client processes:\n%s", strings.Join(left, "\n"))
	}
	buf := make([]byte, 1<<20)
	if stacks := string(buf[:runtime.Stack(buf, true)]); strings.Contains(stacks, "os/exec.(*Cmd)") {
		t.Errorf("the look left a goroutine that waits for its command:\n%s", stacks)
	}
}

// ---- What tmux says ----

// TestTmuxSaysNoPane: only a line that starts with the answer is the answer. The
// same words in a socket's path say nothing about a pane.
func TestTmuxSaysNoPane(t *testing.T) {
	for detail, want := range map[string]bool{
		"can't find pane: <pane>":                                                      true,
		"some warning\ncan't find pane: <pane>":                                        true,
		"no server running on /tmp/can't find pane":                                    false,
		"error connecting to /tmp/can't find pane/default (No such file or directory)": false,
		"": false,
	} {
		if got := tmuxSaysNoPane(detail); got != want {
			t.Errorf("tmuxSaysNoPane(%q) = %v, want %v", detail, got, want)
		}
	}
}

// TestOutageAtAMisleadingPath: the server's socket is in a folder whose name is
// tmux's answer for a missing pane, and moves away for a while. The watch waits
// for it.
func TestOutageAtAMisleadingPath(t *testing.T) {
	t.Parallel()
	s, socket := aloneLostSlotIn(t, "can't find pane")
	back := awayFor(t, socket, s.ran, 5*time.Second)
	w, _ := s.start(t, "sleep 1; touch {ran}; sh -c 'sleep 7; exit 3'", lostTimeout)
	back()
	requireExited(t, w, 3)
}

// TestSilentReadBelowAWrappedRow: the output above a read with no prompt is the
// prompt's text, padded to one column more than the pane has. It wraps, and the
// cursor stands on the blank row it wrapped onto, which is no prompt.
func TestSilentReadBelowAWrappedRow(t *testing.T) {
	t.Parallel()
	const timeout = 6
	s := hookedLostSlot(t, "bash")
	qaExec(t, s.c, map[string]any{"slot": s.n, "command": "PS1='review$ '"})
	w, _ := s.start(t, "printf \"%-$((COLUMNS+1))s\" 'review$'; read -e x; touch {ran}; sh -c 'sleep 3; exit 3'", timeout)
	s.answerRead(t)
	requireUnknown(t, w)
	requireTimedOut(t, w, fmt.Sprintf("Timed out after %ds", timeout)+noStatusTimeout)
	requireExited(t, s.watchAgain(t), 3)
}
