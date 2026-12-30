# Changelog

All notable changes to tmux-mcp are documented here.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed

- **A watch with the `exit` trigger ran to its timeout when the command's exit status was
  lost.** The status file was missing, could not be opened or held no number, or the
  command replaced or killed the slot's shell. `start-and-watch` and `watch-pane` now end
  with the event `exit`, `exitStatus: "unknown"` and `exitCode: null`, and the detail says
  what the server saw:
  - `the shell is at its prompt; the command's exit code could not be read`, once the
    shell has been back at its prompt for 2 seconds with no status. A command that still
    waits in a read under a prompt that looks like the shell's gets this answer too, and a
    later `watch-pane` can give its code once the read is answered;
  - `the command ended; its exit code could not be read`, when a status was written and is
    not readable;
  - `the pane is gone; the command's exit code could not be read`, once the multiplexer has
    said for 2 seconds that the pane does not exist, or has not answered while the pane's
    shell has ended. A watch on a pane with no tracked command ends then too, with `the
    pane is gone`.
- **A timeout can say that the status is missing.** When the shell waits for input at the
  deadline and the command has no readable status, the timeout detail adds `; the
  command's exit status is missing or unreadable, so it may have ended or may be waiting
  for input`. This is what a watch gives when the command changed the prompt, so that the
  server does not recognise it.
- **A watch on a multiplexer that hangs ran past its timeout**, for as long as the
  multiplexer hung. While it watches, no single look at the pane takes longer than 10
  seconds now, and the watch ends close to its timeout. A multiplexer that hangs just as
  the output is read back, at the very end of a watch, can still hold the call until it
  answers. When the multiplexer already hangs before the watch begins, `watch-pane`
  fails with `the terminal multiplexer did not answer`. `start-and-watch` does so when it
  hangs right before the command is typed, and types nothing.
- **A timeout says when the multiplexer did not answer.** A watch goes on while the
  multiplexer is out of reach. When the last look before the timeout got no answer, the
  detail adds `; the terminal multiplexer did not answer`.
- Closing a slot during a watch gave the detail `another command was started in the slot`,
  although none was. The detail now says so only when one was.
- A code from the shell's history that arrived just after the `exit` trigger had given up
  came with the detail `the command ended; its exit code could not be read`. The detail
  now names the code.

## [2.4.2] — 2026-12-06

### Fixed

- **A new slot could show the wrapper line instead of the command.** Rarely, on a new
  slot, the server read the shell's input state at the moment it was not yet settled:
  bytes still queued, a probe that did not answer, or a moment out of the line editor.
  The call then fell back to the 2.3.0 wrapper line
  (`printf '' > /tmp/tmux-mcp-….start; …`), which the pane showed. `execute-command` and
  `start-and-watch` now read the input state again until it settles, inside the call's
  time. If it has not settled when that time runs out, the call fails with `the shell
  did not become ready to read input, so nothing was typed`, and nothing is typed.
- Four cases still run a command inside the wrapper, because the command cannot be typed
  as it is there. In the first two, an `execute-command` result carries a note that says
  why:
  - **The slot's shell hook is not installed**, for example because a startup file
    replaces the prompt hook. The note is `the slot's shell hook is not installed, so the
    command ran inside a wrapper the pane shows; check that the shell's startup files do
    not replace the prompt hook`.
  - **The shell reads input in canonical mode.** This means its line editor is off: either
    it was started without one, or it reads in canonical mode for 150 ms in a row, as it
    also does while a `read` waits. The note is `the slot's shell is reading input with
    its line editor off, or with a read waiting, so the command ran inside a wrapper the
    pane shows; switch the line editor back on to have commands typed as they are`.
  - **The server cannot read the pane's terminal state at all** for 3 seconds. This is the
    same budget the readiness check gives such a pane.
  - **A command that is not one line that parses:** several lines, a heredoc, a trailing
    backslash, or a line the shell rejects.

## [2.4.1] — 2026-12-06

### Fixed

- **A command's output on a new slot could start with the prompt and the command line.**
  When a new slot's shell had not drawn its first prompt by the time the command was
  typed, as fish sometimes had not, the pane read before typing was empty. The server
  then could not find the command line and took the pane for cleared: `output` held the
  prompt and the command (`false` returned `user@host ~> false`), `totalLines` was
  `null`, and the note `the start of the output is no longer in the pane's history`
  followed. The server now finds the command line in such a pane as its first line that
  ends with the command. The note still follows when the command line really is gone
  from the history.

## [2.4.0] — 2026-12-02

Fourteen tools: the thirteen of 2.3.0, unchanged in name, plus `list-panes`. New optional
arguments and new response fields; no argument or field was removed. The 2.3.0 contract
fields keep their meaning: `exitStatus` (`"exited"`, `"running"`, `"unknown"`),
`exitCode`, `timeoutClamped`, and slot ownership.

### Added

- **The pane shows only the command you sent.** `execute-command`, `start-and-watch` and
  the one-shot `execute-command` form (`isolated: true` with no slot) type the command as
  it is, then Enter. The 2.3.0 wrapper line (`printf '' > /tmp/tmux-mcp-….start; { ( trap
  … ) … } | tee …`) and the `. /tmp/tmux-mcp-r-…/run` line with its `$ <command>` marker
  are gone from slots the server starts. The server reads the output from the pane
  itself. It returns as soon as the command ends, with `exitCode` (`execute-command`) or
  `exitStatus` and `exitCode` (`start-and-watch`, `watch-pane`). While the command runs,
  `capture-pane` reads its output at any time. This works in zsh, bash (3.2 included) and
  fish. `run-in-repl` already typed its input as it is, and still does.
  - A prompt hook reports each command's end. It reaches a pane through the environment
    the server starts the pane with: `ZDOTDIR` for zsh, `PROMPT_COMMAND` for bash,
    `XDG_DATA_DIRS` for fish. The user's own rc still runs in full, and the hook counts
    the pane as ready only at the first prompt, after that rc. In zsh and bash the rc
    runs before the hook installs; in fish the hook file is read before
    `config.fish`.
  - A pane the server did not start has no hook. There the exit code comes from the
    shell's history when it holds a finished record of the command (see *Exit codes from
    history* below). Otherwise `start-and-watch` reports `exitStatus: "unknown"` with
    `exitCode: null`, and `execute-command` returns `exitCode: -1` with its unreadable
    note.
  - The 2.3.0 wrapper stays as the last fallback: for a multi-line command, a heredoc, a
    line that ends in a backslash, a line the shell would not parse, and a shell without
    the hook (one that is not zsh, bash or fish, or whose hook did not install).
- **`list-panes`, the fourteenth tool.** It lists every pane in the agent's own window or
  tab, top to bottom, then left to right. Each entry has:
  - `ref`: a name such as `"p3"`. It names that pane for the server's lifetime and is
    never reused. A pane whose process changes gets a new ref.
  - `role`: `self` (the agent's own pane), `slot` (one of this session's slots),
    `other-agent-slot` or `user`.
  - `slot` and `kind` (`beside`, `window`, `isolated`, `borrowed`) for this session's
    slots.
  - `state`: `idle` (its shell at a prompt), `running` or `agent`.
  - `command`: the foreground program. `agent`: the coding agent running there, when
    one is.
  - `cwd`: the working directory.
  - `screen`: the visible text. `screen: false` leaves it out.

  No multiplexer pane id appears. Outside a terminal pane the call fails with
  `list-panes needs the agent to run inside a terminal pane`.
- **`open-pane` takes `borrow: "pN"`.** It lends a user's pane from `list-panes` to this
  session as a slot: the `slot` given, or the lowest free slot from 2. The result carries
  `borrowed: true`. Nothing is typed into the pane, and its title stays the user's. The
  checks run again at borrow time. A borrow is refused when the pane is:
  - the agent's own pane (`pane pN is this agent's own pane`);
  - another agent's slot (`pane pN belongs to another agent`);
  - already one of this session's slots (`pane pN is already slot N`);
  - running an agent (`pane pN is running an agent (…); only a pane at a shell prompt can
    be borrowed`);
  - busy (`pane pN is running …; borrow it when it is back at a prompt`).

  An unknown ref, a pane no longer in the window, or a pane whose process changed gives
  `pane pN is gone; call list-panes again`. A taken slot gives `slot N is already open;
  close it first or borrow into another slot`. `isolated`, `window` and `layout` are
  refused beside `borrow` with `borrow takes a pane as it is; <name> does not apply`.
- **A new owner kind, `borrowed`.** `list-slots` reports such a slot with
  `origin: "borrowed"`. `origin: "adopted"` keeps its 2.3.0 meaning: a shell an older
  version took over. A borrowed pane is never killed, never sent C-c and never swept,
  on either multiplexer. `close-pane`, for its slot or for `"all"`, releases it with
  `action: "released"`: the marks are cleared and no key is sent. When the server
  restarts, it leaves the pane as it is.
- **`capture-pane` reads long output by page.** The unit is the line: rows the terminal
  wrapped are joined, on both multiplexers.
  - `lines: N` alone returns the last N lines (at most 1000).
  - `offset: N` returns a page of `lines` rows (default and at most 1000) that ends N
    rows above the pane's last row; 0 is the bottom. Offsets count rows. When a page
    starts inside a wrapped line, `partialFirstLine` is `true`, with a note.
  - Both forms add `offset`, `rows`, `totalLines` (the rows the pane holds),
    `hasEarlier` and, when there is more above, `earlierOffset` to `structuredContent`,
    with the note `earlier lines: capture-pane offset=N`. When the pane printed during
    the read, the note `the pane printed while it was read; offsets may have moved`
    comes too.
  - Offset reads are plain text; `colors` applies only without `offset`. An offset read
    of a full-screen program is refused, and a negative offset is refused with `offset
    must be 0 or more`.
- **Command results say where the output sits.** `execute-command` returns at most the
  last 1000 lines of output, whichever way the command ran, the wrapper fallback
  included, with `totalLines` (the whole output's line count while its
  command line is in the pane's history, `null` once it is not),
  `hasEarlier` and `earlierOffset`. When the output began above those lines, the note
  `earlier lines: capture-pane offset=N` names the read for the rest. The one-shot form
  adds `totalLines` only, since its pane is gone. `start-and-watch` and `watch-pane`
  carry the same three fields and the same note, over what the pane printed during the
  watch.

### Changed

- **Commands run in the slot's own shell.** In a slot the server started, `cd`,
  `export`, `set -e`, `trap` and background jobs act on the slot's shell and last into
  later commands. This reverses 2.3.0, where `start-and-watch` ran its command in a
  subshell. `exit` ends the slot's shell: the result reports `exitStatus: "exited"` with
  the code and the note `the pane's shell exited when the command ended, so the pane is
  gone; the next call into this slot opens a new one`. A command on the wrapper path
  still runs in a subshell (under fish, in a child `fish`).
- **History expansion is off in slots the server starts.** bash and zsh leave a `!`
  in a command as it is. zsh spelling correction is off too, and
  `PROMPT_EOL_MARK` is empty.
- **`PAGER=cat` and `GIT_PAGER=cat` in slots the server starts.** A user who types
  `git log` in a visible slot gets no pager there.
- **`capture-pane` `lines: N` means the last N lines.** Wrapped rows are joined, and
  blank rows at the bottom are dropped. The result is identical on tmux and herdr. In
  2.3.0, tmux returned N history rows plus the whole screen, and herdr returned N − 1
  rows.
- **`send-keys` `enter: true` confirms past autosuggestions and transient prompts.** The
  input row may lose what the line editor drew after the typed text, such as a
  zsh-autosuggestions suggestion or a transient right prompt. That no longer turns a
  line that ran into `submit: "unconfirmed"`.
- **`run-in-repl` ignores trailing spaces in `promptPattern`.** The screen is read with
  each line's trailing spaces trimmed, so `">>> "` now matches. An escaped space is kept.
- **A second call into a busy slot types nothing.** `execute-command` and
  `start-and-watch` wait for the call already working in the slot. When their own wait
  ends first, they answer `the slot is busy with another call, and nothing was typed;
  try again`. `capture-pane` waits up to 3 seconds for the same lock.
- **A call into a slot still running this server's earlier command types nothing.** When
  a command `execute-command` left running at its timeout, or the command the latest
  `start-and-watch` started, still runs, `execute-command` and `start-and-watch` answer
  `the slot is busy: an earlier command is still running in it, and nothing was typed;
  wait for it to end with watch-pane, or interrupt it with send-keys`. In 2.3.0 the new
  command was typed into the running one's input. Neither tool renames a window slot
  for a call it refuses.
- **`execute-command` types the bare command into a program in front of the shell.** In a
  slot whose foreground is a program the user or the agent started some other way, such
  as ssh or a REPL, the command goes in as it is, as that program's input, never wrapped.
  The output is what the pane printed until it stopped changing for 500 ms; `exitCode` is
  -1, with the note `the command was typed into the program running in the slot, not into
  its shell, so there is no exit code; the output is what the slot printed until it
  stopped changing`. 2.3.0 typed its wrapper line there. `start-and-watch` types the bare
  command there, as in 2.3.0.
- **Isolated slots no longer inherit `HERDR` variables or an outer `TMUX`.** The isolated
  server's global environment loses every variable with `HERDR` in its name, whatever its
  prefix (`HERDR_ENV`, `_HERDR_CONT_OWNER`), and any inherited `TMUX` and
  `TMUX_PANE` before each isolated session is created. A tool started in an isolated
  slot used to take the agent's pane as its own. tmux still sets `TMUX` and `TMUX_PANE`
  for each isolated pane, to that pane.

### Limits

- **tmux history.** Panes the server spawns on its isolated server keep 200000 lines of
  history. Window and beside slots in the user's session keep that session's
  `history-limit` (2000 by default) on tmux 3.8, where a pane follows its session's
  value for as long as it lives.
- **herdr history.** herdr's scrollback is server-wide: `[advanced]
  scrollback_limit_bytes`, 10 MB by default. That held about 19 000 rows of short lines
  when measured (`seq 1 60000` left 19 225–19 528 rows). Pages are read from any row
  without scrolling the user's view, at about 85 ms per 1000-row page (measured, the
  whole `capture-pane` call).
- **Output over the history limit.** When a command prints more than the pane keeps,
  the result says so: `the command printed more than the pane's history keeps; the
  first N rows of its output are gone` on tmux 3.8 and later, where the count is known,
  and `…; the start of its output is gone` on older tmux and on herdr, where it is not.
- **Exit codes from history.** In a pane the server did not start, such as a borrowed
  pane, the exit code comes from the shell's history database (Atuin) when the pane's
  shell records into it, and `atuin` and `sqlite3` are on the server's `PATH`. The
  shell must be zsh, bash or fish, at its prompt. The command counts as ended when the
  shell is back in the foreground. The server then waits up to 1500 ms for the finished
  record. Measured under load, the record took at most 1.05 s (median 35–210 ms). When
  no record arrives in that time, `start-and-watch` reports `exitStatus: "unknown"` with
  `exitCode: null` and the detail `the command ended; its exit code could not be read`;
  `execute-command` returns `exitCode: -1` with its unreadable note. Without these
  tools, such a pane takes the wrapper path.

### Fixed

- **A command was typed into a question a shell asked before its first prompt.** A
  startup file that asks with `read -q`, as zsh's `compinit` does when it finds
  completion directories others can write, holds the terminal out of canonical mode the
  way a line editor does. The server took it for a prompt, and the first key it typed
  answered the question. A line editor turns echo off and a key read leaves it on, and
  the server now tells them apart by that. It types nothing into such a shell. A new
  slot whose shell is still asking when the wait runs out is closed, and the call fails
  with `the shell did not become ready to read input, so nothing was typed; it is
  waiting for a key press, …`.
- **`capture-pane` `lines` was one line short on herdr.** `lines: 5` returned 4 lines.
- **`run-in-repl` with `promptPattern: ">>> "` timed out.** The trailing space never
  matched the trimmed screen.
- **`send-keys` answered `"unconfirmed"` on a herdr window slot although the line ran.**
  The cause was an autosuggestion drawn after the typed text, and, on a herdr beside
  slot, a suggestion that wrapped onto the row below.

## [2.3.0] — 2026-12-02

Same thirteen tools. New optional arguments and new response fields; no argument or field
was removed.

### Added

- **`window: true` on the six creating tools.** `open-pane`, `send-keys`, `run-in-repl`,
  `execute-command`, `start-and-watch` and `write-to-display` can open a slot in a window
  of its own: a new tmux window in the agent's session, inserted right after the agent's
  window, or a new herdr tab in the agent's workspace. The user's focus does not move,
  and the agent's window gains no pane. A window slot needs a slot number and is reached
  by that number alone, like any other slot. The window is named `agent:N`, or
  `agent:N · <label>`. `start-and-watch` and `execute-command` rename it
  `agent:N · <command>`, cut to 32 characters, but only while the slot's pane is alone in
  its window or tab. Titles reach tmux literally, so `#(…)` in a label or a command never
  runs. `window: true` with `isolated: true` is refused, as is `window: true` with no
  slot, and `window: true` outside a terminal pane (`use isolated: true`). The four
  reading tools, `close-pane`, `list-slots` and `notify` refuse `window`.
- **`open-pane` takes `label`.** A short name shown with the slot number: in the window
  or tab name of a window slot, and in the pane title of a slot beside the agent
  (`agent · <label>` for slot 1, `agent:N · <label>` for the others). It is cut to its
  first line, its control characters become spaces, and a result over 40 characters is
  refused. `label` on an existing visible slot renames it. An isolated slot refuses it
  with `label applies to visible slots`.
- **`start-and-watch` reports the exit status of the command it started.** `WatchResult`
  gains `exitStatus` (`"exited"`, `"running"` or `"unknown"`) and `exitCode`, an integer
  only when `exitStatus` is `"exited"` and `null` otherwise. The code is never a guessed
  0: when the server cannot know it, the status is `"unknown"`. Both fields describe the
  command the latest `start-and-watch` started in the slot, in this server process, and
  nothing typed after it. `watch-pane` reports the same two fields. The `exit` trigger
  now also fires when that command ends, with the detail `the command exited with code
  N`; a pane whose process exits gives `the pane's process exited`. Channel
  notifications carry `meta.exitStatus`, and `meta.exitCode` only when the code is known.
- **`start-and-watch`'s `pattern` is optional.** With no pattern the watch ends on its
  triggers, by default when the command exits or prints an error.
- **`send-keys` reports what became of the Enter.** The response gains `submit`:
  `"none"` when `enter` was false, `"sent"` when the keys went to something other than
  the pane's shell at its prompt (a REPL, a TUI, ssh, a busy shell) or were key names,
  `"confirmed"` when the shell showed it accepted the line, and `"unconfirmed"` when it
  showed nothing either way. `"unconfirmed"` is a success with a second text item: the
  line may have run, so read the slot with `capture-pane` before sending it again.
- **`WatchResult` carries `timeout` and `timeoutClamped`.** `timeout` is the wait the
  call used, in seconds; `timeoutClamped` is `true` when the requested value was above
  1500.
- **`open-pane` and `list-slots` report `window`.** Together with `isolated` it names
  the slot's kind: a slot with neither is beside the agent. These two tools are the only
  ones that report kind.

### Fixed

- **A nested agent's server leaves its parent's slots alone.** A Claude Code started
  inside a helper pane used to find its parent's record on its own pane and erase it,
  and could list, reuse and close the parent's other slots. Its server now sees none of
  them.
- **`list-slots` lists only this agent session's slots.** It used to list every slotted
  pane in the window, including other agents' slots.
- **`send-keys` never says a line that ran was "not run".** After an Enter, the server
  either confirms the line, or answers `submit: "unconfirmed"`. The only input error left
  is for text sent without Enter that the shell provably never read.
- **Waits are capped at 1500 seconds, and the result says so.** `watch-pane`,
  `start-and-watch`, `run-in-repl` and `execute-command` all stop at 1500 seconds, below
  the 1800-second idle limit MCP clients put on a call, so a long wait comes back as a
  result rather than as a dropped call. A clamped watch says `Timed out after 1500s (the
  longest one call can wait; 3600 was asked for). Watch the slot again to keep waiting.`
  `execute-command` and `run-in-repl` add the text item `<name> was clamped to 1500
  seconds, the longest one call can wait`. `run-in-repl` now returns by its deadline
  even while its reads keep failing.
- **Progress notifications are sent only when the request carried a `progressToken`.**
  Each one carries that token, `progress`, `total` (the timeout) and `message`.
- **A dead pane reads as dead on tmux 3.8.** tmux 3.8 leaves `#{pane_pid}` empty on a
  dead pane, which read as a pane that was gone. The `exit` trigger never fired and
  `pane-state` refused the slot. Both now see the dead pane.
- **`capture-pane` with `lines` no longer mixes the shell's history into a full-screen
  program.** On a tmux pane showing `less`, `vim` or `htop`, `lines: 200` returned the
  normal screen's history above the program's screen. It now returns the program's
  screen only, and a second text item says the history was left out. The first text
  item and `structuredContent` are still the captured text, byte for byte. herdr does
  not report which screen a pane shows, so herdr panes are read as before.

### Changed

- **Slots belong to the agent session, not to the pane.** The agent session is the
  Claude Code process that launched the server, named by its pid and start time,
  together with the agent's pane. A `/mcp` reconnect is the same session, so its
  visible slots (beside and window) are listed and reused. Isolated slots belong to the
  server process and end with it, as before. A new session in the same pane (quit and
  restart, or `--resume`) sees none of the old slots, and a nested agent sees none of
  its parent's. When the server cannot read its parent's start time, visible creation
  is refused with `cannot identify the agent session that started this server; use
  isolated: true`; isolated slots and reads still work.
- **Panes left by older servers or by ended sessions are no session's.** They are never
  listed, reused, reclaimed or closed, `slot: "all"` included. They stay on screen,
  titled "agent" or `agent:N`, and are yours to close by hand. That includes a shell an
  older version took over: `close-pane` used to interrupt and release it, and now
  answers `action: "none"` and leaves it as it is.
- **`start-and-watch` runs its command in a subshell.** Under fish it runs in a child
  `fish`. `cd`, `export`, `source .venv/bin/activate` and `nvm use` therefore no longer
  persist into later commands in the slot. Use `send-keys` to change the slot's shell
  itself. The child fish is non-interactive, so it reads `config.fish` without the
  interactive branch.
- **`execute-command`'s default timeout is 1500 seconds.** It used to wait without a
  limit.
- **A wait that is not a number, or is under one second, is refused.** The refusals are
  `<name> must be a number of seconds` and `<name> must be at least 1 second`.
  `execute-command`'s old `timeoutSeconds: 0`, meaning no timeout, is refused too.
- **`open-pane`'s grid refusal names the kind it is for.** `layout` with `isolated: true`
  or `window: true` is refused with `layout applies to slots beside the agent`. A window
  slot never joins the grid. Two new `layoutDetail` reasons: `the window holds a window
  slot that was moved into it, so no pane was moved or resized`, and `a slot left by an
  earlier session is in this window; close it`.
- **`isolated: false` means the same as omitting it.** Only `true` states a kind. A call
  that echoes `isolated: false` to an isolated slot now reaches that slot instead of
  being refused.
- **herdr keeps slot ownership in a new file.** `<sha256 of the herdr socket
  path>.owners.json` sits beside the slot records and the layout file, which keep their
  2.2.0 shapes. Only 2.3.0 and later read or write it.

### Mixed versions and upgrading

- **A 2.2.0 server still running in another Claude session keeps its old behaviour**
  until that session restarts; a 2.3.0 binary cannot change it. It can still clear a
  slot marker on the pane it runs in, and it still sees every slot in its window. Under
  herdr it can prune layout stamps. That costs grid membership only, a 2.3.0 server
  repairs the stamp when it reuses the slot, and it never touches ownership. The
  exposure ends when the old session restarts.
- **The first call after the upgrade opens a new slot 1 beside the old pane titled
  "agent".** The old pane belongs to no session. Close it by hand, once per window.
- **A `tmux-mcp` launched through a wrapper script loses its slots across
  reconnects.** The server takes its parent process as the agent session, so it sees
  the wrapper, which is new on every reconnect. Launch the binary directly from the MCP
  config.
- **The exit status has limits.** It is `"unknown"` for a command typed with
  `send-keys`; when the pane's shell is not at its prompt or is not bash, zsh, sh, dash,
  ksh or fish (ssh, `docker exec`, a REPL, csh, tcsh); after a server restart between
  the start and the watch; and after `exec` over the shell. In a pane narrower than 64
  columns, part of the typed wrapper line can reach the triggers.

## [2.2.0] — 2026-11-07

Same thirteen tools. `open-pane` gains one optional argument, and its response gains
fields.

### Added

- **`open-pane` takes `layout: "agent-grid" | "default"`.** Grid mode keeps the agent's
  own pane full height on the left and lays its visible slots out on the right in slot
  order, row by row:

  | Slots | Agent width | Right side |
  |---|---|---|
  | 0 | 100% | — |
  | 1 | 50% | one pane |
  | 2–3 | 40% | one column |
  | 4–6 | 30% | 2 rows |
  | 7–10 | 25% | 2 rows |
  | 11 and up | 25% | 3 rows |

  Rows are equal height, and a short last row's panes widen to fill it. The mode belongs
  to the window and to the agent that set it, so one agent setting its mode never erases
  another's, and it survives a server restart.

  In grid mode the grid is re-applied after every visible open, by any of the six tools
  that can open a pane, and after every `close-pane`; closing `"all"` gives the agent the
  full width back and clears the mode. Passing `"default"` turns grid mode off and leaves
  the panes where they are, while omitting `layout` or sending `null` keeps the window's
  mode. A window that never had `layout` keeps today's placement. Focus never moves.
- **The grid never moves a pane the server does not own.** A window holding a user pane,
  a pane an earlier version took over, another agent's helper, or a helper that does not
  record which agent opened it is left as it is: the slot still opens, and the response
  says `layoutApplied: false` with a `layoutDetail` sentence naming the reason. A zoomed
  window is left alone the same way. A window too small for the grid is left as it is
  when no grid fits at all, and gets the grid as far as it fits when the cells come out
  cramped; both report `layoutApplied: false`. `layout` with `isolated: true` is refused
  with "layout applies to visible slots" before anything is created. Any other value is
  refused with `layout must be "agent-grid" or "default", got "<value>"`.
- **`open-pane`'s response carries `layout`, `layoutApplied` and `layoutDetail`.**
  `layout` is the window's mode after the call, `layoutApplied` is `true` in default
  mode and for isolated slots, and `layoutDetail` appears only when `layoutApplied` is
  `false`. Older servers send none of the three, which is how a caller tells whether the
  server supports the grid.
- **The grid works under herdr as well as tmux.** herdr rebuilds the tab through a
  holding tab and puts focus back afterwards. When the cursor is in a slot pane of a tab
  that is not in view, the tab is not rebuilt and the response says so.

### Fixed

- **`capture-pane`'s `structuredContent` is `{slot, content}`.** It used to be `{slot}`
  alone, so a client that shows only `structuredContent` dropped the captured text.
  `content` is the text body byte for byte; the text body itself is unchanged.
- **`screenshot-pane` carries what it returns.** HTML, browser and PNG-fallback results
  carry `{slot, content}`, image results carry `{slot}`, and an error carries no
  `structuredContent`.

## [2.1.1] — 2026-11-06

Same tools, same arguments, same result shapes.

### Fixed

- **`execute-command` no longer hangs when the pane's shell is not the one
  `--shell-type` names.** The exit-status wrapper was spelled for the flag, so a zsh pane
  under `--shell-type bash` wrote an empty status (zsh has no `PIPESTATUS`), a bash pane
  under `--shell-type zsh` never closed its `{ }` group, and the call waited forever.
  Neither tmux nor herdr lets the server choose a pane's shell. The wrapper now follows
  the pane's real shell, read from the pane's own process: one POSIX form for bash, zsh,
  sh, dash and ksh, and a fish form for fish. The command runs in a subshell whose EXIT
  trap records its status, so `exit` and errexit (`bash -e`, `setopt errexit`) cannot
  skip the status write, and errexit still stops the command where it would stop it
  typed directly. The status is moved into place only after `tee` has exited, so output a
  background job prints after the command returns is still in the result.
  `--shell-type` is still accepted, and is now only the fallback for a pane whose shell
  cannot be identified.
- **A status that cannot be read ends the wait.** A status line that is not a number,
  or no status line at all once the command is over and its shell is back at the prompt,
  now ends the call with `exitCode: -1` and `timedOut: false`, and a second text item says
  the exit status could not be read. A long-running command still runs as long as it
  runs.
- **A shell that exits with its command ends the wait.** Under errexit with pipefail, a
  failing command fails the wrapper's pipeline and the pane's shell exits, as it would if
  the command had been typed directly, so no prompt ever came back and the call waited.
  The call now notices the shell is gone, returns the status the command left, and adds a
  text item saying the pane's shell exited; the next call into the slot opens a new pane.
  That includes the last pane of an isolated slot, whose private server exits with it: a
  server that is no longer running now counts as a pane that is gone, under tmux and
  herdr alike.

## [2.1.0] — 2026-11-06

Same tools, same arguments, same result shapes. Three slot defects are fixed, and the
server now runs under herdr as well as tmux.

### Fixed

- **The first command into a new pane is no longer lost to the shell's startup.** A
  pane counted as ready as soon as its shell was in the foreground, which is already true
  while zsh is still sourcing its rc file, and the wait gave up after two seconds. A new or
  reclaimed pane is now typed into only once its line editor is reading input: the tty has
  left canonical mode and has no unread bytes. Shells without a line editor are recognised
  by a settled prompt. Text typed at a prompt is checked to have been read, and the call
  fails, rather than reporting success, when the shell did not take it.
  `execute-command` never types a command twice: when its start marker does not appear, the
  call fails with "the command was not confirmed to start, and it was not sent again".
  Known line-editor shells (zsh, bash, fish, tcsh) count as ready only on a positive
  signal; a zsh with `unsetopt zle` in its rc is never ready on macOS and those calls fail
  after their wait instead of losing the command.
- **An idle helper pane is reused instead of piling up.** A pane this server made that
  lost its slot number (a duplicate-slot race, a failed slot write, a pane from 1.x) was
  never reused and never adopted, so every call opened another one. Such a pane is now
  reclaimed for the requested slot when it is an idle shell, and put back in the server's
  working directory.
- **Slots open where the placement rule says.** Slot 1 beside the agent, slot 2 under
  slot 1 (beside the agent when there is no slot 1), slot 3 under the agent, slot 4 and up
  by splitting the largest helper along its longer side. Slot 1 used to adopt any idle
  shell in the window, which moved every later slot off the rule.

### Changed

- **A pane the user opened is never taken.** Adopting an idle, unmarked shell is gone:
  only panes this server made can be reused or reclaimed, and a busy pane, a TUI or a shell
  still starting up never is. Panes adopted by earlier versions are released, never
  killed, by `close-pane`, and are no longer typed into.
- **send-keys:** key names (`literal: false`) are always sent at once, so `C-c` reaches a
  busy pane.
- Error text no longer names the multiplexer.

### Added

- **herdr backend.** The server detects at startup whether it runs in a tmux pane or a
  herdr pane (`TMUX_PANE`, or `HERDR_ENV=1` with `HERDR_PANE_ID`). When both are present,
  the nearest one in its own process ancestry wins. `--backend auto|tmux|herdr` overrides
  the choice. Under herdr, slot records live in
  `$XDG_STATE_HOME/tmux-mcp/herdr/<sha256 of HERDR_SOCKET_PATH>.json`. Isolated slots still
  use a private tmux server. See [Running under herdr](README.md#running-under-herdr).

## [2.0.0] — 2026-09-04

**Breaking, on every axis. There is no compatibility path — see [Migration](#migration).**

The server used to hand out tmux pane identifiers and expect them back. An agent that
held one could address any pane on the machine, including the user's and its own, and an
agent that had lost one went looking for `$TMUX_PANE` and started driving raw tmux. Both
of those are now impossible: a **slot** — a number the caller picks, 1, 2, 3 — is the only
handle the server has. Twenty tools become thirteen, no schema declares an identifier, no
response or notification returns one, and a request that sends one is refused rather than
quietly redirected to slot 1.

### Changed

- **The slot is the only way to name a pane.** Every tool that touches a pane takes
  `slot`, and nothing else. Omitting it means slot 1. The same slot number returns the
  same pane on every call, so a process started there is still there next time.
- **A request carrying a pane, window or session id is REFUSED**, with
  `paneId is not accepted; address the pane by slot` — and the same sentence for the window
  and session forms. This is a safety rule, not strictness:
  an MCP server that drops an unknown property resolves the call to slot 1 and *succeeds*,
  so a caller that sent an identifier would get keystrokes in a pane it did not name. The
  retired `headless` argument is refused the same way, and for the same reason — a caller
  asking for an invisible pane must not silently be given a visible one beside the user.
- **The three tools that resolve no slot refuse a pane argument too.** `close-pane` closes
  whichever kind of pane the slot holds, so a stated `isolated` is refused rather than
  ignored — ignoring it would kill the visible pane for a caller who said it meant the
  invisible one, and report success. `list-slots` and `notify` address no pane at all, and
  refuse `slot` and `isolated` for the same reason.
- **`open-pane`** — renamed from `split-pane`. It no longer splits a pane you name; it
  returns the pane for a slot, opening it if the slot is empty.
- **`notify`** — renamed from `display-message`.
- **`close-pane` returns a bare array**, dropping the `{"closed": [...]}` wrapper, so both
  registry tools have one shape: `[{slot, action, detail}]`.
- **Reading no longer creates.** `capture-pane`, `screenshot-pane`, `pane-state` and
  `watch-pane` now error on a slot that was never opened, instead of splitting the user's
  window (or adopting one of their idle shells) to answer a question about a pane that did
  not exist. They declare no `isolated` argument and carry no `created` field.
- **`created` is present on every creating call**, as `true` or `false`, and absent from
  every reading call. The v1.7.x "absent on reuse, test for `=== true`" rule is gone.
  `created: true` on a slot you already had is the signal that the pane was closed and the
  process you started in it died.
- **`exited` (`run-in-repl`) and `timedOut` (`execute-command`) are always present.** An
  absent key made `result.exited === false` unsatisfiable and gave a model reading the
  response no way to learn the field exists.
- **`pane-state` answers about a dead pane** rather than refusing: `isAlive: false` with an
  exit code is the fact the caller is asking for.
- **Channel notifications carry `meta.slot`**, not a pane identifier, and their text reads
  `slot 2: exit — …`. The image caption from `screenshot-pane` and the progress
  notifications from the watching tools name the slot too.
- **The "not inside tmux" error names the one route that still exists**:
  `no window to place a pane in: this server is not running inside tmux — use isolated: true`.
  The previous text named three routes, all three of which this release deletes.
- **The Go module path is now `github.com/MadAppGang/tmux-mcp/v2`.** Go requires the
  `/vN` suffix at major version 2 and above; without it `go install …@v2.0.0` fails
  outright. The binary is still `tmux-mcp`.
- **Internal: a `Backend` port sits between policy and tmux.** `tmux.go` became
  `backend_tmux.go`, and it is now the only file that runs a tmux command or knows what a
  pane identifier looks like. A new `--backend` flag selects the implementation; `tmux` is
  the only one today.

### Added

- **`list-slots`** — what this agent has open and what is running in each:
  `[{slot, isolated, origin, foregroundCmd, isAlive}]`. `origin` distinguishes a pane the
  server created from one it adopted from an idle shell of the user's. Other agents' panes
  and the user's own panes are not listed.
- **`isolated: true`** on the six tools that can open a pane — `open-pane`, `send-keys`,
  `execute-command`, `run-in-repl`, `start-and-watch`, `write-to-display`. The slot is
  placed on a private tmux server with no window and no client attached, so nothing appears
  beside the user, and every later call reaches it by the same slot number. It requires a
  slot, because a pane nobody can see cannot be found again any other way. Omitting the
  argument means "whichever kind this slot already is" — never "visible".
- **An ephemeral form of `execute-command`**: `isolated: true` with no slot opens a pane,
  runs the command, destroys the pane inside the call, and returns `{output, exitCode,
  timedOut}` with no slot, because there is no pane left to address.
- **Orphaned isolated namespaces are reaped at startup** by process liveness. A crashed
  server used to leave live shells nobody could see, list or reach until reboot.

### Removed

**Eight tools**, deleted outright with no replacement argument:

- `list-sessions`
- `list-windows`
- `list-panes`
- `create-session`
- `create-headless`
- `kill-session`
- `kill-headless-server`
- `kill-pane`

**Both non-default tool scopes, and everything that selected them:**

- the `primitives` scope
- the `all` scope
- the `--scope` command-line flag — deleted, not kept as a no-op and not kept accepting
  `agentic` alone; a flag that accepts one value teaches a reader that others once existed
- the `TMUX_MCP_SCOPE` environment variable

The binary now registers exactly one surface. Four more tools existed only inside the
deleted scopes and go with them: `create-window`, `resize-pane`, `rename-session` and
`kill-window`.

**Both MCP resources**, along with the resource capability that advertised them:

- `tmux://sessions`
- the per-pane content resource template, whose URI was an identifier in the surface

**Arguments**, from every tool that had them:

- the pane, window and session id arguments. Sending one is now an error:
  `paneId is not accepted; address the pane by slot`
- `headless` — replaced by `isolated`, and likewise refused rather than ignored:
  `headless is not accepted; open an invisible pane with isolated: true and a slot number`
- `direction` and `size` on the tool now called `open-pane`, which no longer splits a pane
  the caller names

**Response fields:** every identifier field on every response type, and the
`{"closed": [...]}` wrapper on `close-pane`.

### Migration

**There is no compatibility path, and none is coming.** Nothing accepts the old arguments,
and no flag restores the old surface.

**If you hold a pane identifier: delete it.** There is nothing to translate it into. Use
the slot number the server gave you — the same number reaches the same pane on every call,
which is the whole reason the identifier is gone. If you do not have a slot number, you did
not open the pane, and this server will not address it.

| Was | Now |
|---|---|
| a call that named the pane by id | `{"slot": 2, "command": "…"}` — or omit `slot` for slot 1 |
| `split-pane` | `open-pane` |
| `display-message` | `notify` |
| `create-headless`, then `headless` on later calls | `isolated: true` on the first call for that slot; the slot alone after |
| `close-pane` → `{"closed": [...]}` | `close-pane` → `[...]` |
| `capture-pane` on an unopened slot returned a fresh pane | it is an error; open the slot first, or use `start-and-watch` to open and watch in one call |
| `created` absent on reuse | `created` is always present on a creating call, `true` or `false` |
| `list-panes` / `list-sessions` to see what you have | `list-slots` |

**If you used the `primitives` or `all` scope: use the `tmux` CLI directly.** That surface
was an experiment, and the thing it was for — an agent driving tmux itself — is already
served by `tmux` through a shell tool, with no MCP round trip and the full command set
rather than seventeen of them. The repo ships a project skill at
`.claude/skills/tmux-control/` that covers doing this well: capturing ids at creation,
marking your own panes, isolated servers that survive tmux-resurrect, and exit-code
capture.

**If you install via the terminal plugin or Homebrew**, nothing is required of you beyond
the usual upgrade. Note that a major tag deliberately does not auto-publish the terminal
plugin: the plugin's matching major ships separately, so the skills that describe these
tools land at the same time as the tools.

**If you depend on the Go module**, the import path is now
`github.com/MadAppGang/tmux-mcp/v2`.

---

## [1.7.1] and earlier

See the [GitHub releases](https://github.com/MadAppGang/tmux-mcp/releases) for the history
before this file existed.

[2.0.0]: https://github.com/MadAppGang/tmux-mcp/releases/tag/v2.0.0
[1.7.1]: https://github.com/MadAppGang/tmux-mcp/releases/tag/v1.7.1
