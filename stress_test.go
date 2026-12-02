package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// stressRuns is how many commands each slot runs in TestConcurrentSlotsKeepTheirOwnResults.
const stressRuns = 100

// stressSizes are the output sizes the commands cycle through: none, a few
// lines, a screenful, and more than one result holds.
var stressSizes = []int{0, 1, 7, 60, 400, 1300}

// TestConcurrentSlotsKeepTheirOwnResults runs stressRuns commands in each of
// three slots at once, every one in a slot whose shell has the prompt hook,
// with varied exit codes and output sizes. Each result must carry the exit
// code and the output of its own command: nothing lost, nothing from another
// command or another slot.
func TestConcurrentSlotsKeepTheirOwnResults(t *testing.T) {
	c, _ := agentPaneFixture(t)
	if shell := filepath.Base(tmuxExec(t, "show-options", "-gv", "default-shell")); shell != "zsh" && shell != "bash" {
		t.Skipf("tmux spawns %q; the commands here are written for zsh or bash", shell)
	}
	slots := []int{2, 3, 4}
	for _, slot := range slots {
		runExec(t, c, map[string]any{"slot": slot, "command": "true"})
	}
	started := time.Now()
	var wg sync.WaitGroup
	errs := make(chan string, len(slots)*stressRuns)
	for _, slot := range slots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < stressRuns; i++ {
				if msg := stressOne(c, t, slot, i); msg != "" {
					errs <- msg
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	n := 0
	for msg := range errs {
		if n++; n <= 20 {
			t.Error(msg)
		}
	}
	if n > 20 {
		t.Errorf("… and %d more", n-20)
	}
	t.Logf("%d commands in %d slots took %v", len(slots)*stressRuns, len(slots),
		time.Since(started).Round(time.Millisecond))
}

var bashSetpgidWarning = regexp.MustCompile(`^-?bash: child setpgid \(\d+ to \d+\): Operation not permitted$`)

// stressOne runs one command and checks its result. It returns what was
// wrong, or "", so it can run outside the test's goroutine.
func stressOne(c *mcpClient, t *testing.T, slot, i int) string {
	size := stressSizes[(i+slot)%len(stressSizes)]
	code := (i*37 + slot*11) % 256
	tag := fmt.Sprintf("S%d-%d", slot, i)
	command := fmt.Sprintf("seq -f '%s-%%g' 1 %d; (exit %d)", tag, size, code)
	if size == 0 {
		command = fmt.Sprintf("(exit %d)", code)
	}
	raw := c.callToolRaw(t, "execute-command", map[string]any{
		"slot": slot, "command": command, "timeoutSeconds": 60,
	})
	var res callToolResult
	if err := json.Unmarshal(raw, &res); err != nil || len(res.Content) == 0 {
		return fmt.Sprintf("%s: undecodable result %s", tag, raw)
	}
	if res.IsError {
		return fmt.Sprintf("%s: %s", tag, res.Content[0].Text)
	}
	var out struct {
		Slot       int    `json:"slot"`
		Output     string `json:"output"`
		ExitCode   int    `json:"exitCode"`
		TimedOut   bool   `json:"timedOut"`
		HasEarlier bool   `json:"hasEarlier"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		return fmt.Sprintf("%s: %v", tag, err)
	}
	if out.Slot != slot || out.TimedOut || out.ExitCode != code {
		return fmt.Sprintf("%s: slot %d, timedOut %v, exit %d; want slot %d, exit %d",
			tag, out.Slot, out.TimedOut, out.ExitCode, slot, code)
	}
	// bash on macOS can print a job-control warning of its own when a child
	// has exec'd before bash moves it into its process group; the shell wrote
	// it to the pane, so it is in the output, and it is not the command's.
	var kept []string
	for _, line := range strings.Split(out.Output, "\n") {
		if !bashSetpgidWarning.MatchString(line) {
			kept = append(kept, line)
		}
	}
	out.Output = strings.Join(kept, "\n")
	from := 1
	if size > bottomRowLimit {
		from = size - len(strings.Split(out.Output, "\n")) + 1
		if !out.HasEarlier || from <= 1 {
			return fmt.Sprintf("%s: %d lines came back whole (hasEarlier %v); want the last ones and hasEarlier",
				tag, size, out.HasEarlier)
		}
	}
	var want []string
	for k := from; k <= size; k++ {
		want = append(want, fmt.Sprintf("%s-%d", tag, k))
	}
	if out.Output != strings.Join(want, "\n") {
		head := out.Output[:min(len(out.Output), 200)]
		return fmt.Sprintf("%s: output is not its own %d lines (from %d): %q…", tag, size, from, head)
	}
	return ""
}

// TestSecondCallIntoABusySlotTypesNothing makes two calls into one slot at
// once. One runs; the other waits for its own time, then is refused as busy,
// with nothing typed: its command never runs, then or later.
func TestSecondCallIntoABusySlotTypesNothing(t *testing.T) {
	c, _ := agentPaneFixture(t)
	runExec(t, c, map[string]any{"slot": 2, "command": "true"})
	marker := filepath.Join(t.TempDir(), "second-ran")

	first := make(chan execOutcomeJSON, 1)
	go func() {
		var out execOutcomeJSON
		c.callToolJSON(t, "execute-command", map[string]any{
			"slot": 2, "command": "sleep 3; echo first-done", "timeoutSeconds": 20,
		}, &out)
		first <- out
	}()
	time.Sleep(700 * time.Millisecond)
	res := callTool(t, c, "execute-command", map[string]any{
		"slot": 2, "command": "echo second > " + marker, "timeoutSeconds": 1,
	})
	if !res.IsError || !strings.Contains(res.text(t, "execute-command"), errSlotBusy.Error()) {
		t.Errorf("the second call answered %q (isError %v), want the busy error", res.text(t, "execute-command"), res.IsError)
	}
	out := <-first
	if out.ExitCode != 0 || strings.TrimSpace(out.Output) != "first-done" {
		t.Errorf("the first call returned %d %q, want 0 and first-done", out.ExitCode, out.Output)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Error("the refused call's command ran")
	}
	if screen := captureOf(t, c, map[string]any{"slot": 2}); strings.Contains(screen, "echo second") {
		t.Errorf("the refused call typed into the slot:\n%s", screen)
	}
}
