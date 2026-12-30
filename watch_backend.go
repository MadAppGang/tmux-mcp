package main

import (
	"context"
	"errors"
	"time"
)

// lookLimit is the most time a watch gives one look at its pane. A look takes
// some hundredths of a second, and seconds on a machine that is badly
// overloaded, so one that takes this long is most likely never answered.
const lookLimit = 10 * time.Second

// Once a watch is over, resultLookLimit is the most time one look for its
// result gets, and resultAllowance what all of them get together. That covers
// the exitStatusGrace the result may wait for a status, and the reads around it.
const (
	resultLookLimit = 2 * time.Second
	resultAllowance = 5 * time.Second
)

// cutOffDelay is how long a client that was cut off has to let go of its output.
// tmux hands its output to the server, and a server that hangs holds it open
// after the client is killed.
const cutOffDelay = 500 * time.Millisecond

// lookKey marks the context of a look.
type lookKey struct{}

// outputDelay is the WaitDelay of a client process run under ctx: cutOffDelay
// for a look, and 0, no limit, for every other call.
func outputDelay(ctx context.Context) time.Duration {
	if ctx.Value(lookKey{}) == nil {
		return 0
	}
	return cutOffDelay
}

// lookContext is a context for looks that end within limit.
func lookContext(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithValue(ctx, lookKey{}, true), limit)
}

// errNoAnswer is a look that was cut off at its limit. It says nothing about the
// pane.
var errNoAnswer = errors.New("the terminal multiplexer did not answer")

// watchBackend is the backend as one watch reads its pane. A multiplexer that
// hangs neither answers nor fails, so every look ends by itself, after lookLimit
// at the latest and never after the watch does, apart from the allowance for
// the result. A command line client that is cut off is killed with it.
//
// Only the reads a watch makes are limited. It serves one watch, whose looks
// come one after the other.
type watchBackend struct {
	Backend
	// end is when the watch is over; zero while that is not known.
	end time.Time
	// ending is set once the watch only reads for its result.
	ending bool
	// hung is set while the latest look had resultLookLimit or more and got no
	// answer. The result then does without further looks.
	hung bool
}

// startResult begins the reads for the result; later calls change nothing.
func (b *watchBackend) startResult() {
	if !b.ending {
		b.ending, b.end = true, time.Now().Add(resultAllowance)
	}
}

// look runs one read of the pane under the limit in force.
func look[T any](ctx context.Context, b *watchBackend, read func(context.Context) (T, error)) (T, error) {
	var none T
	limit := lookLimit
	if b.ending {
		limit = resultLookLimit
	}
	if !b.end.IsZero() {
		limit = min(limit, time.Until(b.end))
	}
	if limit <= 0 || (b.ending && b.hung) {
		return none, errNoAnswer
	}
	cut, cancel := lookContext(ctx, limit)
	defer cancel()
	out, err := read(cut)
	if ctx.Err() == nil && cut.Err() != nil {
		b.hung = limit >= resultLookLimit
		return none, errNoAnswer
	}
	b.hung = false
	return out, err
}

func (b *watchBackend) Capture(ctx context.Context, p paneRef, lines int, colors bool) (string, error) {
	return look(ctx, b, func(ctx context.Context) (string, error) { return b.Backend.Capture(ctx, p, lines, colors) })
}

func (b *watchBackend) BottomLines(ctx context.Context, p paneRef) (bottomRead, error) {
	return look(ctx, b, func(ctx context.Context) (bottomRead, error) { return b.Backend.BottomLines(ctx, p) })
}

func (b *watchBackend) ReadRows(ctx context.Context, p paneRef, offset, rows int) (rowPage, error) {
	return look(ctx, b, func(ctx context.Context) (rowPage, error) { return b.Backend.ReadRows(ctx, p, offset, rows) })
}

func (b *watchBackend) AlternateScreen(ctx context.Context, p paneRef) (bool, error) {
	return look(ctx, b, func(ctx context.Context) (bool, error) { return b.Backend.AlternateScreen(ctx, p) })
}

func (b *watchBackend) Foreground(ctx context.Context, p paneRef) (*PaneState, error) {
	return look(ctx, b, func(ctx context.Context) (*PaneState, error) { return b.Backend.Foreground(ctx, p) })
}

func (b *watchBackend) Bell(ctx context.Context, p paneRef) (bool, error) {
	return look(ctx, b, func(ctx context.Context) (bool, error) { return b.Backend.Bell(ctx, p) })
}
