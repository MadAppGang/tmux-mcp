package main

import (
	"context"
	"errors"
	"fmt"
)

// ---- Pages of a pane's rows ----
//
// A pane's text is addressed by rows counted up from its last row, which is
// the cursor row: offset 0 ends a read there, offset N ends it N rows higher.
// Rows are what a terminal stores, so an offset stays put while lines are
// joined and split around it; a page is returned as lines, wrapped rows joined,
// like every other read of a pane.

// pageRowLimit is the most rows one page covers.
const pageRowLimit = bottomRowLimit

// rowPage is a run of a pane's rows, joined into lines.
type rowPage struct {
	// Lines are the page's rows joined into lines, right-trimmed, with blank
	// lines at the end of the page dropped.
	Lines []string
	// Total is how many rows the pane holds, from the top of its history to
	// its last row.
	Total int
	// Rows is how many rows the page covers: fewer than asked when it reached
	// the top of the history, none when the offset is past it.
	Rows int
	// Partial is set when the page's first row continues a line that began on
	// the row above it, so the first line is the end of a longer one.
	Partial bool
}

// earlier reports whether rows exist above the page.
func (p rowPage) earlier(offset int) bool { return offset+p.Rows < p.Total }

// ---- capture-pane's reads ----

// captureRead is what capture-pane returns for a read with lines or offset.
type captureRead struct {
	Lines []string
	// Offset is where the read ended, in rows above the last row.
	Offset int
	// Rows is how many rows the returned lines cover.
	Rows  int
	Total int
	// Partial is set when the first line is the end of a longer line.
	Partial bool
	// Moved is set when the pane's row count changed between the reads one
	// call made, so the offsets may have shifted under it.
	Moved bool
}

func (r captureRead) hasEarlier() bool { return r.Offset+r.Rows < r.Total }

// readPage reads one page of rows: rows rows ending offset rows above the
// last row.
func readPage(ctx context.Context, b Backend, p paneRef, offset, rows int) (captureRead, error) {
	page, err := b.ReadRows(ctx, p, offset, min(rows, pageRowLimit))
	if err != nil {
		return captureRead{}, err
	}
	return captureRead{Lines: page.Lines, Offset: offset, Rows: page.Rows, Total: page.Total,
		Partial: page.Partial}, nil
}

// readLastLines reads the last n lines above offset 0.
func readLastLines(ctx context.Context, b Backend, p paneRef, n int) (captureRead, error) {
	return readLastLinesAt(ctx, b, p, 0, n)
}

// readLastLinesAt reads the last n lines of the rows that end offset rows
// above the last row: the fewest rows that hold n whole lines, or every row
// up to the top of the history when there are fewer. Rows are added by
// doubling and then halved back down, so the lines returned start where a
// line starts and the rows they cover are exact; offset plus that row count is
// the offset the next read up starts from.
func readLastLinesAt(ctx context.Context, b Backend, p paneRef, offset, n int) (captureRead, error) {
	whole := func(pg rowPage) int {
		if pg.Partial {
			return len(pg.Lines) - 1
		}
		return len(pg.Lines)
	}
	var (
		best  rowPage
		first = -1
		moved bool
	)
	read := func(rows int) (rowPage, error) {
		pg, err := b.ReadRows(ctx, p, offset, rows)
		if err == nil {
			if first >= 0 && pg.Total != first {
				moved = true
			}
			if first < 0 {
				first = pg.Total
			}
		}
		return pg, err
	}
	// Fewer than n rows cannot hold n lines.
	lo, hi := n-1, n
	for {
		pg, err := read(hi)
		if err != nil {
			return captureRead{}, err
		}
		best = pg
		if whole(pg) >= n {
			hi = pg.Rows
			break
		}
		if pg.Rows < hi {
			// The top of the history, with fewer than n lines in all.
			break
		}
		lo, hi = hi, hi*2
	}
	if whole(best) >= n {
		// The fewest rows in (lo, hi] that still hold n whole lines.
		for lo+1 < hi {
			mid := (lo + hi) / 2
			pg, err := read(mid)
			if err != nil {
				return captureRead{}, err
			}
			if whole(pg) >= n {
				hi, best = mid, pg
			} else {
				lo = mid
			}
		}
	}
	lines := best.Lines
	partial := best.Partial
	if len(lines) > n {
		lines, partial = lines[len(lines)-n:], false
	}
	return captureRead{Lines: lines, Offset: offset, Rows: best.Rows, Total: best.Total, Partial: partial,
		Moved: moved}, nil
}

// Notes a paged read carries. None names a backend.
const (
	partialFirstLineNote = "the first line is the end of a longer line that began above this page"
	panePrintedNote      = "the pane printed while it was read; offsets may have moved"
)

// earlierNote points at the read that returns the rows just above.
func earlierNote(offset int) string {
	return fmt.Sprintf("earlier lines: capture-pane offset=%d", offset)
}

// errOffsetAlternate refuses an offset read of a full-screen program, whose
// screen has no rows above it.
var errOffsetAlternate = errors.New("the slot is showing a full-screen program, whose screen has no " +
	"history; read it without offset")
