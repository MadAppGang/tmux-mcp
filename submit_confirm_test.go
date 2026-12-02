package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// requireConfirmedSubmits types a line with enter:true into a slot a few
// times. Each line must run (its marker file appears) and the answer must be
// "confirmed".
func requireConfirmedSubmits(t *testing.T, c *mcpClient, slot int) {
	t.Helper()
	dir := t.TempDir()
	for round := 0; round < 3; round++ {
		marker := filepath.Join(dir, fmt.Sprintf("m-%d", round))
		var sent struct {
			Submit string `json:"submit"`
		}
		c.callToolJSON(t, "send-keys", map[string]any{
			"slot": slot, "keys": "echo ran > " + marker, "enter": true,
		}, &sent)
		if !waitForFile(marker, 5*time.Second) {
			t.Fatalf("round %d: the line never ran (submit %q)", round, sent.Submit)
		}
		if sent.Submit != submitConfirmed {
			t.Errorf("slot %d round %d: submit %q for a line that ran, want %q; the slot shows:\n%s",
				slot, round, sent.Submit, submitConfirmed, captureOf(t, c, map[string]any{"slot": slot}))
		}
		_ = os.Remove(marker)
	}
}

// TestHerdrSubmitIsConfirmedInEverySlotKind types a line with enter:true into
// a herdr slot of each kind and requires the answer "confirmed".
func TestHerdrSubmitIsConfirmedInEverySlotKind(t *testing.T) {
	h := startHerdrSession(t)
	c := h.mcpClient(t)
	for _, kind := range []struct {
		name string
		args map[string]any
	}{
		{"beside", map[string]any{"slot": 2}},
		{"window", map[string]any{"slot": 3, "window": true}},
		{"isolated", map[string]any{"slot": 4, "isolated": true}},
	} {
		t.Run(kind.name, func(t *testing.T) {
			if res := callTool(t, c, "open-pane", kind.args); res.IsError {
				t.Fatalf("open-pane %v: %s", kind.args, res.text(t, "open-pane"))
			}
			requireConfirmedSubmits(t, c, kind.args["slot"].(int))
		})
	}
}

// TestAcceptedRowMatches pins which rows count as the input row after Enter:
// the whole row, or the row cut at or after the end of the typed text.
func TestAcceptedRowMatches(t *testing.T) {
	cases := []struct {
		name, row, typed string
		match            []string
		noMatch          []string
	}{
		{"suggestion after the text", "% echo hi and-a-suggestion", "echo hi",
			[]string{"% echo hi", "% echo hi and-a-suggestion", "% echo hi and"},
			[]string{"% echo h", "% ", "%", "", "% echo hi there"}},
		{"right prompt", "% ls          [right]", "ls",
			[]string{"% ls", "% ls          [right]"},
			[]string{"%", "% l"}},
		{"wrapped input row", "rest-of-it", "echo the-start-and-rest-of-it",
			[]string{"rest-of-it"},
			[]string{"rest-of", ""}},
		{"multi-line text: only its last line", "> done", "for x in 1\ndone",
			[]string{"> done"},
			[]string{"> do"}},
		{"nothing typed: the whole row only", "% ", "",
			[]string{"% "},
			[]string{"%"}},
		{"text not on the row: the whole row only", "% something", "other",
			[]string{"% something"},
			[]string{"% some"}},
	}
	for _, tc := range cases {
		a := newAcceptedRow(tc.row, tc.typed)
		for _, r := range tc.match {
			if !a.matches(r) {
				t.Errorf("%s: %q should count as the input row %q after Enter", tc.name, r, tc.row)
			}
		}
		for _, r := range tc.noMatch {
			if a.matches(r) {
				t.Errorf("%s: %q must not count as the input row %q after Enter", tc.name, r, tc.row)
			}
		}
	}
}

// Line editors that draw more on the input row than what was typed, and take
// it away once the line is accepted.
const (
	// suggestionZshrc draws a suggestion after the typed text while the line
	// is edited, and clears it on Enter, which is what zsh-autosuggestions does.
	suggestionZshrc = "typeset -gi _sugg_on=0\n" +
		"_sugg_init() { _sugg_on=1 }\n" +
		"_sugg_redraw() { if (( _sugg_on )) && [[ -n $BUFFER ]]; then POSTDISPLAY=' and-a-suggestion'; " +
		"else POSTDISPLAY=''; fi }\n" +
		"_sugg_accept() { _sugg_on=0; POSTDISPLAY=''; zle .accept-line }\n" +
		"autoload -Uz add-zle-hook-widget\n" +
		"add-zle-hook-widget line-init _sugg_init\n" +
		"add-zle-hook-widget line-pre-redraw _sugg_redraw\n" +
		"zle -N accept-line _sugg_accept\n"
	// transientRpromptZshrc draws a right prompt on the input row and removes
	// it from the row once the line is accepted.
	transientRpromptZshrc = "RPROMPT='[right]'\nsetopt transient_rprompt\n"
)

// TestSubmitIsConfirmedWhenTheInputRowChangesOnEnter types into a slot whose
// line editor shows more on the input row than what was typed: a suggestion
// after the text, or a right prompt, both removed when the line is accepted.
// The line runs, and the answer must be "confirmed", in a beside slot and a
// window slot, on both multiplexers.
//
// REGRESSION: send-keys enter:true answered "unconfirmed" in a herdr window slot although the line ran
func TestSubmitIsConfirmedWhenTheInputRowChangesOnEnter(t *testing.T) {
	for _, rc := range []struct{ name, text string }{
		{"suggestion", suggestionZshrc},
		{"transient right prompt", transientRpromptZshrc},
	} {
		t.Run(rc.name+"/tmux", func(t *testing.T) {
			installZshrc(t, rc.text)
			c, _ := agentPaneFixture(t)
			for _, args := range []map[string]any{{"slot": 2}, {"slot": 3, "window": true}} {
				if res := callTool(t, c, "open-pane", args); res.IsError {
					t.Fatalf("open-pane %v: %s", args, res.text(t, "open-pane"))
				}
				requireConfirmedSubmits(t, c, args["slot"].(int))
			}
		})
		t.Run(rc.name+"/herdr", func(t *testing.T) {
			skipWithoutHerdr(t)
			installZshrc(t, rc.text)
			h := startHerdrSessionEnv(t, []string{"SHELL=/bin/zsh"})
			c := h.mcpClient(t)
			for _, args := range []map[string]any{{"slot": 2}, {"slot": 3, "window": true}} {
				if res := callTool(t, c, "open-pane", args); res.IsError {
					t.Fatalf("open-pane %v: %s", args, res.text(t, "open-pane"))
				}
				requireConfirmedSubmits(t, c, args["slot"].(int))
			}
		})
	}
}
