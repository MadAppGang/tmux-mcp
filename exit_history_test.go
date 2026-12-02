package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSessionStartedReadsTheUUIDTime(t *testing.T) {
	// Measured: this session was made at 11:30:18.858 by a shell started at
	// 11:30:18.
	got, ok := sessionStarted("01a23428ccea74f4b62c18142ba05365")
	if !ok || got.UnixMilli() != 1796171418858 {
		t.Fatalf("sessionStarted = %v, %v; want ms 1796171418858", got.UnixMilli(), ok)
	}
	for _, bad := range []string{"", "01a23428ccea44f4b62c18142ba05365", "zz", strings.Repeat("g", 32)} {
		if _, ok := sessionStarted(bad); ok {
			t.Errorf("sessionStarted(%q) read a time from a session that is not a UUIDv7", bad)
		}
	}
}

func TestSQLTextQuotes(t *testing.T) {
	if got := sqlText(`echo "don't"`); got != `'echo "don''t"'` {
		t.Fatalf("sqlText = %s", got)
	}
}

// fakeHistory is a shellHistory whose database is rows held in memory: every
// query answers the rows whose command and time fit, the way the real query
// selects them.
func fakeHistory(t *testing.T, rows []historyRecord, commands map[int64]string) *shellHistory {
	t.Helper()
	db := filepath.Join(t.TempDir(), "history.db")
	if err := os.WriteFile(db, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATUIN_DB_PATH", db)
	h := newShellHistory()
	h.tools = func() bool { return true }
	h.query = func(_ context.Context, _, query string) ([]byte, error) {
		var out []historyRecord
		for _, r := range rows {
			if strings.Contains(query, sqlText(commands[r.Timestamp])) {
				out = append(out, r)
			}
		}
		return json.Marshal(out)
	}
	return h
}

func TestHistoryLookupMatches(t *testing.T) {
	key := shellKey{pane: newPaneRef("%9"), pid: 42}
	t0 := time.Unix(100, 0)
	rows := []historyRecord{
		{Timestamp: 1, Exit: 3, Duration: 5, Session: "a", Cwd: "/w"},
		{Timestamp: 2, Exit: -1, Duration: -1, Session: "a", Cwd: "/w"},
		{Timestamp: 3, Exit: 0, Duration: 5, Session: "a", Cwd: "/w"},
		{Timestamp: 4, Exit: 1, Duration: 5, Session: "b", Cwd: "/w"},
	}
	commands := map[int64]string{1: "make", 2: "sleep 9", 3: "true", 4: "true"}
	h := fakeHistory(t, rows, commands)
	ctx := context.Background()

	if code, m, _ := h.lookup(ctx, key, "make", t0, "/w"); m != matchFinished || code != 3 {
		t.Fatalf("make: %v %d, want finished 3", m, code)
	}
	if h.session(key) != "a" {
		t.Fatalf("the unique row did not teach the shell's session: %q", h.session(key))
	}
	if _, m, _ := h.lookup(ctx, key, "sleep 9", t0, "/w"); m != matchRunning {
		t.Fatalf("an unfinished row is %v, want running", m)
	}
	// Two sessions ran true; the known session picks this shell's.
	if code, m, rows := h.lookup(ctx, key, "true", t0, "/w"); m != matchFinished || code != 0 || rows != 2 {
		t.Fatalf("true with the session known: %v %d (%d rows), want finished 0 of 2 rows", m, code, rows)
	}
	other := shellKey{pane: newPaneRef("%8"), pid: 43}
	if _, m, _ := h.lookup(ctx, other, "true", t0, "/w"); m != matchAmbiguous {
		t.Fatalf("true with no session known and two rows: %v, want ambiguous", m)
	}
	if _, m, rows := h.lookup(ctx, key, "ls", t0, "/w"); m != matchNone || rows != 0 {
		t.Fatalf("a command with no row: %v (%d rows), want none", m, rows)
	}
}

func TestHistoryRecordingNeedsTheTools(t *testing.T) {
	h := fakeHistory(t, nil, nil)
	h.tools = func() bool { return false }
	if h.recording(context.Background(), shellKey{pane: newPaneRef("%1"), pid: os.Getpid()}) {
		t.Fatal("a history without its programs counted as recording")
	}
}

// TestHistoryRecordingBySessionTime: a shell records when a session made just
// after it started has rows; one made long before it does not count.
func TestHistoryRecordingBySessionTime(t *testing.T) {
	started, err := processStartTime(os.Getpid())
	if err != nil {
		t.Skipf("no process start time here: %v", err)
	}
	session := func(at time.Time) string {
		return fmt.Sprintf("%012x7%s", at.UnixMilli(), strings.Repeat("a", 19))
	}
	key := shellKey{pane: newPaneRef("%1"), pid: os.Getpid()}
	near := session(started.Add(300 * time.Millisecond))
	for _, tc := range []struct {
		name     string
		sessions []string
		want     bool
	}{
		{"made with the shell", []string{near}, true},
		{"made long before", []string{session(started.Add(-time.Hour))}, false},
		{"no rows", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := fakeHistory(t, nil, nil)
			h.query = func(context.Context, string, string) ([]byte, error) {
				var out []historyRecord
				for _, s := range tc.sessions {
					out = append(out, historyRecord{Session: s})
				}
				return json.Marshal(out)
			}
			if got := h.recording(context.Background(), key); got != tc.want {
				t.Fatalf("recording = %v, want %v", got, tc.want)
			}
			if tc.want && h.session(key) != near {
				t.Fatalf("the one session made with the shell was not learned: %q", h.session(key))
			}
		})
	}
}

// TestLocateEndFindsTheEarlierBottom: what a pane printed after an earlier
// read is the lines after that read's last line, however far it scrolled.
func TestLocateEndFindsTheEarlierBottom(t *testing.T) {
	before := []string{"a", "b", "P> "}
	cases := []struct {
		name  string
		after []string
		want  []string
		ok    bool
	}{
		{"nothing new", []string{"a", "b", "P> "}, []string{}, true},
		{"typed and printed", []string{"a", "b", "P> ls", "x", "P> "}, []string{"x", "P> "}, true},
		{"scrolled by one", []string{"b", "P> ls", "x"}, []string{"x"}, true},
		{"scrolled away", []string{"x", "y"}, nil, false},
		{"one line that starts alike", []string{"P> other", "y"}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i, ok := locateEnd(before, tc.after)
			if ok != tc.ok {
				t.Fatalf("found %v, want %v", ok, tc.ok)
			}
			if ok && strings.Join(tc.after[i+1:], "|") != strings.Join(tc.want, "|") {
				t.Fatalf("new lines %q, want %q", tc.after[i+1:], tc.want)
			}
		})
	}
	if i, ok := locateEnd(nil, []string{"x"}); !ok || i != -1 {
		t.Fatalf("an empty earlier read: %d %v, want everything new", i, ok)
	}
}

func TestEndsWithPrompt(t *testing.T) {
	before := []string{"out", "user@host ~ %   [12:00]"}
	if !endsWithPrompt(before, []string{"x", "user@host ~ %   [12:01]"}) {
		t.Error("the same prompt with another right prompt was not seen")
	}
	if endsWithPrompt(before, []string{"x", "y"}) {
		t.Error("an output line was taken for the prompt")
	}
}
