package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
	rec := tr.install(4, dir)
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

	next := tr.install(4, t.TempDir())
	again := tr.install(4, t.TempDir())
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
