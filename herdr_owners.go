package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// The herdr owners file says which agent session each slot belongs to, and
// what kind of slot it is. Under tmux the same two facts are pane options
// (@mcp_session and @mcp_kind); herdr panes carry no options, so they live in
// a file beside the registry:
//
//	$XDG_STATE_HOME/tmux-mcp/herdr/<sha256 of the socket path>.owners.json
//
// It is a file of its own, and that is the point. The registry and the layout
// store keep the shapes every earlier version reads and rewrites, so their
// readers outside this binary keep working, and an older server sharing the
// herdr server can rewrite or prune either of them from a stale snapshot. No
// older binary knows this file exists, so nothing but this code ever rewrites
// it, and ownership cannot be lost to an older server's write.
//
// A slot is this session's only when the registry confirms it (owner and slot,
// witnessed by herdr's terminal id) AND this file names it with the same pane
// id, the same terminal id and this session's mark. A registry record with no
// entry here belongs to nobody: every record an older server wrote is such a
// record, and none of them says which session wrote it.
//
// # Reads and writes
//
// Every write is one read-modify-write under an exclusive lock on the sibling
// .lock file, written to a temporary file and renamed into place, with the same
// helpers the layout store uses. A writer that prunes entries herdr no longer
// confirms takes its pane list INSIDE that lock, for the reason validFrom
// gives: a list taken before the lock can predate a pane another server has
// just registered, and pruning against it would delete a live slot's entry.
//
// A read never prunes. A file that cannot be read or parsed is an error, never
// "empty": empty would answer "this session has no slots", and the next call
// would open a second pane for a slot that already has one.
//
// The owners lock and the registry lock are never held together.

// herdrOwner is one slot's owner and kind.
type herdrOwner struct {
	PaneID       string `json:"pane_id"`
	TerminalID   string `json:"terminal_id"`
	AgentSession string `json:"agent_session"`
	Kind         string `json:"kind"`
}

// herdrOwnersFile is the file's shape.
type herdrOwnersFile struct {
	Version int          `json:"version"`
	Entries []herdrOwner `json:"entries"`
}

const herdrOwnersVersion = 1

// herdrOwners is the owners file for one herdr server.
type herdrOwners struct {
	path string
	mu   sync.Mutex
}

// herdrOwnersPath names the owners file that sits beside a registry file.
func herdrOwnersPath(registryPath string) string {
	return strings.TrimSuffix(registryPath, ".json") + ".owners.json"
}

// errNoOwnersFile is a write to a backend that was built without one.
var errNoOwnersFile = errors.New("there is nowhere to record which session owns a slot")

// ownersPruneHook, when set, runs in every pruning write just before the lock
// is taken. It is nil in production. It lets a test publish another server's
// entry at the moment a stale snapshot would have missed it.
var ownersPruneHook func()

// read returns the entries, under the lock. A missing file is empty; any other
// failure is an error.
func (o *herdrOwners) read() ([]herdrOwner, error) {
	if o == nil {
		return nil, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	unlock, err := lockSibling(o.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return o.load()
}

// write applies change under the lock and stores the result. When snapshot is
// not nil, the entries herdr no longer confirms are dropped first, against a
// pane list snapshot takes once the lock is held.
func (o *herdrOwners) write(
	snapshot func() (map[string]string, error), change func([]herdrOwner) []herdrOwner,
) error {
	if o == nil {
		return errNoOwnersFile
	}
	if snapshot != nil && ownersPruneHook != nil {
		ownersPruneHook()
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	unlock, err := lockSibling(o.path)
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := o.load()
	if err != nil {
		return err
	}
	if snapshot != nil {
		live, err := snapshot()
		if err != nil {
			return err
		}
		entries = pruneOwners(entries, live)
	}
	next := change(entries)
	if next == nil {
		next = []herdrOwner{}
	}
	data, err := json.MarshalIndent(herdrOwnersFile{Version: herdrOwnersVersion, Entries: next}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the slot owners: %w", err)
	}
	return writeFileAtomic(o.path, append(data, '\n'))
}

// upsert records one slot's owner, replacing any entry for the same pane, and
// prunes on the way past.
func (o *herdrOwners) upsert(snapshot func() (map[string]string, error), e herdrOwner) error {
	return o.write(snapshot, func(entries []herdrOwner) []herdrOwner {
		out := entries[:0]
		for _, old := range entries {
			if old.PaneID != e.PaneID {
				out = append(out, old)
			}
		}
		return append(out, e)
	})
}

// remove drops a pane's entry, if it has one.
func (o *herdrOwners) remove(paneID string) error {
	return o.write(nil, func(entries []herdrOwner) []herdrOwner {
		out := entries[:0]
		for _, e := range entries {
			if e.PaneID != paneID {
				out = append(out, e)
			}
		}
		return out
	})
}

// rename carries a pane's entry over to the identity herdr gave the pane when
// it moved it, with the terminal id herdr now reports as its witness. Session
// and kind are kept. A pane with no entry has nothing to carry over.
func (o *herdrOwners) rename(oldID, newID, terminalID string) error {
	return o.write(nil, func(entries []herdrOwner) []herdrOwner {
		for i := range entries {
			if entries[i].PaneID == oldID {
				entries[i].PaneID, entries[i].TerminalID = newID, terminalID
			}
		}
		return entries
	})
}

// load reads the file. The caller holds the lock.
func (o *herdrOwners) load() ([]herdrOwner, error) {
	data, err := os.ReadFile(o.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the slot owners: %w", err)
	}
	var file herdrOwnersFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("the slot owners file does not parse: %w", err)
	}
	if file.Version != herdrOwnersVersion {
		return nil, fmt.Errorf("the slot owners file has version %d, and this binary reads version %d",
			file.Version, herdrOwnersVersion)
	}
	return file.Entries, nil
}

// pruneOwners keeps the entries whose pane herdr still lists with the same
// terminal id. live must be the server's whole pane list.
func pruneOwners(entries []herdrOwner, live map[string]string) []herdrOwner {
	out := entries[:0]
	for _, e := range entries {
		if term, ok := live[e.PaneID]; ok && term != "" && term == e.TerminalID {
			out = append(out, e)
		}
	}
	return out
}
