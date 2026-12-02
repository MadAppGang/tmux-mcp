package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- Shell integration ----
//
// A pane this server spawns gets, through its environment, a bootstrap for the
// one shell the multiplexer will launch there: zsh through ZDOTDIR, bash
// through PROMPT_COMMAND, fish through XDG_DATA_DIRS. The user's own startup
// files run first. At the first prompt the bootstrap installs a prompt hook
// and writes ready.<pid> into the pane's slot dir.
//
// To run a command, the server writes "<token> snap" to the slot dir's armed
// file and types the command as it is. When the command ends, the prompt hook
// reads armed and, for a token it has not seen, writes the pane's last lines
// to screen, the rows they covered to rows, and "<token> <status>" to done.
// Everything the hook reads must be owned by this user, and it executes
// nothing it reads, so a dir another user prepared never steers a shell.
//
// Everything lives under one per-user root, 0700, checked before use. If the
// check fails, integration is off for the process and every command takes the
// path that types the wrapper.

//go:embed shellhooks/zshenv.zsh
var zshBootstrap string

//go:embed shellhooks/hook.bash
var bashBootstrap string

//go:embed shellhooks/tmux-mcp.fish
var fishBootstrap string

const (
	// bootDirName is the versioned bootstrap dir under the root. It is never
	// removed, so a running shell never names a path that is gone.
	bootDirName = "boot-v1"
	// slotDirPrefix names the per-pane dirs: s-<server pid>-<random>.
	slotDirPrefix = "s-"
	// spawnHistoryLimit is the history, in rows, the isolated server's panes
	// keep: it is that server's global history-limit. A slot in the user's
	// session is made with the session's history-limit raised to it, which
	// lasts only on a tmux that reads the limit when a pane is created; tmux
	// 3.8 does not, and such a slot keeps the session's own limit (see
	// spawnPane).
	spawnHistoryLimit = 200000
	// readyWait bounds the wait for a ready file that has not appeared yet.
	readyWait = time.Second
	// syntaxCheckTimeout bounds the shell's -n check of a command.
	syntaxCheckTimeout = 2 * time.Second
)

// isolatedDropped reports whether an isolated pane must not inherit a
// variable: every variable with HERDR in its name, whatever its prefix, which
// tells a program it runs in a herdr pane or names that pane's server, and the
// TMUX and TMUX_PANE of another tmux server. A tool started in an isolated
// slot would otherwise take the agent's pane as its own. tmux sets TMUX and
// TMUX_PANE for each pane it spawns, to that pane, so dropping the inherited
// ones loses nothing.
func isolatedDropped(name string) bool {
	return strings.Contains(name, "HERDR") || name == "TMUX" || name == "TMUX_PANE"
}

// isolatedDroppedNames is the names isolatedDropped matches among the
// variables of each environment given, as KEY=VALUE pairs, sorted and without
// repeats.
func isolatedDroppedNames(envs ...[]string) []string {
	var names []string
	for _, env := range envs {
		for _, kv := range env {
			name, _, _ := strings.Cut(strings.TrimPrefix(kv, "-"), "=")
			if isolatedDropped(name) && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return names
}

// integration owns the per-user root, the bootstrap files and the slot dir of
// every pane this process spawned with integration.
type integration struct {
	root string // "" when integration is off
	boot string

	mu    sync.Mutex
	panes map[paneRef]*hookSlot
}

// hookSlot is what the server knows about one integrated pane.
//
// unhooked is the pid of a shell found without its ready file, so later
// commands in the same shell take the wrapper path without waiting for it
// again. The pane's lock serialises every use of it.
type hookSlot struct {
	dir       string
	shell     string // zsh, bash or fish
	shellPath string
	unhooked  int
}

// newIntegration prepares the root and the bootstrap files, and returns an
// integration that is off when either could not be made safe.
func newIntegration() *integration {
	in := &integration{panes: map[paneRef]*hookSlot{}}
	root := integrationRoot()
	if err := ensurePrivateDir(root); err != nil {
		return in
	}
	boot := filepath.Join(root, bootDirName)
	// The bash guard quotes the hook's path in single quotes, so a path
	// holding one cannot be written into it.
	if strings.ContainsAny(boot, "'\n") {
		return in
	}
	if err := writeBootstraps(boot); err != nil {
		return in
	}
	in.root, in.boot = root, boot
	return in
}

// integrationRoot is the per-user root: under macOS's per-user $TMPDIR, or
// /tmp on Linux, named for the uid as tmux names its own socket dir.
func integrationRoot() string {
	return filepath.Join(os.TempDir(), "tmux-mcp-"+strconv.Itoa(os.Getuid()))
}

// ensurePrivateDir creates dir 0700 if it is missing, then checks that it is a
// real directory, not a symlink, owned by this user, with mode exactly 0700.
func ensurePrivateDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if !ownedByThisUser(info) {
		return fmt.Errorf("%s is not owned by this user", dir)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%s is not private", dir)
	}
	return nil
}

// writeBootstraps writes each bootstrap file where its shell looks for it. A
// file that already holds the same text is left alone; a different one is
// replaced by rename, so a shell reading it sees the old text or the new.
func writeBootstraps(boot string) error {
	files := []struct{ path, text string }{
		{filepath.Join(boot, "zsh", ".zshenv"), zshBootstrap},
		{filepath.Join(boot, "bash", "hook.bash"), bashBootstrap},
		{filepath.Join(boot, "fish", "fish", "vendor_conf.d", "tmux-mcp.fish"), fishBootstrap},
	}
	for _, dir := range []string{boot, filepath.Join(boot, "zsh"), filepath.Join(boot, "bash"),
		filepath.Join(boot, "fish"), filepath.Join(boot, "fish", "fish"),
		filepath.Join(boot, "fish", "fish", "vendor_conf.d")} {
		if err := ensurePrivateDir(dir); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := writePrivateFile(f.path, f.text, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// writePrivateFile writes text to path through a temporary file and a rename,
// unless path already holds exactly that text.
func writePrivateFile(path, text string, mode os.FileMode) error {
	if cur, err := os.ReadFile(path); err == nil && string(cur) == text {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

func (in *integration) enabled() bool { return in != nil && in.root != "" }

// ---- Spawning ----

// spawnRequest travels on the context of one pane creation. The backend that
// creates the pane reads it to build the pane's environment and records the
// shell it found; the slot layer then binds the pane to the dir.
type spawnRequest struct {
	in        *integration
	dir       string
	shell     string
	shellPath string
}

type spawnKey struct{}

func withSpawn(ctx context.Context, r *spawnRequest) context.Context {
	return context.WithValue(ctx, spawnKey{}, r)
}

func spawnFrom(ctx context.Context) *spawnRequest {
	r, _ := ctx.Value(spawnKey{}).(*spawnRequest)
	return r
}

// prepareSpawn makes a slot dir for a pane about to be created and puts the
// request on the context. With integration off, or a dir that could not be
// made, the request carries no dir and the pane gets only the base env.
func (in *integration) prepareSpawn(ctx context.Context) (context.Context, *spawnRequest) {
	r := &spawnRequest{in: in}
	if in.enabled() {
		if dir, err := os.MkdirTemp(in.root, fmt.Sprintf("%s%d-", slotDirPrefix, os.Getpid())); err == nil {
			if os.Chmod(dir, 0o700) == nil {
				r.dir = dir
			} else {
				os.RemoveAll(dir)
			}
		}
	}
	return withSpawn(ctx, r), r
}

// finishSpawn binds a created pane to its request's dir, or removes the dir
// when the pane was not created or its shell gets no hook.
func (in *integration) finishSpawn(r *spawnRequest, pane paneRef, err error) {
	if r == nil || r.dir == "" {
		return
	}
	if err != nil || pane.empty() || r.shell == "" {
		os.RemoveAll(r.dir)
		return
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if old, ok := in.panes[pane]; ok {
		os.RemoveAll(old.dir)
	}
	in.panes[pane] = &hookSlot{dir: r.dir, shell: r.shell, shellPath: r.shellPath}
}

// slotFor is the integration record of a pane, or nil.
func (in *integration) slotFor(pane paneRef) *hookSlot {
	if in == nil {
		return nil
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.panes[pane]
}

// release forgets a pane and removes its dir. Its shell, if still running,
// finds no owned dir and does nothing.
func (in *integration) release(pane paneRef) {
	if in == nil {
		return
	}
	in.mu.Lock()
	hs, ok := in.panes[pane]
	delete(in.panes, pane)
	in.mu.Unlock()
	if ok {
		os.RemoveAll(hs.dir)
	}
}

// removeAll removes every slot dir this process made. It runs at exit.
func (in *integration) removeAll() {
	if in == nil {
		return
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	for pane, hs := range in.panes {
		os.RemoveAll(hs.dir)
		delete(in.panes, pane)
	}
	if in.root != "" {
		matches, _ := filepath.Glob(filepath.Join(in.root, fmt.Sprintf("%s%d-*", slotDirPrefix, os.Getpid())))
		for _, m := range matches {
			os.RemoveAll(m)
		}
	}
}

// sweepSlotDirs removes the slot dirs of servers that are gone: dirs under the
// root named for a pid that is not running, owned by this user. It runs once,
// at startup. The root and the bootstrap dir are never removed.
func (in *integration) sweepSlotDirs() {
	if !in.enabled() {
		return
	}
	matches, err := filepath.Glob(filepath.Join(in.root, slotDirPrefix+"*"))
	if err != nil {
		return
	}
	for _, path := range matches {
		rest := strings.TrimPrefix(filepath.Base(path), slotDirPrefix)
		digits, _, ok := strings.Cut(rest, "-")
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(digits)
		if err != nil || pid <= 0 || processIsRunning(pid) {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || !ownedByThisUser(info) {
			continue
		}
		os.RemoveAll(path)
	}
}

// launchFacts is what a backend knows about the shell a new pane will run.
type launchFacts struct {
	// shellPath is the shell the multiplexer will launch; "" when unknown.
	shellPath string
	// wrapped is true when the multiplexer runs a command of its own instead
	// of the shell, which the bootstrap cannot be trusted to reach.
	wrapped bool
	// original reads a variable as the new pane would inherit it.
	original func(name string) (string, bool)
	// mux is "tmux" or "herdr": the read the hook uses for its snapshot.
	mux string
	// muxBin is the multiplexer's absolute path, the only program the hook runs.
	muxBin string
}

// spawnEnv is the environment for a pane about to be created, as KEY=VALUE
// pairs. Every spawned pane gets ATUIN_AUTO_SYNC=false, so a slot never syncs
// shell history. A pane created with a slot dir also gets the bootstrap for
// its shell, when that shell is zsh, bash or fish and runs unwrapped, and the
// request records which shell that was.
func spawnEnv(ctx context.Context, f launchFacts) []string {
	env := []string{"ATUIN_AUTO_SYNC=false"}
	r := spawnFrom(ctx)
	if r == nil || r.dir == "" || f.wrapped || f.muxBin == "" || !filepath.IsAbs(f.muxBin) {
		return env
	}
	shell := shellFromArgv([]string{f.shellPath})
	original := f.original
	if original == nil {
		original = os.LookupEnv
	}
	boot := r.in.boot
	switch shell {
	case "zsh":
		orig, set := original("ZDOTDIR")
		env = append(env,
			"ZDOTDIR="+filepath.Join(boot, "zsh"),
			"TMUX_MCP_ZDOTDIR="+orig,
			"TMUX_MCP_ZDOTDIR_SET="+boolFlag(set))
	case "bash":
		hook := filepath.Join(boot, "bash", "hook.bash")
		env = append(env, "PROMPT_COMMAND="+bashGuard(hook))
	case "fish":
		orig, set := original("XDG_DATA_DIRS")
		rest := orig
		if !set || rest == "" {
			rest = "/usr/local/share:/usr/share"
		}
		env = append(env,
			"XDG_DATA_DIRS="+filepath.Join(boot, "fish")+":"+rest,
			"TMUX_MCP_XDG="+orig,
			"TMUX_MCP_XDG_SET="+boolFlag(set))
	default:
		return env
	}
	env = append(env,
		"TMUX_MCP_DIR="+r.dir,
		"TMUX_MCP_MUX="+f.mux,
		"TMUX_MCP_MUX_BIN="+f.muxBin,
		"PAGER=cat",
		"GIT_PAGER=cat")
	r.shell, r.shellPath = shell, f.shellPath
	return env
}

// bashGuard is the PROMPT_COMMAND a bash pane starts with: source the hook if
// it is owned by this user. hook.bash rebuilds this exact text from its own
// path to take it out again.
func bashGuard(hook string) string {
	return "[ -O '" + hook + "' ] && . '" + hook + "'"
}

func boolFlag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// ---- Arming and reading ----

// newToken is a fresh 32-hex-digit token for one armed command.
func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// arm clears the previous command's files and writes armed. snap asks the
// hook for a snapshot of the pane.
func (hs *hookSlot) arm(token string, snap bool) error {
	for _, name := range []string{"done", "screen", "rows"} {
		if err := os.Remove(filepath.Join(hs.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	flag := "nosnap"
	if snap {
		flag = "snap"
	}
	return writePrivateFile(filepath.Join(hs.dir, "armed"), token+" "+flag+"\n", 0o600)
}

// disarm removes armed, so no later prompt reports against its token.
func (hs *hookSlot) disarm() { os.Remove(filepath.Join(hs.dir, "armed")) }

// armedToken is the token armed holds, when it holds one.
func (hs *hookSlot) armedToken() (string, bool) {
	data, err := os.ReadFile(filepath.Join(hs.dir, "armed"))
	if err != nil {
		return "", false
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 || len(fields[0]) != 32 {
		return "", false
	}
	return fields[0], true
}

// doneRead is what the done file says about a token.
type doneRead int

// doneExited is a status the shell's exit hook wrote: the command ended the
// shell, as `exit 3` or errexit makes it do.
const (
	donePending doneRead = iota
	doneWritten
	doneExited
	doneUnreadable
)

// readDone reads the status the hook wrote for token: "<token> <status>",
// with " exit" after it when the exit hook wrote it. A line for another token
// is pending: it is an older command's, and the server ignores it.
func (hs *hookSlot) readDone(token string) (int, doneRead) {
	data, err := os.ReadFile(filepath.Join(hs.dir, "done"))
	if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
		return 0, donePending
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 || fields[0] != token {
		return 0, donePending
	}
	if len(fields) < 2 || len(fields) > 3 || (len(fields) == 3 && fields[2] != "exit") {
		return 0, doneUnreadable
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, doneUnreadable
	}
	if len(fields) == 3 {
		return code, doneExited
	}
	return code, doneWritten
}

// readSnapshot reads the hook's snapshot: its lines and the rows they covered.
// ok is false when the hook wrote none.
func (hs *hookSlot) readSnapshot() (bottomRead, bool) {
	data, err := os.ReadFile(filepath.Join(hs.dir, "screen"))
	if err != nil {
		return bottomRead{}, false
	}
	rows := 0
	if raw, err := os.ReadFile(filepath.Join(hs.dir, "rows")); err == nil {
		rows, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	return bottomRead{Lines: paneLines(string(data)), Rows: rows}, true
}

// readyPath is the ready file the hook writes for the shell with that pid.
func (hs *hookSlot) readyPath(pid int) string {
	return filepath.Join(hs.dir, "ready."+strconv.Itoa(pid))
}

// awaitReady reports whether the hook of the shell with that pid has
// installed itself, waiting up to readyWait for it to do so.
func (hs *hookSlot) awaitReady(ctx context.Context, pid int) bool {
	if pid == hs.unhooked {
		return false
	}
	deadline := time.Now().Add(readyWait)
	for {
		if _, err := os.Stat(hs.readyPath(pid)); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			hs.unhooked = pid
			return false
		}
		if !sleepCtx(ctx, execPollInterval) {
			return false
		}
	}
}

// forgetReady removes the ready file of the shell with that pid, so the next
// command in the pane takes the wrapper path.
func (hs *hookSlot) forgetReady(pid int) {
	os.Remove(hs.readyPath(pid))
	hs.unhooked = pid
}

// ---- Choosing the path ----

// typedBareSafe reports whether a command can be typed as it is: one line,
// no control characters, no heredoc and no trailing backslash. Those two pass
// the shell's -n check and still leave the shell asking for more input when
// typed.
func typedBareSafe(command string) bool {
	c := strings.TrimSpace(command)
	if c == "" {
		return false
	}
	for _, r := range c {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	if strings.Contains(c, "<<") {
		return false
	}
	trailing := len(c) - len(strings.TrimRight(c, `\`))
	return trailing%2 == 0
}

// syntaxOK asks the pane's shell whether the command parses, without running
// it and without reading any startup file. A check that fails, times out or
// cannot run says no.
func syntaxOK(ctx context.Context, hs *hookSlot, command string) bool {
	if hs.shellPath == "" {
		return false
	}
	return shellParses(ctx, hs.shell, hs.shellPath, command)
}

// shellParses asks the shell named shell, started from path (a path, or a
// name looked up on PATH), whether the command parses.
func shellParses(ctx context.Context, shell, path, command string) bool {
	var args []string
	switch shell {
	case "zsh":
		args = []string{"-f", "-n", "-c", command}
	case "bash":
		args = []string{"--norc", "--noprofile", "-n", "-c", command}
	case "fish":
		args = []string{"--no-config", "--no-execute", "-c", command}
	default:
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, syntaxCheckTimeout)
	defer cancel()
	return runShellCheck(ctx, path, args...) == nil
}

// ---- One command at a time per pane ----

// paneLocks serialises the commands run in one pane: a second call waits for
// the first, and gives up when its own context ends, having typed nothing.
//
// It also keeps, per pane, the command an execute-command typed that was
// still running when the call returned, on the paths with no prompt hook to
// report it: running answers whether it still runs.
type paneLocks struct {
	mu      sync.Mutex
	locks   map[paneRef]chan struct{}
	started map[paneRef]func() bool
}

func newPaneLocks() *paneLocks {
	return &paneLocks{locks: map[paneRef]chan struct{}{}, started: map[paneRef]func() bool{}}
}

// leftRunning records that a command this server typed into the pane was
// still running when its call returned. running reports whether it still
// runs, and cleans up after it once it does not.
func (l *paneLocks) leftRunning(pane paneRef, running func() bool) {
	l.mu.Lock()
	l.started[pane] = running
	l.mu.Unlock()
}

// stillRunning reports whether the command leftRunning recorded for the pane
// still runs, and forgets it once it does not.
func (l *paneLocks) stillRunning(pane paneRef) bool {
	l.mu.Lock()
	running := l.started[pane]
	l.mu.Unlock()
	if running == nil {
		return false
	}
	if running() {
		return true
	}
	l.forgetStarted(pane)
	return false
}

func (l *paneLocks) forgetStarted(pane paneRef) {
	l.mu.Lock()
	delete(l.started, pane)
	l.mu.Unlock()
}

// errSlotBusy is a call that waited for another call in the same pane until
// its own time ran out. Nothing was typed.
var errSlotBusy = errors.New("the slot is busy with another call, and nothing was typed; try again")

// errSlotRunning is a command sent while an earlier command in the slot is
// still running, so its shell is not reading a line: the line would be that
// program's input. Nothing was typed. It is a busy slot, so errors.Is matches
// errSlotBusy too.
var errSlotRunning error = slotRunningError{}

type slotRunningError struct{}

func (slotRunningError) Error() string {
	return "the slot is busy: an earlier command is still running in it, and nothing was typed; " +
		"wait for it to end with watch-pane, or interrupt it with send-keys"
}

func (slotRunningError) Is(target error) bool { return target == errSlotBusy }

// earlierCommandRunning reports whether a command this server started in the
// slot is still running, so a line typed now would be its input: something
// other than the pane's own shell holds the terminal, and that command is
// the slot's start-and-watch record with no status yet, a hooked command
// whose status the hook has not written (execute-command leaves its token
// armed when it times out), or a command an execute-command left running on
// a path without the hook. A program the user or the agent started some other
// way, such as ssh or a REPL opened with send-keys, does not count: text sent
// to it is its input on purpose. With the shell back in front, nothing of
// this server's runs, and the record left behind is dropped.
func (s *slots) earlierCommandRunning(ctx context.Context, tgt paneTarget) bool {
	state, err := s.b.Foreground(ctx, tgt.Ref)
	if err != nil || state == nil || !state.IsAlive || state.PanePID <= 0 || state.ForegroundPID <= 0 {
		return false
	}
	if state.ForegroundPID == state.PanePID {
		// Asked once more so it can clean up after itself, then dropped.
		s.locks.stillRunning(tgt.Ref)
		s.locks.forgetStarted(tgt.Ref)
		return false
	}
	if s.locks.stillRunning(tgt.Ref) {
		return true
	}
	if hs := s.integ.slotFor(tgt.Ref); hs != nil {
		if token, ok := hs.armedToken(); ok {
			if _, st := hs.readDone(token); st == donePending {
				return true
			}
		}
	}
	if r := s.runs.current(tgt.Slot); r != nil {
		if _, st := r.status(); st == exitPending {
			return true
		}
	}
	return false
}

// claimForCommand takes the pane's lock for a command about to be typed into
// the slot, and refuses, with nothing typed, a slot that is busy: another call
// works there (errSlotBusy), or a command this server started there still
// runs (errSlotRunning). The tools call it before they rename a window slot
// after the command, so a refused call renames nothing.
func (s *slots) claimForCommand(ctx context.Context, tgt paneTarget) (func(), error) {
	unlock, err := s.locks.lock(ctx, tgt.Ref)
	if err != nil {
		return nil, err
	}
	if s.earlierCommandRunning(ctx, tgt) {
		unlock()
		return nil, errSlotRunning
	}
	return unlock, nil
}

// programInFront reports whether a program other than a shell holds the
// pane's terminal. Text sent to the pane is then that program's input.
func (s *slots) programInFront(ctx context.Context, pane paneRef) bool {
	state, err := s.b.Foreground(ctx, pane)
	return err == nil && state != nil && state.IsAlive && state.PanePID > 0 && state.ForegroundPID > 0 &&
		state.ForegroundPID != state.PanePID && !isShellProcess(state.ForegroundCmd)
}

// lock takes the pane's lock, or fails with errSlotBusy when ctx ends first.
func (l *paneLocks) lock(ctx context.Context, pane paneRef) (func(), error) {
	l.mu.Lock()
	ch, ok := l.locks[pane]
	if !ok {
		ch = make(chan struct{}, 1)
		l.locks[pane] = ch
	}
	l.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, errSlotBusy
	}
}

// forget drops a closed pane's lock and its record of a command left running.
func (l *paneLocks) forget(pane paneRef) {
	l.mu.Lock()
	delete(l.locks, pane)
	delete(l.started, pane)
	l.mu.Unlock()
}
