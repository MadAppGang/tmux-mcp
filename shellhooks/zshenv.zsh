# zsh reads this file as $ZDOTDIR/.zshenv in a pane the tmux-mcp server
# started. It puts ZDOTDIR back, so zsh reads the user's own startup files
# next, sources the user's .zshenv, and at the first prompt installs a prompt
# hook that reports each command the server arms: its exit status in "done",
# and, when asked, the pane's last lines in "screen".
#
# The slot dir and every file the hook reads must be owned by this user, so a
# dir another user created never steers the hook. The hook runs only the
# multiplexer, by the absolute path the server gave, and executes nothing it
# reads.

if [[ ${TMUX_MCP_ZDOTDIR_SET-} == 1 ]]; then
  export ZDOTDIR=${TMUX_MCP_ZDOTDIR-}
else
  unset ZDOTDIR
fi
typeset -g _tmux_mcp_dir=${TMUX_MCP_DIR-} _tmux_mcp_bin=${TMUX_MCP_MUX_BIN-}
typeset -g _tmux_mcp_mux=${TMUX_MCP_MUX-} _tmux_mcp_last=
unset TMUX_MCP_ZDOTDIR TMUX_MCP_ZDOTDIR_SET TMUX_MCP_DIR TMUX_MCP_MUX_BIN TMUX_MCP_MUX

if [[ -f ${ZDOTDIR:-$HOME}/.zshenv ]]; then
  builtin source ${ZDOTDIR:-$HOME}/.zshenv
fi

if [[ -o interactive && -n $_tmux_mcp_dir && -O ${_tmux_mcp_dir:h} && -O $_tmux_mcp_dir ]]; then
  # _tmux_mcp_record writes the status of the command the server armed, once
  # per token. The snapshot is taken before "done" exists, so the server never
  # reads a half-written screen.
  #
  # It acts only in the pane's own shell. A subshell or a forked worker, such
  # as a prompt's async job, inherits the EXIT trap and zshexit, and must not
  # report for it. $$ names the main shell in every subshell; sysparams[pid]
  # is the process itself.
  zmodload -F zsh/system p:sysparams 2>/dev/null
  _tmux_mcp_record() {
    emulate -L zsh
    (( ${ZSH_SUBSHELL:-0} == 0 )) || return 0
    if (( ${+sysparams} )); then
      [[ ${sysparams[pid]} == $$ ]] || return 0
    fi
    local s=$1 e=${2-} d=$_tmux_mcp_dir t f
    [[ -O ${d:h} && -O $d && -O $d/armed ]] || return 0
    IFS=' ' read -r t f < $d/armed || return 0
    [[ ${#t} == 32 && $t != *[^0-9a-f]* && $t != $_tmux_mcp_last ]] || return 0
    _tmux_mcp_last=$t
    # The snapshot is the last 1000 rows of the pane, ending at the cursor
    # row, with wrapped rows joined into lines; "rows" says how many rows it
    # covered, so the server can tell a full window from a short history.
    # The exit hook always takes it: the pane goes with the shell, and the
    # snapshot is all that is left of the output.
    if [[ $f == snap || -n $e ]]; then
      if [[ $_tmux_mcp_mux == tmux ]]; then
        local sock=${TMUX%%,*} yh y h
        yh=$(command $_tmux_mcp_bin -S $sock display-message -p -t $TMUX_PANE '#{cursor_y} #{history_size}' 2>/dev/null)
        y=${yh%% *} h=${yh##* }
        command $_tmux_mcp_bin -S $sock capture-pane -p -J -S $(( y - 999 )) -E $y -t $TMUX_PANE >| $d/screen 2>/dev/null
        print -r -- $(( h + y + 1 < 1000 ? h + y + 1 : 1000 )) >| $d/rows 2>/dev/null
      else
        # The read leaves out blank rows at its end, the cursor row among
        # them, so its row count can fall short of the rows it covered. A
        # read of 1000 rows that holds more than a read of 999 has a row the
        # shorter one does not: the history goes on above it, so it is full.
        local a b
        command $_tmux_mcp_bin pane read $HERDR_PANE_ID --source recent-unwrapped --lines 1000 >| $d/screen 2>/dev/null
        a=$(command $_tmux_mcp_bin pane read $HERDR_PANE_ID --source recent --lines 1000 2>/dev/null | command wc -l)
        b=$(command $_tmux_mcp_bin pane read $HERDR_PANE_ID --source recent --lines 999 2>/dev/null | command wc -l)
        print -r -- $(( a > b ? 1000 : a )) >| $d/rows 2>/dev/null
      fi
    fi
    print -r -- "$t $s${e:+ $e}" >| $d/done 2>/dev/null
    return 0
  }
  _tmux_mcp_precmd() {
    local s=$?
    _tmux_mcp_record $s
    return $s
  }
  _tmux_mcp_exit() {
    _tmux_mcp_record $? exit
  }
  # At the first prompt, after the user's .zshrc: go first among the prompt
  # hooks, so that what other hooks print lands after the snapshot. Options are
  # set here, outside any emulate, so they stay set for the shell.
  _tmux_mcp_install() {
    precmd_functions=(_tmux_mcp_precmd "${(@)precmd_functions[@]:#_tmux_mcp_*}")
    zshexit_functions+=(_tmux_mcp_exit)
    setopt no_bang_hist no_correct no_correct_all
    PROMPT_EOL_MARK=''
    export PAGER=cat GIT_PAGER=cat
    print -r -- zsh >| $_tmux_mcp_dir/ready.$$ 2>/dev/null
  }
  precmd_functions+=(_tmux_mcp_install)
  # zshexit does not run when errexit ends the shell; an EXIT trap does, with
  # the failing status. It is set here, at the top level, because a trap set
  # inside a function belongs to that function. An EXIT trap of the user's
  # replaces it, and zshexit still reports a normal exit.
  trap _tmux_mcp_exit EXIT
else
  unset _tmux_mcp_dir _tmux_mcp_bin _tmux_mcp_mux _tmux_mcp_last
fi
