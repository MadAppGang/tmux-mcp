package main

import "testing"

// A shell that has not drawn its first prompt yet leaves the pane blank, so the
// read taken before typing is empty. The command line is then the first
// thing the pane shows, and the output is what follows it.
func TestCutOutputFindsTheCommandWhenThePaneWasBlankBeforeTyping(t *testing.T) {
	cases := []struct {
		name    string
		before  []string
		after   bottomRead
		command string
		want    string
	}{
		{
			name:    "command with output",
			before:  nil,
			after:   bottomRead{Lines: []string{"user@host ~> echo ok", "ok"}, Rows: 3},
			command: "echo ok",
			want:    "ok",
		},
		{
			name:    "command without output",
			before:  nil,
			after:   bottomRead{Lines: []string{"user@host ~> false"}, Rows: 2},
			command: "false",
			want:    "",
		},
		{
			name:    "empty but non-nil read before typing",
			before:  []string{},
			after:   bottomRead{Lines: []string{"user@host ~> echo ok", "ok"}, Rows: 3},
			command: "echo ok",
			want:    "ok",
		},
		{
			name:    "output that repeats the command",
			before:  nil,
			after:   bottomRead{Lines: []string{"user@host ~> echo echo ok", "echo ok"}, Rows: 3},
			command: "echo echo ok",
			want:    "echo ok",
		},
		{
			name:    "output lines that hold the command",
			before:  nil,
			after:   bottomRead{Lines: []string{"> cat notes", "cat notes", "done"}, Rows: 4},
			command: "cat notes",
			want:    "cat notes\ndone",
		},
		{
			name:    "two-line prompt",
			before:  nil,
			after:   bottomRead{Lines: []string{"~/src", "> echo ok", "ok"}, Rows: 4},
			command: "echo ok",
			want:    "ok",
		},
		{
			name:    "a line above the command line holds the command",
			before:  nil,
			after:   bottomRead{Lines: []string{"~/tools", "> ls", "a"}, Rows: 4},
			command: "ls",
			want:    "a",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cut := cutOutput(tc.before, tc.after, tc.command)
			if got := cut.text(); got != tc.want {
				t.Errorf("text() = %q, want %q (lines %q)", got, tc.want, cut.Lines)
			}
			if notes := cut.notes(); len(notes) != 0 {
				t.Errorf("notes() = %q, want none", notes)
			}
			if cut.Cleared {
				t.Errorf("Cleared = true, want false")
			}
			if cut.Earlier {
				t.Errorf("Earlier = true, want false")
			}
			w := cut.window()
			if w.TotalLines == nil {
				t.Fatalf("window().TotalLines = nil, want %d", len(cut.Lines))
			}
			if *w.TotalLines != len(cut.Lines) {
				t.Errorf("window().TotalLines = %d, want %d", *w.TotalLines, len(cut.Lines))
			}
		})
	}
}

// When the command line cannot be found, cutOutput says why: a read that
// reached the top of the history without it means the pane was cleared, and a
// read that stopped at its row limit means the start scrolled above it.
func TestCutOutputReportsAMissingCommandLine(t *testing.T) {
	t.Run("earlier lines gone from a read that reached the top", func(t *testing.T) {
		after := bottomRead{Lines: []string{"something else", "x"}, Rows: 2}
		cut := cutOutput([]string{"$ ls", "a", "$"}, after, "pwd")
		if !cut.Cleared {
			t.Errorf("Cleared = false, want true")
		}
		if cut.Earlier {
			t.Errorf("Earlier = true, want false")
		}
		notes := cut.notes()
		if len(notes) != 1 || notes[0] != clearedStartNote {
			t.Errorf("notes() = %q, want [%q]", notes, clearedStartNote)
		}
		if w := cut.window(); w.TotalLines != nil {
			t.Errorf("window().TotalLines = %d, want nil", *w.TotalLines)
		}
		if got, want := cut.text(), "something else\nx"; got != want {
			t.Errorf("text() = %q, want %q", got, want)
		}
	})

	t.Run("blank pane before typing and the command scrolled above a full read", func(t *testing.T) {
		lines := make([]string, 0, bottomRowLimit)
		for len(lines) < bottomRowLimit {
			lines = append(lines, "y")
		}
		after := bottomRead{Lines: lines, Rows: bottomRowLimit}
		cut := cutOutput(nil, after, "yes")
		if !cut.Earlier {
			t.Errorf("Earlier = false, want true")
		}
		if cut.Cleared {
			t.Errorf("Cleared = true, want false")
		}
		if cut.EarlierOffset != bottomRowLimit {
			t.Errorf("EarlierOffset = %d, want %d", cut.EarlierOffset, bottomRowLimit)
		}
		if len(cut.Lines) != bottomRowLimit {
			t.Errorf("len(Lines) = %d, want %d", len(cut.Lines), bottomRowLimit)
		}
		if w := cut.window(); !w.HasEarlier {
			t.Errorf("window().HasEarlier = false, want true")
		}
	})

	t.Run("blank pane before typing and no line ends with the command", func(t *testing.T) {
		after := bottomRead{Lines: []string{"something else", "x"}, Rows: 2}
		cut := cutOutput(nil, after, "pwd")
		if !cut.Cleared {
			t.Errorf("Cleared = false, want true")
		}
		if cut.Earlier {
			t.Errorf("Earlier = true, want false")
		}
		notes := cut.notes()
		if len(notes) != 1 || notes[0] != clearedStartNote {
			t.Errorf("notes() = %q, want [%q]", notes, clearedStartNote)
		}
		if got, want := cut.text(), "something else\nx"; got != want {
			t.Errorf("text() = %q, want %q", got, want)
		}
	})
}
