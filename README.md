# tmux-mcp

Agent-oriented MCP server for tmux and herdr — native process detection, smart triggers,
and one handle: the slot.

## Quick start

**Prerequisites**: tmux or [herdr](#running-under-herdr) installed, Go 1.26.1+ or a
pre-built binary.

```bash
# Install via Go
go install github.com/MadAppGang/tmux-mcp/v2@latest

# Or build from source
git clone https://github.com/MadAppGang/tmux-mcp
cd tmux-mcp && go build -o tmux-mcp .
```

Add to your MCP client config (`~/.claude/settings.json` for Claude Code):

```json
{
  "mcpServers": {
    "tmux": {
      "command": "tmux-mcp",
      "args": ["--shell-type", "zsh"]
    }
  }
}
```

Get a terminal and run something in it — no setup call, no handle to carry:

```json
// A pane beside the agent is created on first use. The pane shows only
// "go build ./...". The call blocks until the command finishes, and returns
// output plus the exit code.
{"tool": "execute-command", "params": {"command": "go build ./..."}}
// → {"slot": 1, "created": true, "output": "", "exitCode": 0, "timedOut": false,
//    "totalLines": 0, "hasEarlier": false, "earlierOffset": null}

// The same slot is the same pane next time.
{"tool": "capture-pane", "params": {}}
// → the pane's text, with structuredContent {"slot": 1, "content": "<the same text>"}
```

## Why this exists

AI coding agents (Claude Code, Codex CLI, Gemini CLI, opencode) need terminal control.
Existing MCP servers treat tmux as a dumb pipe: send a command, poll for output, repeat.

That model breaks down in four ways:

- An agent starts `npm run dev` and needs to know when the server is **ready** — not when
  it produced any output.
- An agent runs a database migration and needs to detect when psql is **waiting for a
  password** — not guess from screen text.
- An agent chains five operations and cannot afford a lookup round-trip between each step.
- An agent watches a build in a background pane while doing other work.

This project solves those four problems directly.

## Comparison

| | nickgnd/tmux-mcp | ht-mcp | mcp-interactive-terminal | **tmux-mcp (this)** |
|---|---|---|---|---|
| Language | TypeScript | Rust | Node.js | **Go** |
| Tools | 13 | 6 | 7 | **14** |
| Dependencies | Node.js / npx | None | Node.js + node-pty | **None (single binary)** |
| Binary size | ~node_modules | ~4MB | ~node_modules | **~7MB** |
| Async monitoring | No | No | No | **Yes (blocking tools with progress notifications)** |
| Process input detection | No | No | Heuristic | **Native OS (kernel-level)** |
| Structured JSON output | Partial | No | No | **Yes (all tools)** |
| Addressing | pane IDs the agent must track | one session | one shell | **Stable slot numbers; no IDs anywhere** |
| Invisible panes | No | Only invisible | Only invisible | **Either, per slot (`isolated`)** |
| Works beside the user | No | No | No | **Yes — panes open in the window they are looking at** |
| execute-command | Polling | N/A | Heuristic | **Synchronous: types the bare command, returns when the shell reports its exit code** |

**ht-mcp** is fast and dependency-free but works only with headless terminals it creates
itself. It cannot attach to existing sessions or manage pane layouts.

**mcp-interactive-terminal** detects prompt readiness via output-settling heuristics, which
fail when prompts vary or output is slow.

**nickgnd/tmux-mcp** pioneered the concept but has known limitations:
[#31](https://github.com/nickgnd/tmux-mcp/issues/31) (C-c sent as literal text),
[#28](https://github.com/nickgnd/tmux-mcp/issues/28) (no consecutive command support),
[#36](https://github.com/nickgnd/tmux-mcp/issues/36) (capture-pane returns too many lines).
`execute-command` returns a task ID; the agent must call `get-command-result` in a polling
loop.

## Helper slots: the only way to name a pane

A **slot** is a small number — 1, 2, 3 — that stands for a pane. It is the only handle
this server has. No tool accepts a pane, window or session identifier, no response returns
one, and a request that sends one is refused rather than quietly redirected.

Omit the argument entirely and the call goes to **slot 1**: a pane beside the agent, in
the window the user is already looking at, opened on first use and reused by every later
call.

```json
{"tool": "execute-command", "params": {"command": "npm test"}}
{"tool": "capture-pane",    "params": {}}
{"tool": "close-pane",      "params": {"slot": "all"}}
```

| `slot` | Meaning |
|---|---|
| omitted | Slot 1 — the default helper pane |
| `2`, `3`, … | A second, third, … helper pane, for running things side by side |
| `"all"` | `close-pane` only: close every slot this agent session holds, of every kind |

Slots are plain numbers you choose. There is no "allocate me a free one" form: a caller
that needs more than one pane already knows how many, and picking the numbers itself is
what lets it address the same pane again on the next call.

These rules hold for every slot.

- **The same slot is the same pane, every time.** A dev server started in slot 2 is still
  running in slot 2 on the next call. That is what makes a bare number sufficient.
- **A slot is never the agent's own pane, and never one the user opened, unless the agent
  borrows it by name** ([list-panes and borrow](#list-panes-and-borrowing-a-users-pane)). Resolution
  reuses the pane already in the slot, reclaims an idle pane this agent session opened
  earlier that holds no slot, or creates a new one. A pane counts as the session's only
  when it carries the server's marks with this session's name in them. A shell the user
  opened carries none, so it is never taken, however idle it looks; nor is a pane another
  session left behind ([Slot ownership](#slot-ownership-each-agent-session-has-its-own-slots)). A reclaimed pane must be an idle shell at its prompt, owned by
  the same user, with nothing waiting in its input — a TUI, a running command or a shell
  still starting up is never taken. The server has to see the shell reading, so a shell
  that reads its prompt in canonical mode (`dash`, `bash --noediting`) is never reclaimed
  on macOS, where that read cannot be seen: a busy one looks the same as an idle one, and
  a new pane is opened instead. A reclaimed pane is put back in the server's working
  directory and its screen is cleared, so `created: true` means a fresh slot in a fresh
  directory — not a fresh shell process: variables an earlier agent exported, or a
  virtualenv it activated, may still be set. The pane the server itself runs in is
  excluded from all of it, so a tool call can never type into the conversation.
- **Typing waits for the shell, and checks that it landed.** A pane a call has just
  created or reclaimed is not typed into until its shell is reading input, so a slow
  `.zshrc` cannot swallow the first command; `execute-command` waits the same way before
  every command. A shell with a line editor (zsh, bash, fish) counts as reading only once
  its editor has taken the terminal, however still its screen is. A new pane gets 30
  seconds for that; one that does not get there is closed and the call fails, so a retry
  starts from a fresh pane rather than typing into the one still starting. Where the
  shell has a line editor, `send-keys`, `run-in-repl`, `write-to-display` and
  `start-and-watch` send the text, confirm the editor took it, then send Enter and
  confirm that too; a call whose text was not taken fails rather than reporting success.
  A shell without a line editor (`dash`), one whose command line switches it off (`bash
  --noediting`, `zsh +Z`; the last option wins) or one the server does not recognise is
  used once its screen has settled. Key names sent with `literal: false` — `C-c`,
  `Escape`, `Enter` — are never held back or checked, so an interrupt always reaches a
  busy pane.
- **A command that did not start is reported, never typed twice.** `execute-command`
  watches for its command to start. When it does not — a widget took the Enter and left
  the line in the buffer — the call fails with "the command was not confirmed to start,
  and it was not sent again". The line may still be at the prompt, so look at the pane
  before running it again.
- **A zsh that turns its editor off after starting is never ready on macOS.** An rc that
  runs `unsetopt zle`, or a zsh started under `TERM=emacs`, still looks like a shell with
  a line editor, and macOS gives no signal that a canonical-mode shell is reading. Calls
  into such a pane fail after their wait (30 seconds for a new pane, 10 for
  `execute-command`) and never lose a command. `--backend` has no effect on this; keep
  zle on in the shells the agent uses.
- **`created` tells you when a slot changed underneath you.** Every creating call answers
  with `slot` and `created`. `created: true` means the pane is new *to that slot*, which is
  how an agent learns that the process it started there earlier is gone — the user closed
  the pane, and the process died with it.
- **Reading does not create.** `capture-pane`, `screenshot-pane`, `pane-state` and
  `watch-pane` error on a slot that was never opened, rather than splitting the user's
  window to answer a question about a pane that did not exist. They carry no `created`
  field, because nothing they do can create.

### Three kinds of slot

Every slot is one of three kinds. The kind is chosen when the slot opens and never
changes, even if the user moves the pane somewhere else.

| Kind | How to ask | Where it opens | Slot number |
|---|---|---|---|
| Beside the agent | omit `isolated` and `window` | In the agent's own window, by the placement table below | optional; defaults to 1 |
| Window | `window: true` | A new tmux window in the agent's session, or a new herdr tab in the agent's workspace | required |
| Isolated | `isolated: true` | A private tmux server with no window; nobody sees it | required, except the one-shot `execute-command` form |

The six tools that can open a pane take both arguments. Only `true` states a kind:
`false` and an absent argument both mean "whichever kind this slot already is, and
beside the agent when the slot is empty". Every later call reaches the slot by its number
alone, whatever its kind. The three kinds share one set of slot numbers, so slot 2 cannot
be a window and an isolated pane at once.

Asking for a different kind on a slot that is already open is refused. There is no silent
swap, and the refusal names the kind the slot holds:

```json
{"tool": "open-pane", "params": {"slot": 2, "window": true}}
// slot 2 is already beside the agent →
// error: "slot 2 is a pane beside the agent; close it or use another slot"
// the other two answers: "slot 2 is a window slot; …" and "slot 2 is an isolated pane; …"
```

Close the slot first, or pick another number. The arguments are checked before anything
opens, and each bad combination has its own fixed answer:

| Request | Answer |
|---|---|
| `window: true` and `isolated: true` | `isolated and window cannot both be true; a slot is one kind of pane` |
| `window: true` with no `slot` | `window needs a slot number, so the window can be addressed later` |
| `window: true` when the server runs outside tmux and herdr | `no window to open: this server is not running inside a terminal pane — use isolated: true` |
| `window` sent to a reading tool | `window is not accepted here; this tool only reads a slot that already exists` |

### Where slots open

These rules place a slot beside the agent. Placement depends only on the slot number, so the layout is the same whichever slots
already exist:

| Slot | Opens |
|---|---|
| 1 | Beside the agent, to its right |
| 2 | Under slot 1, or beside the agent when slot 1 is not open |
| 3 | Under the agent |
| 4 and up | By halving the largest helper pane this server opened, along its longer side |

A pane the user opened is never split to make room.

### Grid layout: every slot in view

With several helpers open, the placement rule above leaves some of them narrow. Pass
`layout: "agent-grid"` to `open-pane` and the agent's own pane stays full height on the
left while its visible slots fill the right side in slot order, row by row:

```json
{"tool": "open-pane", "params": {"slot": 1, "layout": "agent-grid"}}
// → {"slot": 1, "created": true, "isolated": false, "layout": "agent-grid", "layoutApplied": true}
```

| Slots | Agent width | Right side |
|---|---|---|
| 0 | 100% | — |
| 1 | 50% | one pane |
| 2–3 | 40% | one column, one row per slot |
| 4–6 | 30% | 2 rows, ⌈n/2⌉ columns |
| 7–10 | 25% | 2 rows, ⌈n/2⌉ columns |
| 11 and up | 25% | 3 rows, ⌈n/3⌉ columns |

Rows are equal height, and a short last row's panes widen to fill it. The grid is
re-applied after every visible open, by any tool, and after every `close-pane`; closing
`"all"` gives the agent the full width back and ends grid mode.

The mode belongs to the window and to the agent that set it, and outlives a server
restart. Passing `layout: "default"` turns it off and leaves the panes where they are,
while omitting `layout` keeps the current mode. Focus never moves.

**The grid never moves a pane the server does not own.** When the window holds a user
pane, another agent's helper, or a helper that does not record which agent opened it, no
pane is moved or resized. The slot still opens, and the response says why:

```json
// → {"slot": 2, "created": true, "isolated": false, "layout": "agent-grid",
//    "layoutApplied": false,
//    "layoutDetail": "the window holds a pane the user opened, so no pane was moved or resized"}
```

A zoomed window is left alone the same way. A window with no room for the grid keeps its
panes where they are, and a cramped one gets the grid as far as it fits; both report
`layoutApplied: false`.

The grid is for slots beside the agent. A window slot never joins it, and a `layout` sent
with `window: true` or `isolated: true` is refused with `layout applies to slots beside
the agent`. Two more reasons can come back in `layoutDetail`:

| `layoutDetail` | Cause |
|---|---|
| `the window holds a window slot that was moved into it, so no pane was moved or resized` | The user moved a window slot's pane into the agent's window |
| `a slot left by an earlier session is in this window; close it` | A slot an earlier agent session opened beside this pane is still there |

A server older than 2.2.0 sends no `layout` field, which is how a caller tells whether
the grid is available.

### Isolated slots: a pane nobody can see

The six tools that can open a pane also take `isolated: true`. The pane is then created on
a private tmux server with no window and no client attached — nothing appears beside the
user. Everything after that is identical: the same slot number reaches it, through tools
that never mention the kind again.

```json
// First call declares the kind. It needs a slot, because a pane you cannot see
// cannot be found again by looking at the screen.
{"tool": "start-and-watch", "params": {
  "slot": 4, "isolated": true,
  "command": "npm run build", "pattern": "compiled successfully"
}}

// Later calls just use the number.
{"tool": "capture-pane", "params": {"slot": 4}}
```

Omitting `isolated` means "whichever kind this slot already is", not "visible".
`execute-command` is the one exception to the slot requirement. With `isolated: true` and
no slot, it opens a pane, runs the command and destroys the pane. The result has output
and no slot at all.

Isolated slots belong to the server process, not to the agent session. A `/mcp`
reconnect starts a new server process, so the isolated slots of the old one end with it.

### Window slots: a window or tab of their own

A window slot opens in a new tmux window in the agent's session, placed right after the
agent's window, or in a new herdr tab in the agent's workspace. The user stays where they
are: focus does not move, and the agent's window gains no pane. Use it for a dev server
or a log the user may want to look at without it taking space beside the conversation.

```json
{"tool": "start-and-watch", "params": {
  "slot": 5, "window": true,
  "command": "npm run dev", "pattern": "ready in"
}}
// → {"slot": 5, "created": true, "event": "pattern:ready in", ...}
// The user's window list gains "agent:5 · npm run dev".

{"tool": "open-pane", "params": {"slot": 6, "window": true, "label": "api logs"}}
// → {"slot": 6, "created": true, "isolated": false, "window": true,
//    "layout": "default", "layoutApplied": true}
```

The window or tab name says which slot it is:

| Event | Window or tab name |
|---|---|
| Opened | `agent:N`, or `agent:N · <label>` when `open-pane` sent a `label` |
| `open-pane` with a `label` on the open slot | `agent:N · <label>` |
| `start-and-watch` or `execute-command` starts a command | `agent:N · <command>`, the command cut to 32 characters |

Renames stop once the slot's pane shares its window. When the user splits that window, or
moves the pane into another one, the server leaves the name exactly as it is. Names reach
tmux literally: a `#(…)` in a label or a command is shown, never run.

`label` works on slots beside the agent too: their pane title becomes `agent · <label>`
for slot 1 and `agent:N · <label>` for the others. A label keeps its first line only,
turns control characters into spaces, and is refused above 40 characters. An isolated
slot refuses it with `label applies to visible slots`.

Closing a window slot kills its pane, never the window. tmux and herdr remove a window or
tab when its last pane goes, so the window disappears with the slot. A pane the user split
into that window keeps the window alive and is never touched.

### Closing

`close-pane` kills panes this agent session created, whatever their kind.
`slot: "all"` closes every slot the session holds: beside the agent, window and isolated.
It also sweeps the session's panes that never received a slot number, such as a pane
left by a call that failed halfway.

A borrowed slot is never killed. `close-pane` releases it with `action: "released"`: the
server clears its marks and sends no keys, so whatever the user left in it stays.

Closing a slot that was never opened is not an error; it answers `action: "none"`. So
does a slot whose pane belongs to no session: a pane an older server opened, or a shell an
older version took over. Those are left exactly as they are. The pane the server itself
runs in is never closed, so a subagent started inside an outer agent's helper pane cannot
close the session its request arrived through.

## Slot ownership: each agent session has its own slots

Slots belong to the **agent session** that opened them. The session is the process that
launched `tmux-mcp`, which for Claude Code is the Claude Code process itself, named by its
pid and its start time, together with the agent's pane. The server writes that name into
every pane it opens. A slot whose pane carries another name, or none, is not this
session's: it is never listed, reused, reclaimed or closed.

| What happens | Same session? | What the agent sees |
|---|---|---|
| `/mcp` reconnect, or the same Claude Code restarts the server | Yes | Its slots beside the agent and its window slots, listed and reused. Isolated slots end with the old server process |
| Quit and start Claude Code again in the same pane, or `--resume` | No | None of the old slots. `list-slots` answers `[]` |
| A Claude Code started inside one of the agent's helper panes | No | None of the parent's slots. It cannot erase, list, reuse or close them |
| `claude -p` run from the agent's Bash tool | No | Its own slots, placed beside the agent's pane as usual |
| The process that started the server has ended | — | Visible creation is refused with `the agent session that started this server has ended; restart it` |

The start time is part of the name, so a later process that reuses the pid cannot inherit
the slots. When the server cannot read its parent's start time at all, it refuses to open
a slot beside the agent or in a window, with `cannot identify the agent session that
started this server; use isolated: true`. Isolated slots and reads still work.

```json
// Inside a Claude Code that was started in the outer agent's slot 2:
{"tool": "list-slots", "params": {}}
// → []   the outer agent's slots 1 and 2 are not listed
{"tool": "close-pane", "params": {"slot": "all"}}
// → closes only what this inner session opened; the outer session's panes stay
```

**A finished session's slots stay on screen and belong to nobody.** Panes beside the agent
keep the title "agent" or `agent:N`, and window slots keep their window. A later session
never closes them, because the server cannot tell an abandoned dev server from one you
still use. Close them by hand when you no longer need them. The same holds for every pane
a 2.2.0 or older server opened: no older record says which session wrote it, so the first
call after an upgrade opens a new slot 1 beside the old pane titled "agent".

**Launch the binary directly.** The server takes its parent process as the session. A
`tmux-mcp` started through a wrapper script sees the wrapper as its parent, and the
wrapper is a new process on every reconnect, so that setup loses its slots each time.
Point the MCP config's `command` at `tmux-mcp` itself.

**A 2.2.0 server in another session keeps its old rules** until that session restarts. It
can still clear a slot marker on the pane it runs in, and it still sees every slot in its
window. Under herdr it can prune grid stamps; that affects only grid membership, and a
2.3.0 server repairs the stamp when it reuses the slot. Restart the old session to end it.

## Tool reference

Fourteen tools. The six that can open a pane take `isolated` and `window`; the four that
read take a slot that must already exist; `list-slots`, `list-panes` and `notify` take no
pane at all.
Every wait argument is in seconds, defaults as listed, and is capped at 1500
([Waits](#waits-are-capped-at-1500-seconds)).

### Working in a pane

| Tool | Purpose | Arguments | Returns |
|---|---|---|---|
| `open-pane` | Get a pane to work in. With no arguments returns slot 1, opening it if needed. Repeated calls for the same slot return the same pane (`created: false`). `borrow` lends a user's pane from `list-panes` as a slot | `slot`, `isolated`, `window`, `layout`, `label`, `borrow` | `{slot, created, isolated, window, layout, layoutApplied}`, plus `layoutDetail` when `layoutApplied` is `false`; `{slot, created, …, borrowed: true}` for a borrow |
| `execute-command` | Run a shell command and wait for it to finish | `command` *(required)*, `slot`, `isolated`, `window`, `timeoutSeconds` (default 1500) | `{slot, created, output, exitCode, timedOut, totalLines, hasEarlier, earlierOffset}`, or `{output, exitCode, timedOut, totalLines}` for the one-shot `isolated`-with-no-`slot` form |
| `send-keys` | Send keystrokes or literal text | `keys` *(required)*, `slot`, `isolated`, `window`, `literal` (default `true`), `enter` (default `false`) | `{slot, created, submit}` |
| `run-in-repl` | Send input to a running REPL and wait for its prompt to reappear | `input` *(required)*, `promptPattern` *(required)*, `slot`, `isolated`, `window`, `timeout` (default 10) | `{slot, created, output, exited}` |
| `start-and-watch` | Start a command and monitor until a readiness pattern matches, a trigger fires, or the timeout expires | `command` *(required)*, `pattern`, `slot`, `isolated`, `window`, `mode`, `triggers`, `timeout` (default 60) | `WatchResult` |
| `write-to-display` | Write coaching text the user sees, without it entering the model's context | `text` *(required)*, `slot`, `isolated`, `window`, `clear` | `{slot, created}` |

### Reading a pane

These four error on a slot that has not been opened. None of them accepts `isolated` or
`window`: they read whichever kind the slot already is.

| Tool | Purpose | Arguments | Returns |
|---|---|---|---|
| `capture-pane` | Read terminal text. The preferred tool for output, logs and anything textual. On a full-screen program, `lines` returns the program's screen only | `slot`, `lines`, `offset`, `colors` | raw text, plus `structuredContent` `{slot, content}` with the same text; with `lines` or `offset`, also `{offset, rows, totalLines, hasEarlier, earlierOffset, partialFirstLine}` ([Long output](#long-output-capture-pane-offset)) |
| `screenshot-pane` | Render a PNG with full ANSI colors and layout via xterm.js. Use only when visual appearance matters | `slot`, `theme`, `output` | image, file path or HTML, plus `structuredContent`: `{slot}` for an image, `{slot, content}` for a text result, none on an error |
| `pane-state` | OS-level process state — alive, waiting for input, exit code | `slot` | `{slot, panePid, foregroundPid, foregroundCmd, isAlive, waitingForInput, exitCode}` |
| `watch-pane` | Monitor an already-open pane until a trigger fires | `slot`, `mode`, `triggers`, `timeout` (default 60) | `WatchResult` (no `created`) |

### Slots and the user

| Tool | Purpose | Arguments | Returns |
|---|---|---|---|
| `list-slots` | What this agent session has open, and what is running in each, sorted by slot. Other sessions' panes and the user's own panes are not listed | — | `[{slot, isolated, window, origin, foregroundCmd, isAlive}]` |
| `list-panes` | Every pane in the agent's own window or tab: its own pane, its slots, other agents' slots and the user's panes, with what runs in each | `screen` (default `true`) | `[{ref, role, slot, kind, state, command, agent, cwd, screen}]` |
| `close-pane` | Close a slot of any kind. Panes this session created are killed; borrowed panes are released with no keys sent; panes that belong to no session are left alone | `slot` (a number or `"all"`) | `[{slot, action, detail}]`, where `action` is `killed`, `released`, `none` or `error` |
| `notify` | Show a transient message to the user. One-way: it cannot report anything about the terminal | `message` *(required)*, `duration` | text |

**execute-command** types your command into the slot as it is and blocks until it
finishes. Output and exit code come back in one response — no polling, no separate
result-fetch call. [How commands run](#how-commands-run) explains how the server learns
the end and reads the output.

**send-keys** separates literal text (`literal: true`, the default) from tmux key names
(`literal: false`). This fixes the original project's issue where `C-c` was sent as five
literal characters instead of an interrupt signal. To cancel a running process:

```json
{"tool": "send-keys", "params": {"keys": "C-c", "literal": false}}
```

`list-slots` reports `origin: "created"` for a pane this server opened and
`origin: "borrowed"` for a user's pane lent with `open-pane` `borrow`. The third value,
`"adopted"`, named a shell an older version took over; such panes belong to no session
now, so they are not listed.

### How commands run

`execute-command`, `start-and-watch` and the one-shot form type the command as it is,
then Enter. The pane shows the command you sent and nothing else:

```json
{"tool": "execute-command", "params": {"slot": 2, "command": "npm test -- --silent"}}
// slot 2 shows:  ~/app $ npm test -- --silent
```

A pane the server starts gets a prompt hook through the environment it starts with:
`ZDOTDIR` for zsh, `PROMPT_COMMAND` for bash (3.2 included), `XDG_DATA_DIRS` for fish.
The user's own rc still runs in full, and the pane counts as ready at its first prompt,
after that rc. When a command ends, the hook writes its exit status, and the call returns
at once. The server reads the output from the pane. While the command runs, `capture-pane`
reads it at any time.

The command runs in the slot's own shell, as if you had typed it there:

| You run | Effect |
|---|---|
| `cd`, `export`, `source .venv/bin/activate`, `set -e`, `trap` | Changes the slot's shell, for every later command |
| `sleep 60 &` | The job stays in the slot's shell |
| `exit 3` | Ends the slot's shell. The result gives code 3 and the note `the pane's shell exited when the command ended, so the pane is gone; the next call into this slot opens a new one` |

Slots the server starts also set `PAGER=cat` and `GIT_PAGER=cat`, so `git log` typed in a
visible slot gets no pager. History expansion is off: bash and zsh leave a `!` as it is.
zsh spelling correction is off, and `PROMPT_EOL_MARK` is empty.

Not every command can take this path:

| Case | What runs |
|---|---|
| A pane the server did not start, such as a borrowed one, whose shell records into the shell's history database | The bare command. The exit code comes from history ([Limits](#limits)) |
| A multi-line command, a heredoc, a line ending in a backslash, a line the shell would not parse | The 2.3.0 wrapper line, in a subshell (under fish, a child `fish`) |
| A shell that is not zsh, bash or fish, or whose hook did not install | The 2.3.0 wrapper line |
| `start-and-watch` into a pane whose foreground is not its shell at a prompt (ssh, a REPL) | The bare command; `exitStatus` is `unknown` |
| `execute-command` into a pane whose foreground is a program other than a shell (ssh, a REPL) | The bare command, as that program's input. The output is what the pane printed until it stopped changing for 500 ms; `exitCode` is -1, with a note |

A second call into a slot while another call works there waits for it. When its own wait
ends first, it answers `the slot is busy with another call, and nothing was typed; try
again`.

A call into a slot where a command this server started is still running types nothing:
a command `execute-command` left running when it timed out, or the command the latest
`start-and-watch` started. `execute-command` and `start-and-watch` answer `the slot is
busy: an earlier command is still running in it, and nothing was typed; wait for it to end
with watch-pane, or interrupt it with send-keys`. A program started some other way, such
as ssh or a REPL opened with `send-keys`, still gets the bare text as its input.

### Long output: capture-pane offset

A command result holds at most the last 1000 lines of output. Rows the terminal wrapped
are joined into one line. Three fields say what lies above:

| Field | Meaning |
|---|---|
| `totalLines` | Lines of output, counted up to the command line in the pane's history; `null` when that line is no longer in the history |
| `hasEarlier` | The output began above the lines returned |
| `earlierOffset` | The `capture-pane` `offset` that reads the rows just above; `null` otherwise |

With `hasEarlier`, a text item says `earlier lines: capture-pane offset=N`. Read the rest
page by page:

```json
{"tool": "capture-pane", "params": {"slot": 2, "offset": 1000}}
// → text of the 1000 rows that end 1000 rows above the bottom, with
//   structuredContent {"slot": 2, "content": "…", "offset": 1000, "rows": 1000,
//   "totalLines": 4000, "hasEarlier": true, "earlierOffset": 2000}
// plus the text item: earlier lines: capture-pane offset=2000
```

| Arguments | Returns |
|---|---|
| none | The visible screen |
| `lines: N` | The last N lines, at most 1000. Wrapped rows joined, blank rows at the bottom dropped. The same on tmux and herdr |
| `offset: N` | A page of `lines` rows (default and at most 1000) that ends N rows above the last row. 0 is the bottom |
| `lines` with `colors: true` | The last N lines with ANSI colors, without the paging fields |

Offsets count rows, not lines. When a page starts inside a wrapped line,
`partialFirstLine` is `true` and a note says so. When the pane printed during the read,
the note `the pane printed while it was read; offsets may have moved` comes too.

Offset reads are plain text. A negative offset is refused, and so is an offset read of a
full-screen program, whose screen has no history. A read waits up to 3 seconds for a call
already working in the slot.

### list-panes and borrowing a user's pane

`list-panes` shows every pane in the agent's own window or tab:

```json
{"tool": "list-panes", "params": {"screen": false}}
// → [{"ref": "p1", "role": "self", "state": "agent", "command": "claude",
//     "agent": "claude", "cwd": "/home/dev/shop"},
//    {"ref": "p2", "role": "slot", "slot": 1, "kind": "beside", "state": "idle",
//     "command": "zsh", "cwd": "/home/dev/shop"},
//    {"ref": "p3", "role": "user", "state": "idle", "command": "zsh",
//     "cwd": "/home/dev/shop/api"}]
```

| Field | Meaning |
|---|---|
| `ref` | `p1`, `p2`, …: names the pane for the server's lifetime. Never reused; a pane whose process changes gets a new ref |
| `role` | `self`, `slot`, `other-agent-slot` or `user` |
| `slot`, `kind` | For this session's slots: the number, and `beside`, `window`, `isolated` or `borrowed` |
| `state` | `idle` (its shell at a prompt), `running` or `agent` |
| `command` | The foreground program |
| `agent` | The coding agent running there, when one is |
| `cwd` | The working directory |
| `screen` | The visible text; left out with `screen: false` |

Borrow an idle user pane with `open-pane`:

```json
{"tool": "open-pane", "params": {"borrow": "p3"}}
// → {"slot": 2, "created": false, "isolated": false, "window": false,
//    "layout": "", "layoutApplied": false, "borrowed": true}
```

The slot is the one you name, or the lowest free slot from 2. Nothing is typed into the
pane, and its title stays the user's. The server checks the pane again at borrow time:

| Pane | Answer |
|---|---|
| The agent's own | `pane p1 is this agent's own pane` |
| Another agent's slot | `pane pN belongs to another agent` |
| Already this session's slot | `pane pN is already slot N` |
| Running an agent | `pane pN is running an agent (claude); only a pane at a shell prompt can be borrowed` |
| Running a command | `pane pN is running make; borrow it when it is back at a prompt` |
| Gone, unknown ref, or its process changed | `pane pN is gone; call list-panes again` |
| Slot already open | `slot N is already open; close it first or borrow into another slot` |

`isolated`, `window` and `layout` are refused beside `borrow`. A borrowed pane is never
killed, never sent C-c and never swept, on either multiplexer. `close-pane` releases it
with no keys sent, and a server restart leaves it as it is. Commands in it run bare, and
their exit codes come from the shell's history when it records them; otherwise they take
the wrapper path.

### send-keys: did the line run?

With `enter: true`, `send-keys` watches the shell after the Enter and says what it saw in
`submit`:

```json
{"tool": "send-keys", "params": {"slot": 2, "keys": "make migrate", "enter": true}}
// → {"slot": 2, "created": false, "submit": "confirmed"}
```

| `submit` | Meaning |
|---|---|
| `none` | `enter` was `false`; nothing was submitted |
| `sent` | The keys went to something other than the pane's shell at its prompt (a REPL, a TUI, ssh, a busy shell), or they were key names (`literal: false`) |
| `confirmed` | The shell showed it accepted the line: a program took over the terminal, or the line moved up above the cursor |
| `unconfirmed` | The shell showed nothing either way. The line may or may not have run |

`unconfirmed` is a success, not an error, and it comes with a second text item:

```
The Enter key was sent, but the server could not confirm the shell accepted the line,
so it may or may not have run. Read the slot with capture-pane before sending anything
else; sending the line again may run it twice.
```

Read the slot before you resend. A continuation prompt (`quote>`, `heredoc>`, a bare `>`)
answers `unconfirmed`, because the shell is still waiting for the rest of the line.
Background output that pushes the line up right after the Enter reads as `confirmed`;
that is the one case where the check errs, and it errs that way. The server never says a
submitted line was "not run". The only input error left is for text sent without Enter
that the shell provably never read.

### Watch results and exit status

`start-and-watch` and `watch-pane` block until a trigger fires or the timeout expires, then
return the result directly. They send progress notifications while they wait, but only
when the request carried a `_meta.progressToken`; each notification carries that token,
`progress`, `total` (the timeout) and `message`.

`WatchResult` structure:

```json
{
  "slot": 2,
  "created": true,
  "event": "exit",
  "detail": "the command exited with code 3",
  "elapsed": 4.07,
  "output": "FAIL ./internal/api ...",
  "exitStatus": "exited",
  "exitCode": 3,
  "timeout": 60,
  "timeoutClamped": false,
  "totalLines": 42,
  "hasEarlier": false,
  "earlierOffset": null,
  "paneState": {
    "panePid": 12345,
    "foregroundPid": 12345,
    "foregroundCmd": "zsh",
    "isAlive": true,
    "waitingForInput": true
  }
}
```

`created` appears on `start-and-watch`, which can open a pane, and never on `watch-pane`,
which cannot. `output` is at most the last 1000 lines the pane printed during the watch,
with `totalLines`, `hasEarlier` and `earlierOffset` as for `execute-command`
([Long output](#long-output-capture-pane-offset)). For a command that is back at the
shell, the trailing prompt is dropped. On the wrapper path, `output` can include the line
the server typed and the `$ <command>` line the wrapper printed; the triggers skip both.

Both exit fields are about one command: the one the latest `start-and-watch` started in
the slot, in this server process. A command typed later, by the user or with `send-keys`,
never changes them.

| `exitStatus` | `exitCode` | When |
|---|---|---|
| `exited` | the command's own exit code | The command ended and the pane's shell is back in the foreground |
| `running` | `null` | The command is still running |
| `unknown` | `null` | The server cannot know. The code is never a guessed 0 |

A watch that ends on `timeout` while the command still runs says `running`. Call
`watch-pane` on the slot later and it reports `exited` with the code once the command
ends. When the status is unknown because another command started in the slot during the
watch, the detail ends with `another command was started in the slot`.

An `exit` event with `exitStatus: "unknown"` means the watch is over and no exit code could
be read. The detail says what the server saw:

| Detail | What it means |
|---|---|
| `the shell is at its prompt; the command's exit code could not be read` | The shell was back at its prompt for 2 seconds and no status came. The command has most likely ended; if it has not, a later `watch-pane` can still give the code |
| `the command ended; its exit code could not be read` | A status was written and holds no readable number, or the shell's history has no usable record of the command |
| `the pane is gone; the command's exit code could not be read` | For 2 seconds the multiplexer said that the pane does not exist, as after `exec` or a killed shell. When the multiplexer does not answer, the pane counts as gone only once its shell's process has ended |
| `the pane is gone` | The same for a pane in which no command is tracked, or whose slot was closed during the watch |
| `the pane's process exited` | The pane's process is over, and no exit code was left |

A multiplexer that does not answer, or that hangs, does not end a watch: the watch goes on, and
gives the code once the multiplexer is back. While it watches, no single look at the pane takes
longer than 10 seconds, so a watch on a multiplexer that hangs still ends close to its timeout.
A multiplexer that hangs just as the output is read back, at the very end of a watch, can still
hold the call until it answers. When the last look before the timeout got no answer, the timeout
detail adds `; the terminal multiplexer did not answer`. That says nothing about the command, and
a later `watch-pane` can still give its code.

Two limits:

- When the status is missing and the prompt is not recognised, for example because the command changed it, or because it ends with an empty line, the watch runs to its timeout, and the detail adds `; the command's exit status is missing or unreadable, so it may have ended or may be waiting for input`.
- A command that reads a line under a prompt that looks like the shell's (the same last word, and the same first word when the last one is only a sign) is reported as a shell at its prompt while it still waits. Numbers count as equal, since a prompt can hold a clock, and the status fish's own prompt adds after a failure is left out. On herdr, which reports no cursor, a read with no prompt of its own counts too when the output above it ends with such a line. Once the read is answered, a later `watch-pane` can still give the command's code.

In a slot the server started, `start-and-watch` types the bare command and the prompt
hook reports its status ([How commands run](#how-commands-run)). `cd` and `export` persist,
and `exit` ends the slot. On the wrapper path the server types one short line that sources
a script it wrote. The script prints `$ <command>`, runs the command in a subshell (under
fish, in a non-interactive child `fish`), and writes its status to a file. There `cd` and
`export` do not persist.

The status is `unknown` in these cases:

| Case | Why |
|---|---|
| A command typed with `send-keys` | Only `start-and-watch` records a command |
| The pane's foreground is not its shell at a prompt: ssh, `docker exec`, a REPL | The server types the bare command there, and no shell reports its end |
| A pane the server did not start, with no finished record in the shell's history | Nothing reports the code ([Limits](#limits)) |
| The pane's shell is csh or tcsh | The wrapper is written for bash, zsh, sh, dash, ksh and fish |
| The server restarted between the start and the watch | The record of the command lives in the server process |
| The command ran `exec` over the shell | No shell is left to write the status |

On the wrapper path, in a pane narrower than 64 columns, the typed line or the printed
marker wraps, and part of it can reach the triggers. A `pattern` or the `error` trigger
can then match the echo. `execute-command` keeps its own `exitCode`, which these limits do
not touch.

### Waits are capped at 1500 seconds

Every wait stops at 1500 seconds. MCP clients drop a call that stays idle for 1800, so a
capped wait comes back as a result rather than as a dropped call:

| Argument | Default | Cap |
|---|---|---|
| `start-and-watch.timeout` | 60 | 1500 |
| `watch-pane.timeout` | 60 | 1500 |
| `run-in-repl.timeout` | 10 | 1500 |
| `execute-command.timeoutSeconds` | 1500 | 1500 |

A larger value is clamped, and the result says so. A watch sets `timeoutClamped: true`,
and its timeout detail names both values:

```
Timed out after 1500s (the longest one call can wait; 3600 was asked for). Watch the slot again to keep waiting.
```

`execute-command` and `run-in-repl` add a text item such as `timeoutSeconds was clamped to
1500 seconds, the longest one call can wait`. A value that is not a number, or is under
one second, is refused: the message starts `timeout must be a number of seconds` or
`timeout must be at least 1 second`. For a dev server or a build that runs longer, call `watch-pane` again on the
same slot.

### Limits

How much output a pane keeps depends on the multiplexer and on who started the pane:

| Pane | History it keeps |
|---|---|
| Isolated slot (a tmux server of the server's own) | 200000 lines |
| Window or beside slot under tmux 3.8 | The session's `history-limit`, 2000 by default. tmux 3.8 applies the session's value to a pane for as long as it lives |
| Any pane under herdr | herdr's server-wide scrollback, `[advanced] scrollback_limit_bytes`, 10 MB by default. That held about 19 000 rows of short lines when measured |

To keep more in visible tmux slots, raise the session's limit yourself:

```bash
tmux set-option -t "$(tmux display -p '#S')" history-limit 50000
```

When a command prints more than the pane keeps, the result says so. On tmux the count is
known: `the command printed more than the pane's history keeps; the first N rows of its
output are gone`. On herdr it is not, and the note ends `the start of its output is gone`.

herdr pages are read from any row without scrolling the user's view. A 1000-row page
took about 85 ms per `capture-pane` call when measured.

**Exit codes from history.** A pane the server did not start, such as a borrowed one, has
no prompt hook. Its exit codes come from the shell's history database (Atuin) when all of
these hold:

- [ ] the pane's shell records into it (`atuin init` in that shell's rc);
- [ ] `atuin` and `sqlite3` are on the server's `PATH`;
- [ ] the shell is zsh, bash or fish, at its prompt.

The command counts as ended when the shell is back in the foreground. The server then
waits up to 1500 ms for the finished record; measured under load, it took at most 1.05
seconds. When no record arrives in that time, `start-and-watch` reports `exitStatus:
"unknown"` with `exitCode: null` and the detail `the command ended; its exit code could
not be read`, and `execute-command` returns `exitCode: -1` with its unreadable note. When
any condition fails, the pane takes the wrapper path.

## Smart trigger system

Triggers control when `start-and-watch` and `watch-pane` stop monitoring. Pass them as a
comma-separated string in the `triggers` parameter.

### Notification modes

| Mode | Poll interval | Notify after |
|---|---|---|
| `quick` | 500ms | 1s elapsed or 10 new lines |
| `medium` | 1s | 5s elapsed or 40 new lines |
| `slow` | 2s | 30s elapsed or 100 new lines |
| `line` | 200ms | every new line |
| `bunch` | 500ms | every 10 new lines |
| `screen` | 1s | every 40 new lines |

### Named triggers

| Trigger | Fires when |
|---|---|
| `exit` | The command `start-and-watch` started ends (detail `the command exited with code N`), its shell is back at the prompt with no exit status, or the pane's process exits (`the pane's process exited`) or its pane is gone. [Without a code](#watch-results-and-exit-status), the detail says why |
| `shell` | Terminal foreground command returns to an interactive shell |
| `user_input` | OS kernel reports the foreground process is blocked reading from the tty |
| `error` | New output matches `error:`, `error `, `fatal`, `panic`, `exception` or `failed` in any case, or the word `FAIL` |
| `bell` | tmux window bell flag is set |
| `idle:N` | No new output for N seconds |
| `pattern:REGEX` | A new output line matches the regex |

`start-and-watch` defaults to `exit,error`. `watch-pane` defaults to `exit,user_input,error`.

When you need the exit code, pass `triggers: "exit"` alone. With `error` in the list, a
test run that prints `FAIL` ends the watch before the command has exited, and the result
says `running`:

```json
{"tool": "start-and-watch", "params": {
  "slot": 3, "command": "go test ./...", "triggers": "exit", "timeout": 600
}}
// → {"slot": 3, "event": "exit", "detail": "the command exited with code 1",
//    "exitStatus": "exited", "exitCode": 1, "timeout": 600, "timeoutClamped": false, ...}
```

The `exit` trigger fires on a command's end only for a command `start-and-watch` started.
When the status is `unknown` for one of the reasons above, other than an `exec` over the
shell, use `shell` to stop when the pane's shell is back in the foreground.

Watch a build, stop on error or after 10 seconds of silence:

```json
{
  "tool": "watch-pane",
  "params": {
    "slot": 2,
    "mode": "medium",
    "triggers": "exit,error,idle:10",
    "timeout": 120
  }
}
```

Start a dev server, stop when it prints a ready message:

```json
{
  "tool": "start-and-watch",
  "params": {
    "command": "npm run dev",
    "pattern": "Local:.*http|ready in|listening on",
    "mode": "quick",
    "triggers": "exit,error",
    "timeout": 60
  }
}
```

## Native process detection

`pane-state` and the `user_input` trigger use OS-level process inspection — not regex
pattern matching on screen output.

**Linux** reads `/proc/<pid>/wchan`. When a process blocks in `n_tty_read`, the kernel
writes that function name to wchan. The server also checks `/proc/<pid>/syscall`: syscall
number `0` (read) with file descriptor `0x0` (stdin) confirms the process is waiting for
terminal input.

**macOS** uses `sysctl kern.proc.pid` to fetch `kinfo_proc`. Two signals are combined: the
kernel wait message field (`Wmesg == "ttyin"`) and a structural check — when the terminal
foreground process group ID equals the shell's own process group and the shell is in
interruptible sleep, no child has seized the terminal.

Both platforms identify the **foreground process** by scanning the terminal foreground
process group (`TPGID`), not just the pane's shell PID.

Why this matters:

```
# Regex-based approach guesses from screen text:
"Enter password:"                    → maybe waiting for input?
"[sudo] password for jack:"          → probably?
"Password:"                          → could be a log line

# Native detection is definitive:
pane-state → {"waitingForInput": true, "foregroundCmd": "sudo"}
```

No false positives from log messages. No missed prompts from non-standard prompt formats.

`pane-state` response:

```json
{
  "slot": 1,
  "panePid": 8421,
  "foregroundPid": 8456,
  "foregroundCmd": "sudo",
  "isAlive": true,
  "waitingForInput": true
}
```

## Agent scenarios

### 1. Dev server in one slot, error monitoring in another

```json
// Slot 1 gets the server. The pane is opened beside the agent, in the window
// the user is looking at, and start-and-watch blocks until it is ready.
{"tool": "start-and-watch", "params": {
  "command": "npm run dev",
  "pattern": "Local:.*http|ready in",
  "timeout": 60
}}
// → {"slot": 1, "created": true, "event": "pattern:ready in", "elapsed": 1.8,
//    "output": "ready in 843ms"}

// Slot 2 tails the log in a second pane, side by side with the first. No pattern:
// the watch ends on its triggers.
{"tool": "execute-command", "params": {"slot": 2, "command": "touch dev.log"}}
{"tool": "start-and-watch", "params": {
  "slot": 2,
  "command": "tail -f dev.log",
  "triggers": "error,pattern:UnhandledPromiseRejection",
  "mode": "medium",
  "timeout": 300
}}

// The server is still in slot 1 whenever you come back to it.
{"tool": "capture-pane", "params": {"slot": 1, "lines": 200}}
```

### 2. REPL session with multiple queries

```json
// Start psql in slot 2 — execute-command blocks until the shell prompt returns.
{"tool": "execute-command", "params": {"slot": 2, "command": "psql -U app mydb"}}

// First query — returns the output between the input and the next prompt.
{"tool": "run-in-repl", "params": {
  "slot": 2,
  "input": "SELECT count(*) FROM users;",
  "promptPattern": "mydb=#",
  "timeout": 10
}}
// → {"slot": 2, "created": false, "output": " count \n-------\n  1247", "exited": false}

// Second query, same REPL, same slot.
{"tool": "run-in-repl", "params": {
  "slot": 2,
  "input": "SELECT id, email FROM users LIMIT 5;",
  "promptPattern": "mydb=#"
}}
```

If a later call comes back with `created: true`, the REPL is gone — the user closed that
pane — and the next `run-in-repl` would be talking to a bare shell.

### 3. Build with an exit code check, out of sight

```json
// isolated:true with no slot opens a pane, runs the command, and destroys the
// pane inside the call. Nothing appears beside the user, and there is no slot
// afterwards because there is no pane left to address.
{"tool": "execute-command", "params": {
  "command": "go build ./...",
  "isolated": true
}}
// success → {"output": "", "exitCode": 0, "timedOut": false, "totalLines": 0}
// failure → {"output": "./main.go:12: syntax error", "exitCode": 1, "timedOut": false,
//            "totalLines": 1}
```

No polling. No parsing return values from a separate call. The exit code is in the response.

The one-shot pane is spawned with the prompt hook like any other, so it too types only
`go build ./...`. Its result has `totalLines` but no `earlierOffset`: the pane is gone, so
there is nothing left to page through.

### 4. Coaching display pane

```json
// Slot 3 becomes a display pane. The text goes on the user's screen and the
// tool returns only the slot, so it never enters the model's context.
{"tool": "write-to-display", "params": {
  "slot": 3,
  "text": "Running database migration — do not interrupt",
  "clear": true
}}
// → {"slot": 3, "created": true}

// Run the migration in slot 1 while the message stays up.
{"tool": "execute-command", "params": {
  "command": "migrate -path ./migrations -database $DATABASE_URL up"
}}

// Tell the user it is done, and hand the panes back.
{"tool": "notify",     "params": {"message": "Migration complete", "duration": 4}}
{"tool": "close-pane", "params": {"slot": "all"}}
```

`clear` wipes the pane's line buffer only on a pane the server created. On a pane the user
opened it never does: a half-typed command line belongs to them, so the screen is redrawn
around it and successive writes append.

### 5. A test run in its own window, with its exit code

```json
// Slot 7 opens as a new window named "agent:7", and the user's focus stays put.
// The window is renamed "agent:7 · go test ./..." when the command starts.
{"tool": "start-and-watch", "params": {
  "slot": 7, "window": true,
  "command": "go test ./...",
  "triggers": "exit",
  "timeout": 900
}}
// → {"slot": 7, "created": true, "event": "exit",
//    "detail": "the command exited with code 0",
//    "exitStatus": "exited", "exitCode": 0, "timeout": 900, "timeoutClamped": false, ...}

// The user looks at the window whenever they like. The agent closes it when done;
// a pane the user split into that window stays.
{"tool": "close-pane", "params": {"slot": 7}}
// → [{"slot": 7, "action": "killed"}]
```

## Comparison with the original TypeScript implementation

This project started as a port of [nickgnd/tmux-mcp](https://github.com/nickgnd/tmux-mcp)
(TypeScript, 239 stars) and became a different design.

| Area | nickgnd/tmux-mcp | This project |
|---|---|---|
| execute-command | Returns task ID; agent polls `get-command-result` | Synchronous; output + exit code in one response |
| Input detection | None; agent regexes screen text | Native OS: `/proc/wchan` (Linux), `sysctl kern.proc.pid` (macOS) |
| send-keys vs execute | Overloaded `execute-command` with `rawMode`+`noEnter` flags | Separate `send-keys` (text or key names) and `execute-command` |
| C-c handling | Issue #31: sends literal "C-c" instead of SIGINT | `send-keys` with `literal: false` interprets `C-c` as interrupt |
| Consecutive commands | Issue #28: unreliable | One call at a time per slot; each command's end comes from the shell's prompt hook |
| Addressing | Agent tracks pane IDs and passes them back | A slot number the caller picks; the server holds the mapping |
| Async monitoring | None | Smart triggers with progress notifications and optional channel push |
| Runtime | Node.js / npx | Single 7MB Go binary |
| Tool count | 13 | 14 |

The polling model requires an agent to call `get-command-result` in a loop, wasting round
trips and complicating timeout handling. Here the wait happens inside the server process
instead — it waits for the shell to report the command's end — so the agent gets the
result in a single call.

## Configuration

```
tmux-mcp [--shell-type bash|zsh|fish] [--backend auto|tmux|herdr] [--channel] [--version]
```

In a slot the server started, a command's exit status comes from the prompt hook
([How commands run](#how-commands-run)), and this section does not apply.

On the wrapper path, `execute-command` captures the status with a wrapper spelled for the shell the pane
really runs, read from the pane's own process: one POSIX form for bash, zsh, sh, dash and
ksh, and `$status` for fish. The command runs in a subshell whose EXIT trap
records its status, so `exit` and errexit cannot skip it, and errexit stops the command
where it would stop it typed directly. The status is published only once `tee` has
exited, so the output includes what a background job printed after the command
returned. A command that sets its own EXIT trap still gets its status, except when it
then fails under errexit: that call ends with `exitCode: -1` and the unreadable note.
The flag does not have to match your panes.

`--shell-type` is the fallback, used only when a pane's shell cannot be identified — the
process cannot be read, or the program is not one of those shells:

| `--shell-type` | Wrapper |
|---|---|
| `bash` (default), `zsh` | the POSIX form |
| `fish` | the fish form |

When a command finishes without a status that can be read, `execute-command` returns
`exitCode: -1` with `timedOut: false`, and a second text item in the result says the exit
status could not be read. When the pane's shell exits with the command — errexit with
pipefail does that on a failure — the call returns the status the command left and adds
a text item saying the shell exited; the next call into that slot opens a new pane.

`--backend` selects the multiplexer. The default, `auto`, detects it at startup (see
[Running under herdr](#running-under-herdr)); `tmux` or `herdr` forces one. The tools are
the same under either: no tool, argument or response says which multiplexer is running.

`--channel` enables Claude Code channel mode. See the [Channel mode](#channel-mode)
section below.

There are no MCP resources and no tool-group switch: the server registers one surface of
fourteen tools and nothing else.

## Running under herdr

The server also runs inside herdr, the terminal multiplexer, with the same
fourteen tools and the same slots. Nothing in the tool surface changes; slot 1 opens beside
the agent's herdr pane exactly as it does beside a tmux pane.

**Detection.** With `--backend auto`, each multiplexer's claim is read from the
environment: tmux sets `TMUX_PANE`, herdr sets `HERDR_ENV=1` and `HERDR_PANE_ID`.

- One claim present: that multiplexer is used, unless the check below disproves it — the
  claimed pane's shell is found and is not an ancestor of this process, which is what a
  variable inherited by an app launched from a pane looks like. Then there is no window.
  When the check cannot run (no `TMUX` or `HERDR_SOCKET_PATH` naming a server, the
  multiplexer not answering), the claim is believed. A server started outside its pane's
  process tree on purpose should pass `--backend tmux` or `--backend herdr`.
- Both present — a herdr started from a tmux pane, or the reverse, passes the outer
  multiplexer's variables down — and each claim is checked: the claimed pane's shell must
  be an ancestor of this process. The nearest verified one wins, since the innermost
  multiplexer is the one whose window holds the agent.
- Neither verified, or no claim at all: tmux with no window. Visible slots are refused
  with a message saying so, and isolated slots still work.

**Requirements.** herdr 0.9.5, the version this release is tested against. Put `herdr` on
`PATH`, or its location in `HERDR_BIN_PATH`. The server reaches the herdr instance it
runs in through the `HERDR_SOCKET_PATH` herdr sets in its panes.

**tmux stays required for isolated slots.** herdr has no pane that nobody can see, so an
isolated slot runs on a private tmux server even under herdr, with no window and no client
attached. Without tmux on `PATH`, an `isolated: true` request fails. Slots beside the
agent and window slots are herdr panes and keep working.

**Window slots are herdr tabs.** `window: true` creates an unfocused tab in the agent's
workspace, labelled `agent:N`. A rename runs only while the slot's pane is the only pane
in its tab. Closing the slot closes the pane, and herdr removes the tab once it is empty.
A window slot the user moves with `herdr pane move` keeps its id, so the server still finds
it and it is still a window slot.

**Where slot records live.** tmux keeps them as pane options. herdr has no equivalent, so
the server writes them to a state file, one per herdr instance:

```
$XDG_STATE_HOME/tmux-mcp/herdr/<sha256 of the herdr socket path>.json
```

`$XDG_STATE_HOME` defaults to `~/.local/state`. The file is
`{"version": 1, "panes": [{"pane_id", "terminal_id", "owner", "slot"}]}`. A record counts
only while herdr still lists that pane with the same terminal id, so a restarted herdr that
reuses pane numbers never hands a slot a stranger's pane; stale records are dropped on the
next read. Writes take a file lock and replace the file atomically, so several servers can
share one herdr. A file that does not parse is moved aside to `<name>.json.corrupt-<unix
time>` and the server starts with no records; the panes those records named are then left
alone, like any pane the user opened.

The [grid layout](#grid-layout-every-slot-in-view) needs two facts herdr has no place for:
which agent opened each helper, and which agents have grid mode on in which tab. They live
beside the records, in `<sha256 of the herdr socket path>.layout.json`. To lay a tab out,
the server moves its slot panes to a holding tab and back in grid order, then restores
focus. When the cursor is in a slot pane of a tab that is not in view, the tab is left
as it is and the response says so.

[Slot ownership](#slot-ownership-each-agent-session-has-its-own-slots) needs a third file:

```
$XDG_STATE_HOME/tmux-mcp/herdr/<sha256 of the herdr socket path>.owners.json
```

It names the agent session that owns each pane, and the slot's kind. Only 2.3.0 and
later read or write it, so the records file and the layout file keep their 2.2.0 shapes.
Like the records file, it takes the file lock and is replaced atomically.

**Restored sessions.** When herdr restores a saved session, it recreates panes with new
terminal ids. The records for the old ones no longer match, so restored helper panes are
unmarked — they count as the user's, and the server opens fresh panes rather than reusing
them.

## Channel mode

tmux-mcp can act as a [Claude Code channel](https://code.claude.com/docs/en/channels),
pushing terminal events into your session proactively — without a pending tool call.

Start with `--channel`:

```bash
claude --channels server:tmux-mcp
```

Or via `.mcp.json`:

```json
{
  "mcpServers": {
    "tmux": {
      "command": "tmux-mcp",
      "args": ["--shell-type", "zsh", "--channel"]
    }
  }
}
```

When a trigger fires during `watch-pane` or `start-and-watch`, the tool result is returned
as usual **and** a `notifications/claude/channel` notification is pushed. Claude sees the
event even while working on something else.

Channel notifications include:
- `content`: human-readable event summary, e.g. `slot 2: exit — process exited (code 1)`
- `meta.slot`: which helper slot fired — the same number every tool takes
- `meta.event`: trigger type (`exit`, `error`, `user_input`, `timeout`, etc.)
- `meta.detail`: explanation
- `meta.exitStatus`: `exited`, `running` or `unknown`, for the command the latest
  `start-and-watch` started in the slot
- `meta.exitCode`: present only when the code is known: that command's code, or the
  status of a pane whose process exited. Never a guessed 0
- `meta.isAlive`: whether the pane's process is still running

Without `--channel`, no channel capability is declared and no notifications are sent.

## Development

**Prerequisites:** Go 1.26.1+, tmux 3.2+ (the suite runs on tmux 3.8); herdr 0.9.5 for
the herdr scenarios, which are skipped without it

```bash
go build -o tmux-mcp .
go test -short ./...   # skip tests requiring tmux
go test ./...          # full suite (tmux must be running)
```

**Project structure:**

| File | Purpose |
|---|---|
| `main.go` | MCP server setup, flags, tool registration |
| `detect.go` | Startup choice of multiplexer: the environment claims, the ancestry check, the `--backend` flag |
| `backend_tmux.go` | The tmux `Backend`: every tmux invocation in the program lives here |
| `backend_herdr.go` | The herdr `Backend`: every herdr invocation lives here; isolated slots are handed to a private tmux server |
| `herdr_registry.go`, `herdr_lock_*.go` | The herdr slot-record state file, its witness check, and the file lock that serialises writes |
| `herdr_owners.go` | The herdr owners file: which agent session owns each slot, and its kind |
| `session.go` | The agent session: the parent process's pid and start time, and the refusals when it cannot be read or has ended |
| `tracked_run.go`, `run_dir_*.go` | `start-and-watch`'s exit status: the per-slot record of the started command, its hooked and wrapper paths, and the sweep of run directories left by dead servers |
| `shell_integration.go`, `shellhooks/` | The prompt hook: the zsh, bash and fish bootstraps, the environment a spawned pane starts with, the per-pane lock, and the sweep of slot dirs left by dead servers |
| `exec_hooked.go` | `execute-command` on the hooked path: when a command can be typed bare, and the wait for the hook's status |
| `exit_history.go` | Exit codes from the shell's history for panes the server did not start |
| `transcript.go` | Cutting a command's output out of the pane: the 1000-line window and its notes |
| `pane_pages.go` | `capture-pane` `lines` and `offset` reads |
| `list_panes.go` | `list-panes`, its refs, and `open-pane` `borrow` |
| `agent_tools.go` | Thirteen of the tool registrations and their handlers |
| `helper_panes.go` | Helper-pane policy: slot resolution, reclaim, placement, ownership marks, teardown, waiting for a shell and confirming typed input landed, `execute-command`'s run-and-wait |
| `pane_arg.go` | The shared `slot`/`isolated` argument parser, the retired-argument rejection, and the response types |
| `channel.go` | Channel mode: `ChannelEmitter`, notifications, instructions |
| `triggers.go` | `NotificationMode`, `Trigger`, `monitorPane` loop, `parseTriggers`, `WatchResult` |
| `watch_backend.go` | The time limit of every look a watch takes at its pane |
| `screenshot.go` | xterm.js rendering for `screenshot-pane` |
| `process.go` | `PaneState` struct, `GetPaneState` (OS dispatch) |
| `tty_darwin.go`, `tty_linux.go`, `tty_other.go` | Terminal line-discipline probe: whether the line editor is reading, and how many typed bytes are still unread |
| `process_darwin.go` | macOS: `sysctl kern.proc.pid`, `wmesg ttyin` detection |
| `process_linux.go` | Linux: `/proc/wchan`, `/proc/syscall` detection |
| `process_other.go` | Stub for other platforms (`WaitingForInput` always false) |

| Test file | Covers |
|---|---|
| `contract_test.go` | The wire contract: no schema declares a retired argument, no response carries an identifier, retired arguments are refused rather than ignored, `created` and `isolated` appear on exactly the right tools |
| `isolated_test.go` | Invisible slots: round trip, namespace isolation, the fixed kind, duplicate healing, orphan reaping |
| `reading_test.go` | The four reading tools do not create, with the pane-count control that proves the probe can see a pane appear |
| `slot_tools_test.go` | Slot resolution per tool, ownership-aware clearing, records living in tmux rather than in this process |
| `pane_safety_test.go` | Idle-shell detection, attribution of every pane the server makes |
| `readiness_test.go` | A new pane is not typed into until its shell's line editor is reading |
| `reclaim_test.go` | An unmarked user shell is never taken; a busy or TUI pane is never reclaimed; slot 1 survives a server restart |
| `placement_test.go` | The placement table, slot by slot |
| `shell_input_test.go` | Shells without a line editor or with an unknown name, C-c into a busy shell, named keys and multi-line text never reported as unsent, a reclaimed pane's directory, a new pane with no record |
| `exec_shell_test.go` | The exit status follows the pane's real shell under tmux and herdr, whatever `--shell-type` says; an unreadable status ends the wait with -1 |
| `server_gone_test.go` | A multiplexer server that is gone counts as a pane that is gone, under tmux and herdr; an isolated slot whose shell exits with its last pane ends its call |
| `strict_readiness_test.go` | A banner then a quiet rc is not a prompt; a slow rc never loses a retried command; a pane that never gets ready is closed; a failed reclaim is unslotted; an unstarted command is never typed twice; an editor switched back on still waits; canonical shells are never reclaimed |
| `detect_test.go`, `detect_probe_test.go` | The detection rule: both claims present, and a lone claim the ancestry check disproves or cannot run |
| `backend_herdr_test.go`, `herdr_send_test.go` | The same scenarios against a private herdr session (skipped without herdr); text starting with a dash |
| `herdr_registry_test.go`, `herdr_unit_test.go` | The state file's witness, locking, snapshot under the lock, write-only-on-change and corrupt-file recovery; key-name mapping; error text naming no multiplexer |
| `helper_panes_test.go`, `pane_arg_test.go` | Policy and argument-parsing units |
| `session_test.go`, `session_slots_test.go` | Session ownership: a nested agent, a new session in the same pane, a reconnect, records from older servers, the herdr owners file |
| `window_slots_test.go` | Window slots under tmux and herdr: focus, fixed kind, titles and literal names, closing beside a user pane, the grid ignoring them |
| `exit_status_test.go`, `tracked_run_test.go` | `exitStatus` and `exitCode` per slot kind and shell, the wrapper's limits, stale and replaced records, the run-directory cleanup |
| `lost_status_test.go` | A status that is absent, forbidden or senseless, or whose pane is gone, ends the watch with a detail that says so; late codes, long commands, waiting reads and a multiplexer out of reach are not taken for one |
| `watch_look_test.go` | A watch on a multiplexer that hangs ends close to its timeout, one slow look ends nothing, a cut-off look leaves no process behind, and the cursor's row is read by itself |
| `send_submit_test.go`, `send_submit_fresh_test.go` | `submit` values, a scrolled pane, no tty probe, a continuation prompt, a fresh pane never reported as "not run" |
| `wait_cap_test.go` | The 1500-second cap, the clamp notes and refusals, `run-in-repl`'s deadline on read errors, progress only with a token |
| `capture_screens_test.go` | A full-screen program's capture with `lines`, and herdr captures while a pane prints |
| `probe_test.go` | The tmux and herdr behaviour this release depends on, pinned as tests |
| `e2e_test.go`, `scenarios_test.go` | MCP client harness, individual tools, multi-step scenarios including channel mode |
| `missing_tests_test.go`, `process_test.go`, `screenshot_test.go` | Review-driven gap coverage, OS process inspection, renderer |
| `oneshot_test.go`, `fish_hook_test.go`, `partb_unit_test.go` | The one-shot form and fish slots type the bare command; `start-and-watch` does too; `run-in-repl` prompt patterns lose trailing spaces |
| `pane_pages_test.go`, `watch_window_test.go`, `overlimit_test.go` | `capture-pane` pages join back into the output; the 1000-line window on watches; output over the history limit and its lost-rows note |
| `cross_backend_test.go`, `one_contract_test.go` | The same output gives the same result fields on tmux and herdr; no description, note or error names a multiplexer |
| `borrow_test.go` | `list-panes` and `borrow` on both multiplexers; a borrowed pane survives duplicate healing and `close-pane` `"all"` |
| `exit_history_test.go`, `history_exit_test.go` | History lookup units; exit codes from history in a borrowed pane, live (opt-in) |
| `submit_confirm_test.go`, `stress_test.go` | `send-keys` confirmation past autosuggestions and transient prompts; parallel slots keep their own results; a busy slot types nothing |

## Troubleshooting

### execute-command returns exit code -1 with timedOut false

The command finished, but its exit status could not be read; the result's second text
says so. The causes differ by path:

| Path | Cause |
|---|---|
| A pane the server did not start, such as a borrowed one | The shell's history held no finished record of the command within 1500 ms: the shell filters that command out, or stopped recording ([Limits](#limits)) |
| Wrapper path | The pane's shell could not be identified and `--shell-type` names the wrong wrapper for it (`--shell-type=fish` for a fish pane, `bash` or `zsh` for any other), or something removed or overwrote the status file under `/tmp` while the command ran |

### A call answers "the slot is busy with another call, and nothing was typed"

Another call was still working in that slot when this one's wait ran out. Nothing was
typed, so it is safe to send the same call again, or use another slot for work in
parallel.

### The output says "earlier lines: capture-pane offset=N"

The output is longer than the 1000 lines a result holds. Read the rest with the offset the
note names, and keep following each page's `earlierOffset`:

```json
{"tool": "capture-pane", "params": {"slot": 2, "offset": 1000}}
```

If the note says the start of the output is gone, the pane's history was too short to
keep it ([Limits](#limits)). Raise the session's `history-limit`, or run the command in an
isolated slot, which keeps 200000 lines.

### A tool says "slot N does not exist"

The four reading tools do not open panes. Open the slot first with `open-pane`, or run
something in it with `execute-command` or `start-and-watch`, then read it. `list-slots`
shows every slot this agent currently has.

### A call comes back with created: true when you expected a running process

The pane that was in that slot is gone — usually the user closed it — and the process died
with it. `created: true` is the only signal you get, so treat it as "restart whatever was
running there".

### start-and-watch times out without firing

The readiness pattern never appeared in the output. Check what the pane actually printed
with `capture-pane` on the same slot, and test the regex against that before putting it
back in `start-and-watch`.

### A request is refused with "… is not accepted; address the pane by slot"

The call carried a pane, window or session identifier. This server has no such argument:
use `slot`. The refusal is deliberate — an ignored identifier would send the call to slot
1 and report success.

### send-keys answers submit: "unconfirmed"

The Enter was sent, and the shell showed no sign either way. Do not send the line again
yet: it may already be running. Read the pane first:

```json
{"tool": "capture-pane", "params": {"slot": 2, "lines": 20}}
```

If the line is still sitting at the prompt, or the pane shows a continuation prompt such
as `quote>`, finish or clear it before you resend.

### start-and-watch returns exitStatus "unknown"

The server could not know the code. The usual causes:

- the command was typed into something other than the pane's shell at its prompt (ssh, a
  REPL, csh);
- the server did not start the pane, and its shell's history held no record;
- another command started in the slot during the watch;
- the server restarted since the command started.

The [limits table](#watch-results-and-exit-status) lists every case. Start the command again with
`start-and-watch` from a shell prompt in a slot the server opened to get a code.

### cd or export in start-and-watch did not stick

In a slot the server started, `cd` and `export` persist. They end with the command only on
the wrapper path: a multi-line command, a shell other than zsh, bash or fish, or a pane
the server did not start without history records. Change the slot's shell with
`send-keys` there:

```json
{"tool": "send-keys", "params": {"slot": 1, "keys": "cd services/api && source .venv/bin/activate", "enter": true}}
```

### A wait stopped at 1500 seconds

Every wait is capped at 1500 seconds; `timeoutClamped: true` or the clamp note says the
value you sent was larger. The command is still running in its slot. Call `watch-pane` on
the same slot to keep waiting.

### After upgrading, an old pane titled "agent" sits beside the new slot 1

The old pane was opened by a 2.2.0 or older server and belongs to no session, so 2.3.0
never reuses or closes it. Close it by hand, once per window. Panes left by a Claude Code
session that has ended stay on screen the same way.

### list-slots is empty after restarting Claude Code

A new Claude Code session is a new agent session, even in the same pane, so it sees none
of the old session's slots. Close the old panes by hand, or leave them for the user. A
`/mcp` reconnect keeps visible slots; if a reconnect loses them, check that the MCP config
launches `tmux-mcp` directly rather than through a wrapper script.

### Opening a slot fails with "cannot identify the agent session that started this server"

The server could not read the start time of the process that launched it, so it cannot
name the session that would own a visible slot. Pass `isolated: true` with a slot number;
isolated slots do not depend on the session.

### pane-state reports waitingForInput=false when a prompt is visible

On Linux, some shells use `select()` or `poll()` rather than blocking `read()`, so
`/proc/wchan` shows `ep_poll` instead of `n_tty_read`. The tool falls back to
`isAlive: true, waitingForInput: false`. Use `idle:N` as a complement when precise input
detection is required.

### MCP client does not see the tools

The binary path in the MCP config is wrong or the binary is not executable.

```bash
chmod +x /path/to/tmux-mcp
/path/to/tmux-mcp --help    # verify it starts
```

## Bundled agent skill: tmux-control

The repo ships a Claude Code project skill at `.claude/skills/tmux-control/` that teaches
an agent to drive **raw tmux from the shell** — a different capability from this MCP
server, not an overlapping one.

Use the MCP tools whenever a slot will do: they are safe beside the user, they monitor,
and they never hand out a raw identifier. Reach for the skill when a task genuinely needs
tmux itself — layouts, windows, sessions, other people's panes, or anything this server
deliberately does not expose. That is also the migration path for anyone who used the
raw-tmux tool group removed in v2.0.0; see `CHANGELOG.md`.

The skill's guidance is empirically verified on tmux 3.6a and was refined through blind
multi-model review (see `.claude/skills/tmux-control/evals/`).

## License

MIT
