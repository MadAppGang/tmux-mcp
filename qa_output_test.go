package main

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// qaZshWorlds runs body on tmux and herdr, both with zsh.
func qaZshWorlds(t *testing.T, body func(t *testing.T, w qaWorld)) {
	t.Run("tmux", func(t *testing.T) { body(t, qaTmuxWorld(t, "zsh")) })
	t.Run("herdr", func(t *testing.T) { body(t, qaHerdrWorld(t, "zsh")) })
}

// qaPage is one capture-pane read.
type qaPage struct {
	lines         []string
	partial       bool
	hasEarlier    bool
	earlierOffset int
	hasOffset     bool
	notes         []string
}

func qaCapture(t *testing.T, c *mcpClient, args map[string]any) qaPage {
	t.Helper()
	res := callTool(t, c, "capture-pane", args)
	if res.IsError {
		t.Fatalf("capture-pane %v failed: %s", args, res.text(t, "capture-pane"))
	}
	var p qaPage
	text := res.text(t, "capture-pane")
	p.lines = qaLines(text)
	for _, item := range res.Content[1:] {
		p.notes = append(p.notes, item.Text)
	}
	sc := res.StructuredContent
	p.partial, _ = sc["partialFirstLine"].(bool)
	p.hasEarlier, _ = sc["hasEarlier"].(bool)
	if v, ok := sc["earlierOffset"].(float64); ok {
		p.earlierOffset, p.hasOffset = int(v), true
	}
	return p
}

// REQ-5: output longer than 1000 lines returns its last 1000, says earlier
// lines exist, and names the offset that reads them.
func TestQALongOutputKeepsLast1000Lines(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "seq 1 1500", "timeoutSeconds": 30})
		lines := qaLines(r.str("output"))
		if len(lines) != 1000 {
			t.Fatalf("seq 1 1500 returned %d lines, want the last 1000", len(lines))
		}
		if lines[0] != "501" || lines[999] != "1500" {
			t.Errorf("seq 1 1500 returned lines %q..%q, want 501..1500", lines[0], lines[999])
		}
		if !r.boolean("hasEarlier") {
			t.Errorf("hasEarlier is %v, want true", r.Body["hasEarlier"])
		}
		off, ok := r.num("earlierOffset")
		if !ok || off <= 0 {
			t.Fatalf("earlierOffset is %v, want a positive offset", r.Body["earlierOffset"])
		}
		if !r.has("totalLines") {
			t.Errorf("the result has no totalLines field")
		} else if n, ok := r.num("totalLines"); ok && n != 1500 {
			t.Errorf("totalLines is %d, want 1500 (or null when unknown)", n)
		}
		want := fmt.Sprintf("earlier lines: capture-pane offset=%d", off)
		if !containsString(r.Notes, want) {
			t.Errorf("notes are %q, want %q", r.Notes, want)
		}
	})
}

// REQ-5: short output has no earlier lines, a null earlierOffset and no
// earlier-lines note.
func TestQAShortOutputHasNoEarlier(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "printf 'a\\nb\\nc\\n'"})
		if r.str("output") != "a\nb\nc" {
			t.Errorf("output is %q, want \"a\\nb\\nc\"", r.str("output"))
		}
		if r.boolean("hasEarlier") || r.Body["earlierOffset"] != nil {
			t.Errorf("hasEarlier %v earlierOffset %v, want false and null", r.Body["hasEarlier"], r.Body["earlierOffset"])
		}
		if n, ok := r.num("totalLines"); ok && n != 3 {
			t.Errorf("totalLines is %d, want 3", n)
		}
		for _, n := range r.Notes {
			if strings.Contains(n, "earlier lines") {
				t.Errorf("short output carries the note %q", n)
			}
		}
	})
}

// REQ-6: reading upward from earlierOffset with capture-pane pages joins back
// to the whole output, with no line missing and none twice.
func TestQAOffsetPagingRejoinsOutput(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		r := qaExec(t, w.c, map[string]any{"slot": 2, "command": "seq 1 1500", "timeoutSeconds": 30})
		off, ok := r.num("earlierOffset")
		if !ok {
			t.Fatalf("no earlierOffset: %s", r.Text)
		}
		joined := qaLines(r.str("output"))
		for pages := 0; pages < 20; pages++ {
			p := qaCapture(t, w.c, map[string]any{"slot": 2, "offset": off, "lines": 150})
			if len(p.lines) == 0 {
				t.Fatalf("the page at offset %d is empty", off)
			}
			joined = append(append([]string{}, p.lines...), joined...)
			if containsLineSuffix(p.lines, "seq 1 1500") || !p.hasEarlier {
				break
			}
			if !p.hasOffset || p.earlierOffset != off+len(p.lines) {
				t.Fatalf("the page at offset %d with %d lines named earlierOffset %v, want %d",
					off, len(p.lines), p.earlierOffset, off+len(p.lines))
			}
			off = p.earlierOffset
		}
		start := -1
		for i, l := range joined {
			if strings.HasSuffix(l, "seq 1 1500") {
				start = i + 1
			}
		}
		if start < 0 {
			t.Fatalf("paging upward never reached the command row")
		}
		got := joined[start:]
		if len(got) != 1500 {
			t.Fatalf("pages plus output hold %d lines after the command row, want 1500", len(got))
		}
		for i, l := range got {
			if l != strconv.Itoa(i+1) {
				t.Fatalf("line %d of the rejoined output is %q, want %d (gap or duplicate)", i+1, l, i+1)
			}
		}
	})
}

func containsLineSuffix(lines []string, suffix string) bool {
	for _, l := range lines {
		if strings.HasSuffix(l, suffix) {
			return true
		}
	}
	return false
}

// REQ-7: a page that starts inside a wrapped line marks its first line
// partial; a page that starts at the beginning of a line does not.
func TestQAPageInsideWrappedLineIsPartial(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		qaExec(t, w.c, map[string]any{"slot": 2, "command": "seq 1 80"})
		// The long line is built by the command, so only the output wraps and
		// the typed row stays shorter than the pane.
		qaExec(t, w.c, map[string]any{"slot": 2,
			"command": "echo BEFORE; printf QSTART; printf 'abcdefghij%.0s' $(seq 40); echo; echo AFTER"})
		sawPartial, sawWhole := false, false
		for off := 0; off <= 12; off++ {
			p := qaCapture(t, w.c, map[string]any{"slot": 2, "offset": off, "lines": 1})
			if len(p.lines) == 0 {
				continue
			}
			first := p.lines[0]
			switch {
			case strings.HasPrefix(first, "QSTART"):
				sawWhole = true
				if p.partial {
					t.Errorf("the page at offset %d starts at the start of the long line but is marked partial", off)
				}
			case first == "BEFORE" || first == "AFTER":
				if p.partial {
					t.Errorf("the page at offset %d starts with the whole line %q but is marked partial", off, first)
				}
			case strings.Trim(first, "abcdefghij") == "" && first != "":
				sawPartial = true
				if !p.partial {
					t.Errorf("the page at offset %d starts inside the wrapped line (%q) and is not marked partial", off, first)
				}
			}
		}
		if !sawPartial || !sawWhole {
			t.Errorf("no single-row page landed inside (%v) and at the start (%v) of the wrapped line", sawPartial, sawWhole)
		}
	})
}

// REQ-7, REQ-15: a typed command line longer than the pane wraps like any
// other line, so a page starting inside it is partial on both backends.
func TestQAPageInsideWrappedTypedLineIsPartial(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		qaExec(t, w.c, map[string]any{"slot": 2, "command": "seq 1 80"})
		long := "QSTART" + strings.Repeat("abcdefghij", 40)
		qaExec(t, w.c, map[string]any{"slot": 2, "command": "printf 'BEFORE\\n%s\\nAFTER\\n' " + long})
		inside := 0
		for off := 0; off <= 16; off++ {
			p := qaCapture(t, w.c, map[string]any{"slot": 2, "offset": off, "lines": 1})
			if len(p.lines) == 0 {
				continue
			}
			first := p.lines[0]
			if first != "" && strings.Trim(first, "abcdefghij") == "" {
				inside++
				if !p.partial {
					t.Errorf("the page at offset %d starts inside a wrapped line (%q) and is not marked partial", off, first)
				}
			}
		}
		if inside == 0 {
			t.Errorf("no single-row page landed inside a wrapped line")
		}
	})
}

// REQ-8: capture-pane lines:N returns exactly the last N lines of the pane's
// text, the same on both backends.
func TestQACaptureLinesReturnsExactlyN(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		qaExec(t, w.c, map[string]any{"slot": 2, "command": "seq 1 60"})
		for _, n := range []int{1, 5, 20} {
			p := qaCapture(t, w.c, map[string]any{"slot": 2, "lines": n})
			if len(p.lines) != n {
				t.Errorf("capture-pane lines:%d returned %d lines: %q", n, len(p.lines), p.lines)
				continue
			}
			if n >= 2 && p.lines[n-2] != "60" {
				t.Errorf("capture-pane lines:%d does not end with the last output line and the prompt: %q", n, p.lines)
			}
		}
	})
}

// REQ-8: without offset, lines are the pane's text with wrapped rows joined.
func TestQACaptureLinesJoinsWrappedRows(t *testing.T) {
	qaZshWorlds(t, func(t *testing.T, w qaWorld) {
		long := "JSTART" + strings.Repeat("0123456789", 30) + "JEND"
		qaExec(t, w.c, map[string]any{"slot": 2, "command": "printf '%s\\n' " + long})
		p := qaCapture(t, w.c, map[string]any{"slot": 2, "lines": 2})
		if len(p.lines) != 2 || p.lines[0] != long {
			t.Errorf("capture-pane lines:2 after a %d-char line returned %q, want the whole line and the prompt",
				len(long), p.lines)
		}
	})
}
