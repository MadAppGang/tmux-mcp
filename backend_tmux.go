package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// The two types below carry NO json tags, and their absence is the point.
//
// Both of them used to be a tool response — list-panes answered with Pane,
// split-pane with CreatedPane — which is why they carried a `json:"paneId"`
// field. Those tools are gone, and nothing in this package marshals these types
// any more: they are the adapter's own vocabulary for what tmux just told it,
// and they reach policy only as paneRef and paneInfo.
//
// Leaving the tags would leave a response shape lying around with a pane id
// already named in it, one `jsonResult(...)` away from being on the wire again.
// A type that cannot be serialised into a tool result without someone writing
// the tags back is a type that cannot leak by accident.

// Pane is a tmux pane with the extended info list-panes reports.
type Pane struct {
	ID             string
	Title          string
	Active         bool
	Width          int
	Height         int
	Left, Top      int
	CurrentCommand string
	CurrentPath    string
}

// CreatedPane holds the IDs tmux returns when a new pane is created.
//
// Reused, Slot and Created went with the tags: they existed to shape split-pane's
// response, and the tool that answered with them is gone. What the adapter needs
// from a split is the pane it made.
type CreatedPane struct {
	PaneID   string
	WindowID string
}

// errPaneGone reports that a pane a caller named no longer exists. It is a
// sentinel so that the handler can name the SLOT — the only handle the caller
// has — instead of the adapter naming the pane.
var errPaneGone = errors.New("the pane is gone")

// errServerGone is the errPaneGone of a multiplexer that is not there to answer:
// no server, or none at its socket. Its panes count as gone, but the same is
// seen while a server that still runs is out of reach, so a caller that can wait
// tells the two apart.
var errServerGone = fmt.Errorf("%w", errPaneGone)

// headlessSocket is the tmux socket every isolated pane lives on: a second tmux
// server, with no client attached and no window anyone can see.
//
// It is SHARED between the several tmux-mcp servers a machine may be running,
// which is what makes the namespace in a session name (see namespacePrefix) load
// bearing rather than decorative. Nothing here may ever run kill-server on it:
// the window in which "is the server up?" fails is exactly the window in which a
// neighbour is starting one, and killing it takes that neighbour's panes with it.
const headlessSocket = "mcp-headless"

// Size given to isolated sessions, which are created detached. tmux would
// otherwise use default-size (80x24), and at 80 columns a dev server's output
// wraps mid-line — which silently breaks readiness regexes that expect their
// match on one line, and looks like the pattern being wrong rather than the pane
// being narrow. Measured; keep it. See openIsolatedSession.
const (
	detachedWidth  = 200
	detachedHeight = 50
)

// headlessPrefix is the ID prefix that identifies isolated targets, so that one
// paneRef can address either server and parseTarget routes it.
const headlessPrefix = "headless:"

// Pane options we set on every pane we create. They are read back to decide
// whether a pane is ours to reuse or kill.
//
// paneOptWitness holds the pane's own ID and exists to make a record
// self-certifying: a record counts only when its witness equals the pane it was
// read from. That is not redundant with the -p (pane-scoped) flag — it is the
// backstop for a missing one. tmux user options inherit down the scope chain
// when interpolated in a pane-context format string, so an option set at
// session scope (any set-option that forgets -p) resolves for *every* pane in
// that session. Without the witness, one such slip would make all of the user's
// panes look agent-owned, and pane reuse would then run commands in their
// shell. A single option value can equal only one pane's ID, so the witness
// makes that failure structurally impossible rather than merely unlikely.
//
// The same hazard applies verbatim to paneOptSlot, and with a sharper edge. A
// slot marker leaked to session scope would make *every* pane in the user's
// session answer to slot 1, so the next resolution would hand the agent one of
// the user's shells and call it "the helper pane" — the witness failure of the
// original bug, now on a path that types into the pane rather than merely
// listing it. That is why the slot is never read on its own: every read of
// paneOptSlot or paneOptOwner goes through paneRegistryAround, which fetches
// paneOptWitness in the *same* tmux call and rejects the record unless it
// equals the pane's own ID. There is ONE such reader now — the single-pane
// lookup went with the explicit-paneId path — so "did this new read keep the
// witness?" is a question with one place to look.
//
// No reader asks the opposite question — "is this pane wholly unclaimed?" —
// any more. It existed to decide whether an unmarked pane could be adopted,
// and nothing unmarked is ever taken now: a pane without a witnessed record is
// the user's.
const (
	paneOptWitness = "@mcp_pane"
	paneOptOwner   = "@mcp_owner"
	paneOptSlot    = "@mcp_slot" // "1", "2", … — the default helper is slot 1
	ownerAgent     = "agent"
	ownerAcquired  = "acquired" // the user opened the pane; an older server took it as a slot
	ownerBorrowed  = "borrowed" // the user's pane, lent to this agent's session as a slot
)

// paneOptAgent names the agent a beside slot belongs to: the pane id of the
// agent whose server opened or reclaimed it. It is how the agent grid tells its
// own helpers from the helpers of another agent in the same window, which slot
// numbers cannot do, because every agent in a window counts its slots from 1.
// It means "a member of this agent's layout", so only beside slots carry it.
//
// It is one of the marks in markOrder, written before the slot marker, but it
// does not decide ownership: the session mark does. Resolution, reuse, reclaim
// and teardown never read it; only the grid does, and the grid reads a missing
// stamp as "not this agent's". So a pane can lose it, or never get it, and the
// worst outcome is a grid that is not applied. It is read in the same
// list-panes as the witness, so it is believed only on a pane whose record is
// valid.
//
// windowOptLayout is the window option holding the grid mode. Its value is a
// space-separated list of "agent-grid:<agent pane id>" tokens, one per agent in
// the window that asked for the grid, so the mode belongs to the window AND the
// agent: a second agent in the same window turning the grid on or off does not
// change the first agent's mode. The pane id in each token is a witness too: a
// value that leaked to a wider scope can still only switch on the grid for the
// agent it names.
const (
	paneOptAgent    = "@mcp_agent"
	windowOptLayout = "@mcp_layout"
	gridModeToken   = "agent-grid:"
)

// paneOptSession names the agent session a slot belongs to: the opaque mark of
// agentSession. It is what makes a slot this session's rather than merely
// this pane's, so a new agent in the same pane, or an agent started inside a
// helper pane, sees none of it. A record without it belongs to nobody.
//
// paneOptKind is the kind of slot the pane was opened as, "beside" or
// "window". It is written once, at creation, and never re-derived from where
// the pane is now, so a pane the user moves keeps its kind.
const (
	paneOptSession = "@mcp_session"
	paneOptKind    = "@mcp_kind"
)

// markOrder is the write order, expressed as DATA rather than as statement
// order, so "does the slot marker still go last?" is a question a test can ask
// instead of a property a reviewer has to notice. TestMarkWriteOrder asserts the
// whole slice — not its ends, which would pass with the middle swapped — and
// asserts that the single set-option in each walker is driven by this slice.
//
// tmux cannot set several options atomically, so every PREFIX of this sequence
// is a state a crashed or cancelled process can leave behind, and the order is
// chosen so that every prefix is safe:
//
//   - witness, or witness and owner: a pane no session claims. Nothing reads
//     it as anybody's slot, and the user closes it.
//   - up to the session and the kind: this session's unslotted pane. It
//     answers to no slot, close-pane({slot:"all"}) sweeps it, and reclaim may
//     take it when it is a beside pane.
//   - up to the agent stamp: the same, and still in nobody's grid until it
//     holds a slot.
//   - all six: a slot.
//
// The slot marker is last because it is the only mark that steers a later call
// into a pane. The reverse order would publish a slot marker on a pane of
// unknown ownership, and teardown keys off exactly that owner value to decide
// whether a pane may be killed or must merely be released.
//
// The open calls write everything up to the agent stamp before they return,
// and the claim writes the slot marker. Not every pane carries every mark: an
// isolated pane carries no session, kind or stamp (its namespace is the name
// of its tmux session; see namespacePrefix), and only a beside slot carries a
// stamp. A mark with no value is skipped, never written empty, so the marks a
// pane does carry are still written in this order.
var markOrder = []string{paneOptWitness, paneOptOwner, paneOptSession, paneOptKind, paneOptAgent, paneOptSlot}

// paneMarks is what one walk of markOrder writes. The witness is always the
// pane's own id; every other field is skipped when it is zero.
type paneMarks struct {
	owner   string
	session string
	kind    paneKind
	agent   string // the agent's bare pane id
	slot    int
}

// value is what a mark is set to on the pane with the given bare id, or "" for
// a mark this walk does not write.
func (m paneMarks) value(opt, paneID string) string {
	switch opt {
	case paneOptWitness:
		return paneID
	case paneOptOwner:
		return m.owner
	case paneOptSession:
		return m.session
	case paneOptKind:
		return string(m.kind)
	case paneOptAgent:
		return m.agent
	case paneOptSlot:
		if m.slot > 0 {
			return strconv.Itoa(m.slot)
		}
	}
	return ""
}

// tmuxClient wraps tmux CLI interactions.
//
// It holds no lock. Slot resolution is serialised by slots.slotMu, in
// helper_panes.go, where the rules it protects live — and this struct carried a
// second, never-locked mutex of the same name until this release. A dead lock
// with a live rationale beside it is worse than no lock: the next edit that
// needs serialising here would take it, compile, read exactly like the design
// document and protect nothing.
//
// It holds no shell type either. Running a command to completion is policy now
// (execInPane), written once for every backend, and the wrapper that needs the
// shell type is built there.
type tmuxClient struct{}

func newTmuxClient() *tmuxClient {
	return &tmuxClient{}
}

// parseTarget splits a target ID into its socket and bare ID.
// IDs prefixed with "headless:" are routed to the mcp-headless socket.
// All other IDs use the default tmux server (empty socket string).
func parseTarget(target string) (socket string, id string) {
	if strings.HasPrefix(target, headlessPrefix) {
		return headlessSocket, strings.TrimPrefix(target, headlessPrefix)
	}
	return "", target
}

// paneRef is a pane handle that is opaque to policy: hold it, pass it back,
// compare it. It is what the port speaks instead of a tmux id.
//
// It is a STRUCT rather than a defined string type, and the String method below
// is the whole reason. A defined string type stops an id reaching a response
// STRUCT and stops nothing else: %s and %v on a defined string type are silent,
// and every id leak this design has to prevent escapes through a path no
// response type covers — an image caption, a progress notification, a channel
// text line, an fmt.Errorf in policy code. Each of those is a format verb the
// type system is perfectly happy about.
//
// Wrapping the id in a struct with a redacting String makes that class of
// mistake visible instead of silent: a leak prints "<pane>" in the output a
// human or a test is reading, rather than "%73" in the model's context. It is
// defence in depth and not the primary control — the primary control is that
// only this file can turn a handle back into an id — but it is the only control
// that works on code nobody thought to check.
//
// The struct is comparable, so it still keys the registry map, and it costs
// nothing at runtime. It marshals to {} if a response type ever embeds one,
// which is the safe direction.
type paneRef struct{ id string }

// String is deliberately lossy. Anything that formats a paneRef is a bug, and
// this is what that bug looks like when it reaches a log, a test failure or a
// response body.
func (p paneRef) String() string { return "<pane>" }

// target is the real id, for this file's tmux invocations. It is the single
// accessor, so "who can turn a handle back into an id" is a question with one
// answer.
func (p paneRef) target() string { return p.id }

// newPaneRef is the only constructor, and it lives here beside target for the
// same reason.
func newPaneRef(id string) paneRef { return paneRef{id: id} }

// empty reports whether this is the zero handle — no pane, as opposed to a pane
// whose id we happen not to like.
func (p paneRef) empty() bool { return p.id == "" }

// socketArgs returns the global tmux flags that must precede a subcommand in
// order to target the given socket. An empty socket means the default server,
// which needs no flags.
//
// The "-f /dev/null" is what makes the headless server actually isolated. tmux
// reads a configuration file when a server first starts, so without this flag
// the very first command on the headless socket loads the user's ~/.tmux.conf —
// and a config using tmux-resurrect/tmux-continuum (or any run-shell that
// creates sessions) then restores the user's entire workspace *into* the
// supposedly isolated server. Passing the flag on every command is harmless,
// because a running server does not re-read its config, and it removes any
// question of which command happens to start the server.
//
// The flag must go here, in the global prefix, and nowhere else: tmux overloads
// -f by position. "tmux -f /dev/null new-session" names a config file, but
// "new-session -f /dev/null" would parse /dev/null as the new session's *client
// flags*, and "split-window -f" is a full-width split.

// paneSeq is the creation ordinal of a pane, extracted from its tmux id
// ("%12" → 12). Policy may only COMPARE it; this is the one place that parses.
//
// It exists because three rules in helper_panes.go are about age: keep the
// OLDEST pane when two servers race for a slot, consider reclaim candidates
// oldest-first, and break geometry ties deterministically. Every one of them
// used to parse "%12" itself, which is a tmux id in policy code.
//
// Sorting pane ids as strings is wrong in a way that only appears after a
// session has been running a while: "%10" sorts before "%9" lexically, so the
// "keep the lowest id" rules — which mean "keep the oldest pane", the one most
// likely to have the caller's process in it — would start preferring the newest
// pane once the window had passed ten panes. An unparseable id sorts last, so a
// pane we cannot rank can never win a tie-break by accident.
func paneSeq(paneID string) int {
	_, bare := parseTarget(paneID)
	n, err := strconv.Atoi(strings.TrimPrefix(bare, "%"))
	if err != nil {
		return math.MaxInt
	}
	return n
}

func socketArgs(socket string) []string {
	if socket == "" {
		return nil
	}
	return []string{"-L", socket, "-f", os.DevNull}
}

// run executes a tmux command and returns its combined output.
func (t *tmuxClient) run(ctx context.Context, args ...string) (string, error) {
	return t.runWithSocket(ctx, "", args...)
}

// runWithSocket executes a tmux command, routing it to the given socket.
// An empty socket uses the default tmux server.
func (t *tmuxClient) runWithSocket(ctx context.Context, socket string, args ...string) (string, error) {
	out, err := t.rawOutput(ctx, socket, args...)
	return strings.TrimRight(out, "\n"), err
}

// rawOutput is runWithSocket with the newlines at the end of the output kept.
func (t *tmuxClient) rawOutput(ctx context.Context, socket string, args ...string) (string, error) {
	full := append(socketArgs(socket), args...)
	cmd := exec.CommandContext(ctx, "tmux", full...)
	cmd.WaitDelay = outputDelay(ctx)
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		// The client ended well and wrote all it had; only the server is late
		// to let go of the output.
		err = nil
	}
	if err != nil {
		detail := ""
		if exitErr, ok := err.(*exec.ExitError); ok {
			detail = scrubIDs(strings.TrimSpace(string(exitErr.Stderr)))
		}
		if tmuxSaysGone(detail) {
			return "", goneError{error: multiplexerError(err, detail), noPane: tmuxSaysNoPane(detail)}
		}
		return "", multiplexerError(err, detail)
	}
	return string(out), nil
}

// multiplexerRefused opens every failed multiplexer call a caller can see.
const multiplexerRefused = "the terminal multiplexer refused the request"

// errMultiplexerMissing is a multiplexer binary that could not be started.
var errMultiplexerMissing = errors.New("the terminal multiplexer could not be started")

// multiplexerError turns a failed CLI call into an error that names neither
// the multiplexer nor its subcommands. Both adapters use it. The agent's tools
// are the same under every backend, so an error that said "tmux split-window"
// or "herdr pane split" would tell it which one it runs under — and the
// subcommand is no use to it anyway. The multiplexer's own explanation, with
// ids already scrubbed, is kept: that is the part that says what went wrong.
//
// A binary that cannot be started is reported as such without its path, which
// would name it.
func multiplexerError(err error, detail string) error {
	var execErr *exec.Error
	var pathErr *fs.PathError
	if errors.As(err, &execErr) || errors.As(err, &pathErr) {
		return errMultiplexerMissing
	}
	if detail == "" {
		return fmt.Errorf("%s: %w", multiplexerRefused, err)
	}
	return fmt.Errorf("%s: %w: %s", multiplexerRefused, err, detail)
}

// errTmuxGone marks a tmux error that says the pane, or the whole server it
// lived on, no longer exists. errors.Is finds it on such an error; the error's
// text is unchanged.
var errTmuxGone = errors.New("the pane or its server no longer exists")

// goneError is a tmux error that also carries errTmuxGone. noPane is set when a
// server answered that it has no such pane.
type goneError struct {
	error
	noPane bool
}

func (g goneError) Unwrap() []error { return []error{g.error, errTmuxGone} }

// tmuxGonePrefixes are the lines tmux prints when a pane, or the server it was
// on, does not exist: a socket with no server, a server that went away
// mid-command, and a pane id that names nothing ("can't find pane", which tmux
// says only of a pane target that resolves to no pane). Each is matched at the
// start of a line, so a message that merely quotes one elsewhere does not
// count.
var tmuxGonePrefixes = []string{
	"no server running on ",
	"server exited unexpectedly",
	"lost server",
	tmuxNoPane,
}

// tmuxNoPane is the answer of a tmux server that has no such pane.
const tmuxNoPane = "can't find pane"

// tmuxSaysNoPane reports whether a line of tmux's stderr is that answer. A line
// that holds the words further on, in the path of a socket, is not.
func tmuxSaysNoPane(detail string) bool {
	return slices.ContainsFunc(strings.Split(detail, "\n"), func(line string) bool {
		return strings.HasPrefix(strings.TrimSpace(line), tmuxNoPane)
	})
}

// tmuxConnectGoneReasons are the reasons, in tmux's own words, for which a
// failed connection means there is no server: its socket is gone, or nothing
// listens on it. Any other reason — Permission denied above all — says the
// server may well be alive and only out of reach for now.
var tmuxConnectGoneReasons = []string{
	"(No such file or directory)",
	"(Connection refused)",
}

// tmuxSaysGone reports whether tmux's stderr says the pane or its server no
// longer exists. Anything else — a transient failure, a bad argument, a socket
// this process may not reach — does not, and callers that poll keep polling.
func tmuxSaysGone(detail string) bool {
	for _, line := range strings.Split(detail, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "error connecting to ") {
			for _, reason := range tmuxConnectGoneReasons {
				if strings.HasSuffix(line, " "+reason) {
					return true
				}
			}
			continue
		}
		for _, prefix := range tmuxGonePrefixes {
			if strings.HasPrefix(line, prefix) {
				return true
			}
		}
	}
	return false
}

// idInText matches a multiplexer id embedded anywhere in a sentence: %3 for a
// pane, @2 for a window, $1 for a session. The leading group keeps it from
// firing inside an identifier or a path (mcp_pane%3 is not an id we wrote), and
// it is deliberately UNANCHORED, because every leak this scrub exists for is an
// id in the middle of a sentence rather than a whole value.
var idInText = regexp.MustCompile(`(^|[^A-Za-z0-9_])[%@$][0-9]+`)

// scrubIDs removes multiplexer ids from text that is about to become an error a
// caller can see. It is applied in runWithSocket, the single place tmux's own
// stderr enters this process, so every wrapped tmux error in the package flows
// through it.
//
// It is not cosmetic. tmux says "can't find pane %3", and that sentence reaches
// the model through closedPane.Detail and every NewToolResultErrorFromErr in
// the package — a path no response type covers and no schema check can see. The
// VALUE is replaced rather than the message dropped, because the rest of the
// sentence is the only diagnostic the caller gets: "can't find pane <pane>"
// still says what went wrong.
func scrubIDs(s string) string {
	return idInText.ReplaceAllString(s, "${1}<pane>")
}

// ListPanes returns panes in the given window with extended info.
func (t *tmuxClient) ListPanes(ctx context.Context, windowID string) ([]Pane, error) {
	socket, bareID := parseTarget(windowID)
	out, err := t.runWithSocket(ctx, socket, "list-panes",
		"-t", bareID,
		"-F", "#{pane_id}\t#{pane_title}\t#{pane_active}\t#{pane_width}\t#{pane_height}\t#{pane_current_command}\t#{pane_current_path}\t#{pane_left}\t#{pane_top}")
	if err != nil {
		return nil, err
	}
	if out == "" {
		return []Pane{}, nil
	}

	prefix := ""
	if socket != "" {
		prefix = headlessPrefix
	}
	var panes []Pane
	for _, line := range strings.Split(out, "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) != 9 {
			continue
		}
		width, _ := strconv.Atoi(parts[3])
		height, _ := strconv.Atoi(parts[4])
		left, _ := strconv.Atoi(parts[7])
		top, _ := strconv.Atoi(parts[8])
		panes = append(panes, Pane{
			ID:             prefix + parts[0],
			Title:          parts[1],
			Active:         parts[2] == "1",
			Width:          width,
			Height:         height,
			Left:           left,
			Top:            top,
			CurrentCommand: parts[5],
			CurrentPath:    parts[6],
		})
	}
	return panes, nil
}

// CapturePane returns the terminal content of a pane.
// lines <= 0 uses the pane's default history size.
// colors controls whether ANSI escape sequences are preserved.
func (t *tmuxClient) CapturePane(ctx context.Context, paneID string, lines int, colors bool) (string, error) {
	socket, bareID := parseTarget(paneID)
	if lines > 0 {
		return t.captureLastLines(ctx, socket, bareID, lines, colors)
	}
	args := []string{"capture-pane", "-t", bareID, "-p"}
	if colors {
		args = append(args, "-e")
	}
	return t.runWithSocket(ctx, socket, args...)
}

// captureLastLines is the last n lines of the pane's text, wrapped rows
// joined (-J) and blank rows at the bottom dropped. A read covers the whole
// visible screen and rows of history above it, so the rows asked of lastLines
// are taken as history rows, which only reads more.
func (t *tmuxClient) captureLastLines(ctx context.Context, socket, bareID string, n int, colors bool) (string, error) {
	out, err := t.runWithSocket(ctx, socket, "display-message", "-p", "-t", bareID, "#{history_size}")
	if err != nil {
		return "", err
	}
	history, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return "", fmt.Errorf("%s: unreadable history size", multiplexerRefused)
	}
	return lastLines(n, func(rows int) (string, bool, error) {
		args := []string{"capture-pane", "-t", bareID, "-p", "-J", "-S", strconv.Itoa(-rows)}
		if colors {
			args = append(args, "-e")
		}
		text, err := t.runWithSocket(ctx, socket, args...)
		return text, rows >= history, err
	})
}

// BottomLines is the pane's last bottomRowLimit rows, ending at the cursor
// row, joined into lines. Rows below the cursor are left out: they are blank,
// or a full-screen program's, and a shell's output ends at the cursor.
func (t *tmuxClient) BottomLines(ctx context.Context, paneID string) (bottomRead, error) {
	socket, bareID := parseTarget(paneID)
	place := []string{"display-message", "-p", "-t", bareID, "#{cursor_y} #{history_size}"}
	out, err := t.runWithSocket(ctx, socket, place...)
	if err != nil {
		return bottomRead{}, err
	}
	var y, history int
	if _, err := fmt.Sscanf(strings.TrimSpace(out), "%d %d", &y, &history); err != nil {
		return bottomRead{}, fmt.Errorf("%s: unreadable cursor position", multiplexerRefused)
	}
	// The cursor's row is read by itself too, since -J joins a blank row to a
	// wrapped one above it. The cursor's place comes last: when it is another one
	// than before, the row read may not be the cursor's.
	row := strconv.Itoa(y)
	args := []string{"capture-pane", "-t", bareID, "-p", "-J", "-S", strconv.Itoa(y - (bottomRowLimit - 1)), "-E", row,
		";", "capture-pane", "-t", bareID, "-p", "-S", row, "-E", row, ";"}
	text, err := t.rawOutput(ctx, socket, append(args, place...)...)
	if err != nil {
		return bottomRead{}, err
	}
	text, now := cutLastLine(text)
	text, cursorRow := cutLastLine(text)
	return bottomRead{
		Lines:       paneLines(text),
		Rows:        min(history+y+1, bottomRowLimit),
		CursorBlank: now != out || strings.TrimSpace(cursorRow) == "",
	}, nil
}

// cutLastLine cuts the last line off text in which every line ends with a
// newline.
func cutLastLine(text string) (rest, last string) {
	text = strings.TrimSuffix(text, "\n")
	i := strings.LastIndex(text, "\n") + 1
	return text[:i], text[i:]
}

// markPaneOwned records that we created a pane, so that reuse and teardown can
// tell our panes from the user's. tmux itself stores no creator.
//
// The -p flag is what scopes an option to a single pane; paneOptWitness is the
// backstop for ever omitting it. See the constant's doc comment — without the
// witness, one session-scoped write would make every pane in the user's session
// look agent-owned.
//
// paneID must be a bare tmux ID (no "headless:" prefix), because it is compared
// against #{pane_id}, which tmux always reports bare.
func (t *tmuxClient) markPaneOwned(ctx context.Context, socket, paneID string) error {
	return t.markPaneOwnedAs(ctx, socket, paneID, paneMarks{owner: ownerAgent})
}

// markPaneOwnedAs writes a pane's registry marks. It is the ONE walker of
// markOrder: the open calls and the port's Claim both write through it.
//
// The order is not restated here: it is markOrder, as data, with the whole
// argument for it written on the variable. What matters at this call site is
// that the loop is the only way an option gets written, so a future edit that
// adds a mark has to add it to the slice — where the prefix argument is —
// rather than as another statement nobody re-derives the safety of.
//
// It returns on the FIRST failure, so a cancelled context or one transient tmux
// error leaves a prefix of markOrder on the pane. A caller whose write fails
// treats the pane as not claimed; see OpenBeside and resolveHelperLocked.
//
// A zero field writes nothing rather than clearing the mark. A pane being
// claimed for the first time has nothing to clear, and an unconditional unset
// would put extra tmux calls on every pane creation for no gain;
// setPaneSlot(id, 0) is the explicit way to remove a slot marker.
//
// paneID must be a bare tmux ID (no "headless:" prefix). This differs from
// setPaneSlot, clearPaneRegistration and setPaneTitle, which take the prefixed
// ID and call parseTarget themselves — the split exists because this function's
// callers are mid-creation and already hold both halves, while the others are
// handed an ID from a response. It is a latent trap (a prefixed ID here would be
// written as a witness that can never equal #{pane_id}, producing a pane that is
// permanently invisible to the registry), which is why it is restated on all
// five functions rather than assumed.
func (t *tmuxClient) markPaneOwnedAs(ctx context.Context, socket, paneID string, m paneMarks) error {
	for _, opt := range markOrder {
		value := m.value(opt, paneID)
		if value == "" {
			continue
		}
		if _, err := t.runWithSocket(ctx, socket,
			"set-option", "-p", "-t", paneID, opt, value); err != nil {
			return err
		}
	}
	return nil
}

// setPaneSlot sets or (slot <= 0) unsets the slot marker on an already-owned
// pane. It is the healing half of slot resolution — clearing the marker from the
// losers of a duplicate-slot race, and from a pane being released — and so it
// deliberately does not touch the witness or the owner: the pane stays ours, it
// just stops answering to a slot.
//
// set-option -p -u is idempotent (rc=0 even when the option was never set,
// verified on tmux 3.7b), which is what lets callers clear a marker without
// first reading whether there is one.
//
// paneID is the prefixed ID as responses report it; parseTarget routes it.
func (t *tmuxClient) setPaneSlot(ctx context.Context, paneID string, slot int) error {
	socket, bareID := parseTarget(paneID)
	if slot <= 0 {
		_, err := t.runWithSocket(ctx, socket,
			"set-option", "-p", "-u", "-t", bareID, paneOptSlot)
		return err
	}
	_, err := t.runWithSocket(ctx, socket,
		"set-option", "-p", "-t", bareID, paneOptSlot, strconv.Itoa(slot))
	return err
}

// clearPaneRegistration removes every marker, walking markOrder in REVERSE for
// the same reason markPaneOwnedAs walks it forwards: every prefix of the
// teardown leaves the pane less claimed than before, never more. Stopping
// halfway can only ever produce a pane we have given up on, never one we still
// steer.
//
// Deriving the order from the same slice rather than restating it is what makes
// that guarantee survive a fourth mark: reversing a hand-written list is a step
// a future edit can forget, and the forgetting looks like nothing.
//
// It is used when releasing an acquired pane. Clearing every mark, rather than
// only the slot, is the truthful state: we no longer own the pane. Leaving
// @mcp_owner=acquired behind would keep the pane looking like ours to every
// later read of the registry, while to the user it is an ordinary shell.
//
// paneID is the prefixed ID as responses report it; parseTarget routes it.
func (t *tmuxClient) clearPaneRegistration(ctx context.Context, paneID string) error {
	socket, bareID := parseTarget(paneID)
	for i := len(markOrder) - 1; i >= 0; i-- {
		if _, err := t.runWithSocket(ctx, socket,
			"set-option", "-p", "-u", "-t", bareID, markOrder[i]); err != nil {
			return err
		}
	}
	return nil
}

// setPaneTitle labels a helper pane so the user can see which panes are the
// agent's ("agent", "agent:2", …).
//
// select-pane -T sets the title and returns without selecting: verified on tmux
// 3.7b, where the active pane was unchanged after titling an inactive one. That
// check matters as much as the -d flag on split-window above — stealing focus in
// order to write a label would move the user's cursor out of whatever they were
// typing, which is the precise interruption -d exists to prevent, and it would
// arrive from a purely cosmetic operation.
//
// paneID is the prefixed ID as responses report it; parseTarget routes it.
func (t *tmuxClient) setPaneTitle(ctx context.Context, paneID, title string) error {
	socket, bareID := parseTarget(paneID)
	_, err := t.runWithSocket(ctx, socket, "select-pane", "-t", bareID, "-T",
		tmuxLiteral(tmuxVerbSelectPaneTitle, title))
	return err
}

// tmuxVerb names a tmux command a title is handed to, because whether tmux
// expands the title as a format is a property of the command.
type tmuxVerb int

const (
	tmuxVerbNewWindow       tmuxVerb = iota // new-window -n
	tmuxVerbRenameWindow                    // rename-window
	tmuxVerbSelectPaneTitle                 // select-pane -T
)

// tmuxLiteral is the only way a title reaches tmux. new-window -n,
// rename-window and select-pane -T all expand their argument as a format, so
// a title holding #{pane_id} would show an id and one holding #(…) would run
// a shell command. Each # is doubled, which a format expands back to one, so
// the title is shown exactly as written. TestTitleIsLiteral pins all three.
func tmuxLiteral(verb tmuxVerb, title string) string {
	switch verb {
	case tmuxVerbNewWindow, tmuxVerbRenameWindow, tmuxVerbSelectPaneTitle:
		return strings.ReplaceAll(title, "#", "##")
	}
	return title
}

// SplitPane splits the given pane. direction is "horizontal" or "vertical".
// size is a percentage (0 means use tmux default of 50%).
// Returns a CreatedPane with the new pane ID and its parent window ID.
func (t *tmuxClient) SplitPane(ctx context.Context, paneID, direction string, size int) (*CreatedPane, error) {
	length := ""
	if size > 0 {
		// "-l N%" and not "-p N". They mean the same thing, but -p is the
		// deprecated spelling and modern tmux has dropped it: on tmux 3.4
		// (Ubuntu 24.04, and so CI) "split-window -p 50" fails with "size
		// missing", because the flag no longer takes a value and 50 is then
		// parsed as the shell command to run. -l accepts a percentage suffix
		// and has done since tmux 3.1, so it is the spelling that works on both.
		//
		// This was survivable while size was an argument callers rarely passed —
		// split-pane defaults it to 0, which appends neither flag. It stopped
		// being survivable when helper placement started requesting 50% for
		// every slot, which put the deprecated flag on the default path of every
		// resolution. Local tmux was new enough to accept it and CI was not,
		// which is exactly the split a version-sensitive flag produces.
		length = strconv.Itoa(size) + "%"
	}
	cp, err := t.splitPaneLength(ctx, paneID, direction, length, false)
	if err != nil {
		return nil, err
	}
	// The mark's error is deliberately dropped: a split that worked must not be
	// reported as a failure because its registry markers did not stick. The pane
	// is real and usable either way; what it loses is its record, so nothing
	// reuses it and close-pane refuses to touch it — a pane the user has to
	// close by hand, which is a smaller harm than no pane at all. It is not
	// logged either: this server speaks JSON-RPC on stdout and shares the host
	// agent's stderr, where a stray line is noise in someone else's log.
	socket, _ := parseTarget(paneID)
	_, bare := parseTarget(cp.PaneID)
	_ = t.markPaneOwned(ctx, socket, bare)
	return cp, nil
}

// splitPaneLength is SplitPane with the -l value given verbatim: "N%" for a
// share of the anchor, "N" for a size in cells, "" for tmux's default.
//
// spawn makes the split one of this server's panes, created by spawnPane.
func (t *tmuxClient) splitPaneLength(ctx context.Context, paneID, direction, length string, spawn bool) (*CreatedPane, error) {
	socket, bareID := parseTarget(paneID)
	// -d leaves the source pane active. Without it every split moves the user's
	// cursor into the pane the agent just made, interrupting whatever they were
	// typing — including, typically, their conversation with the agent.
	args := []string{"split-window", "-d", "-t", bareID, "-P", "-F", "#{pane_id}\t#{window_id}"}
	if direction == "horizontal" {
		args = append(args, "-h")
	}
	if length != "" {
		args = append(args, "-l", length)
	}
	var out string
	var err error
	if spawn {
		out, err = t.spawnPane(ctx, socket, bareID, args)
	} else {
		out, err = t.runWithSocket(ctx, socket, args...)
	}
	if err != nil {
		return nil, err
	}
	parts := strings.Split(out, "\t")
	if len(parts) != 2 {
		// Scrubbed, because this is tmux's STDOUT and the scrub in runWithSocket
		// only reaches its stderr. The value being quoted here is the output of
		// -F "#{pane_id}\t#{window_id}", so it is a pane id and a window id by
		// construction, and this error travels to the model verbatim: OpenBeside
		// → resolveHelperLocked → "could not open a pane for slot %d". It needs
		// tmux to violate its own format to fire at all, which is exactly why it
		// would never have been noticed leaking.
		return nil, fmt.Errorf("unexpected multiplexer output: %q", scrubIDs(out))
	}
	// No mark is written here. Each caller writes the ones it needs: SplitPane
	// the owner, OpenBeside everything a beside slot carries before its claim.

	prefix := ""
	if socket != "" {
		prefix = headlessPrefix
	}
	return &CreatedPane{
		PaneID:   prefix + parts[0],
		WindowID: prefix + parts[1],
	}, nil
}

// ---- Panes this server spawns ----

// spawnPane runs create, a command that makes a pane, beside the pane anchor:
// with the environment of spawnEnv as -e flags, and with the session's
// history-limit raised to spawnHistoryLimit while the pane is made.
//
// The raise reaches the new pane only on a tmux that reads history-limit
// when a pane is created. tmux 3.8 does not: there a pane follows its
// session's history-limit for as long as it lives, so once the session's
// value is put back, a pane in the user's session keeps that session's limit.
// The isolated server is this server's own, and its global history-limit is
// spawnHistoryLimit, so its panes keep that many rows on every version.
//
// The raise, the pane and the restore run as ONE command list: tmux runs a
// list without another client's commands between its parts, so no other pane
// is created under the raised value. A list stops at a command that fails, so
// the value is put back again when the list fails.
func (t *tmuxClient) spawnPane(ctx context.Context, socket, anchor string, create []string) (string, error) {
	session, err := t.runWithSocket(ctx, socket, "display-message", "-p", "-t", anchor, "#{session_id}")
	if err != nil {
		return "", err
	}
	session = strings.TrimSpace(session)
	create = append(create, envFlags(spawnEnv(ctx, t.launchFacts(ctx, socket, session)))...)
	prev, err := t.runWithSocket(ctx, socket, "show-options", "-t", session, "-v", "history-limit")
	if err != nil {
		// The session's own value is unknown, so it is left alone.
		return t.runWithSocket(ctx, socket, create...)
	}
	restore := []string{"set-option", "-u", "-t", session, "history-limit"}
	if prev = strings.TrimSpace(prev); prev != "" {
		restore = []string{"set-option", "-t", session, "history-limit", prev}
	}
	list := []string{"set-option", "-t", session, "history-limit", strconv.Itoa(spawnHistoryLimit), ";"}
	list = append(append(append(list, create...), ";"), restore...)
	out, err := t.runWithSocket(ctx, socket, list...)
	if err != nil {
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), partialMarkUndoTimeout)
		defer cancel()
		_, _ = t.runWithSocket(restoreCtx, socket, restore...)
	}
	return out, err
}

// envFlags turns KEY=VALUE pairs into tmux -e flags.
func envFlags(env []string) []string {
	flags := make([]string, 0, 2*len(env))
	for _, kv := range env {
		flags = append(flags, "-e", kv)
	}
	return flags
}

// runShellCheck runs a shell to check a command without running it, with only
// PATH and HOME in its environment. It lives here, with the multiplexer calls,
// because the files that may start a process are kept to these few.
func runShellCheck(ctx context.Context, shell string, args ...string) error {
	cmd := exec.CommandContext(ctx, shell, args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	return cmd.Run()
}

// historyToolsPresent reports whether the programs a shell history is read
// with are on PATH: atuin, which writes the history, and sqlite3, which reads
// its database.
func historyToolsPresent() bool {
	for _, name := range []string{"atuin", "sqlite3"} {
		if _, err := exec.LookPath(name); err != nil {
			return false
		}
	}
	return true
}

// queryHistoryDB runs one query against the history database at db and
// returns its rows as sqlite3's JSON: an array of objects, or nothing for no
// rows. A database the shell is writing to is waited on for up to a second.
//
// The database is always opened read-only. A database in WAL mode whose -wal
// and -shm files are gone, as they are after the last writer closed it, cannot
// be opened read-only as it is, because opening it would create them; it is
// then opened as immutable, which takes no locks and reads the main file,
// which holds every committed row at that moment. A writer that starts in
// between makes the read stale or fail, and the caller reads again.
//
// It lives here, with the multiplexer calls, because the files that may start
// a process are kept to these few.
func queryHistoryDB(ctx context.Context, db, query string) ([]byte, error) {
	run := func(target string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "sqlite3", "-readonly", "-json", "-cmd", ".timeout 1000", target, query)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
		return cmd.Output()
	}
	immutable := "file:" + strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(db) + "?immutable=1"
	_, walErr := os.Stat(db + "-wal")
	_, shmErr := os.Stat(db + "-shm")
	if walErr != nil || shmErr != nil {
		return run(immutable)
	}
	out, err := run(db)
	var exitErr *exec.ExitError
	if err != nil && errors.As(err, &exitErr) && strings.Contains(string(exitErr.Stderr), "unable to open database file") {
		return run(immutable)
	}
	return out, err
}

// tmuxBinPath is tmux's absolute path, the program the prompt hook runs for
// its snapshot; "" when it cannot be found.
func tmuxBinPath() string {
	p, err := exec.LookPath("tmux")
	if err != nil {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	return abs
}

// launchFacts reads what the server on socket will run in a new pane of
// session: its default-shell, whether a default-command runs instead, and the
// variables the pane would inherit, from the session's environment and then
// the global one. With no server running yet, the server that starts takes
// this process's environment, so that is what is read.
func (t *tmuxClient) launchFacts(ctx context.Context, socket, session string) launchFacts {
	f := launchFacts{mux: "tmux", muxBin: tmuxBinPath()}
	shell, err := t.runWithSocket(ctx, socket, "show-options", "-gv", "default-shell")
	if err != nil {
		f.shellPath, f.original = os.Getenv("SHELL"), os.LookupEnv
		return f
	}
	f.shellPath = strings.TrimSpace(shell)
	if cmd, err := t.runWithSocket(ctx, socket, "show-options", "-gv", "default-command"); err != nil ||
		strings.TrimSpace(cmd) != "" {
		f.wrapped = true
	}
	f.original = func(name string) (string, bool) {
		scopes := [][]string{{"-g"}}
		if session != "" {
			scopes = [][]string{{"-t", session}, {"-g"}}
		}
		for _, scope := range scopes {
			args := append(append([]string{"show-environment"}, scope...), name)
			out, err := t.runWithSocket(ctx, socket, args...)
			if err != nil {
				continue
			}
			out = strings.TrimSpace(out)
			if strings.HasPrefix(out, "-") {
				return "", false
			}
			if v, ok := strings.CutPrefix(out, name+"="); ok {
				return v, true
			}
		}
		return "", false
	}
	return f
}

// SendKeys sends keystrokes to a pane.
// When literal is true, -l flag is used so tmux treats input as literal text
// rather than interpreting key names like "Enter" or "C-c".
// When enter is true, a real Enter keystroke is appended after the keys.
func (t *tmuxClient) SendKeys(ctx context.Context, paneID, keys string, literal, enter bool) error {
	socket, bareID := parseTarget(paneID)
	args := []string{"send-keys", "-t", bareID}
	if literal {
		args = append(args, "-l")
	}
	args = append(args, keys)
	if _, err := t.runWithSocket(ctx, socket, args...); err != nil {
		return err
	}
	if enter {
		// Send Enter as a separate call so that the -l flag (if set above)
		// does not cause "Enter" to be treated as the five literal characters
		// E-n-t-e-r. This second call intentionally omits -l so tmux
		// interprets "Enter" as the Return key.
		if _, err := t.runWithSocket(ctx, socket, "send-keys", "-t", bareID, "Enter"); err != nil {
			return err
		}
	}
	return nil
}

// KillPane kills a tmux pane.
func (t *tmuxClient) KillPane(ctx context.Context, paneID string) error {
	socket, bareID := parseTarget(paneID)
	_, err := t.runWithSocket(ctx, socket, "kill-pane", "-t", bareID)
	return err
}

// Bell reports the multiplexer's CURRENT bell indication for the pane's window.
//
// It is NOT read-and-clear, and the name is the trap: tmux does not clear
// #{window_bell_flag} when a client reads it, and neither does this. The bell
// trigger fires on every poll until something else clears the flag, which is
// what the code has always done — the contract is written down here so the next
// reader does not infer a consume from the verb.
//
// A tmux failure is reported as an error and never as "no bell": the trigger
// that owns the decision is the one place that knows a failed read must not be
// mistaken for a quiet pane.
func (t *tmuxClient) Bell(ctx context.Context, paneID string) (bool, error) {
	socket, bareID := parseTarget(paneID)
	out, err := t.runWithSocket(ctx, socket, "display-message", "-p", "-t", bareID,
		"#{window_bell_flag}")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "1", nil
}

// DisplayMessage shows a transient message in the tmux status bar.
// durationMs controls how long (in milliseconds) the message is shown.
func (t *tmuxClient) DisplayMessage(ctx context.Context, message string, durationMs int) error {
	_, err := t.run(ctx, "display-message", "-d", strconv.Itoa(durationMs), message)
	return err
}

// screen is one visual snapshot of a pane: what it is showing, and how big it
// is. It exists so the two tmux commands behind a screenshot stay on this side
// of the file boundary.
type screen struct {
	ANSI       string
	Cols, Rows int
}

// Screen takes the snapshot the screenshot renderer works from.
//
// It is BEST-EFFORT and explicitly NOT atomic: two tmux commands behind one
// method are still two commands, and a pane resized between them yields a
// capture measured against the wrong geometry. Saying so here is cheaper than
// implying an atomicity the tmux CLI cannot give.
//
// The failure behaviour is the renderer's, moved verbatim rather than
// redesigned: a dimension failure falls back to 80x24, because a screenshot at
// the wrong size beats no screenshot; a capture failure is fatal, because there
// is nothing left to draw. Keeping both here is what lets "-N" (preserve
// trailing whitespace, without which the layout collapses) stay a detail of this
// file instead of becoming a boolean flag every caller has to know about.
func (t *tmuxClient) Screen(ctx context.Context, paneID string) (screen, error) {
	cols, rows, err := t.GetPaneDimensions(ctx, paneID)
	if err != nil {
		cols, rows = 80, 24
	}
	ansi, err := t.CapturePaneRaw(ctx, paneID)
	if err != nil {
		return screen{}, err
	}
	return screen{ANSI: ansi, Cols: cols, Rows: rows}, nil
}

// CapturePaneRaw captures pane content with ANSI escape codes and preserved
// trailing whitespace. Unlike CapturePane, it always uses -e -p -N flags:
// -e preserves color/style escape codes, -p prints to stdout, -N preserves
// trailing spaces. This is intended for visual reproduction (screenshots)
// where whitespace layout matters.
func (t *tmuxClient) CapturePaneRaw(ctx context.Context, paneID string) (string, error) {
	socket, bareID := parseTarget(paneID)
	args := []string{"capture-pane", "-t", bareID, "-e", "-p", "-N"}
	return t.runWithSocket(ctx, socket, args...)
}

// cursorRow is the row of the pane's cursor, from the top of the visible
// screen.
func (t *tmuxClient) cursorRow(ctx context.Context, paneID string) (int, error) {
	socket, bareID := parseTarget(paneID)
	out, err := t.runWithSocket(ctx, socket, "display-message", "-p", "-t", bareID, "#{cursor_y}")
	if err != nil {
		return 0, err
	}
	row, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("unexpected cursor row %q", scrubIDs(out))
	}
	return row, nil
}

// GetPaneDimensions queries a pane's current width and height.
func (t *tmuxClient) GetPaneDimensions(ctx context.Context, paneID string) (cols, rows int, err error) {
	socket, bareID := parseTarget(paneID)
	out, err := t.runWithSocket(ctx, socket, "display-message",
		"-t", bareID, "-p", "#{pane_width}\t#{pane_height}")
	if err != nil {
		return 0, 0, err
	}
	parts := strings.Split(strings.TrimSpace(out), "\t")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("unexpected display-message output: %q", out)
	}
	cols, err = strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("parse pane width %q: %w", parts[0], err)
	}
	rows, err = strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, fmt.Errorf("parse pane height %q: %w", parts[1], err)
	}
	return cols, rows, nil
}

// paneRecord is one pane's registry entry, as read back from its tmux options.
// A zero Slot means "no slot marker"; slots start at 1.
type paneRecord struct {
	Ref   paneRef // the handle; the id inside it never leaves this file
	Owner string  // ownerAgent or ownerAcquired; never empty in a valid record
	Slot  int     // 0 when the pane carries no slot marker
	Dead  bool    // #{pane_dead}: the pane exists but its process has exited
	Seq   int     // creation ordinal — see paneSeq. Policy compares, never parses.

	// Agent is the agent pane this helper was opened for, or empty when the pane
	// carries no stamp. Only the agent grid reads it. See paneOptAgent.
	Agent paneRef

	// Session is the agent session the slot belongs to, as its opaque mark, or
	// empty when the pane carries none. See paneOptSession.
	Session string

	// Kind is the kind of slot the pane was opened as, or empty when the pane
	// carries no kind mark. See paneOptKind.
	Kind paneKind
}

// paneKind is the kind of slot a pane was opened as. It is stored when the pane
// is opened and never derived from where the pane is now.
type paneKind string

const (
	paneBeside   paneKind = "beside"   // split beside the agent, in the agent's window
	paneWindow   paneKind = "window"   // a window (herdr: a tab) of its own
	paneIsolated paneKind = "isolated" // in this server's namespace, in no window
	paneBorrowed paneKind = "borrowed" // a pane of the user's, lent as a slot; never closed by us
)

// ownedKind reports whether a kind mark names a kind of visible slot this
// binary implements. A record with any other value is a later version's, and
// is left alone for the reason parseRegistryLine gives for an unknown owner.
func ownedKind(k paneKind) bool { return k == paneBeside || k == paneWindow || k == paneBorrowed }

// sessionOwner reports whether an owner value can belong to an agent session:
// a pane the session opened, or one the user lent it.
func sessionOwner(owner string) bool { return owner == ownerAgent || owner == ownerBorrowed }

// registryFormat is the tmux format string every registry reader uses. Keeping
// it in one place is what makes the witness impossible to drop from one of
// them: there is a single expression naming every option variable, and it
// always names paneOptWitness alongside the others.
//
// New fields go at the end, so every field before them keeps the place it has
// always had.
func registryFormat() string {
	return fmt.Sprintf("#{pane_id}\t#{%s}\t#{%s}\t#{%s}\t#{pane_dead}\t#{%s}\t#{%s}\t#{%s}",
		paneOptWitness, paneOptOwner, paneOptSlot, paneOptAgent, paneOptSession, paneOptKind)
}

// registryFields is how many tab-separated fields registryFormat produces.
const registryFields = 8

// parseRegistryLine turns one line of registryFormat output into a record.
// ok is false when the line is malformed or when the pane carries no valid
// registry record. prefix is "headless:" for panes on the headless socket.
//
// The witness test lives here rather than in each caller for the reason given
// on paneOptWitness: a record is only a record when the pane says so about
// itself, in the same read.
//
// An unrecognised owner is treated as "not ours" rather than as an error. A
// later version may add owner kinds, and an old binary must never reclaim, reuse
// or kill a pane whose ownership semantics it does not implement — forward
// compatibility here means doing nothing, not guessing.
func parseRegistryLine(line, prefix string) (paneRecord, bool) {
	// SplitN with the exact field count, not Split: an option that is unset
	// renders as an empty field, so a valid line can have empty middles and
	// must still parse. runWithSocket trims only "\n", never tabs, so the
	// field count is stable.
	parts := strings.SplitN(line, "\t", registryFields)
	if len(parts) != registryFields {
		return paneRecord{}, false
	}
	paneID, witness, owner, slotField, dead, agent := parts[0], parts[1], parts[2], parts[3], parts[4], parts[5]
	session, kind := strings.TrimSpace(parts[6]), paneKind(strings.TrimSpace(parts[7]))
	if paneID == "" || witness != paneID {
		return paneRecord{}, false
	}
	if owner != ownerAgent && owner != ownerAcquired && owner != ownerBorrowed {
		return paneRecord{}, false
	}
	// A garbage or negative slot marker degrades to "unslotted agent pane"
	// rather than failing the read. Atoi's error is deliberately dropped: one
	// unparseable option value must not take down every resolution in the
	// window, and an owned pane with no usable slot is still a legitimate,
	// safely handled state.
	slot, _ := strconv.Atoi(strings.TrimSpace(slotField))
	if slot < 0 {
		slot = 0
	}
	rec := paneRecord{
		Ref:     newPaneRef(prefix + paneID),
		Owner:   owner,
		Slot:    slot,
		Dead:    dead == "1",
		Seq:     paneSeq(paneID),
		Session: session,
		Kind:    kind,
	}
	// The stamp names a pane on the same server as the pane carrying it, and a
	// value that is not a pane id is no stamp at all.
	if agent = strings.TrimSpace(agent); strings.HasPrefix(agent, "%") {
		rec.Agent = newPaneRef(prefix + agent)
	}
	return rec, true
}

// paneRegistryAround returns every pane in the window CONTAINING the given
// target that carries a valid registry record. One tmux call, eight format
// variables.
//
// The target is a pane, not a window, and that is what lets a window id stay out
// of the port: "list-panes -t %5" enumerates %5's whole window, exactly as
// "list-panes -t @1" does (verified on tmux 3.7c). The scope is unchanged and
// still deliberate — helper panes belong beside the agent, in the window the
// user is looking at, and a resolution that could reach into their other windows
// could hand back a pane they are not watching, which from the agent's side is
// indistinguishable from a pane it made.
//
// A record counts only when the witness equals the pane's own ID and the owner
// is a value this binary recognises — see parseRegistryLine.
//
// Dead is carried because a pane whose process has exited still appears in
// list-panes when the user has remain-on-exit set. Such a pane accepts
// send-keys and silently swallows every keystroke, which is the worst possible
// failure for a helper pane: no error, no output, no clue.
func (t *tmuxClient) paneRegistryAround(ctx context.Context, target string) (map[paneRef]paneRecord, error) {
	socket, bareID := parseTarget(target)
	out, err := t.runWithSocket(ctx, socket, "list-panes", "-t", bareID, "-F", registryFormat())
	if err != nil {
		return nil, err
	}
	prefix := ""
	if socket != "" {
		prefix = headlessPrefix
	}
	reg := make(map[paneRef]paneRecord)
	for _, line := range strings.Split(out, "\n") {
		rec, ok := parseRegistryLine(line, prefix)
		if !ok {
			continue
		}
		reg[rec.Ref] = rec
	}
	return reg, nil
}

// ---- The isolated namespace ----

// Isolated panes are namespaced by the NAME of the session they live in, not by
// a pane option, and that is what makes the namespace isolated-only by
// construction rather than by convention.
//
// Three things follow, and each was a defect in the design this replaces:
//
//  1. There is no fourth mark, so markOrder is exactly what it has always been —
//     witness, owner, slot — with one walker. No path that claims a pane in the
//     USER'S window can write a namespace, because there is no namespace to
//     write. The earlier design made it a fourth pane option stamped by that
//     same single walker, which would have landed a namespace on every pane
//     that walker marked, including any of the user's own shells.
//  2. Attribution is ATOMIC with creation. The session name is set by the same
//     new-session command that makes the pane, so there is no window in which a
//     live isolated pane exists that nobody can attribute. A pane option cannot
//     achieve that: it is always a second command, and a process that dies
//     between the two leaves a shell no tool can see or reach.
//  3. A session name cannot leak down the option scope chain. The witness exists
//     because pane options inherit when interpolated in a pane-context format,
//     so one set-option that forgets -p makes every pane in a session look
//     owned. A session has exactly one name and a pane belongs to exactly one
//     session, so "panes whose session name carries our prefix" is structurally
//     one-to-one and needs no witness to be trustworthy.
//
// The witness still guards the OWNER and SLOT marks on those panes, exactly as
// it does in the user's window, because those marks are still pane options.
func (b *tmuxBackend) namespacePrefix() string { return "mcp-" + b.nsKey + "-" }

// newNamespaceKey identifies this server among the several that share the
// isolated socket. It is "<pid>-<nonce>", fixed at construction.
//
// It does NOT read $TMUX_PANE, which is the obvious alternative. Two reasons,
// and the second is the one that decides it. A pane id does not identify a tmux
// server, so the same %N is reissued by a restarted or a different server and
// the key collides anyway — it is not a better key. And reading TMUX_PANE here
// would add a second reader of "which pane am I", which is exactly the closed
// set Invariant S exists to keep closed; a namespace generator is a poor reason
// to widen it. TestOnlyPolicyCodeKnowsOurOwnPane is what keeps that set closed.
//
// The nonce is what makes inheritance impossible. A pid alone is reusable: a
// server that restarts can be handed a dead server's pid, inherit its slots, and
// then close-pane("all") kills panes it never created while a send-keys to
// slot 1 types into another session's REPL. Orphaning — old panes nobody
// reclaims — is a resource leak; inheritance is a wrong-pane write. The nonce
// trades the second for the first, which is the safe direction, and it keeps the
// pid in the name so reapOrphanedNamespaces can ask whether that process is
// still alive.
func newNamespaceKey() string {
	return fmt.Sprintf("%d-%s", os.Getpid(), strings.SplitN(uuid.New().String(), "-", 2)[0])
}

// namespaceReapTimeout bounds the startup sweep. It is short because the sweep
// runs before the server answers its first request and must never be the reason
// a session takes visibly long to start; an orphan that survives one start is
// reaped by the next.
const namespaceReapTimeout = 3 * time.Second

// reapOrphanedNamespaces closes isolated namespaces whose server process is
// gone. It runs once, at construction.
//
// An isolated namespace outlives the server that made it: a crashed or killed
// server leaves live shells in a named session that nothing reclaims until the
// machine reboots. Nobody can see them — there is no window — and no tool can
// reach them, because the nonce in the name means no later server inherits the
// namespace.
//
// It fails safe in the only direction that matters. A live server's pid is by
// definition running, so a live namespace is never reaped. The residual risk is
// pid REUSE by an unrelated process, which can only make the reaper DECLINE and
// leave the orphan — the same outcome as not reaping at all.
//
// This is what CleanStaleHeadlessSocket used to do, minus the kill-server that
// made it dangerous: that ran list-sessions on the shared socket and, if it
// failed, killed the server — and the window in which list-sessions fails is
// exactly the window in which a neighbour is starting one. Under a design whose
// premise is several servers sharing this socket, that is the routine case.
// Nothing in this file runs kill-server.
func (b *tmuxBackend) reapOrphanedNamespaces() {
	ctx, cancel := context.WithTimeout(context.Background(), namespaceReapTimeout)
	defer cancel()

	// A failure here means "no server on that socket", which is the ordinary
	// case on a machine that has not used an isolated slot yet. It is not
	// reported: this server speaks JSON-RPC on stdout and shares the host
	// agent's stderr, where a stray line is noise in someone else's log.
	out, err := b.c.runWithSocket(ctx, headlessSocket, "list-sessions", "-F", "#{session_name}")
	if err != nil || out == "" {
		return
	}
	for _, name := range strings.Split(out, "\n") {
		pid, ok := namespacePID(name)
		if !ok || processIsRunning(pid) {
			continue
		}
		_, _ = b.c.runWithSocket(ctx, headlessSocket, "kill-session", "-t", name)
	}
}

// namespacePID extracts the pid from a session name this package wrote —
// "mcp-<pid>-<nonce>-<uuid>". ok is false for any name that is not ours,
// including a session some other program happens to have created on this socket:
// an unrecognised name is left alone, because the only thing this file knows
// about a name it did not write is that it must not touch it.
func namespacePID(session string) (int, bool) {
	rest, ok := strings.CutPrefix(session, "mcp-")
	if !ok {
		return 0, false
	}
	digits, _, ok := strings.Cut(rest, "-")
	if !ok || digits == "" {
		return 0, false
	}
	pid, err := strconv.Atoi(digits)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// processIsRunning reports whether a pid names a live process.
//
// Signal 0 is the portable "does this exist?" probe: it performs the permission
// check and delivers nothing. A permission error is an ANSWER, not a failure —
// the process exists and belongs to someone else — and it is reported as alive,
// which is the safe direction for every caller here: the cost of a false "alive"
// is one orphan left behind, and the cost of a false "dead" is killing a live
// server's panes.
func processIsRunning(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EPERM)
}

// openIsolatedSession creates one detached session on the isolated socket whose
// NAME carries this server's namespace, and returns the pane inside it.
//
// It writes NO registry marks. Claiming is markPaneOwnedAs's job and there must
// be one walker of markOrder: the session creator this replaces wrote
// witness → owner before returning, which produced the total order
// witness → owner → … → slot from two different writers and made the prefix
// argument on markOrder unanalysable.
//
// The pane id comes back prefixed, so one paneRef addresses either server and
// parseTarget routes every later command to the right socket.
//
// The session is created in one command list that first starts the server if
// none runs, raises its global history-limit to spawnHistoryLimit, and removes
// from its global environment every variable isolatedDropped names, so the
// pane inherits none of them, whoever started the server. Those names are
// read from this process and from the server's global environment, since the
// server may have been started by another process. The pane gets the
// environment of spawnEnv as -e flags.
func (t *tmuxClient) openIsolatedSession(ctx context.Context, session string) (string, error) {
	f := t.launchFacts(ctx, headlessSocket, "")
	global := []string(nil)
	if out, err := t.runWithSocket(ctx, headlessSocket, "show-environment", "-g"); err == nil {
		global = strings.Split(out, "\n")
	}
	list := []string{"start-server", ";",
		"set-option", "-g", "history-limit", strconv.Itoa(spawnHistoryLimit), ";"}
	for _, name := range isolatedDroppedNames(os.Environ(), global) {
		list = append(list, "set-environment", "-g", "-u", name, ";")
	}
	list = append(list, "new-session", "-d",
		"-s", session,
		"-x", strconv.Itoa(detachedWidth),
		"-y", strconv.Itoa(detachedHeight),
		"-P", "-F", "#{pane_id}")
	list = append(list, envFlags(spawnEnv(ctx, f))...)
	out, err := t.runWithSocket(ctx, headlessSocket, list...)
	if err != nil {
		return "", err
	}
	if out == "" {
		return "", fmt.Errorf("%s: no pane was reported for session %q", multiplexerRefused, session)
	}
	return headlessPrefix + out, nil
}

// isolatedFormat prefixes registryFormat with the session name, so one
// list-panes answers both questions this file asks of that socket: which panes
// are in our namespace, and which of those carry a registry record.
func isolatedFormat() string {
	return "#{session_name}\t" + registryFormat()
}

// noIsolatedServer reports whether a failed read of the isolated socket means
// there is no server on it — "this agent has opened no invisible panes", the
// state every machine starts in — rather than a read that failed.
//
// The distinction has to be made because tmux does not make it: both are an
// ordinary non-zero exit, and the whole difference is in the sentence. So the
// sentence is what is matched, which is unlovely and is the only signal there
// is. tmux has phrased the missing-server case as "no server running on <path>"
// since 2.x and as "error connecting to <path> (No such file or directory)"
// before that; both spellings are accepted, and the socket path in them is a
// filesystem path rather than an id, so the scrub in runWithSocket has not
// eaten anything this needs.
//
// Anything UNRECOGNISED is a failure, which is the safe direction on both
// paths: on resolution a false "it failed" is swallowed again by
// IsolatedRecords, and on teardown a false "it failed" produces an error entry
// the agent can act on, where the opposite mistake produces a live shell nobody
// can see and a response saying it is gone.
func noIsolatedServer(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, phrase := range []string{
		"no server running on",
		"error connecting to",
		"no such file or directory",
	} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

// scanNamespace reads every pane in this server's namespace in ONE tmux call,
// and returns both views of it.
//
// panes is EVERY pane in the namespace, marked or not: on this socket every pane
// in our namespace is ours by construction, so a pane whose marks are missing
// or partial is still ours to close. Without that view, a process that died
// between creating a pane and claiming it leaves a live shell no tool can see
// or reach.
//
// records is the witnessed subset, parsed exactly as the visible registry is:
// the same registryFormat, the same parseRegistryLine, the same rejection of a
// line whose witness is not the pane's own id. There is one format expression in
// this file naming the three options, which is what makes the witness impossible
// to drop from one reader and not the other.
// It reports its failures, and that is a change from the version that read every
// one of them as "empty". "No server running on that socket" genuinely IS empty —
// it is the state every machine starts in — but a read that FAILED is not, and
// collapsing the two here made close-pane({slot:"all"}) answer "nothing to
// close, no error" for a namespace it could not see. The discrimination is
// noIsolatedServer's; the two callers below then choose what to do with a real
// failure, because they want different things from it.
func (b *tmuxBackend) scanNamespace(ctx context.Context) ([]paneRef, map[paneRef]paneRecord, error) {
	out, err := b.c.runWithSocket(ctx, headlessSocket, "list-panes", "-a", "-F", isolatedFormat())
	if err != nil {
		if noIsolatedServer(err) {
			return nil, map[paneRef]paneRecord{}, nil
		}
		return nil, nil, err
	}
	prefix := b.namespacePrefix()
	var panes []paneRef
	records := map[paneRef]paneRecord{}
	for _, line := range strings.Split(out, "\n") {
		session, rest, ok := strings.Cut(line, "\t")
		if !ok || !strings.HasPrefix(session, prefix) {
			continue
		}
		bareID, _, _ := strings.Cut(rest, "\t")
		if bareID == "" {
			continue
		}
		panes = append(panes, newPaneRef(headlessPrefix+bareID))
		if rec, ok := parseRegistryLine(rest, headlessPrefix); ok {
			// Where a pane lives is what makes it isolated, so its kind is
			// that, whatever marks it carries.
			rec.Kind = paneIsolated
			records[rec.Ref] = rec
		}
	}
	return panes, records, nil
}

// ownedPanesInWindow returns the panes in the window that we *created*, keyed by
// the same (possibly "headless:"-prefixed) ID that ListPanes reports.
//
// This is deliberately narrower than paneRegistryAround: it excludes panes
// with owner ownerAcquired. Its only caller is findIdlePaneInWindow, which backs
// split-pane's reuse, and split-pane's contract is that a pane reported
// "reused": true was created by the server and is therefore safe to kill. An
// acquired pane is one the *user* opened; widening this set would silently
// convert "reused": true into a licence to kill a pane the user is using, which
// is the one unrecoverable half of the whole hazard.
//
// Slot resolution needs both owner kinds and reaches the same read through the
// port's Records. The two callers want genuinely different sets, so they get two
// functions rather than one function with a flag.
//
// Dead panes are deliberately NOT filtered here even though the record now
// carries the flag. A dead pane reaches GetPaneState today, which reports
// IsAlive: false, and paneIsIdleShell rejects it; filtering earlier would be
// equivalent *today* but is still a behaviour change to a path with existing
// tests. The Dead flag is for the new resolver, which has no GetPaneState call
// to lean on.
func (t *tmuxClient) ownedPanesInWindow(ctx context.Context, windowID string) (map[string]bool, error) {
	reg, err := t.paneRegistryAround(ctx, windowID)
	if err != nil {
		return nil, err
	}
	owned := make(map[string]bool, len(reg))
	for ref, rec := range reg {
		if rec.Owner == ownerAgent {
			owned[ref.target()] = true
		}
	}
	return owned, nil
}

// GetPaneState returns the native OS-level state of the process in a tmux pane.
// It queries tmux for the pane's PID, dead flag, and dead status in a single
// call, then uses OS-specific inspection to determine whether the foreground
// process is alive and waiting for input.
func (t *tmuxClient) GetPaneState(ctx context.Context, paneID string) (*PaneState, error) {
	socket, bareID := parseTarget(paneID)
	// Query pid, dead flag, and dead exit status in a single tmux call.
	// The tty comes first so that the field that may legitimately be empty —
	// pane_dead_status on a live pane — stays in the middle, where trimming the
	// output cannot drop it.
	out, err := t.runWithSocket(ctx, socket, "display-message", "-p", "-t", bareID,
		"#{pane_tty}\t#{pane_pid}\t#{pane_dead}\t#{pane_dead_status}")
	if gone := (goneError{}); errors.As(err, &gone) {
		// The pane is gone, or the server it lived on exited — which is what an
		// isolated server does when its last pane's shell exits.
		if gone.noPane {
			return nil, errPaneGone
		}
		return nil, errServerGone
	}
	if err != nil {
		return nil, fmt.Errorf("get pane state: %w", err)
	}

	// run() already strips trailing newlines; split on tab to get the four
	// fields. Do NOT TrimSpace the whole string since the trailing tab (empty
	// dead_status) would be stripped, yielding one field too few.
	parts := strings.SplitN(out, "\t", 4)
	if len(parts) != 4 {
		return nil, fmt.Errorf("unexpected multiplexer output for pane state: %q", scrubIDs(out))
	}

	tty := strings.TrimSpace(parts[0])
	pidStr := strings.TrimSpace(parts[1])
	deadFlag := strings.TrimSpace(parts[2])
	deadStatusStr := strings.TrimSpace(parts[3])

	// A dead pane is checked before the pid. tmux 3.8 renders #{pane_pid}
	// empty on a dead pane (remain-on-exit), so testing the pid first would
	// make a dead pane read as gone and hide its exit. A dead pane with no pid
	// is dead, not gone. No OS-level inspection is done for a dead pane.
	if deadFlag == "1" {
		pid, _ := strconv.Atoi(pidStr)
		exitCode, _ := strconv.Atoi(deadStatusStr)
		return &PaneState{
			PanePID:  pid,
			IsAlive:  false,
			ExitCode: exitCode,
		}, nil
	}

	// A live pane with no pid does not exist. This is a SENTINEL and not a
	// sentence, because the adapter cannot write the sentence: the caller is
	// the only party that knows the slot number the user should be told about,
	// and "pane %3 does not exist" is an id in the model's context.
	if pidStr == "" {
		return nil, errPaneGone
	}

	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		return nil, fmt.Errorf("parse pane pid %q: %w", pidStr, err)
	}

	state := &PaneState{PanePID: pid}
	if err := fillPaneState(ctx, state); err != nil {
		// Treat inspection errors as "alive, no input-wait detected" rather
		// than hard failures — the pane is still usable even if we cannot
		// determine the precise state.
		state.IsAlive = true
	}
	fillInputState(state, tty)
	return state, nil
}

// paneIsIdleShell reports whether a pane is an idle shell at its prompt: alive,
// with a shell as the foreground process and no child command running. The
// "no child" part is the foreground PID matching the pane's own (shell) PID —
// when a command like `cat` or `yes` runs, it becomes the foreground process
// and ForegroundPID diverges from PanePID. This signal is reliable on both
// macOS and Linux, unlike PaneState.WaitingForInput.
func paneIsIdleShell(state *PaneState) bool {
	if state == nil || !state.IsAlive {
		return false
	}
	if !isShellProcess(state.ForegroundCmd) {
		return false
	}
	// The shell must be the foreground process (no child command running).
	return state.ForegroundPID == state.PanePID
}

// detectProbeTimeout bounds each ancestry probe at startup, which runs before
// the server answers its first request.
const detectProbeTimeout = 2 * time.Second

// tmuxPaneShellPID returns the pid of the shell tmux started in a pane, asked
// of the tmux server named in $TMUX (its first comma-separated field is the
// socket path). It is detection's half of the ancestry check: the pane is a
// claim from the environment, and this is how the claim is tested.
func tmuxPaneShellPID(tmuxEnv, pane string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), detectProbeTimeout)
	defer cancel()
	var args []string
	if socket, _, _ := strings.Cut(tmuxEnv, ","); socket != "" {
		args = append(args, "-S", socket)
	}
	args = append(args, "display-message", "-p", "-t", pane, "#{pane_pid}")
	out, err := exec.CommandContext(ctx, "tmux", args...).Output()
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}

// isShellProcess returns true if the command name is a known shell.
func isShellProcess(cmd string) bool {
	switch cmd {
	case "zsh", "-zsh", "bash", "-bash", "fish", "sh", "-sh",
		"dash", "ksh", "-ksh", "csh", "-csh", "tcsh", "-tcsh":
		return true
	}
	return false
}

// ---- The port ----
//
// Everything below is the boundary between policy and the multiplexer. Policy
// holds a Backend and nothing else; this file is the only implementation, and
// the only code in the package that knows what a "%" is.

// splitAxis is which way a new pane goes relative to its anchor. It is typed
// because "horizontal" and "vertical" are tmux's words for it, and a second
// multiplexer would have its own.
type splitAxis int

const (
	splitBeside splitAxis = iota // side by side
	splitBelow                   // stacked
)

// tmuxDirection is the only place the two words are spelled.
func (a splitAxis) tmuxDirection() string {
	if a == splitBeside {
		return "horizontal"
	}
	return "vertical"
}

// placement is the server-decided geometry for a new visible pane. The agent
// never passes any of it — placementForSlot decides — and this is how that
// decision crosses the seam.
type placement struct {
	Anchor      paneRef
	Axis        splitAxis
	SizePercent int // 0 means the backend's default
}

// paneInfo is geometry and label, for the decisions that need them: which
// pane has the most room to give up, what order to consider reclaim candidates
// in, and whether the agent grid's panes are where it put them. Seq is the same creation ordinal paneRecord carries, so both
// discovery views rank panes the same way.
type paneInfo struct {
	Ref           paneRef
	Title         string
	X, Y          int
	Width, Height int
	Seq           int
}

// execOutcome is what running one command in a pane produced.
type execOutcome struct {
	Output   string
	ExitCode int
	TimedOut bool
	// StatusUnreadable is set when the command finished but left no exit
	// status that could be read; ExitCode is then -1.
	StatusUnreadable bool
	// ShellExited is set when the pane's shell exited with the command, as
	// errexit makes it do on a failed pipeline. The pane is gone.
	ShellExited bool
	// Notes are sentences about the output that go out with it: where it
	// starts, or that its end is approximate.
	Notes []string
	// Window is where the output sits in the pane, when that is known.
	Window outputWindow
}

// Backend is the port. Policy calls only this; only this file implements it.
//
// It is one interface rather than four because a resolution needs identity,
// discovery, registry writes and IO inside a single slotMu hold: segregating
// them would move the fan-in out one level and buy nothing while there is one
// consumer and one implementation.
type Backend interface {
	// ---- Identity ----

	// Self is the pane this server runs in, and is the ONLY reader of TMUX_PANE
	// in the package (Invariant S). It returns errNoWindow when there is none.
	Self(ctx context.Context) (paneRef, error)

	// ---- Structure ----

	// OpenBeside splits place.Anchor and, before returning, writes every mark
	// a beside slot carries except its slot: the witness, owner "agent", the
	// session mark of s, kind "beside", and s's pane as the agent stamp. A
	// crash before the claim therefore leaves a pane this session can sweep. A
	// pane whose marks could not be written is closed and the error returned.
	OpenBeside(ctx context.Context, place placement, s agentSession) (paneRef, error)

	// OpenWindow opens a new window (herdr: a tab) beside the agent's own, in
	// its session (herdr: its workspace), starting in this server's working
	// directory and named title, without moving focus. title is plain text,
	// which the adapter shows literally. Before returning it writes the
	// witness, owner "agent", the session mark of s and kind "window", and no
	// agent stamp, so a crash before the claim leaves a pane this session can
	// sweep. A pane whose marks could not be written is closed and the error
	// returned.
	OpenWindow(ctx context.Context, s agentSession, title string) (paneRef, error)

	// OpenIsolated creates a pane with no window, inside a namespace that
	// belongs to this server. It writes no registry marks: Claim is the single
	// mark writer, and a second writer is what made the previous design's write
	// order unanalysable.
	//
	// It returns a non-empty ref whenever the pane was created, even if a later
	// step of creation failed, so the caller can always clean up what exists.
	OpenIsolated(ctx context.Context) (paneRef, error)

	Close(ctx context.Context, p paneRef) error

	// ---- Discovery ----

	// Siblings lists every pane sharing a window with the given one, geometry
	// included. A failure here DEGRADES rather than being fatal — slot 4 and up
	// split the agent rather than a helper — which is why it is separate from
	// AgentRecords, whose failure is fatal to a resolution.
	Siblings(ctx context.Context, of paneRef) ([]paneInfo, error)

	// AgentRecords is every witnessed, agent-owned record on the main
	// multiplexer server whose session mark equals s, slotted or not, with
	// Kind set from the kind mark. Records with no session mark, or another
	// session's, are absent. Every read error is returned; a corrupt owners
	// file is an error, not empty.
	//
	// It is the read every slot decision is made from. It is not scoped to a
	// window: a slot is this session's wherever it is.
	AgentRecords(ctx context.Context, s agentSession) (map[paneRef]paneRecord, error)

	// WindowRecords is the witnessed registry of the window around the given
	// pane, every session's records included, each with its Session and Kind.
	// Only the agent grid reads it: it is the one question that is about a
	// window rather than about this session's slots.
	WindowRecords(ctx context.Context, of paneRef) (map[paneRef]paneRecord, error)

	// IsolatedRecords is the witnessed registry of this server's isolated
	// namespace — the same question AgentRecords answers, asked of the panes nobody
	// can see. It DEGRADES: an unreadable namespace answers "empty", because
	// resolution consults it on the way past and its caller is about to create
	// a pane either way.
	IsolatedRecords(ctx context.Context) (map[paneRef]paneRecord, error)

	// IsolatedPanes returns EVERY pane in this server's namespace, marked or
	// not. It is the reclamation view: on that socket every pane in our
	// namespace is ours by construction, so a pane whose marks are missing or
	// partial is still ours to close. Without it, a process that died between
	// creating a pane and claiming it leaves a live shell no tool can reach.
	//
	// It PROPAGATES, where its sibling degrades, and the asymmetry is the
	// contract rather than an oversight: its caller is teardown, for which
	// "empty" and "I could not look" are opposite answers.
	IsolatedPanes(ctx context.Context) ([]paneRef, error)

	// ---- Registry writes ----

	// Claim gives a pane its slot. On a pane an open call has already marked it
	// writes the slot marker after everything else; on an isolated pane, which
	// OpenIsolated leaves unmarked, it writes the witness and owner first.
	Claim(ctx context.Context, p paneRef, owner string, slot int) error

	// SetSlot sets or (slot <= 0) unsets ONLY the slot marker on an
	// already-claimed pane. The healing half of resolution: the pane stays ours,
	// it stops answering to a slot.
	SetSlot(ctx context.Context, p paneRef, slot int) error

	ClearMarks(ctx context.Context, p paneRef) error

	// ---- IO ----

	SendKeys(ctx context.Context, p paneRef, keys string, literal, enter bool) error
	// Capture with lines > 0 is the last lines lines of the pane's text,
	// wrapped rows joined and blank rows at the bottom dropped; with lines <= 0
	// it is the visible screen.
	Capture(ctx context.Context, p paneRef, lines int, colors bool) (string, error)
	// BottomLines is the pane's last bottomRowLimit rows, ending at the cursor
	// row, joined into lines, with the number of rows read.
	BottomLines(ctx context.Context, p paneRef) (bottomRead, error)
	// ReadRows is rows rows of the pane ending offset rows above its last
	// row, joined into lines; see rowPage.
	ReadRows(ctx context.Context, p paneRef, offset, rows int) (rowPage, error)
	// HistoryMark is the pane's history at this moment; see historyMark. A
	// multiplexer that does not count the rows its history drops leaves
	// Counted unset.
	HistoryMark(ctx context.Context, p paneRef) (historyMark, error)
	// Borrow marks a pane of the user's as a slot of session s, under owner
	// ownerBorrowed and kind paneBorrowed. Nothing is typed into it.
	Borrow(ctx context.Context, p paneRef, s agentSession, slot int) error
	// PaneFacts is where the pane's process works and, when the multiplexer
	// tracks it, the agent running there.
	PaneFacts(ctx context.Context, p paneRef) (paneFacts, error)
	Screen(ctx context.Context, p paneRef) (screen, error)

	// Cursor is the row the pane's cursor is on, counted from the top of the
	// visible screen, so it indexes the lines of Capture(p, 0). known is false
	// when the backend does not report a cursor at all (herdr); the caller then
	// has to judge from the screen alone.
	Cursor(ctx context.Context, p paneRef) (row int, known bool, err error)

	// AlternateScreen reports whether the pane is showing its alternate
	// screen, the one a full-screen program draws on. That screen has no
	// history: lines above it belong to the screen underneath. A backend that
	// cannot tell answers false.
	AlternateScreen(ctx context.Context, p paneRef) (bool, error)

	// Foreground is the OS-level state of the pane's process, including the
	// tty facts the readiness gate reads (InputKnown, LineEditing,
	// PendingInput). It returns errPaneGone for a pane that no longer exists.
	Foreground(ctx context.Context, p paneRef) (*PaneState, error)

	// Bell reports the backend's CURRENT bell indication for the pane. It is not
	// read-and-clear — see the implementation.
	Bell(ctx context.Context, p paneRef) (bool, error)

	// ---- UI ----

	SetTitle(ctx context.Context, p paneRef, title string) error

	// SetWindowTitle renames the window (herdr: the tab) holding p, but only
	// while p is the only pane in it; otherwise it renames nothing and returns
	// nil. A window the user split, or a pane moved into another window, is
	// not the slot's to name. title is plain text, shown literally.
	SetWindowTitle(ctx context.Context, p paneRef, title string) error

	Notify(ctx context.Context, message string, d time.Duration) error

	// ---- The agent grid ----

	// Window describes the window (herdr: the tab) the given pane is in, and
	// whether that pane's agent has the grid switched on there.
	Window(ctx context.Context, of paneRef) (windowInfo, error)

	// SetGridMode switches the grid on or off for the agent in the given pane,
	// in that pane's window. It is stored with the window, so it survives a
	// restart of this server, and it moves nothing.
	SetGridMode(ctx context.Context, of paneRef, on bool) error

	// SetAgentPane stamps a helper with the agent it was opened for, or clears
	// the stamp when agent is empty. The stamp is not an ownership mark: no
	// resolution or teardown reads it, and a pane without one is simply left
	// out of every grid.
	SetAgentPane(ctx context.Context, p, agent paneRef) error

	// Arrange lays the agent's window out as plan says: the agent in
	// plan.Agent and slots[i] in plan.Cells[i]. The caller has established that
	// the window holds those panes and no others.
	//
	// The agent's own pane is never given a new identity: it is the anchor the
	// slots are arranged around. A slot pane that comes out under a new identity
	// is returned in renamed, old ref to new, with its registry record and agent
	// stamp already carried over, so the caller can carry on with the pane that
	// is there now. Focus must not move. A gridRefusal error means nothing was
	// moved, and says why.
	Arrange(ctx context.Context, agent paneRef, slots []paneRef, plan gridPlan) (renamed map[paneRef]paneRef, err error)
}

// windowInfo is what the agent grid needs to know about a window.
//
// Gap is the cells between two neighbouring panes (tmux's border). Tolerance is
// how far a pane may land from its planned edge and still count as placed.
// Border is where tmux draws the pane status line, which takes a row from some
// panes. Grid is the stored mode for the agent the window was asked about.
type windowInfo struct {
	Width, Height int
	Gap           int
	Tolerance     int
	Zoomed        bool
	Border        borderStatus
	Grid          bool
}

// tmuxBackend is the tmux implementation of Backend.
//
// It wraps tmuxClient rather than being it, and the split is the point: the
// client's methods take strings, because they are a thin transcription of a CLI
// that takes strings, while the port takes handles. One type carrying both
// would be two overlapping APIs on one receiver, which is exactly the ambiguity
// the seam exists to remove — a policy author would have a stringly-typed
// escape hatch on the same value.
type tmuxBackend struct {
	c *tmuxClient

	// nsKey is this server's isolated namespace, fixed for the process
	// lifetime. See newNamespaceKey for why it is "<pid>-<nonce>" and why it
	// does not read TMUX_PANE.
	nsKey string

	// noWindow makes Self answer errNoWindow whatever TMUX_PANE says. It is set
	// when detection found the variable and could not believe it — a leak from
	// an outer multiplexer — and on the instance herdr uses for isolated slots
	// only. See detectBackend.
	noWindow bool

	// cwd is where a new window starts: this server's own working directory,
	// which is the agent's. Without -c, tmux would start it in the directory
	// the session was created in.
	cwd string
}

// newTmuxBackend fixes the namespace and reclaims the orphans of servers that
// are gone. Both happen HERE, once, rather than lazily on first use: a namespace
// that could change mid-process would make close-pane("all") sweep a different
// set than the one it created, and a reaper that ran on first use would run
// while another resolution held the slot lock.
func newTmuxBackend(c *tmuxClient) *tmuxBackend {
	b := &tmuxBackend{c: c, nsKey: newNamespaceKey()}
	if wd, err := os.Getwd(); err == nil {
		b.cwd = wd
	}
	b.reapOrphanedNamespaces()
	return b
}

// Compile-time proof that the adapter still satisfies the port. Without it, a
// method whose signature drifts produces an error at the construction site in
// main.go, several files away from the change that caused it.
var _ Backend = (*tmuxBackend)(nil)

// Self reads TMUX_PANE, and is the ONLY place in the package that does.
//
// The value is inherited from the environment at spawn and is stable for the
// process lifetime, which is the entire point: it cannot race with the user
// switching windows, panes or sessions, unlike any query of tmux's "active"
// pane, which answers a question about the user's cursor rather than about this
// process. A resolution that consulted the active pane would place the agent's
// helper next to wherever the user happened to be looking at that instant.
//
// It is also not a guess: every agent runtime that starts this server starts it
// inside the pane the user is looking at, so an empty answer means something
// specific and reportable — "this process is not in tmux" — rather than "lookup
// failed", which is why the caller can turn it into errNoWindow instead of a
// fallback.
//
// Reading it here rather than at each call site is deliberate: the set of
// callers permitted to ask "which pane am I?" is a safety property (a pane the
// agent may split, never a pane the agent may type into), and a single named
// accessor is what makes that set auditable — see
// TestOnlyPolicyCodeKnowsOurOwnPane.
func (b *tmuxBackend) Self(_ context.Context) (paneRef, error) {
	if b.noWindow {
		return paneRef{}, errNoWindow
	}
	id := os.Getenv("TMUX_PANE")
	if id == "" {
		return paneRef{}, errNoWindow
	}
	return newPaneRef(id), nil
}

// OpenBeside sizes the new pane in cells rather than passing the percentage
// through, so that an odd split leaves the larger half with the anchor. "-l 50%"
// gives the NEW pane the rounded-up half, and when the anchor is the agent's own
// pane that one row is the difference between the agent keeping half its height
// and losing it. The border between the two panes is a cell of the anchor's that
// neither pane gets, which is why it is taken off first. If the anchor cannot be
// measured the percentage is passed as it is.
func (b *tmuxBackend) OpenBeside(ctx context.Context, place placement, s agentSession) (paneRef, error) {
	length := ""
	if place.SizePercent > 0 {
		length = strconv.Itoa(place.SizePercent) + "%"
		if cols, rows, err := b.c.GetPaneDimensions(ctx, place.Anchor.target()); err == nil {
			dim := rows
			if place.Axis == splitBeside {
				dim = cols
			}
			if cells := (dim - 1) * place.SizePercent / 100; cells >= 1 {
				length = strconv.Itoa(cells)
			}
		}
	}
	cp, err := b.c.splitPaneLength(ctx, place.Anchor.target(), place.Axis.tmuxDirection(), length, true)
	if err != nil {
		return paneRef{}, err
	}
	pane := newPaneRef(cp.PaneID)
	marks := paneMarks{owner: ownerAgent, session: s.mark(), kind: paneBeside}
	if !s.pane.empty() {
		_, marks.agent = parseTarget(s.pane.target())
	}
	socket, bareID := parseTarget(cp.PaneID)
	if err := b.c.markPaneOwnedAs(ctx, socket, bareID, marks); err != nil {
		// A pane with no session mark belongs to nobody: no call of this
		// session would ever reach it again. It is closed on a context the
		// caller's cancellation does not reach, because a cancelled caller is
		// the likeliest reason the marks did not stick.
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), partialMarkUndoTimeout)
		defer cancel()
		_ = b.c.KillPane(undoCtx, cp.PaneID)
		return paneRef{}, err
	}
	return pane, nil
}

// OpenWindow inserts the window right after the agent's own (-a), without
// selecting it (-d). new-window does not take a pane as its target, so the
// agent's window is named by session id and window index, read from the agent
// pane in the same breath. -n names the window and switches off
// automatic-rename for it, so the name holds while a command runs there.
func (b *tmuxBackend) OpenWindow(ctx context.Context, s agentSession, title string) (paneRef, error) {
	if b.noWindow || s.pane.empty() {
		return paneRef{}, errNoWindow
	}
	socket, agentID := parseTarget(s.pane.target())
	where, err := b.c.runWithSocket(ctx, socket, "display-message", "-p", "-t", agentID,
		"#{session_id}:#{window_index}")
	if err != nil {
		return paneRef{}, err
	}
	args := []string{"new-window", "-a", "-d", "-t", strings.TrimSpace(where),
		"-n", tmuxLiteral(tmuxVerbNewWindow, title), "-P", "-F", "#{pane_id}"}
	if b.cwd != "" {
		args = append(args, "-c", b.cwd)
	}
	out, err := b.c.spawnPane(ctx, socket, agentID, args)
	if err != nil {
		return paneRef{}, err
	}
	id := strings.TrimSpace(out)
	if !strings.HasPrefix(id, "%") {
		// Scrubbed for the reason splitPaneLength gives.
		return paneRef{}, fmt.Errorf("unexpected multiplexer output: %q", scrubIDs(out))
	}
	marks := paneMarks{owner: ownerAgent, session: s.mark(), kind: paneWindow}
	if err := b.c.markPaneOwnedAs(ctx, socket, id, marks); err != nil {
		// See OpenBeside: a pane with no session mark belongs to nobody. Killing
		// its only pane closes the window too.
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), partialMarkUndoTimeout)
		defer cancel()
		_ = b.c.KillPane(undoCtx, id)
		return paneRef{}, err
	}
	prefix := ""
	if socket != "" {
		prefix = headlessPrefix
	}
	return newPaneRef(prefix + id), nil
}

// OpenIsolated names the session after the namespace and a fresh uuid, so two
// isolated slots in one namespace are two sessions rather than two panes in one:
// killing the last pane of a session ends that session, and tmux exits the
// server by itself when its last session goes — which is how the isolated server
// is reclaimed without anyone running kill-server on a socket other servers
// share.
func (b *tmuxBackend) OpenIsolated(ctx context.Context) (paneRef, error) {
	id, err := b.c.openIsolatedSession(ctx, b.namespacePrefix()+uuid.New().String())
	if err != nil {
		return paneRef{}, err
	}
	return newPaneRef(id), nil
}

func (b *tmuxBackend) Close(ctx context.Context, p paneRef) error {
	return b.c.KillPane(ctx, p.target())
}

func (b *tmuxBackend) Siblings(ctx context.Context, of paneRef) ([]paneInfo, error) {
	// A pane target resolves to its window, so the window id never reaches the
	// port — see paneRegistryAround for the verification.
	panes, err := b.c.ListPanes(ctx, of.target())
	if err != nil {
		return nil, err
	}
	infos := make([]paneInfo, 0, len(panes))
	for _, p := range panes {
		infos = append(infos, paneInfo{
			Ref:    newPaneRef(p.ID),
			Title:  p.Title,
			X:      p.Left,
			Y:      p.Top,
			Width:  p.Width,
			Height: p.Height,
			Seq:    paneSeq(p.ID),
		})
	}
	return infos, nil
}

func (b *tmuxBackend) WindowRecords(ctx context.Context, of paneRef) (map[paneRef]paneRecord, error) {
	return b.c.paneRegistryAround(ctx, of.target())
}

// AgentRecords reads every pane on the main tmux server in one list-panes -a,
// with the same format and the same witness rule as every other registry read,
// and keeps the records of this session: owner "agent", a kind this binary
// implements, and a session mark equal to s's. A session with no mark owns
// nothing, so it is answered empty after the read, which still reports a
// server that cannot be reached.
//
// The read is server-wide on purpose. A window slot lives in a window of its
// own, and a beside slot the user moved is somewhere else too; the session
// mark is what makes a pane this session's, not where it is.
func (b *tmuxBackend) AgentRecords(ctx context.Context, s agentSession) (map[paneRef]paneRecord, error) {
	if b.noWindow {
		return map[paneRef]paneRecord{}, nil
	}
	out, err := b.c.run(ctx, "list-panes", "-a", "-F", registryFormat())
	if err != nil {
		return nil, err
	}
	reg := map[paneRef]paneRecord{}
	mark := s.mark()
	if mark == "" {
		return reg, nil
	}
	for _, line := range strings.Split(out, "\n") {
		rec, ok := parseRegistryLine(line, "")
		if !ok || !sessionOwner(rec.Owner) || rec.Session != mark || !ownedKind(rec.Kind) {
			continue
		}
		reg[rec.Ref] = rec
	}
	return reg, nil
}

// IsolatedRecords is the RESOLUTION view, and it is forgiving on purpose.
//
// An unstated kind consults this registry on its way past, so propagating a
// transient failure would fail a plain send-keys — the most common call this
// server serves — on any machine whose isolated socket hiccupped. Reading the
// failure as "empty" costs a duplicate pane and nothing else, and the duplicate
// repairs itself: the next successful read finds two panes claiming one slot,
// keeps the oldest and closes the other.
//
// That argument is about a caller who is about to CREATE. It does not transfer
// to a caller who is about to report that it cleaned up — see IsolatedPanes,
// which is why these two methods no longer share an error policy.
func (b *tmuxBackend) IsolatedRecords(ctx context.Context) (map[paneRef]paneRecord, error) {
	_, records, err := b.scanNamespace(ctx)
	if err != nil {
		return map[paneRef]paneRecord{}, nil
	}
	return records, nil
}

// IsolatedPanes is the RECLAMATION view, and it propagates.
//
// Its only production caller is sweepNamespaceLocked, whose entire contract is
// "leave nothing invisible behind". A failure read as "empty" there makes
// close-pane({slot:"all"}) answer that the sweep found nothing — no entry, no
// error — while the shells are still running, unreachable by any tool until this
// process exits and the next server's reaper collects them. A cancelled caller
// context is enough to trigger it, because runWithSocket uses CommandContext.
func (b *tmuxBackend) IsolatedPanes(ctx context.Context) ([]paneRef, error) {
	panes, _, err := b.scanNamespace(ctx)
	return panes, err
}

// Claim splits the handle back into socket and bare id, which is the step that
// used to happen in policy: markPaneOwnedAs takes them separately because its
// original callers are mid-creation and hold both.
//
// It writes the witness and the owner again before the slot. On a pane an open
// call marked they are already there, and writing the same values again keeps
// the order of every prefix; on an isolated pane they are the first marks it
// gets.
func (b *tmuxBackend) Claim(ctx context.Context, p paneRef, owner string, slot int) error {
	socket, bareID := parseTarget(p.target())
	return b.c.markPaneOwnedAs(ctx, socket, bareID, paneMarks{owner: owner, slot: slot})
}

func (b *tmuxBackend) SetSlot(ctx context.Context, p paneRef, slot int) error {
	return b.c.setPaneSlot(ctx, p.target(), slot)
}

func (b *tmuxBackend) ClearMarks(ctx context.Context, p paneRef) error {
	return b.c.clearPaneRegistration(ctx, p.target())
}

func (b *tmuxBackend) SendKeys(ctx context.Context, p paneRef, keys string, literal, enter bool) error {
	return b.c.SendKeys(ctx, p.target(), keys, literal, enter)
}

func (b *tmuxBackend) Capture(ctx context.Context, p paneRef, lines int, colors bool) (string, error) {
	return b.c.CapturePane(ctx, p.target(), lines, colors)
}

func (b *tmuxBackend) BottomLines(ctx context.Context, p paneRef) (bottomRead, error) {
	return b.c.BottomLines(ctx, p.target())
}

func (b *tmuxBackend) Screen(ctx context.Context, p paneRef) (screen, error) {
	return b.c.Screen(ctx, p.target())
}

func (b *tmuxBackend) AlternateScreen(ctx context.Context, p paneRef) (bool, error) {
	socket, bareID := parseTarget(p.target())
	out, err := b.c.runWithSocket(ctx, socket, "display-message", "-p", "-t", bareID, "#{alternate_on}")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "1", nil
}

func (b *tmuxBackend) Cursor(ctx context.Context, p paneRef) (int, bool, error) {
	row, err := b.c.cursorRow(ctx, p.target())
	return row, err == nil, err
}

func (b *tmuxBackend) Foreground(ctx context.Context, p paneRef) (*PaneState, error) {
	return b.c.GetPaneState(ctx, p.target())
}

func (b *tmuxBackend) Bell(ctx context.Context, p paneRef) (bool, error) {
	return b.c.Bell(ctx, p.target())
}

func (b *tmuxBackend) SetTitle(ctx context.Context, p paneRef, title string) error {
	return b.c.setPaneTitle(ctx, p.target(), title)
}

// SetWindowTitle counts the panes in p's window and renames the window only
// when p is the one pane there. The count and the rename are two commands, so
// a split the user makes between them is renamed over; the next rename skips
// it.
func (b *tmuxBackend) SetWindowTitle(ctx context.Context, p paneRef, title string) error {
	socket, bareID := parseTarget(p.target())
	out, err := b.c.runWithSocket(ctx, socket, "list-panes", "-t", bareID, "-F", "#{pane_id}")
	if err != nil {
		return err
	}
	if ids := strings.Fields(out); len(ids) != 1 || ids[0] != bareID {
		return nil
	}
	_, err = b.c.runWithSocket(ctx, socket, "rename-window", "-t", bareID,
		tmuxLiteral(tmuxVerbRenameWindow, title))
	return err
}

func (b *tmuxBackend) Notify(ctx context.Context, message string, d time.Duration) error {
	return b.c.DisplayMessage(ctx, message, int(d.Milliseconds()))
}

// ---- The agent grid ----

// Window is one display-message about the pane's window. The grid mode is
// resolved through the pane's own scope chain, so it is the value the window
// holds, and the token naming this pane is what makes it this agent's.
func (b *tmuxBackend) Window(ctx context.Context, of paneRef) (windowInfo, error) {
	socket, bareID := parseTarget(of.target())
	out, err := b.c.runWithSocket(ctx, socket, "display-message", "-p", "-t", bareID,
		"#{window_width}\t#{window_height}\t#{window_zoomed_flag}\t#{pane-border-status}\t#{"+
			windowOptLayout+"}")
	if err != nil {
		return windowInfo{}, err
	}
	parts := strings.SplitN(out, "\t", 5)
	if len(parts) != 5 {
		return windowInfo{}, fmt.Errorf("%s: unexpected window description", multiplexerRefused)
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil {
		return windowInfo{}, fmt.Errorf("%s: unexpected window size", multiplexerRefused)
	}
	info := windowInfo{
		Width: w, Height: h, Gap: 1, Tolerance: 1,
		Zoomed: strings.TrimSpace(parts[2]) == "1",
		Grid:   hasGridToken(parts[4], bareID),
	}
	switch strings.TrimSpace(parts[3]) {
	case "top":
		info.Border = borderTop
	case "bottom":
		info.Border = borderBottom
	}
	return info, nil
}

// hasGridToken reports whether a layout option value switches the grid on for
// the agent in the given pane.
func hasGridToken(value, paneID string) bool {
	for _, tok := range strings.Fields(value) {
		if tok == gridModeToken+paneID {
			return true
		}
	}
	return false
}

// SetGridMode rewrites the window's layout option with this agent's token added
// or removed. Tokens naming a pane that is no longer in the window are dropped
// on the way past, so an agent that went away does not leave its mode behind
// for good. The option is unset once no token is left.
//
// It reads the WINDOW's own value (show-options -w, without inheritance), so a
// value somebody set at a wider scope is never copied down into this window.
// Two servers writing at once can lose one of the two changes; the mode is
// cosmetic, and the next open-pane with a layout sets it again.
func (b *tmuxBackend) SetGridMode(ctx context.Context, of paneRef, on bool) error {
	socket, bareID := parseTarget(of.target())
	cur, err := b.c.runWithSocket(ctx, socket, "show-options", "-w", "-q", "-v", "-t", bareID, windowOptLayout)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	if panes, err := b.c.ListPanes(ctx, of.target()); err == nil {
		for _, p := range panes {
			_, id := parseTarget(p.ID)
			present[id] = true
		}
	}
	var keep []string
	for _, tok := range strings.Fields(cur) {
		id, ok := strings.CutPrefix(tok, gridModeToken)
		if !ok || id == bareID || (len(present) > 0 && !present[id]) {
			continue
		}
		keep = append(keep, tok)
	}
	if on {
		keep = append(keep, gridModeToken+bareID)
	}
	if len(keep) == 0 {
		_, err = b.c.runWithSocket(ctx, socket, "set-option", "-w", "-u", "-t", bareID, windowOptLayout)
		return err
	}
	_, err = b.c.runWithSocket(ctx, socket, "set-option", "-w", "-t", bareID, windowOptLayout,
		strings.Join(keep, " "))
	return err
}

// SetAgentPane writes the stamp as a pane option, scoped with -p like every
// mark, and read back only beside the witness.
func (b *tmuxBackend) SetAgentPane(ctx context.Context, p, agent paneRef) error {
	socket, bareID := parseTarget(p.target())
	if agent.empty() {
		_, err := b.c.runWithSocket(ctx, socket, "set-option", "-p", "-u", "-t", bareID, paneOptAgent)
		return err
	}
	_, agentID := parseTarget(agent.target())
	_, err := b.c.runWithSocket(ctx, socket, "set-option", "-p", "-t", bareID, paneOptAgent, agentID)
	return err
}

// Arrange puts the panes into the order the layout string fills its cells in,
// then sets the whole tree with one select-layout.
//
// select-layout gives its leaves to the window's panes in index order, which
// is a depth-first walk of the tree: the agent first, then the cells row by
// row. So the panes are first sorted into that order with swap-pane, one swap
// per pane that is out of place. -d keeps focus where it is: the pane the user
// was in stays the active pane, wherever it moves to. A pane id never changes
// under tmux, so nothing is ever renamed.
//
// The window must hold exactly the panes named, which the caller has checked
// already; a count that disagrees here means the window changed in between,
// and nothing is moved.
func (b *tmuxBackend) Arrange(ctx context.Context, agent paneRef, slots []paneRef, plan gridPlan) (map[paneRef]paneRef, error) {
	return nil, b.arrange(ctx, agent, slots, plan)
}

func (b *tmuxBackend) arrange(ctx context.Context, agent paneRef, slots []paneRef, plan gridPlan) error {
	socket, agentID := parseTarget(agent.target())
	want := make([]string, 0, len(slots)+1)
	want = append(want, agentID)
	for _, s := range slots {
		_, id := parseTarget(s.target())
		want = append(want, id)
	}
	out, err := b.c.runWithSocket(ctx, socket, "list-panes", "-t", agentID, "-F", "#{pane_id}")
	if err != nil {
		return err
	}
	cur := strings.Split(out, "\n")
	if len(cur) != len(want) || len(plan.Cells) != len(slots) {
		return errWindowChanged
	}
	for i, id := range want {
		if cur[i] == id {
			continue
		}
		j := slices.Index(cur, id)
		if j < 0 {
			return errWindowChanged
		}
		if _, err := b.c.runWithSocket(ctx, socket, "swap-pane", "-d", "-s", cur[j], "-t", cur[i]); err != nil {
			return err
		}
		cur[i], cur[j] = cur[j], cur[i]
	}
	layout := tmuxLayoutString(plan)
	_, err = b.c.runWithSocket(ctx, socket, "select-layout", "-t", agentID, layoutChecksum(layout)+","+layout)
	return err
}

// errWindowChanged is Arrange finding a different set of panes from the one
// it was handed: something opened or closed a pane in between.
var errWindowChanged = errors.New("the window changed while the grid was being applied")

// ---- Pages of rows ----

// ReadRows on tmux: the cursor row and the history size place the page,
// capture-pane -J reads it, and a second capture of the two rows around the
// page's top says whether they are one line.
func (t *tmuxClient) ReadRows(ctx context.Context, paneID string, offset, rows int) (rowPage, error) {
	socket, bareID := parseTarget(paneID)
	out, err := t.runWithSocket(ctx, socket, "display-message", "-p", "-t", bareID,
		"#{cursor_y} #{history_size} #{pane_width}")
	if err != nil {
		return rowPage{}, err
	}
	var y, history, width int
	if _, err := fmt.Sscanf(strings.TrimSpace(out), "%d %d %d", &y, &history, &width); err != nil {
		return rowPage{}, fmt.Errorf("%s: unreadable cursor position", multiplexerRefused)
	}
	page := rowPage{Total: history + y + 1}
	if offset < 0 || offset >= page.Total || rows <= 0 {
		return page, nil
	}
	end := y - offset
	start := max(-history, end-rows+1)
	text, err := t.runWithSocket(ctx, socket, "capture-pane", "-t", bareID, "-p", "-J",
		"-S", strconv.Itoa(start), "-E", strconv.Itoa(end))
	if err != nil {
		return rowPage{}, err
	}
	page.Lines, page.Rows = paneLines(text), end-start+1
	if start > -history {
		// With -J, capture-pane ends every line it prints with a newline, so
		// the row above the page and the page's first row come back with one
		// newline when they are one line and two when they are not. The
		// output is read raw: the trimmed one would lose the last newline.
		full := append(socketArgs(socket), "capture-pane", "-t", bareID, "-p", "-J",
			"-S", strconv.Itoa(start-1), "-E", strconv.Itoa(start))
		probe, err := exec.CommandContext(ctx, "tmux", full...).Output()
		if err != nil {
			return rowPage{}, multiplexerError(err, "")
		}
		above, _, _ := strings.Cut(string(probe), "\n")
		page.Partial = strings.Count(string(probe), "\n") == 1 || rowFilled(above, width)
	}
	return page, nil
}

// rowFilled reports whether a row's text reaches the pane's last column. A
// line editor such as zsh's draws a typed line longer than the pane itself,
// and the terminal does not mark those rows as wrapped, so capture-pane -J
// does not join them; a row filled to the last column is taken to continue
// on the next, as a terminal that wrapped it would show it.
func rowFilled(row string, width int) bool {
	return width > 0 && utf8.RuneCountInString(strings.TrimRight(row, " ")) >= width
}

func (b *tmuxBackend) ReadRows(ctx context.Context, p paneRef, offset, rows int) (rowPage, error) {
	return b.c.ReadRows(ctx, p.target(), offset, rows)
}

func (b *tmuxBackend) HistoryMark(ctx context.Context, p paneRef) (historyMark, error) {
	return b.c.HistoryMark(ctx, p.target())
}

// HistoryMark on tmux: the history size and cursor row give the rows held.
// history_collected counts the rows dropped at the history limit and
// history_generation changes when the history is cleared or reflowed; a tmux
// without them expands them to nothing, and the count is then unknown.
func (t *tmuxClient) HistoryMark(ctx context.Context, paneID string) (historyMark, error) {
	socket, bareID := parseTarget(paneID)
	out, err := t.runWithSocket(ctx, socket, "display-message", "-p", "-t", bareID,
		"#{history_size} #{cursor_y} #{history_collected} #{history_generation}")
	if err != nil {
		return historyMark{}, err
	}
	f := strings.Fields(out)
	if len(f) < 2 {
		return historyMark{}, fmt.Errorf("%s: unreadable history size", multiplexerRefused)
	}
	h, errH := strconv.Atoi(f[0])
	y, errY := strconv.Atoi(f[1])
	if errH != nil || errY != nil {
		return historyMark{}, fmt.Errorf("%s: unreadable history size", multiplexerRefused)
	}
	m := historyMark{Held: h + y + 1}
	if len(f) == 4 {
		if dropped, err := strconv.Atoi(f[2]); err == nil {
			m.Dropped, m.Generation, m.Counted = dropped, f[3], true
		}
	}
	return m, nil
}

func (b *tmuxBackend) Borrow(ctx context.Context, p paneRef, s agentSession, slot int) error {
	socket, bareID := parseTarget(p.target())
	return b.c.markPaneOwnedAs(ctx, socket, bareID,
		paneMarks{owner: ownerBorrowed, session: s.mark(), kind: paneBorrowed, slot: slot})
}

// PaneFacts reads where the pane's process is working. tmux names no agent.
func (b *tmuxBackend) PaneFacts(ctx context.Context, p paneRef) (paneFacts, error) {
	socket, bareID := parseTarget(p.target())
	out, err := b.c.runWithSocket(ctx, socket, "display-message", "-p", "-t", bareID, "#{pane_current_path}")
	if err != nil {
		return paneFacts{}, err
	}
	return paneFacts{Cwd: strings.TrimSpace(out)}, nil
}
