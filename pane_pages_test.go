package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// pageResult is capture-pane's structuredContent for a read by lines or
// offset.
type pageResult struct {
	Content       string
	Offset        int
	Rows          int
	Total         int
	HasEarlier    bool
	EarlierOffset int
	HasEarlierOff bool
	Partial       bool
	Notes         []string
}

func capturePageOf(t *testing.T, c *mcpClient, slot int, args map[string]any) pageResult {
	t.Helper()
	args["slot"] = slot
	res := callTool(t, c, "capture-pane", args)
	if res.IsError {
		t.Fatalf("capture-pane %v: %s", args, res.text(t, "capture-pane"))
	}
	sc := res.StructuredContent
	num := func(k string) int {
		v, _ := sc[k].(float64)
		return int(v)
	}
	p := pageResult{
		Content: fmt.Sprint(sc["content"]), Offset: num("offset"), Rows: num("rows"),
		Total: num("totalLines"),
	}
	p.HasEarlier, _ = sc["hasEarlier"].(bool)
	p.Partial, _ = sc["partialFirstLine"].(bool)
	if v, ok := sc["earlierOffset"].(float64); ok {
		p.EarlierOffset, p.HasEarlierOff = int(v), true
	}
	for _, b := range res.Content[1:] {
		p.Notes = append(p.Notes, b.Text)
	}
	if p.HasEarlier != p.HasEarlierOff {
		t.Errorf("hasEarlier=%v but earlierOffset present=%v", p.HasEarlier, p.HasEarlierOff)
	}
	if p.HasEarlier {
		want := fmt.Sprintf("earlier lines: capture-pane offset=%d", p.EarlierOffset)
		if !containsString(p.Notes, want) {
			t.Errorf("notes %q lack %q", p.Notes, want)
		}
	}
	return p
}

// pageLine is the printed line number i of the fixture: long enough to wrap
// at any pane width this suite uses.
func pageLine(i int) string { return fmt.Sprintf("L%03d-%s-E", i, strings.Repeat("x", 230)) }

const pageFixtureLines = 40

// pageFixture prints the fixture's lines into slot.
func pageFixture(t *testing.T, c *mcpClient, slot int) {
	t.Helper()
	c.callToolJSON(t, "execute-command", map[string]any{
		"slot": slot, "timeoutSeconds": 20,
		"command": fmt.Sprintf(`for i in $(seq 1 %d); do printf 'L%%03d-%%s-E\n' $i %s; done`,
			pageFixtureLines, strings.Repeat("x", 230)),
	}, &map[string]any{})
}

// checkPaging walks a slot's rows upward a few rows at a time, joins the pages
// back together, and requires every fixture line, whole and in order.
func checkPaging(t *testing.T, c *mcpClient, slot int) {
	t.Helper()
	pageFixture(t, c, slot)

	var pages []pageResult
	offset := 0
	for n := 0; n < 400; n++ {
		p := capturePageOf(t, c, slot, map[string]any{"offset": offset, "lines": 7})
		if p.Offset != offset || p.Rows > 7 {
			t.Fatalf("page at offset %d: offset=%d rows=%d", offset, p.Offset, p.Rows)
		}
		if p.Partial && !containsString(p.Notes, partialFirstLineNote) {
			t.Errorf("partial page at offset %d has no partial note: %q", offset, p.Notes)
		}
		pages = append(pages, p)
		if !p.HasEarlier {
			break
		}
		if p.EarlierOffset != offset+p.Rows {
			t.Fatalf("earlierOffset=%d, want %d", p.EarlierOffset, offset+p.Rows)
		}
		offset = p.EarlierOffset
	}
	var joined []string
	for i := len(pages) - 1; i >= 0; i-- {
		lines := strings.Split(pages[i].Content, "\n")
		if pages[i].Content == "" {
			lines = nil
		}
		if pages[i].Partial && len(joined) > 0 && len(lines) > 0 {
			joined[len(joined)-1] += lines[0]
			lines = lines[1:]
		}
		joined = append(joined, lines...)
	}
	next := 1
	for _, l := range joined {
		if next <= pageFixtureLines && l == pageLine(next) {
			next++
		}
	}
	if next <= pageFixtureLines {
		t.Fatalf("pages joined back hold the fixture only up to line %d of %d.\njoined tail:\n%s",
			next-1, pageFixtureLines, strings.Join(tail(joined, 12), "\n"))
	}

	// The last lines, and the page just above them, meet without a gap.
	last := capturePageOf(t, c, slot, map[string]any{"lines": 3})
	lastLines := strings.Split(last.Content, "\n")
	if len(lastLines) != 3 || last.Partial || !last.HasEarlier {
		t.Fatalf("lines:3 = %q partial=%v hasEarlier=%v", lastLines, last.Partial, last.HasEarlier)
	}
	above := capturePageOf(t, c, slot, map[string]any{"offset": last.EarlierOffset, "lines": 20})
	aboveLines := strings.Split(above.Content, "\n")
	whole := append(append([]string{}, aboveLines...), lastLines...)
	var found bool
	for i := range whole {
		if whole[i] == pageLine(pageFixtureLines) && i+1 < len(whole) {
			found = i >= len(aboveLines)-1
		}
	}
	if !found {
		t.Errorf("the page above lines:3 does not end where they begin.\nabove tail: %q\nlast: %q",
			tail(aboveLines, 3), lastLines)
	}

	// Past the top: nothing, and nothing earlier.
	past := capturePageOf(t, c, slot, map[string]any{"offset": last.Total + 5})
	if past.Content != "" || past.HasEarlier || past.Rows != 0 {
		t.Errorf("offset past the top = %q hasEarlier=%v rows=%d", past.Content, past.HasEarlier, past.Rows)
	}

	// A full page, timed.
	start := time.Now()
	full := capturePageOf(t, c, slot, map[string]any{"offset": 0})
	t.Logf("a %d-row page took %v (whole tool call)", full.Rows, time.Since(start))
}

func tail(s []string, n int) []string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func TestCapturePagesJoinBackTmux(t *testing.T) {
	c, _ := agentPaneFixture(t)
	checkPaging(t, c, 3)
}

func TestCapturePagesJoinBackHerdr(t *testing.T) {
	h := startHerdrSession(t)
	c := h.mcpClient(t)
	checkPaging(t, c, 2)
}

// TestHerdrFullPageTime times 1000-row offset pages on a herdr pane with a few
// thousand rows of history. It asserts only a generous bound; the times are
// logged for the changelog.
func TestHerdrFullPageTime(t *testing.T) {
	h := startHerdrSession(t)
	c := h.mcpClient(t)
	c.callToolJSON(t, "execute-command", map[string]any{
		"slot": 2, "timeoutSeconds": 30, "command": "seq 1 4000",
	}, &map[string]any{})
	var total time.Duration
	const n = 10
	for i := 0; i < n; i++ {
		start := time.Now()
		p := capturePageOf(t, c, 2, map[string]any{"offset": i * 300, "lines": 1000})
		total += time.Since(start)
		if p.Rows != 1000 {
			t.Fatalf("page %d covered %d rows, want 1000", i, p.Rows)
		}
	}
	t.Logf("1000-row page, whole capture-pane call: %v on average over %d", total/n, n)
	if total/n > 2*time.Second {
		t.Errorf("a 1000-row page took %v", total/n)
	}
}

func TestCaptureRefusesANegativeOffset(t *testing.T) {
	c, _ := agentPaneFixture(t)
	c.callToolJSON(t, "execute-command", map[string]any{"slot": 3, "command": "true"}, &map[string]any{})
	res := callTool(t, c, "capture-pane", map[string]any{"slot": 3, "offset": -1})
	if !res.IsError {
		t.Fatalf("offset -1 was accepted: %s", res.text(t, "capture-pane"))
	}
}
