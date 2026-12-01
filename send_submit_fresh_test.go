package main

import (
	"strings"
	"testing"
	"time"
)

// da1Zshrc asks the terminal for its primary device attributes before every
// prompt and then waits two and a half seconds before reading the answer,
// which is what prompt themes that detect the terminal do. The tty is out of
// canonical mode while it waits, so the terminal's answer sits on the tty as
// typed input the shell has not read, with the shell itself in the
// foreground. The wait is zselect, a builtin, so no other process takes the
// foreground meanwhile; the answer is drained before the prompt is drawn, so
// the line editor never sees it.
const da1Zshrc = "zmodload zsh/zselect\n" +
	"precmd() { stty -icanon -echo; printf '\\e[c'; zselect -t 250; " +
	"while read -t 0 -k 1 -s _x; do :; done; stty icanon echo }\n"

// TestSendKeysEnterFreshPaneNeverNotRun types a line with Enter into a pane
// this call creates, whose prompt hook asks the terminal a question and waits.
// The line runs at once, and the terminal's answer then sits unread on the tty
// for longer than any check of the Enter waits. The line ran, so the call must
// succeed, and its output must reach the screen.
//
// It uses only the tool surface every released version has, so the same test
// runs unchanged against older servers.
func TestSendKeysEnterFreshPaneNeverNotRun(t *testing.T) {
	c, _ := agentPaneFixture(t)
	installZshrc(t, da1Zshrc)

	res := callTool(t, c, "send-keys", map[string]any{"keys": "echo OK", "enter": true})
	if res.IsError {
		t.Fatalf("send-keys echo OK with Enter into a fresh pane answered an error for a line that runs: %s",
			res.text(t, "send-keys"))
	}
	deadline := time.Now().Add(5 * time.Second)
	var screen string
	for time.Now().Before(deadline) {
		out := callTool(t, c, "capture-pane", map[string]any{})
		if !out.IsError {
			screen = out.text(t, "capture-pane")
			for _, line := range strings.Split(screen, "\n") {
				if strings.TrimSpace(line) == "OK" {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("send-keys echo OK succeeded, but OK never appeared on its own line:\n%s", screen)
}
