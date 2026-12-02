# bash sources this file from PROMPT_COMMAND in a pane the tmux-mcp server
# started, at the first prompt, after the user's own startup files. It takes
# its own guard out of PROMPT_COMMAND, stops exporting PROMPT_COMMAND, and
# puts a prompt hook first that reports each command the server arms: its
# exit status in "done", and, when asked, the pane's last lines in "screen".
#
# The slot dir and every file the hook reads must be owned by this user, so a
# dir another user created never steers the hook. The hook runs only the
# multiplexer, by the absolute path the server gave, and executes nothing it
# reads. The file is written for bash 3.2.

if [ -z "${_tmux_mcp_installed-}" ]; then
  _tmux_mcp_installed=1
  _tmux_mcp_dir=${TMUX_MCP_DIR-}
  _tmux_mcp_bin=${TMUX_MCP_MUX_BIN-}
  _tmux_mcp_mux=${TMUX_MCP_MUX-}
  _tmux_mcp_last=
  unset TMUX_MCP_DIR TMUX_MCP_MUX_BIN TMUX_MCP_MUX
  export -n PROMPT_COMMAND 2>/dev/null

  # The guard the server put in PROMPT_COMMAND names this file.
  _tmux_mcp_guard="[ -O '${BASH_SOURCE[0]}' ] && . '${BASH_SOURCE[0]}'"

  # _tmux_mcp_trim drops separators left at either end once the guard is gone.
  _tmux_mcp_trim() {
    local v=$1
    while :; do
      case $v in
        [\;\ $'\t'$'\n']*) v=${v#?} ;;
        *[\;\ $'\t'$'\n']) v=${v%?} ;;
        *) break ;;
      esac
    done
    printf '%s' "$v"
  }

  # _tmux_mcp_record writes the status of the command the server armed, once
  # per token. The snapshot is taken before "done" exists, so the server never
  # reads a half-written screen.
  _tmux_mcp_record() {
    # Only the pane's own shell reports, never a subshell that inherited this.
    [ "${BASH_SUBSHELL:-0}" = 0 ] || return 0
    local s=$1 e=${2-} d=$_tmux_mcp_dir t f
    [ -O "${d%/*}" ] && [ -O "$d" ] && [ -O "$d/armed" ] || return 0
    IFS=' ' read -r t f < "$d/armed" || return 0
    case $t in
      *[!0-9a-f]* | '') return 0 ;;
    esac
    [ ${#t} -eq 32 ] && [ "$t" != "$_tmux_mcp_last" ] || return 0
    _tmux_mcp_last=$t
    # The snapshot is the last 1000 rows of the pane, ending at the cursor
    # row, with wrapped rows joined into lines; "rows" says how many rows it
    # covered, so the server can tell a full window from a short history.
    # The exit hook always takes it: the pane goes with the shell, and the
    # snapshot is all that is left of the output.
    if [ "$f" = snap ] || [ -n "$e" ]; then
      if [ "$_tmux_mcp_mux" = tmux ]; then
        local sock=${TMUX%%,*} yh y h
        yh=$(command "$_tmux_mcp_bin" -S "$sock" display-message -p -t "$TMUX_PANE" '#{cursor_y} #{history_size}' 2>/dev/null)
        y=${yh%% *} h=${yh##* }
        command "$_tmux_mcp_bin" -S "$sock" capture-pane -p -J -S $(( y - 999 )) -E "$y" -t "$TMUX_PANE" >| "$d/screen" 2>/dev/null
        printf '%s\n' $(( h + y + 1 < 1000 ? h + y + 1 : 1000 )) >| "$d/rows" 2>/dev/null
      else
        # The read leaves out blank rows at its end, the cursor row among
        # them, so its row count can fall short of the rows it covered. A
        # read of 1000 rows that holds more than a read of 999 has a row the
        # shorter one does not: the history goes on above it, so it is full.
        local a b
        command "$_tmux_mcp_bin" pane read "$HERDR_PANE_ID" --source recent-unwrapped --lines 1000 >| "$d/screen" 2>/dev/null
        a=$(command "$_tmux_mcp_bin" pane read "$HERDR_PANE_ID" --source recent --lines 1000 2>/dev/null | command wc -l)
        b=$(command "$_tmux_mcp_bin" pane read "$HERDR_PANE_ID" --source recent --lines 999 2>/dev/null | command wc -l)
        printf '%s\n' $(( ${a:-0} > ${b:-0} ? 1000 : ${a:-0} )) >| "$d/rows" 2>/dev/null
      fi
    fi
    printf '%s %s%s\n' "$t" "$s" "${e:+ $e}" >| "$d/done" 2>/dev/null
    return 0
  }

  # _tmux_mcp_precmd runs first in PROMPT_COMMAND. errexit, nounset and xtrace
  # are cleared while it runs and restored after, so a slot that set them
  # neither exits, fails nor traces inside the hook.
  _tmux_mcp_precmd() {
    local s=$? o=$-
    set +eux
    _tmux_mcp_record "$s"
    case $o in *e*) set -e ;; esac
    case $o in *u*) set -u ;; esac
    case $o in *x*) set -x ;; esac
    return $s
  }

  _tmux_mcp_exit() {
    local s=$?
    set +eux
    _tmux_mcp_record "$s" exit
  }

  if [ -n "$_tmux_mcp_dir" ] && [ -O "${_tmux_mcp_dir%/*}" ] && [ -O "$_tmux_mcp_dir" ]; then
    case $(declare -p PROMPT_COMMAND 2>/dev/null) in
      'declare -a'* | 'declare -ax'*)
        _tmux_mcp_pc=()
        for _tmux_mcp_e in "${PROMPT_COMMAND[@]}"; do
          _tmux_mcp_e=${_tmux_mcp_e//"$_tmux_mcp_guard"/}
          _tmux_mcp_e=$(_tmux_mcp_trim "$_tmux_mcp_e")
          [ -n "$_tmux_mcp_e" ] && _tmux_mcp_pc[${#_tmux_mcp_pc[@]}]=$_tmux_mcp_e
        done
        PROMPT_COMMAND=(_tmux_mcp_precmd "${_tmux_mcp_pc[@]}")
        unset _tmux_mcp_pc _tmux_mcp_e
        ;;
      *)
        _tmux_mcp_e=${PROMPT_COMMAND-}
        _tmux_mcp_e=${_tmux_mcp_e//"$_tmux_mcp_guard"/}
        _tmux_mcp_e=$(_tmux_mcp_trim "$_tmux_mcp_e")
        PROMPT_COMMAND="_tmux_mcp_precmd${_tmux_mcp_e:+
$_tmux_mcp_e}"
        unset _tmux_mcp_e
        ;;
    esac
    [ -z "$(trap -p EXIT)" ] && trap _tmux_mcp_exit EXIT
    set +H
    export PAGER=cat GIT_PAGER=cat
    printf 'bash\n' >| "$_tmux_mcp_dir/ready.$$" 2>/dev/null
  else
    _tmux_mcp_e=${PROMPT_COMMAND-}
    PROMPT_COMMAND=$(_tmux_mcp_trim "${_tmux_mcp_e//"$_tmux_mcp_guard"/}")
    unset _tmux_mcp_e _tmux_mcp_dir _tmux_mcp_bin _tmux_mcp_mux
  fi
  unset _tmux_mcp_guard
fi
