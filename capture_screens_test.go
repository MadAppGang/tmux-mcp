package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"strings"
	"testing"
	"time"
)

// pngInk decodes a screenshot-pane result and counts the pixels that differ
// from its most common colour, the background. ok is false when the result
// holds no image (no headless Chrome on this machine).
func pngInk(t *testing.T, c *mcpClient, args map[string]any) (ink int, ok bool) {
	t.Helper()
	raw := c.callToolRaw(t, "screenshot-pane", args)
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Data string `json:"data"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode screenshot-pane: %v\n%s", err, raw)
	}
	if res.IsError {
		t.Fatalf("screenshot-pane %v failed: %s", args, raw)
	}
	for _, item := range res.Content {
		if item.Type != "image" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(item.Data)
		if err != nil {
			t.Fatalf("decode the screenshot's base64: %v", err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode the screenshot's PNG: %v", err)
		}
		counts := map[[4]uint32]int{}
		b := img.Bounds()
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				r, g, bl, a := img.At(x, y).RGBA()
				counts[[4]uint32{r, g, bl, a}]++
			}
		}
		background := 0
		for _, n := range counts {
			background = max(background, n)
		}
		return b.Dx()*b.Dy() - background, true
	}
	return 0, false
}

// captureOf calls capture-pane and returns its first text item.
func captureOf(t *testing.T, c *mcpClient, args map[string]any) string {
	t.Helper()
	res := callTool(t, c, "capture-pane", args)
	if res.IsError {
		t.Fatalf("capture-pane %v failed: %s", args, res.text(t, "capture-pane"))
	}
	return res.text(t, "capture-pane")
}

// TestCaptureIsolatedAlternateScreen puts a full-screen program's sentinel on
// the alternate screen of an isolated slot whose shell printed history first.
// Both capture forms must show the sentinel, the screenshot must not be
// blank, and a capture that asks for history must not hand back the shell's
// old output as if it were on screen: the alternate screen has no history.
//
// It uses only the tool surface every released version has, so the same test
// runs unchanged against older servers.
func TestCaptureIsolatedAlternateScreen(t *testing.T) {
	c, _ := agentPaneFixture(t)
	callTool(t, c, "open-pane", map[string]any{"slot": 3, "isolated": true})
	callTool(t, c, "send-keys", map[string]any{"slot": 3, "keys": "seq 1 120 | sed 's/^/NORMAL-/'", "enter": true})
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(captureOf(t, c, map[string]any{"slot": 3}), "NORMAL-120") {
		if time.Now().After(deadline) {
			t.Fatal("the shell's history never finished printing")
		}
		time.Sleep(100 * time.Millisecond)
	}
	callTool(t, c, "send-keys", map[string]any{
		"slot": 3, "keys": `printf '\e[?1049h\e[2J\e[HFULLSCREEN-SENTINEL\n'; sleep 30`, "enter": true,
	})
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(captureOf(t, c, map[string]any{"slot": 3}), "FULLSCREEN-SENTINEL") {
		if time.Now().After(deadline) {
			t.Fatal("the full-screen sentinel never appeared in capture-pane")
		}
		time.Sleep(100 * time.Millisecond)
	}

	historyRes := callTool(t, c, "capture-pane", map[string]any{"slot": 3, "lines": 200})
	if len(historyRes.Content) < 2 || !strings.Contains(historyRes.Content[1].Text, "alternate screen") {
		t.Errorf("capture-pane lines:200 of a full-screen program does not say the history was left out: %+v",
			historyRes.Content)
	}
	withHistory := captureOf(t, c, map[string]any{"slot": 3, "lines": 200})
	if !strings.Contains(withHistory, "FULLSCREEN-SENTINEL") {
		t.Errorf("capture-pane lines:200 of a full-screen program lacks its screen:\n%s", withHistory)
	}
	if strings.Contains(withHistory, "NORMAL-") {
		t.Errorf("capture-pane lines:200 of a full-screen program returned the shell's history from the screen underneath:\n%s",
			withHistory)
	}
	if ink, ok := pngInk(t, c, map[string]any{"slot": 3}); ok && ink == 0 {
		t.Error("the screenshot of a full-screen program is blank")
	}
	callTool(t, c, "send-keys", map[string]any{"slot": 3, "keys": "C-c", "literal": false})
	callTool(t, c, "close-pane", map[string]any{"slot": 3})
}

// TestHerdrCaptureWhilePrinting reads a visible herdr slot thirty times while
// it prints. No capture may come back empty and no screenshot blank.
func TestHerdrCaptureWhilePrinting(t *testing.T) {
	h := startHerdrSession(t)
	c := h.mcpClient(t)
	callTool(t, c, "start-and-watch", map[string]any{
		"slot":     1,
		"command":  "for i in $(seq 1 100000); do printf '\\e[3%dmline-%d\\e[0m\\n' $((i % 7 + 1)) $i; sleep 0.01; done",
		"triggers": "pattern:line-50", "timeout": 30,
	})
	// Every read is a text capture in both forms. A screenshot costs a render
	// of about two seconds, so every fifth read also takes one: six in all,
	// spread over the same printing window.
	emptyText, emptyHistory, blank, shots := 0, 0, 0, 0
	for i := 0; i < 30; i++ {
		if strings.TrimSpace(captureOf(t, c, map[string]any{"slot": 1})) == "" {
			emptyText++
		}
		if strings.TrimSpace(captureOf(t, c, map[string]any{"slot": 1, "lines": 50})) == "" {
			emptyHistory++
		}
		if i%5 == 0 {
			shots++
			if ink, ok := pngInk(t, c, map[string]any{"slot": 1}); ok && ink == 0 {
				blank++
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if emptyText+emptyHistory+blank > 0 {
		t.Errorf("in 30 reads of a printing slot: %d empty captures, %d empty captures with lines:50, %d of %d screenshots blank",
			emptyText, emptyHistory, blank, shots)
	}
	callTool(t, c, "send-keys", map[string]any{"slot": 1, "keys": "C-c", "literal": false})
	callTool(t, c, "close-pane", map[string]any{"slot": 1})
}
