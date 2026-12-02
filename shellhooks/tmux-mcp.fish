# fish reads this file from vendor_conf.d, through XDG_DATA_DIRS, in a pane
# the tmux-mcp server started. It puts XDG_DATA_DIRS back and installs a hook
# at the prompt after each command that reports what the server armed: the
# exit status in "done", and, when asked, the pane's last lines in "screen".
# At the first prompt, after config.fish, it writes "ready".
#
# The slot dir and every file the hook reads must be owned by this user, so a
# dir another user created never steers the hook. The hook runs only the
# multiplexer, by the absolute path the server gave, and executes nothing it
# reads.

if set -q TMUX_MCP_XDG_SET
    if test "$TMUX_MCP_XDG_SET" = 1
        set -gx XDG_DATA_DIRS $TMUX_MCP_XDG
    else
        set -e XDG_DATA_DIRS
    end
    set -e TMUX_MCP_XDG
    set -e TMUX_MCP_XDG_SET
end

if set -q TMUX_MCP_DIR; and status is-interactive
    set -g _tmux_mcp_dir $TMUX_MCP_DIR
    set -g _tmux_mcp_bin $TMUX_MCP_MUX_BIN
    set -g _tmux_mcp_mux $TMUX_MCP_MUX
    set -g _tmux_mcp_last ''
    set -e TMUX_MCP_DIR
    set -e TMUX_MCP_MUX_BIN
    set -e TMUX_MCP_MUX

    # fish runs fish_postexec after every command line, exit among them,
    # before it is known whether the shell goes on. So postexec takes the
    # command's armed token, its status and, when asked, the snapshot, while
    # no prompt has been drawn yet; "done" is written at the next prompt, or
    # with "exit" by the exit hook when the shell ends instead. That is how
    # the server tells a command that ended the shell from one that did not.
    # A prompt with no command before it, as a repaint is, writes nothing.

    # _tmux_mcp_take claims the armed token once, keeps it and the status in
    # _tmux_mcp_pending, and takes the snapshot when the server asked for one
    # or the shell is exiting.
    function _tmux_mcp_take --argument-names s exiting
        set -l d $_tmux_mcp_dir
        set -l root (string replace -r '/[^/]*$' '' -- $d)
        test -O $root; and test -O $d; and test -O $d/armed; or return 0
        read -l t f <$d/armed; or return 0
        string match -qr '^[0-9a-f]{32}$' -- $t; or return 0
        test "$t" != "$_tmux_mcp_last"; or return 0
        set -g _tmux_mcp_last $t
        set -g _tmux_mcp_pending $t $s
        if test "$f" = snap; or test -n "$exiting"
            _tmux_mcp_snap
        else
            set -g _tmux_mcp_pending $t $s nosnap
        end
        return 0
    end

    # _tmux_mcp_snap writes the snapshot: the last 1000 rows of the pane,
    # ending at the cursor row, with wrapped rows joined into lines; "rows"
    # says how many rows it covered, so the server can tell a full window from
    # a short history.
    function _tmux_mcp_snap
        set -l d $_tmux_mcp_dir
        if test "$_tmux_mcp_mux" = tmux
            set -l sock (string split -m1 ',' -- $TMUX)[1]
            set -l yh (command $_tmux_mcp_bin -S $sock display-message -p -t $TMUX_PANE '#{cursor_y} #{history_size}' 2>/dev/null | string split ' ')
            set -l y $yh[1]
            set -l h $yh[2]
            command $_tmux_mcp_bin -S $sock capture-pane -p -J -S (math $y - 999) -E $y -t $TMUX_PANE >$d/screen 2>/dev/null
            math "min($h + $y + 1, 1000)" >$d/rows 2>/dev/null
        else
            # The read leaves out blank rows at its end, the cursor row among
            # them, so its row count can fall short of the rows it covered. A
            # read of 1000 rows that holds more than a read of 999 has a row
            # the shorter one does not: the history goes on above it, so it is
            # full.
            command $_tmux_mcp_bin pane read $HERDR_PANE_ID --source recent-unwrapped --lines 1000 >$d/screen 2>/dev/null
            set -l a (command $_tmux_mcp_bin pane read $HERDR_PANE_ID --source recent --lines 1000 2>/dev/null | command wc -l | string trim)
            set -l b (command $_tmux_mcp_bin pane read $HERDR_PANE_ID --source recent --lines 999 2>/dev/null | command wc -l | string trim)
            if test "$a" -gt "$b" 2>/dev/null
                set a 1000
            end
            echo $a >$d/rows 2>/dev/null
        end
    end

    # _tmux_mcp_done writes "done" for the pending token, after the snapshot,
    # so the server never reads a half-written screen.
    function _tmux_mcp_done --argument-names e
        set -q _tmux_mcp_pending[2]; or return 0
        set -l t $_tmux_mcp_pending[1]
        set -l s $_tmux_mcp_pending[2]
        set -e _tmux_mcp_pending
        if test -n "$e"
            echo "$t $s $e" >$_tmux_mcp_dir/done 2>/dev/null
        else
            echo "$t $s" >$_tmux_mcp_dir/done 2>/dev/null
        end
    end

    function _tmux_mcp_postexec --on-event fish_postexec
        _tmux_mcp_take $status
    end

    function _tmux_mcp_prompt --on-event fish_prompt
        _tmux_mcp_done
    end

    # The pane goes with the shell, so the exit hook always leaves a snapshot:
    # it is all that is left of the output.
    function _tmux_mcp_exit --on-event fish_exit
        set -l s $status
        if set -q _tmux_mcp_pending[3]
            set -e _tmux_mcp_pending[3]
            _tmux_mcp_snap
        else if not set -q _tmux_mcp_pending[1]
            _tmux_mcp_take $s exit
        end
        _tmux_mcp_done exit
    end

    function _tmux_mcp_ready --on-event fish_prompt
        functions -e _tmux_mcp_ready
        set -gx PAGER cat
        set -gx GIT_PAGER cat
        echo fish >$_tmux_mcp_dir/ready.$fish_pid 2>/dev/null
    end
end
