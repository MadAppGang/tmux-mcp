package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// sendSubmit calls send-keys and returns the submit it answered, failing the
// test on an error.
func sendSubmit(t *testing.T, c *mcpClient, args map[string]any) (string, callToolResult) {
	t.Helper()
	res := callTool(t, c, "send-keys", args)
	if res.IsError {
		t.Fatalf("send-keys %v failed: %s", args, res.text(t, "send-keys"))
	}
	var out struct {
		Submit string `json:"submit"`
	}
	if err := json.Unmarshal([]byte(res.text(t, "send-keys")), &out); err != nil {
		t.Fatalf("send-keys %v answered %q: %v", args, res.text(t, "send-keys"), err)
	}
	return out.Submit, res
}

// waitForScreen polls capture-pane on a slot until a line equal to want
// appears, and returns the last screen read.
func waitForScreen(t *testing.T, c *mcpClient, slot int, want string, budget time.Duration) (string, bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	var screen string
	for time.Now().Before(deadline) {
		res := callTool(t, c, "capture-pane", map[string]any{"slot": slot})
		if !res.IsError {
			screen = res.text(t, "capture-pane")
			for _, line := range strings.Split(screen, "\n") {
				if strings.TrimSpace(line) == want {
					return screen, true
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return screen, false
}

// ---- A full pane ----

// TestSendKeysEnterOnScrolledPane fills a slot past one screen, so Enter
// scrolls the screen instead of moving the cursor down, and submits two lines:
// one that prints nothing and one that prints. Both are accepted, and the
// server must see it from the screen.
func TestSendKeysEnterOnScrolledPane(t *testing.T) {
	scrolled := func(t *testing.T, c *mcpClient) {
		t.Helper()
		sendSubmit(t, c, map[string]any{"slot": 1, "keys": "seq 1 300", "enter": true})
		if screen, ok := waitForScreen(t, c, 1, "300", 10*time.Second); !ok {
			t.Fatalf("seq 1 300 never finished printing:\n%s", screen)
		}
		if submit, _ := sendSubmit(t, c, map[string]any{"slot": 1, "keys": "export FOO=1", "enter": true}); submit != submitConfirmed {
			t.Errorf("export FOO=1 on a full pane answered submit %q, want %q", submit, submitConfirmed)
		}
		if submit, _ := sendSubmit(t, c, map[string]any{"slot": 1, "keys": "echo OK-$FOO", "enter": true}); submit != submitConfirmed {
			t.Errorf("echo OK-$FOO on a full pane answered submit %q, want %q", submit, submitConfirmed)
		}
		if screen, ok := waitForScreen(t, c, 1, "OK-1", 5*time.Second); !ok {
			t.Errorf("echo OK-$FOO did not print OK-1:\n%s", screen)
		}
	}
	t.Run("tmux", func(t *testing.T) {
		c, _ := agentPaneFixture(t)
		scrolled(t, c)
	})
	t.Run("herdr", func(t *testing.T) {
		h := startHerdrSession(t)
		scrolled(t, h.mcpClient(t))
	})
}

// ---- No tty probe ----

// failTTYProbe makes every tty probe in this process fail from now until the
// test ends, as on a platform with none.
func failTTYProbe(t *testing.T) {
	t.Helper()
	ttyOfPIDHook = func(int) (string, error) { return "", errors.New("no tty probe") }
	t.Cleanup(func() { ttyOfPIDHook = nil })
}

// submitWithoutProbe opens slot 1, switches the tty probe off and submits a
// line. The probe answers nothing, so the only evidence left is the screen.
func submitWithoutProbe(t *testing.T, sl *slots) {
	t.Helper()
	ctx := context.Background()
	tgt, err := sl.resolveHelper(ctx, 1, kindUnstated)
	if err != nil {
		t.Fatalf("open slot 1: %v", err)
	}
	failTTYProbe(t)
	if st, err := sl.b.Foreground(ctx, tgt.Ref); err != nil || st.InputKnown {
		t.Fatalf("with the probe switched off the pane state is %+v (%v); InputKnown must be false", st, err)
	}
	marker := shortTempDir(t) + "/ran"
	submit, err := sl.sendValidated(ctx, tgt.Ref, "touch "+marker, true, true)
	if err != nil {
		t.Fatalf("sendValidated with no tty probe: %v", err)
	}
	if submit != submitConfirmed {
		t.Errorf("a line submitted with no tty probe answered %q, want %q from the screen", submit, submitConfirmed)
	}
	if !waitForFile(marker, 5*time.Second) {
		t.Error("the submitted line never ran")
	}
}

// TestSendKeysEnterWithoutTTYProbe submits a line at a shell whose tty the
// server cannot probe. The probe's silence must not skip the check: the line
// is confirmed from where the cursor went.
func TestSendKeysEnterWithoutTTYProbe(t *testing.T) {
	t.Run("tmux", func(t *testing.T) {
		sl, _ := slotFixture(t)
		submitWithoutProbe(t, sl)
	})
	t.Run("herdr", func(t *testing.T) {
		_, b := herdrSlotsFixture(t)
		submitWithoutProbe(t, newSlots(b))
	})
}

// ---- A line the shell holds as incomplete ----

// TestSendKeysContinuationIsUnconfirmed submits an unterminated quote. The
// shell draws its continuation prompt and runs nothing, so the call cannot
// confirm the line: it answers unconfirmed, as a success, with the note that
// tells the agent to look before sending again.
func TestSendKeysContinuationIsUnconfirmed(t *testing.T) {
	continuation := func(t *testing.T, c *mcpClient) {
		t.Helper()
		submit, res := sendSubmit(t, c, map[string]any{"keys": `echo "a`, "enter": true})
		if submit != submitUnconfirmed {
			t.Errorf("an unterminated quote answered submit %q, want %q", submit, submitUnconfirmed)
		}
		if len(res.Content) != 2 || res.Content[1].Text != unconfirmedSubmitNote {
			t.Errorf("the unconfirmed submit's content is %+v, want a second text item exactly %q",
				res.Content, unconfirmedSubmitNote)
		}
		sendSubmit(t, c, map[string]any{"keys": "C-c", "literal": false})
	}
	t.Run("bash", func(t *testing.T) {
		bash, err := lookBash()
		if err != nil {
			t.Skip(err)
		}
		c, _ := agentPaneFixture(t)
		useDefaultCommand(t, "exec "+bash+" --norc --noprofile")
		continuation(t, c)
	})
	t.Run("zsh", func(t *testing.T) {
		c, _ := agentPaneFixture(t)
		requireZshPanes(t)
		continuation(t, c)
	})
}

// ---- Each submit value ----

// TestSendKeysSubmitValues walks a slot through every submit value: text with
// no Enter is none; Enter alone at the prompt runs that text and is
// confirmed; a line that starts cat is confirmed; a line typed into cat is for
// cat, not the shell, so it is sent.
func TestSendKeysSubmitValues(t *testing.T) {
	c, _ := agentPaneFixture(t)
	n := time.Now().UnixNano()

	if submit, _ := sendSubmit(t, c, map[string]any{"keys": fmt.Sprintf("echo NONE-%d", n)}); submit != submitNone {
		t.Errorf("text without Enter answered submit %q, want %q", submit, submitNone)
	}
	if submit, _ := sendSubmit(t, c, map[string]any{"keys": "", "enter": true}); submit != submitConfirmed {
		t.Errorf("Enter at a prompt holding a line answered submit %q, want %q", submit, submitConfirmed)
	}
	if screen, ok := waitForScreen(t, c, 1, fmt.Sprintf("NONE-%d", n), 5*time.Second); !ok {
		t.Errorf("the line Enter submitted did not run:\n%s", screen)
	}
	if submit, _ := sendSubmit(t, c, map[string]any{"keys": "cat", "enter": true}); submit != submitConfirmed {
		t.Errorf("a line that starts cat answered submit %q, want %q", submit, submitConfirmed)
	}
	time.Sleep(300 * time.Millisecond)
	if submit, _ := sendSubmit(t, c, map[string]any{"keys": fmt.Sprintf("CAT-%d", n), "enter": true}); submit != submitSent {
		t.Errorf("a line typed into cat answered submit %q, want %q", submit, submitSent)
	}
	if submit, _ := sendSubmit(t, c, map[string]any{"keys": "C-c", "literal": false}); submit != submitNone {
		t.Errorf("C-c with no Enter answered submit %q, want %q", submit, submitNone)
	}
}
