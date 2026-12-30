package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ---- What a command printed, read back from the pane ----
//
// A typed command's output is read from the pane, not from a pipe. The unit is
// the line: rows the terminal wrapped are joined, on both backends, so a long
// line comes back as the program printed it. A read covers the last
// bottomRowLimit rows of the pane, ending at the cursor row, so its first line
// can be the end of a longer line.

// bottomRowLimit is how many rows of the pane a bottom read covers. It is
// herdr's cap on a read from the bottom, and tmux reads the same window.
const bottomRowLimit = 1000

// bottomRead is the pane's last rows, joined into lines, with the number of
// rows the read covered. Rows below bottomRowLimit means the read reached the
// top of the pane's history.
type bottomRead struct {
	Lines []string
	Rows  int
	// CursorBlank is set when the cursor is on a blank row, or may be since it
	// moved during the read, so the last of Lines is not the cursor's. A backend
	// that reports no cursor leaves it false.
	CursorBlank bool
}

// full reports whether the read stopped at its row limit rather than at the
// top of the history.
func (r bottomRead) full() bool { return r.Rows >= bottomRowLimit }

// paneLines turns a multiplexer's text into output lines: each line
// right-trimmed of spaces and carriage returns, trailing blank lines dropped.
// tmux keeps a joined line's trailing spaces and herdr trims them, so trimming
// here is what makes the two backends agree. A line holding only styling is
// blank.
func paneLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \r")
	}
	for len(lines) > 0 && strings.TrimSpace(styling.ReplaceAllString(lines[len(lines)-1], "")) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// styling matches the escape sequences a styled read carries.
var styling = regexp.MustCompile(`\x1b\[[0-9;:?]*[A-Za-z]`)

// lastLines is the last n lines of a pane's text, wrapped rows joined and
// blank rows at the bottom dropped. read returns the pane's text over its
// last rows rows, joined, and whether that reached the top of what can be
// read. A read's first line can be the tail of a longer line, so a read is
// used only once it holds more than n lines, or nothing more can be read;
// each try doubles the rows.
func lastLines(n int, read func(rows int) (text string, top bool, err error)) (string, error) {
	for rows := n + 1; ; rows *= 2 {
		text, top, err := read(rows)
		if err != nil {
			return "", err
		}
		lines := paneLines(text)
		if len(lines) > n || top {
			if len(lines) > n {
				lines = lines[len(lines)-n:]
			}
			return strings.Join(lines, "\n"), nil
		}
	}
}

// hookTrace matches the lines bash prints for the prompt hook's own first
// statements when the slot has xtrace on: the hook switches xtrace off, but
// only after those statements have been traced.
var hookTrace = regexp.MustCompile(`^\++ (_tmux_mcp_precmd|local s=[0-9]+ o=[A-Za-z]*|set \+eux)$`)

// dropHookTrace removes the hook's own trace lines from the end of a snapshot.
func dropHookTrace(lines []string) []string {
	for len(lines) > 0 && hookTrace.MatchString(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// maxPromptLines is the most lines a prompt may span for locateCommand.
const maxPromptLines = 3

// locateCommand finds the line where the command was accepted, in a read taken
// after it ran, from a read of the same pane taken just before it was typed.
//
// Before typing, the pane ended with the prompt. The lines above the prompt
// are still there afterwards, shifted up by however far the output scrolled
// them, and the next line is the accepted command line. That line is
// whatever the shell left: the prompt and the command, a right prompt after
// it, or a transient prompt's short form; it is only required to contain the
// command. A prompt of up to maxPromptLines lines is allowed, since a
// transient prompt can collapse a two-line prompt into one.
//
// The first line of after may be the tail of a longer line, because a read
// starts on a row, so it is matched as a suffix. The smallest shift that fits
// is taken: it keeps the most lines in agreement. promptLines is how many
// lines the prompt took before typing.
func locateCommand(before, after []string, command string) (index, promptLines int, found bool) {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return 0, 0, false
	}
	for m := 1; m <= maxPromptLines && m <= len(before); m++ {
		base := before[:len(before)-m]
		for s := 0; s <= len(base); s++ {
			k := len(base) - s
			if k == 0 && len(base) > 0 {
				// No line of the earlier pane is left to vouch for the position.
				break
			}
			if k >= len(after) {
				continue
			}
			if !linesOverlap(base[s:], after[:k]) {
				continue
			}
			if strings.Contains(after[k], cmd) {
				return k, m, true
			}
		}
	}
	return 0, 0, false
}

// linesOverlap reports whether b repeats a, with b's first line allowed to be
// the end of a's first line.
func linesOverlap(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := len(a) - 1; i >= 1; i-- {
		if a[i] != b[i] {
			return false
		}
	}
	return len(a) == 0 || strings.HasSuffix(a[0], b[0])
}

// outputCut is a command's output as cut from a read of its pane.
type outputCut struct {
	Lines []string
	// Earlier is set when the output began above the read: the command line
	// is not in it and the read covered its full row limit.
	Earlier bool
	// Cleared is set when the command line is not in a read that reached the
	// top of the history, so something removed it: clear, or a reset.
	Cleared bool
	// PromptLines is how many lines the prompt took before typing, when the
	// command line was found; 1 otherwise.
	PromptLines int
	// EarlierOffset, with Earlier, is the capture-pane offset that reads the
	// rows above the read, counted from the bottom of the pane when the read
	// was taken; a caller that knows how many rows were printed since adds
	// them.
	EarlierOffset int
	// Total, with Earlier, is how many lines the whole output has, when its
	// command line was found in the history above the lines returned.
	Total *int
	// StartGone, with Earlier, is set when the history above the lines
	// returned was searched and does not hold the command line.
	StartGone bool
}

// outputWindow is where a command's output sits in its pane: how many lines
// it has when its start was found, and the offset that reads the rows above
// the returned ones when its start is above them.
type outputWindow struct {
	TotalLines    *int
	HasEarlier    bool
	EarlierOffset *int
	// startGone is set when the history was searched for the command line
	// and does not hold it.
	startGone bool
}

// window is the cut's outputWindow.
func (c outputCut) window() outputWindow {
	switch {
	case c.Earlier:
		off := c.EarlierOffset
		return outputWindow{TotalLines: c.Total, HasEarlier: true, EarlierOffset: &off, startGone: c.StartGone}
	case c.Cleared:
		return outputWindow{}
	}
	n := len(c.Lines)
	return outputWindow{TotalLines: &n}
}

// exactCut makes a cut whose output began above its read exact, from reads of
// the pane by row. A bottom read is bounded by rows and ends at the cursor
// row, which can hold the prompt or nothing, so its lines and the offset above
// them can be off by the rows below the output. endOffset is how many rows
// below the output's last line the pane has now: the prompt's, or none while
// the command runs.
//
// The output's last bottomRowLimit lines are read ending endOffset rows above
// the last row, so the lines returned and the offset above them touch. When
// the command line is among those lines, the output is shorter than that and
// is cut after it. Otherwise the history above is searched for the command
// line, which gives the output's total line count, or StartGone when the
// history no longer holds it. command is "" for a cut that has no command
// line, which is then only read exactly. A read that fails leaves the cut as
// it was.
func exactCut(ctx context.Context, b Backend, pane paneRef, cut outputCut, endOffset int, before []string, command string) outputCut {
	if !cut.Earlier {
		return cut
	}
	read, err := readLastLinesAt(ctx, b, pane, endOffset, bottomRowLimit)
	if err != nil || len(read.Lines) == 0 {
		return cut
	}
	top := !read.hasEarlier()
	if k, ok := commandIndex(before, read.Lines, command, top); ok {
		return outputCut{Lines: read.Lines[k+1:], PromptLines: cut.PromptLines}
	}
	out := outputCut{Lines: read.Lines, Earlier: true, PromptLines: cut.PromptLines,
		EarlierOffset: endOffset + read.Rows}
	if top || strings.TrimSpace(command) == "" {
		return out
	}
	page, err := b.ReadRows(ctx, pane, out.EarlierOffset, historySearchRows)
	if err != nil {
		return out
	}
	k, ok := commandIndex(before, page.Lines, command, !page.earlier(out.EarlierOffset))
	if !ok {
		out.StartGone = true
		return out
	}
	above := len(page.Lines) - k - 1
	if above == 0 {
		// The command line is just above the lines returned: they are the
		// whole output.
		return outputCut{Lines: read.Lines, PromptLines: cut.PromptLines}
	}
	total := len(read.Lines) + above
	out.Total = &total
	return out
}

// historySearchRows bounds the rows read when looking for a command line
// above the output a result returned: more than any pane's history holds.
const historySearchRows = 1 << 22

// cutOutput takes the lines after the command line out of a read of the pane,
// located against the read taken before the command was typed.
func cutOutput(before []string, after bottomRead, command string) outputCut {
	lines := dropHookTrace(after.Lines)
	if i, m, ok := locateCommand(before, lines, command); ok {
		return outputCut{Lines: lines[i+1:], PromptLines: m}
	}
	if len(before) == 0 && !after.full() {
		if i, ok := firstCommandLine(lines, command); ok {
			return outputCut{Lines: lines[i+1:], PromptLines: 1}
		}
	}
	if after.full() {
		return outputCut{Lines: lines, Earlier: true, PromptLines: 1, EarlierOffset: after.Rows}
	}
	return outputCut{Lines: lines, Cleared: true, PromptLines: 1}
}

// firstCommandLine finds the command line in a read that reached the top of
// the history of a pane that showed nothing before the command was typed.
// Every line above it was drawn since that read, by the prompt or by anything
// the shell printed while starting, such as a greeting, and any of those may
// hold the command's text. The command line is the prompt followed by the
// typed command, so only a line that ends with the command, as a word of its
// own after the space that closes the prompt, is taken, and the first such
// line, since output that repeats the command comes after it. A path line
// such as ~/tools does not end with the command ls.
func firstCommandLine(lines []string, command string) (index int, found bool) {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return 0, false
	}
	for i, line := range lines {
		if endsWithCommand(line, cmd) {
			return i, true
		}
	}
	return 0, false
}

// endsWithCommand reports whether line ends with cmd standing on its own: the
// whole line, or cmd after whitespace.
func endsWithCommand(line, cmd string) bool {
	rest, ok := strings.CutSuffix(line, cmd)
	if !ok {
		return false
	}
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(rest)
	return unicode.IsSpace(r)
}

// locateEnd finds where an earlier read of a pane ends in a later read of it:
// the index in after of the line that was before's last line. The lines above
// it have only moved up; the last one may have grown since, as a prompt does
// when something is typed at it, or a line the program was still printing.
// The first line of after may be the tail of a longer line. The smallest
// shift that fits is taken, and at least one line above the last must still
// agree, so a single line that happens to start the same way is not taken for
// the place. An empty before ends above the first line.
func locateEnd(before, after []string) (index int, found bool) {
	if len(before) == 0 {
		return -1, true
	}
	last := len(before) - 1
	if last == 0 {
		if len(after) > 0 && strings.HasPrefix(after[0], before[0]) {
			return 0, true
		}
		return 0, false
	}
	for s := 0; s < last; s++ {
		k := len(before) - s
		if k > len(after) {
			continue
		}
		if strings.HasPrefix(after[k-1], before[last]) && linesOverlap(before[s:last], after[:k-1]) {
			return k - 1, true
		}
	}
	return 0, false
}

// cutSince takes the lines a pane printed after an earlier read of it, the way
// cutOutput takes a command's: located when the earlier read is still in the
// later one, everything read when the earlier read scrolled above a full read,
// and cleared otherwise.
func cutSince(before []string, after bottomRead) outputCut {
	if i, ok := locateEnd(before, after.Lines); ok {
		return outputCut{Lines: after.Lines[i+1:], PromptLines: 1}
	}
	if after.full() {
		return outputCut{Lines: after.Lines, Earlier: true, PromptLines: 1, EarlierOffset: after.Rows}
	}
	return outputCut{Lines: after.Lines, Cleared: true, PromptLines: 1}
}

// Notes an output cut can carry. None names a backend.
const (
	clearedStartNote   = "the start of the output is no longer in the pane's history"
	approximateEndNote = "the end of the output is approximate"
	// lostStartNote is said when the command printed more than the pane's
	// history keeps and the number of rows it dropped is not known;
	// lostRowsNote, with that number, when it is.
	lostStartNote = "the command printed more than the pane's history keeps; " +
		"the start of its output is gone"
	lostRowsNote = "the command printed more than the pane's history keeps; " +
		"the first %d rows of its output are gone"
)

// historyMark is a pane's history at one moment: the rows it holds from the
// top of its history to the cursor row, and, where the multiplexer counts
// them, the rows its history has dropped at its limit so far, with the
// generation that changes when the history is cleared or reflowed.
type historyMark struct {
	Held       int
	Dropped    int
	Generation string
	Counted    bool
}

// lostRows is how many rows printed after the mark from were dropped from
// the history by the mark to: the rows dropped in between, less the rows the
// history held up to the cursor at from, which went first. ok is false when
// either mark has no count, or the history was cleared or reflowed between.
func lostRows(from, to historyMark) (n int, ok bool) {
	if !from.Counted || !to.Counted || from.Generation != to.Generation || to.Dropped < from.Dropped {
		return 0, false
	}
	return max(0, to.Dropped-from.Dropped-from.Held), true
}

// commandHeld reports whether a read of a pane's history still holds the line
// a command was accepted on: a line with the command in it, right after the
// last line the pane showed above its prompt before the command was typed.
// When every line it showed is taken as the prompt, nothing is left above to
// vouch for the place, and the command line must be the first line the
// history holds.
func commandHeld(before, history []string, command string) bool {
	_, ok := commandIndex(before, history, command, true)
	return ok
}

// commandIndex is the index in lines of the line a command was accepted on,
// found as commandHeld finds it: a line with the command in it, right after
// the last line the pane showed above its prompt before the command was
// typed, or the first line when the pane showed nothing above its prompt and
// top says lines start at the top of the history. The last such line is
// taken: it is the closest to the output below it.
func commandIndex(before, lines []string, command string, top bool) (int, bool) {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return 0, false
	}
	found := -1
	for m := 1; m <= maxPromptLines && m <= len(before); m++ {
		base := before[:len(before)-m]
		for k, line := range lines {
			if k <= found || !strings.Contains(line, cmd) {
				continue
			}
			if (len(base) == 0 && k == 0 && top) || (len(base) > 0 && k > 0 && lines[k-1] == base[len(base)-1]) {
				found = k
			}
		}
	}
	return found, found >= 0
}

// lostNote is the note for an output whose first rows are gone: with their
// number when it is known (n >= 0).
func lostNote(n int) string {
	if n < 0 {
		return lostStartNote
	}
	return fmt.Sprintf(lostRowsNote, n)
}

// notes is the text an output cut adds to a result.
func (c outputCut) notes() []string {
	switch {
	case c.Earlier:
		return []string{earlierNote(c.EarlierOffset)}
	case c.Cleared:
		return []string{clearedStartNote}
	}
	return nil
}

func (c outputCut) text() string { return strings.Join(c.Lines, "\n") }
