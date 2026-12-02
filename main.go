package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"runtime/debug"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// version is the build's version string. GoReleaser sets it at link time
// (-ldflags "-X main.version=<tag>"), so release tarballs report the clean git
// tag; a plain `go build` leaves it as "dev".
var version = "dev"

// resolveVersion returns the build's version. GoReleaser's injected tag wins.
// Failing that — the case that matters for the terminal plugin, which installs
// this via `go install github.com/MadAppGang/tmux-mcp/v2@latest` (its setup.go
// dependency) — the resolved tag is carried in the binary's build info. That is
// accepted only when it is a clean release tag: never the "(devel)" placeholder
// and never a build with metadata such as the "+dirty" suffix a modified working
// tree adds, so the reported version is always a real release and never a weird
// local-build string.
func resolveVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" && !strings.Contains(v, "+") {
			return v
		}
	}
	return version
}

func main() {
	shellType := flag.String("shell-type", "bash",
		"Fallback shell for execute-command's exit-status wrapper (bash/zsh/fish), "+
			"used only when a pane's own shell cannot be identified")
	channelMode := flag.Bool("channel", false, "Enable Claude Code channel mode: push terminal events as channel notifications")
	showVersion := flag.Bool("version", false, "Print the version and exit")

	// -backend selects the multiplexer: auto (the default), tmux or herdr.
	// Nothing about the tool surface depends on the answer — the same tools,
	// arguments and results under every backend — so an agent cannot tell
	// which one it is under, and a config that says --backend=tmux keeps
	// working.
	//
	// auto is detectBackend's rule: the multiplexer whose pane this process
	// runs in, with process ancestry deciding between the two when both have
	// left their variables in the environment. With nothing detected the answer
	// is still tmux — invisible slots need no window and work outside it, so
	// refusing to start would remove the one mode that still functions there.
	//
	// $MAGMUX_SOCK is RESERVED and deliberately not implemented: detecting it now
	// would hand a caller a backend that does not exist.
	backendName := flag.String("backend", backendAuto, "Multiplexer backend: auto, tmux or herdr")

	flag.Parse()

	if *showVersion {
		fmt.Println(resolveVersion())
		return
	}

	if !validBackendFlag(*backendName) {
		log.Fatal(errUnknownBackend(*backendName))
	}

	// The policy layer holds the port and nothing else, so no handler can reach
	// a multiplexer command even by accident.
	//
	// Constructing a tmux backend also fixes this server's isolated namespace
	// and reclaims the namespaces of servers that are gone — see
	// reapOrphanedNamespaces. Under herdr the same happens for the tmux
	// namespace that serves isolated slots, when tmux is installed.
	var backend Backend
	switch detectFromProcess(*backendName) {
	case detectedHerdr:
		hb, err := newHerdrBackend()
		if err != nil {
			log.Fatalf("herdr backend: %v", err)
		}
		backend = hb
	case detectedTmux:
		backend = newTmuxBackend(newTmuxClient())
	default:
		tb := newTmuxBackend(newTmuxClient())
		tb.noWindow = true
		backend = tb
	}
	sl := newSlots(backend)
	sl.shell = *shellType

	// The run directories of start-and-watch commands whose server is gone are
	// removed now; this server's own go when it shuts down. Slot dirs of the
	// shell integration are kept the same way.
	sweepRunDirs()
	sl.integ.sweepSlotDirs()

	// Resource capabilities are NOT advertised: this server registers no
	// resources. The two it used to serve were tmux://sessions and the
	// tmux://pane/{paneId} template, and the template is a paneId in the
	// surface — the one thing this contract does not have. Advertising an empty
	// capability would tell a client to call resources/list for nothing.
	var serverOpts []server.ServerOption
	serverOpts = append(serverOpts,
		server.WithToolCapabilities(true),
	)

	if *channelMode {
		hooks := &server.Hooks{}
		hooks.AddAfterInitialize(func(
			ctx context.Context, id any,
			req *mcp.InitializeRequest,
			result *mcp.InitializeResult,
		) {
			if result.Capabilities.Experimental == nil {
				result.Capabilities.Experimental = make(map[string]any)
			}
			result.Capabilities.Experimental["claude/channel"] = map[string]any{}
		})
		serverOpts = append(serverOpts,
			server.WithHooks(hooks),
			server.WithInstructions(channelInstructions),
		)
	}

	s := server.NewMCPServer("tmux-mcp", resolveVersion(), serverOpts...)

	emitter := newChannelEmitter(*channelMode, s)

	registerAgentTools(s, sl, emitter)

	err := server.ServeStdio(s)
	sl.runs.dropAll()
	sl.integ.removeAll()
	if err != nil {
		log.Fatalf("server error: %v", err)
	}
}

// ---- Helpers ----

// jsonResult marshals v to indented JSON and returns it as a tool result.
func jsonResult(v any) (*mcp.CallToolResult, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultErrorFromErr("failed to serialize result", err), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}
