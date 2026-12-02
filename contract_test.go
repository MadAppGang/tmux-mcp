package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// This file is the contract, tested at the wire.
//
// Everything here asks the same question from a different side: can a pane id
// get IN, and can one get OUT? The answer has to be no through the schema, no
// through any response type, no through any error, notification or caption, and
// a request that carries one has to be REFUSED rather than ignored — because an
// ignored paneId resolves to slot 1, and on close-pane that kills it.

// theFourteenTools is the whole agentic surface, and the list is written out
// rather than counted so that adding a tool is a deliberate edit here as well as
// in the registration. A surface a consumer pins is a surface that must not grow
// by accident.
var theFourteenTools = []string{
	"capture-pane",
	"close-pane",
	"execute-command",
	"list-panes",
	"list-slots",
	"notify",
	"open-pane",
	"pane-state",
	"run-in-repl",
	"screenshot-pane",
	"send-keys",
	"start-and-watch",
	"watch-pane",
	"write-to-display",
}

// retiredArguments are the four keys no request may carry. windowId and
// sessionId never appeared on the agentic surface at all and are refused anyway:
// they were arguments of tools this release deletes, and a caller that learned
// them from an older build must be told, not silently redirected to slot 1.
var retiredArguments = []string{"paneId", "windowId", "sessionId", "headless"}

// toolSchemas fetches tools/list and returns each tool's raw input schema.
func toolSchemas(t *testing.T, c *mcpClient) map[string]map[string]any {
	t.Helper()
	raw := c.call(t, "tools/list", map[string]any{})
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	schemas := map[string]map[string]any{}
	for _, tool := range list.Tools {
		schemas[tool.Name] = tool.InputSchema
	}
	return schemas
}

// idPropertiesIn walks a JSON Schema to any depth and returns every retired
// property name it declares.
//
// The recursion is the point. A schema that declared paneId at the top level
// would be caught by a one-level check, and the shape nobody would catch is the
// one a future edit is most likely to produce: an object-valued property, an
// array's items, or a oneOf branch carrying it further down.
func idPropertiesIn(node any) []string {
	var found []string
	switch n := node.(type) {
	case map[string]any:
		if props, ok := n["properties"].(map[string]any); ok {
			for name, child := range props {
				for _, retired := range retiredArguments {
					if name == retired {
						found = append(found, name)
					}
				}
				found = append(found, idPropertiesIn(child)...)
			}
		}
		for key, child := range n {
			if key == "properties" {
				continue // walked above, by name
			}
			found = append(found, idPropertiesIn(child)...)
		}
	case []any:
		for _, child := range n {
			found = append(found, idPropertiesIn(child)...)
		}
	}
	return found
}

// TestSchemaHasNoIdProperties is the surface itself: exactly fourteen tools, and
// not one of them declares an argument that names a pane, window or session.
//
// The schema is where an agent LEARNS what it may send, so a property here is
// worse than a handler that accepts one: the model is being taught to reach for
// an identifier the whole design exists to keep out of its context.
func TestSchemaHasNoIdProperties(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	c := newMCPClient(t)
	schemas := toolSchemas(t, c)

	for _, want := range theFourteenTools {
		if _, ok := schemas[want]; !ok {
			t.Errorf("%s is missing from tools/list", want)
		}
	}
	for got := range schemas {
		if !containsString(theFourteenTools, got) {
			t.Errorf("%s is registered and is not one of the fourteen tools", got)
		}
	}
	if len(schemas) != len(theFourteenTools) {
		t.Errorf("tools/list holds %d tools, want exactly %d", len(schemas), len(theFourteenTools))
	}

	for name, schema := range schemas {
		if found := idPropertiesIn(schema); len(found) > 0 {
			t.Errorf("%s declares %v; a schema is what teaches the model which arguments exist, so "+
				"a retired one here is worse than a handler that accepts it", name, found)
		}

		// layout is an optional enum on open-pane, not a fourteenth tool
		// or an argument advertised by the twelve other tools.
		props, _ := schema["properties"].(map[string]any)
		value, declared := props["layout"]
		if name != "open-pane" {
			if declared {
				t.Errorf("%s advertises layout; only open-pane may declare it", name)
			}
			continue
		}
		layout, ok := value.(map[string]any)
		if !declared || !ok {
			t.Errorf("open-pane lacks the layout property: %#v", props)
			continue
		}
		if layout["type"] != "string" {
			t.Errorf("layout type=%#v, want string", layout["type"])
		}
		values, ok := layout["enum"].([]any)
		if !ok || len(values) != 2 {
			t.Errorf("layout enum=%#v, want agent-grid/default", layout["enum"])
		} else {
			seen := map[any]bool{}
			for _, v := range values {
				if text, ok := v.(string); ok {
					seen[text] = true
				}
			}
			if !seen["agent-grid"] || !seen["default"] {
				t.Errorf("layout enum=%#v, want exactly agent-grid/default", values)
			}
		}
		if required, ok := schema["required"].([]any); ok {
			for _, key := range required {
				if key == "layout" {
					t.Error("layout must be optional")
				}
			}
		}
	}

	// The control: the same walker, over a tool declared here that hides a paneId
	// one level down. Without it a walker that read the wrong schema key — or
	// stopped recursing — would report a clean surface for any input at all.
	fixture := mcp.NewTool("fixture",
		mcp.WithString("keys"),
		mcp.WithObject("target", mcp.Properties(map[string]any{
			"paneId": map[string]any{"type": "string"},
		})),
	)
	encoded, err := json.Marshal(fixture.InputSchema)
	if err != nil {
		t.Fatalf("marshal the fixture schema: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal the fixture schema: %v", err)
	}
	if found := idPropertiesIn(decoded); len(found) != 1 || found[0] != "paneId" {
		t.Errorf("the walker found %v in a fixture schema that nests a paneId property, so the "+
			"clean result above proves nothing: it is not reading schemas at all", found)
	}
}

// ---- Responses ----

// false and default values are wire data, not omitted capabilities.
func TestOpenedPaneLayoutFields(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response openedPane
	}{
		{"default", openedPane{Layout: "default", LayoutApplied: true}},
		{"isolated", openedPane{Isolated: true, Layout: "default", LayoutApplied: true}},
		{"window", openedPane{Window: true, Layout: "default", LayoutApplied: true}},
		{"grid applied", openedPane{Layout: "agent-grid", LayoutApplied: true}},
		{"grid refused", openedPane{Layout: "agent-grid", LayoutApplied: false,
			LayoutDetail: "the window holds a pane the user opened, so no pane was moved or resized"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.response)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"layout", "layoutApplied"} {
				if _, present := fields[key]; !present {
					t.Errorf("openedPane omits required %q: %s", key, data)
				}
			}
			var mode string
			if err := json.Unmarshal(fields["layout"], &mode); err != nil || mode != tc.response.Layout {
				t.Errorf("layout=%s, want %q (%v)", fields["layout"], tc.response.Layout, err)
			}
			var applied bool
			if err := json.Unmarshal(fields["layoutApplied"], &applied); err != nil || applied != tc.response.LayoutApplied {
				t.Errorf("layoutApplied=%s, want %v (%v)", fields["layoutApplied"], tc.response.LayoutApplied, err)
			}
			detail, present := fields["layoutDetail"]
			if tc.response.LayoutApplied && present {
				t.Errorf("successful openedPane carries layoutDetail: %s", data)
			}
			if !tc.response.LayoutApplied {
				var text string
				if !present || json.Unmarshal(detail, &text) != nil || text != tc.response.LayoutDetail {
					t.Errorf("refused openedPane has no exact layoutDetail: %s", data)
				}
			}
		})
	}
}

// TestNoResponseCarriesAnId marshals every response type this server can produce
// and asserts that no key names an id and no VALUE looks like one.
//
// Two separate assertions, because the two failures are different. A forbidden
// KEY is a response type that grew a field back. A forbidden VALUE is an id that
// arrived inside a string — an error message, a detail, a caption — which is how
// every confirmed leak in this design actually escaped, and which no amount of
// key checking can see.
func TestNoResponseCarriesAnId(t *testing.T) {
	// A real error, because closedPane.Detail carries err.Error() verbatim to the
	// caller and a hand-written "boom" would prove nothing about the sentences
	// this package actually produces.
	realFailure := visibleError(errNoWindow).Error()

	for name, response := range map[string]any{
		"slotResolution":  slotResolution{Slot: 2, Created: creating(true)},
		"slotRef":         slotRef{Slot: 1},
		"paneStateResult": paneStateResult{PaneState: &PaneState{PanePID: 7, IsAlive: true}, slotRef: slotRef{Slot: 1}},
		"replResult":      replResult{slotResolution: slotResolution{Slot: 2, Created: creating(false)}, Output: "2", Exited: true},
		"execResult":      execResult{slotResolution: slotResolution{Slot: 1, Created: creating(false)}, Output: "x", ExitCode: 1, TimedOut: true},
		"WatchResult": WatchResult{
			Slot: 2, Created: creating(false), Event: "exit", Detail: realFailure,
			Output: "...", ExitStatus: exitStatusExited, ExitCode: new(int), PaneState: &PaneState{PanePID: 7},
		},
		"closedPane":    closedPane{Slot: 1, Action: actionError, Detail: realFailure},
		"slotListing":   slotListing{Slot: 2, Isolated: true, Origin: originCreated, ForegroundCmd: "python3", IsAlive: true},
		"windowListing": slotListing{Slot: 3, Window: true, Origin: originCreated, ForegroundCmd: "zsh", IsAlive: true},
		"openedPane":    openedPane{slotResolution: slotResolution{Slot: 2, Created: creating(true)}, Isolated: true},
		"windowPane":    openedPane{slotResolution: slotResolution{Slot: 3, Created: creating(true)}, Window: true},
		"oneShotResult": oneShotResult{Output: "x", ExitCode: 0, TimedOut: false},
	} {
		data, err := json.Marshal(response)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		for _, key := range retiredArguments {
			if strings.Contains(string(data), `"`+key+`"`) {
				t.Errorf("%s carries a %q key: %s", name, key, data)
			}
		}
		if m := idInText.FindString(string(data)); m != "" {
			t.Errorf("%s carries something shaped like a multiplexer id (%q): %s", name, m, data)
		}
	}

	// Control (a): the VALUE matcher, proven independently of key detection. The
	// keys here are harmless; the ids are buried inside a sentence, which is the
	// shape of every leak this release fixed — an image caption, a progress
	// message, a channel line, an error string. An anchored regex sees none of
	// them.
	buried := struct {
		Note   string `json:"note"`
		Detail string `json:"detail"`
	}{
		Note:   "see %3 and @2 and $1",
		Detail: "can't find pane %73",
	}
	data, err := json.Marshal(buried)
	if err != nil {
		t.Fatalf("marshal the value fixture: %v", err)
	}
	if got := len(idInText.FindAllString(string(data), -1)); got != 4 {
		t.Errorf("the matcher found %d of the 4 ids embedded in %s; it cannot see an id inside a "+
			"longer string, which is where every confirmed leak was", got, data)
	}

	// Control (b): key detection, proven independently of the regex. The value is
	// harmless, so only the key can fire.
	forbidden := struct {
		PaneID string `json:"paneId"`
	}{PaneID: "a perfectly ordinary sentence"}
	data, err = json.Marshal(forbidden)
	if err != nil {
		t.Fatalf("marshal the key fixture: %v", err)
	}
	if !strings.Contains(string(data), `"paneId"`) {
		t.Fatalf("the key check cannot see a paneId key in %s", data)
	}
	if idInText.MatchString(string(data)) {
		t.Errorf("the value matcher fired on %s, which carries no id — the two controls are not "+
			"independent and either could be passing for the other's reason", data)
	}
}

// ---- Rejection ----

// argsFor returns a request body for a tool that would SUCCEED if the retired
// argument were ignored rather than refused.
//
// That is the whole design of the test. A call that fails for a missing
// argument proves nothing about rejection, and a call that would hang for a
// minute if rejection broke turns a failure into a timeout — so every required
// field is present and every wait is short.
//
// "keys" carries the sentinel the ignored-and-defaulted control looks for. It
// used to be "echo hi", which made that control vacuous: it searched slot 1 for
// "LEAK", and no request in this test could ever have put the word there, so it
// passed whatever the server did. A control that cannot fail is worse than no
// control — it advertises a rigour that is not there.
func argsFor(tool string, retired string) map[string]any {
	args := map[string]any{
		"keys":          "echo LEAK",
		"command":       "true",
		"pattern":       "never-matches-anything",
		"input":         "1+1",
		"promptPattern": ">>> ",
		"text":          "hello",
		"message":       "hello",
		"timeout":       2,
		"duration":      1,
	}
	args[retired] = "%1"
	if retired == "headless" {
		args[retired] = true
	}
	return args
}

// TestRetiredArgumentsAreRejected is ground rule 3 at the wire: a request
// carrying a retired argument is an ERROR, never ignored.
//
// Refusing rather than ignoring is not strictness for its own sake. An MCP
// server that drops an unknown property resolves the call to slot 1 and
// SUCCEEDS: the caller that sent paneId gets its keystrokes delivered to a pane
// it did not name, and the caller that sent headless:true — asking for a pane
// nobody can see — gets a visible one beside the user. Both are the failure the
// refusal makes impossible.
//
// All fourteen tools and all four keys, because the rule lives in one wrapper
// and a wrapper is only as good as the number of registrations that go through
// it. close-pane, list-slots and notify are in the table for a specific reason:
// none of them resolves a slot, so a check placed inside the resolver would miss
// all three — and on close-pane an ignored paneId does not type into the wrong
// pane, it kills slot 1.
func TestRetiredArgumentsAreRejected(t *testing.T) {
	c, self := agentPaneFixture(t)

	// The state the controls read: slot 1 exists, holds a sentinel process, and
	// the window has a known number of panes.
	pane := openSlot(t, c, self, 1)
	window := tmuxExec(t, "display-message", "-p", "-t", self, "#{window_id}")
	tmuxExec(t, "send-keys", "-t", pane, "cat", "Enter")
	waitForPaneBusy(t, pane)
	panesBefore := panesInWindow(t, window)

	wantMessage := map[string]string{
		"paneId":    "paneId is not accepted; address the pane by slot",
		"windowId":  "windowId is not accepted; address the pane by slot",
		"sessionId": "sessionId is not accepted; address the pane by slot",
		"headless": "headless is not accepted; open an invisible pane with isolated: true and " +
			"a slot number",
	}

	for _, tool := range theFourteenTools {
		for _, retired := range retiredArguments {
			res := callTool(t, c, tool, argsFor(tool, retired))
			if !res.IsError {
				t.Errorf("%s accepted %s; an ignored argument resolves the call to slot 1, which "+
					"is the failure the refusal exists to prevent", tool, retired)
				continue
			}
			if got := res.text(t, tool); got != wantMessage[retired] {
				t.Errorf("%s refused %s with %q, want exactly %q — the message names the property "+
					"that was sent, because a caller told \"paneId is not accepted\" after sending "+
					"windowId learns nothing about its own request", tool, retired, got, wantMessage[retired])
			}
		}
	}

	// Control (a): rejected, not ignored-and-defaulted. If the argument were
	// dropped, send-keys would have resolved to slot 1 and typed there — and
	// what it would have typed is argsFor's sentinel, which is why that value is
	// "echo LEAK" and not something innocuous. Slot 1 is running cat, so the
	// text would be echoed back onto the screen even without an Enter.
	if captured := c.callToolText(t, "capture-pane", map[string]any{}); strings.Contains(captured, "LEAK") {
		t.Errorf("a rejected call still reached slot 1; the pane holds:\n%s", captured)
	}

	// Control (b): the destructive half, which a pane count cannot see. close-pane
	// with an ignored paneId defaults to slot 1 and KILLS it — or, on a pane
	// the user opened, C-c's it and hands it back. The sentinel process is
	// what catches the second one: a release leaves the pane alive and only the
	// process dies.
	if !paneExists(t, pane) {
		t.Fatal("a rejected close-pane killed slot 1")
	}
	if cmd := paneStateNow(t, pane).ForegroundCmd; cmd != "cat" {
		t.Errorf("slot 1's process is %q, want the sentinel \"cat\" still running: a rejected "+
			"close-pane released the pane instead of refusing the call", cmd)
	}

	// Control (c): nothing was created either. A rejected call that resolved a
	// slot on its way to the refusal would leave the user a pane to tidy up, and
	// no response would mention it.
	if after := panesInWindow(t, window); len(after) != len(panesBefore) {
		t.Errorf("the window went from %d panes to %d (%v → %v): a rejected call resolved a slot "+
			"before refusing", len(panesBefore), len(after), panesBefore, after)
	}
}

// TestRejectedSendKeysNeverTypes is control (a) above, made its own test so the
// sentinel it needs cannot collide with the process the close-pane control
// leaves running.
func TestRejectedSendKeysNeverTypes(t *testing.T) {
	c, self := agentPaneFixture(t)
	pane := openSlot(t, c, self, 1)
	waitForPaneIdle(t, pane)

	res := callTool(t, c, "send-keys", map[string]any{
		"paneId": "%1", "keys": "echo LEAK", "enter": true,
	})
	if !res.IsError {
		t.Fatalf("send-keys accepted a paneId: %v", res)
	}
	sleep(500 * time.Millisecond)

	captured := c.callToolText(t, "capture-pane", map[string]any{})
	if strings.Contains(captured, "LEAK") {
		t.Errorf("the rejected send-keys typed into slot 1 anyway — which is what \"ignored\" "+
			"looks like, and it is indistinguishable from success to the caller:\n%s", captured)
	}
}

// ---- created ----

// TestCreatedIsPresentOnCreatingToolsAndAbsentOnReading pins the one field whose
// ABSENCE is meaningful.
//
// created is a discontinuity signal, not a success flag: every call succeeds, and
// what created reports is whether this slot already had a pane. An agent that
// started a dev server in slot 1 and later sees created:true has learned the only
// way it can that the user closed that pane and its process died with it. So a
// creating tool must report it every time, true or false.
//
// A reading tool must not report it at all. A field that is structurally always
// false would teach the model that a read might create — and reads must not.
func TestCreatedIsPresentOnCreatingToolsAndAbsentOnReading(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"send-keys", map[string]any{"keys": "echo created-probe", "enter": true}},
		{"execute-command", map[string]any{"command": "true"}},
		{"write-to-display", map[string]any{"text": "probe"}},
		{"open-pane", map[string]any{}},
		{"run-in-repl", map[string]any{"input": "", "promptPattern": "\\$|>|#|%", "timeout": 3}},
		{"start-and-watch", map[string]any{
			"command": "echo created-probe", "pattern": "created-probe", "timeout": 10,
		}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			c, _ := agentPaneFixture(t)

			// The key is read out of the RAW JSON rather than a decoded bool,
			// because a decoded bool cannot tell "absent" from "false" — which is
			// the whole distinction this test exists for.
			first := createdKey(t, callTool(t, c, tc.tool, tc.args).text(t, tc.tool))
			if first != "true" {
				t.Errorf("the first %s reported created=%s, want true: it had to open slot 1",
					tc.tool, first)
			}
			second := createdKey(t, callTool(t, c, tc.tool, tc.args).text(t, tc.tool))
			if second != "false" {
				t.Errorf("the second %s reported created=%s, want false: the slot already had a "+
					"pane, and a caller that is told otherwise concludes its process died",
					tc.tool, second)
			}
		})
	}

	t.Run("reading tools", func(t *testing.T) {
		c, self := agentPaneFixture(t)
		openSlot(t, c, self, 1)

		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"pane-state", map[string]any{}},
			{"watch-pane", map[string]any{"triggers": "pattern:never-xyzzy", "timeout": 2}},
			{"capture-pane", map[string]any{}},
			{"screenshot-pane", map[string]any{"output": "html"}},
		} {
			res := callTool(t, c, tc.tool, tc.args)
			body := res.text(t, tc.tool)
			// capture-pane and screenshot-pane answer with a pane's content, so
			// their slot rides in structuredContent; the assertion is the same
			// either way — no created key anywhere in the answer.
			if strings.Contains(body, `"created"`) {
				t.Errorf("%s reports created in its body; a reading tool must omit the key, or the "+
					"model learns that a read might create:\n%s", tc.tool, body)
			}
			if _, ok := res.StructuredContent["created"]; ok {
				t.Errorf("%s reports created in structuredContent: %v", tc.tool, res.StructuredContent)
			}
		}
	})

	t.Run("control: a plain bool cannot pass this", func(t *testing.T) {
		// The same assertion applied to a struct with `omitempty` on a plain bool
		// must FAIL to find the key when the value is false. That is the defect
		// D2's pointer removes, and without this control the assertions above
		// would be satisfied by a type that cannot express "absent".
		fixture := struct {
			Slot    int  `json:"slot"`
			Created bool `json:"created,omitempty"`
		}{Slot: 1}
		data, err := json.Marshal(fixture)
		if err != nil {
			t.Fatalf("marshal the control fixture: %v", err)
		}
		if got := createdKey(t, string(data)); got != "" {
			t.Fatalf("the fixture reported created=%s; a bool with omitempty cannot report false, "+
				"which is why created is a pointer", got)
		}
		// And the real type CAN.
		data, err = json.Marshal(slotResolution{Slot: 1, Created: creating(false)})
		if err != nil {
			t.Fatalf("marshal slotResolution: %v", err)
		}
		if got := createdKey(t, string(data)); got != "false" {
			t.Fatalf("slotResolution reported created=%q for an explicit false, want \"false\"", got)
		}
	})
}

// createdKey returns the raw JSON value of the "created" key, or "" when the key
// is absent. Working on the raw text is deliberate: decoding into a bool erases
// the difference this test is about.
func createdKey(t *testing.T, body string) string {
	t.Helper()
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &probe); err != nil {
		// Not a JSON body at all (capture-pane's text, an image) — no key.
		return ""
	}
	raw, ok := probe["created"]
	if !ok {
		return ""
	}
	return string(raw)
}

// ---- The channel event ----

// TestChannelEventNamesTheSlot is the bug this contract would otherwise have
// shipped.
//
// Emit fires from inside monitorPaneFrom, at four return paths, and the handlers
// used to fill the slot in after that function returned. It was invisible while
// WatchResult carried a pane id the monitor populated itself; with the id gone,
// every channel notification would have announced "slot 0" — the one field the
// event exists to carry, and the field the agent passes back to capture-pane.
//
// The controls are what make it a test rather than a coincidence: slot 0 is
// rejected explicitly, and the same watch is run on slot 3, so a hard-coded "1"
// fails as loudly as a zero.
func TestChannelEventNamesTheSlot(t *testing.T) {
	for _, slot := range []int{2, 3} {
		t.Run("slot "+strconv.Itoa(slot), func(t *testing.T) {
			c, self := agentPaneFixture(t, "--channel")
			pane := openSlot(t, c, self, slot)
			tmuxExec(t, "set-option", "-p", "-t", pane, "remain-on-exit", "on")
			drainNotifications(c)

			var result map[string]any
			c.callToolJSON(t, "start-and-watch", map[string]any{
				"slot":     slot,
				"command":  "exit 0",
				"pattern":  "never-matches-anything",
				"triggers": "exit",
				"timeout":  15,
			}, &result)

			if got, _ := result["slot"].(float64); int(got) != slot {
				t.Fatalf("start-and-watch answered for slot %v, want %d", result["slot"], slot)
			}

			notif := waitNotification(t, c, 5*time.Second)
			meta, _ := notif["meta"].(map[string]any)
			if meta == nil {
				t.Fatalf("notification missing meta: %v", notif)
			}
			gotSlot, _ := meta["slot"].(string)
			if gotSlot == "0" {
				t.Fatalf("the channel event reports slot 0: the monitor emitted before the handler "+
					"filled the slot in, so every notification names a slot that does not exist: %v", notif)
			}
			if gotSlot != strconv.Itoa(slot) {
				t.Errorf("meta.slot is %q, want %q", gotSlot, strconv.Itoa(slot))
			}
			content, _ := notif["content"].(string)
			if !strings.Contains(content, "slot "+strconv.Itoa(slot)) {
				t.Errorf("the notification text does not name slot %d: %q", slot, content)
			}
			if idInText.MatchString(content) {
				t.Errorf("the notification text carries a pane id: %q", content)
			}
		})
	}
}

// ---- The isolated socket is reached only when it is asked for ----

// TestVisibleCallsNeverReachTheIsolatedSocket is the negative space around the
// isolated half: a call that names no kind, on a server with no isolated slots,
// must leave that socket alone.
//
// It matters more now than when nothing could reach that socket at all. The
// resolver consults the isolated registry on the way past — that is how an
// omitted kind finds an invisible slot — and CONSULTING must never be
// CREATING. A read that started the isolated server would put a second tmux
// server on every developer's machine for the lifetime of every agent session
// that ever ran one command.
func TestVisibleCallsNeverReachTheIsolatedSocket(t *testing.T) {
	c, _ := agentPaneFixture(t)
	_ = exec.Command("tmux", "-L", headlessSocket, "kill-server").Run()

	// probe answers "what is on the isolated socket right now". An error means no
	// server at all, which is the same answer as an empty list here.
	probe := func() string {
		t.Helper()
		out, err := exec.Command("tmux", append(socketArgs(headlessSocket), "list-sessions")...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}

	c.callToolJSON(t, "execute-command", map[string]any{"command": "echo visible-only"},
		&map[string]any{})
	c.callToolJSON(t, "list-slots", map[string]any{}, &[]map[string]any{})

	if sessions := probe(); sessions != "" {
		t.Errorf("a call that asked for nothing invisible started a session on the isolated "+
			"socket:\n%s", sessions)
	}

	// The positive control, and without it the assertion above is untestable: a
	// probe that can never see anything reports "never reached" for a server that
	// reaches that socket on every call. So make one call that MUST touch it and
	// require the same probe, run the same way, to see the result.
	//
	// The isolated pane is a slotted one rather than an ephemeral one on purpose.
	// An ephemeral pane is destroyed inside its own call and tmux exits the
	// server with its last pane, so the probe would find nothing afterwards and
	// the control would be as blind as the thing it is controlling.
	c.callToolJSON(t, "execute-command", map[string]any{
		"command": "echo invisible", "isolated": true, "slot": 6,
	}, &map[string]any{})
	t.Cleanup(func() { c.callToolJSON(t, "close-pane", map[string]any{"slot": "all"}, &[]map[string]any{}) })

	if probe() == "" {
		t.Fatal("a call that explicitly asked for an isolated pane left nothing on the isolated " +
			"socket either, so the probe cannot see that socket at all and the assertion above " +
			"passes for every possible server")
	}
}

// ---- isolated is on the creating tools and nowhere else ----

// TestIsolatedIsDeclaredOnCreatingToolsOnly reads the property off tools/list,
// because tools/list is what teaches the model which arguments exist.
//
// A reading tool that advertised isolated would be advertising a read that
// creates. A creating tool that did not advertise it would leave the invisible
// half of the contract undiscoverable — the model would have to be told about it
// out of band, which is the situation the whole surface exists to remove.
func TestIsolatedIsDeclaredOnCreatingToolsOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	creating := []string{
		"send-keys", "run-in-repl", "execute-command",
		"start-and-watch", "write-to-display", "open-pane",
	}

	c := newMCPClient(t)
	for name, schema := range toolSchemas(t, c) {
		props, _ := schema["properties"].(map[string]any)
		want := containsString(creating, name)
		for _, arg := range []string{"isolated", "window"} {
			if _, declared := props[arg]; declared != want {
				t.Errorf("%s declares %s=%v, want %v (the six tools that can open a pane declare "+
					"it; the four reading tools and the two registry tools do not)", name, arg, declared, want)
			}
		}
		// label names a slot's pane, which only open-pane is about.
		if _, declared := props["label"]; declared != (name == "open-pane") {
			t.Errorf("%s declares label=%v, want it on open-pane only", name, declared)
		}
	}

	// The rejection is the other half, and it is what stops "not in the schema"
	// from meaning "silently ignored". A reading tool handed isolated:true would
	// otherwise answer about a visible pane and report success.
	res := callTool(t, c, "capture-pane", map[string]any{"slot": 1, "isolated": true})
	if !res.IsError {
		t.Fatalf("capture-pane accepted isolated: a caller that asked for an invisible pane and "+
			"was answered about a visible one has been told its request succeeded: %v", res)
	}
	if got := res.text(t, "capture-pane"); got != isolatedNotAcceptedText {
		t.Errorf("capture-pane refused isolated with %q, want exactly %q", got, isolatedNotAcceptedText)
	}
	res = callTool(t, c, "capture-pane", map[string]any{"slot": 1, "window": true})
	if !res.IsError {
		t.Fatalf("capture-pane accepted window: %v", res)
	}
	if got := res.text(t, "capture-pane"); got != windowNotAcceptedText {
		t.Errorf("capture-pane refused window with %q, want exactly %q", got, windowNotAcceptedText)
	}
}

// ---- tmux's own stderr ----

// TestScrubIDsKeepsTheSentence pins the one chokepoint where the multiplexer's
// own words enter this process.
//
// tmux says "can't find pane %3", and that sentence reaches the model through
// closedPane.Detail and every NewToolResultErrorFromErr in the package — a path
// no response type covers and no schema check can see. The value is replaced
// rather than the message dropped, because the rest of the sentence is the only
// diagnostic the caller gets.
func TestScrubIDsKeepsTheSentence(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"can't find pane %3", "can't find pane <pane>"},
		{"can't find window @2", "can't find window <pane>"},
		{"session not found: $1", "session not found: <pane>"},
		{"%3", "<pane>"},
		{"no server running on /tmp/tmux-501/default", "no server running on /tmp/tmux-501/default"},
		{"100% done", "100% done"},
		{"mcp_pane%3 is not an id we wrote", "mcp_pane%3 is not an id we wrote"},
	} {
		if got := scrubIDs(tc.in); got != tc.want {
			t.Errorf("scrubIDs(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// The control: the scrub is reached from a REAL tmux failure, not only from a
	// unit test. A pane that does not exist is the error tmux phrases with an id
	// in it, and the wrapped error a caller would see must not carry one.
	if testing.Short() {
		t.Skip("the live half requires tmux")
	}
	_, err := newTmuxClient().CapturePane(context.Background(), "%999999", 0, false)
	if err == nil {
		t.Fatal("capturing a pane that does not exist succeeded; the control proves nothing")
	}
	if idInText.MatchString(err.Error()) {
		t.Errorf("a real tmux failure carried an id to the caller: %q", err)
	}
	if !strings.Contains(err.Error(), "<pane>") {
		t.Logf("note: tmux phrased this failure without an id at all: %q", err)
	}
}

// ---- Nothing an id can ride out on ----

// TestNoIdReachesAnyContentBlock is the other half of TestNoResponseCarriesAnId,
// and it is the half that can see where the leaks actually were.
//
// That test marshals response STRUCTS. Three of the four confirmed leaks were
// not in a struct: an image caption, a channel notification line and an error
// sentence built with %v. All three travel as CallToolResult CONTENT — text
// blocks, captions, notification payloads — which a struct-marshalling test is
// structurally blind to. It would have passed through every one of them.
//
// So this drives real calls against real tmux and scans what actually goes on
// the wire: every content block, the structuredContent, and every channel
// notification the calls emitted. The calls are chosen to cover the paths where
// a raw id could plausibly still be formatted — a creation, a read, a render, a
// dead pane, a refusal that names a pane, and a teardown that reports per-pane
// details — rather than to be an exhaustive tour of the surface.
//
// Two paths it deliberately does not reach, so the coverage is not overstated:
// the PNG caption (screenshot-pane's default output needs headless Chrome; the
// html branch is driven here instead), and tmux's own stderr, whose scrub is
// driven end to end by TestScrubIDsKeepsTheSentence's live control.
func TestNoIdReachesAnyContentBlock(t *testing.T) {
	c, self := agentPaneFixture(t, "--channel")

	scanned := 0
	scan := func(label string, raw json.RawMessage) {
		t.Helper()
		scanned++
		if m := idInText.FindString(string(raw)); m != "" {
			t.Errorf("%s emitted something shaped like a multiplexer id (%q) in its result; "+
				"a content block reaches the model verbatim:\n%s", label, m, raw)
		}
	}

	// The control comes FIRST, because a scanner that cannot see a planted id is
	// a test that passes for the wrong reason for the rest of its body. This is
	// the shape every leak had: an id inside a sentence inside a text block.
	planted := json.RawMessage(
		`{"content":[{"type":"text","text":"could not open a pane for slot 1: %3"}],"isError":true}`)
	if m := idInText.FindString(string(planted)); m == "" {
		t.Fatalf("the scanner cannot see an id planted in a content block, so nothing below "+
			"this line proves anything: %s", planted)
	}

	// A creation and a write: the response carries created/slot, and the error
	// texts behind them are the ones that used to name a pane.
	scan("open-pane", c.callToolRaw(t, "open-pane", map[string]any{"slot": 1}))
	scan("send-keys", c.callToolRaw(t, "send-keys", map[string]any{
		"slot": 1, "keys": "echo scan-probe", "enter": true,
	}))

	// The three reads, including the renderer. screenshot-pane goes through the
	// html branch, which is the one that runs without Chrome.
	scan("capture-pane", c.callToolRaw(t, "capture-pane", map[string]any{"slot": 1}))
	scan("pane-state", c.callToolRaw(t, "pane-state", map[string]any{"slot": 1}))
	scan("screenshot-pane", c.callToolRaw(t, "screenshot-pane", map[string]any{
		"slot": 1, "output": "html",
	}))
	scan("list-slots", c.callToolRaw(t, "list-slots", map[string]any{}))

	// The invisible half. An ephemeral one-shot leaves no pane; a slotted
	// isolated pane leaves one, and both answer about a pane with no window.
	scan("execute-command (ephemeral)", c.callToolRaw(t, "execute-command", map[string]any{
		"command": "echo scan-probe", "isolated": true,
	}))
	scan("open-pane (isolated)", c.callToolRaw(t, "open-pane", map[string]any{
		"slot": 4, "isolated": true,
	}))

	// Refusals, which is where an id is likeliest to be formatted into a
	// sentence: a slot that holds nothing, and a slot whose kind disagrees.
	scan("capture-pane (no such slot)", c.callToolRaw(t, "capture-pane", map[string]any{"slot": 9}))
	scan("open-pane (kind conflict)", c.callToolRaw(t, "open-pane", map[string]any{
		"slot": 1, "isolated": true,
	}))

	// A dead pane, which is a pane tmux still knows about and no process is
	// behind — the state pane-state reports through a different branch.
	dead := openSlot(t, c, self, 2)
	tmuxExec(t, "set-option", "-p", "-t", dead, "remain-on-exit", "on")
	tmuxExec(t, "send-keys", "-t", dead, "exit", "Enter")
	waitForPaneDead(t, dead)
	scan("pane-state (dead pane)", c.callToolRaw(t, "pane-state", map[string]any{"slot": 2}))

	// A channel notification, which is not a tool result at all and is the one
	// emission no response type covers.
	drainNotifications(c)
	scan("start-and-watch", c.callToolRaw(t, "start-and-watch", map[string]any{
		"slot": 5, "command": "echo scan-probe", "pattern": "scan-probe", "timeout": 15,
	}))
	notif := waitNotification(t, c, 5*time.Second)
	payload, err := json.Marshal(notif)
	if err != nil {
		t.Fatalf("marshal the channel notification: %v", err)
	}
	scan("notifications/claude/channel", payload)

	// Teardown, whose per-pane detail strings are the closest thing this surface
	// has to a free-text field. The self pane is first marked into slot 3 the
	// way an outer agent's older server would have marked it: a record that
	// carries no session, so this session neither closes nor names it, and the
	// answer for slot 3 is scanned with a real pane in that state.
	tmuxExec(t, "set-option", "-p", "-t", self, paneOptWitness, self)
	tmuxExec(t, "set-option", "-p", "-t", self, paneOptOwner, ownerAgent)
	tmuxExec(t, "set-option", "-p", "-t", self, paneOptSlot, "3")
	scan("close-pane (self)", c.callToolRaw(t, "close-pane", map[string]any{"slot": 3}))
	scan("close-pane (all)", c.callToolRaw(t, "close-pane", map[string]any{"slot": "all"}))

	// Anything that arrived while the calls above ran.
	for {
		select {
		case n := <-c.channelNotifications:
			extra, err := json.Marshal(n)
			if err != nil {
				t.Fatalf("marshal a trailing channel notification: %v", err)
			}
			scan("notifications/claude/channel (trailing)", extra)
			continue
		default:
		}
		break
	}

	if scanned < 15 {
		t.Errorf("only %d results were scanned; the test lost calls somewhere and its silence "+
			"means less than it looks", scanned)
	}
}

// ---- The two tools that never resolve a slot ----

// TestClosePaneRefusesAStatedKind is the rejection rule reaching the one tool it
// stopped short of.
//
// close-pane parses its own slot argument and never calls resolveSlot, so the
// isolated refusal in parseKindArg was unreachable from it: close-pane({slot:2,
// isolated:true}) on a VISIBLE slot 2 killed the pane beside the user, left the
// invisible one running, and reported success. That is the failure D5 refuses
// headless for — the caller stated which pane it meant and the server acted on
// the other one — on the most destructive tool on the surface.
//
// Both spellings are refused. isolated:false is as much a claim about the kind
// as isolated:true is, and close-pane honours neither.
func TestClosePaneRefusesAStatedKind(t *testing.T) {
	c, self := agentPaneFixture(t)
	pane := openSlot(t, c, self, 2)

	for _, stated := range []any{true, false} {
		res := callTool(t, c, "close-pane", map[string]any{"slot": 2, "isolated": stated})
		if !res.IsError {
			t.Fatalf("close-pane accepted isolated:%v; an ignored kind closes whichever pane the "+
				"registry happens to prefer and calls it success: %v", stated, res)
		}
		if got := res.text(t, "close-pane"); got != closeKindNotAcceptedText {
			t.Errorf("close-pane refused isolated:%v with %q, want exactly %q — the refusal has "+
				"to name the way out, or the agent sends the argument again in another shape",
				stated, got, closeKindNotAcceptedText)
		}
	}

	for _, stated := range []any{true, false} {
		res := callTool(t, c, "close-pane", map[string]any{"slot": 2, "window": stated})
		if !res.IsError {
			t.Fatalf("close-pane accepted window:%v: %v", stated, res)
		}
		if got := res.text(t, "close-pane"); got != closeWindowNotAcceptedText {
			t.Errorf("close-pane refused window:%v with %q, want exactly %q", stated, got, closeWindowNotAcceptedText)
		}
	}

	// The refusal is not a no-op dressed as one: the pane it would have killed
	// is still there.
	if !paneExists(t, pane) {
		t.Fatal("close-pane refused the call and closed the pane anyway")
	}

	// Control: the refusal comes from the ARGUMENT, not from the slot. The same
	// call with isolated omitted closes the same pane.
	entries := closedEntries(t, c, map[string]any{"slot": 2})
	if len(entries) != 1 || entries[0]["action"] != actionKilled {
		t.Fatalf("close-pane({slot:2}) answered %v, want a single action:%q entry — if this "+
			"fails, the refusals above prove nothing about isolated", entries, actionKilled)
	}
	if paneExists(t, pane) {
		t.Error("close-pane reported the pane killed and it is still there")
	}
}

// TestPaneArgumentsAreRefusedWhereThereIsNoPane covers the other two tools that
// never resolve a slot.
//
// Neither list-slots nor notify has a pane to address — one answers for every
// slot, the other writes to the user's status line — so a slot or isolated
// argument is a caller belief neither can honour. Silence there is milder than
// close-pane's (nothing is destroyed) but it is the same shape: notify({slot:2})
// would put the message exactly where notify always puts it and report success
// to a caller who thought it had addressed a pane.
func TestPaneArgumentsAreRefusedWhereThereIsNoPane(t *testing.T) {
	c, _ := agentPaneFixture(t)

	for _, tool := range []string{"list-slots", "notify"} {
		for _, arg := range []any{"slot", "isolated", "window"} {
			name, _ := arg.(string)
			args := map[string]any{"message": "hello"}
			if name == "slot" {
				args[name] = 2
			} else {
				args[name] = true
			}
			res := callTool(t, c, tool, args)
			if !res.IsError {
				t.Errorf("%s accepted %s: %v", tool, name, res)
				continue
			}
			if got, want := res.text(t, tool), fmt.Sprintf(noPaneArgumentText, name); got != want {
				t.Errorf("%s refused %s with %q, want exactly %q", tool, name, got, want)
			}
		}

		// Control: the refusal is about the argument. Without it the same call
		// succeeds, so "everything errors" cannot be what the loop measured.
		if res := callTool(t, c, tool, map[string]any{"message": "hello"}); res.IsError {
			t.Errorf("%s failed with no pane argument at all (%v); the refusals above prove "+
				"nothing", tool, res)
		}
	}
}

// TestSendKeysContract: send-keys answers submit on every call, its
// description says what the values mean, and no error text left in the server
// claims that a submitted line was not run.
func TestSendKeysContract(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	c, _ := agentPaneFixture(t)

	raw := c.call(t, "tools/list", map[string]any{})
	var list struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	described := false
	for _, tool := range list.Tools {
		if tool.Name != "send-keys" {
			continue
		}
		described = true
		for _, want := range []string{"submit", `"none"`, `"sent"`, `"confirmed"`, `"unconfirmed"`, "capture-pane"} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("send-keys' description lacks %s:\n%s", want, tool.Description)
			}
		}
	}
	if !described {
		t.Fatal("tools/list has no send-keys")
	}

	for _, args := range []map[string]any{
		{"keys": "echo contract-probe"},
		{"keys": "", "enter": true},
		{"keys": "C-c", "literal": false, "enter": true},
	} {
		res := callTool(t, c, "send-keys", args)
		if res.IsError {
			t.Fatalf("send-keys %v failed: %s", args, res.text(t, "send-keys"))
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(res.text(t, "send-keys")), &out); err != nil {
			t.Fatalf("send-keys %v answered %q: %v", args, res.text(t, "send-keys"), err)
		}
		switch out["submit"] {
		case submitNone, submitSent, submitConfirmed, submitUnconfirmed:
		default:
			t.Errorf("send-keys %v answered submit %v, want one of none, sent, confirmed, unconfirmed", args, out["submit"])
		}
	}

	for _, err := range []error{errShellNotReady, errInputNotTaken, errInputUnconfirmed} {
		if strings.Contains(err.Error(), "line it holds was not run") || strings.Contains(err.Error(), "Enter key") {
			t.Errorf("an input error still claims a submitted line was not run: %q", err)
		}
	}
}

// startAndWatchExitSentence is the sentence start-and-watch's description
// carries about what exitStatus and exitCode describe.
const startAndWatchExitSentence = "exitStatus and exitCode describe the command that the latest " +
	"start-and-watch started in the slot; they say nothing about a command the user typed later, " +
	"or about input sent with send-keys."

// TestStartAndWatchContract: pattern is optional, command is required, and the
// description states what the exit fields describe and when the command runs
// in a subshell.
func TestStartAndWatchContract(t *testing.T) {
	if testing.Short() {
		t.Skip("requires tmux")
	}
	c := newMCPClient(t)
	schema := toolSchemas(t, c)["start-and-watch"]
	props, _ := schema["properties"].(map[string]any)
	if _, ok := props["pattern"]; !ok {
		t.Fatalf("start-and-watch declares no pattern: %v", props)
	}
	required, _ := schema["required"].([]any)
	if containsString(anyStrings(required), "pattern") || !containsString(anyStrings(required), "command") {
		t.Errorf("start-and-watch requires %v, want command and not pattern", required)
	}

	raw := c.call(t, "tools/list", map[string]any{})
	var list struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	for _, tool := range list.Tools {
		if tool.Name != "start-and-watch" {
			continue
		}
		for _, want := range []string{startAndWatchExitSentence, "subshell", "exitStatus", "pattern is optional"} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("start-and-watch's description lacks %q:\n%s", want, tool.Description)
			}
		}
	}

	// A start-and-watch with no pattern ends on its triggers. exit runs in the
	// slot's own shell and ends the slot with it.
	w := watch(t, c, "start-and-watch", map[string]any{"command": "exit 5", "isolated": true, "slot": 9, "timeout": 20})
	requireShellEnded(t, w, 5)
	c.callToolJSON(t, "close-pane", map[string]any{"slot": 9}, &[]closedPane{})
}

// anyStrings keeps the strings of a decoded JSON array.
func anyStrings(values []any) []string {
	var out []string
	for _, v := range values {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
