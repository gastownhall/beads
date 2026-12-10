package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// renderLockTimeout prints an embedded open's bounded lock-wait failure
// (GH#8682): the LOCK path, how long the command waited, the
// BEADS_LOCK_TIMEOUT bound and who most likely holds the lock. The message is
// spelled by remedy.PrintedText, as bd's other error printers spell theirs.
func renderLockTimeout(e *embeddeddolt.LockTimeoutError) {
	if jsonOutput {
		handleLockTimeoutJSON(e)
		return
	}
	fmt.Fprintf(os.Stderr, "Error: failed to open database: %s\n", remedy.PrintedText(e.Error()))
}

// handleLockTimeoutJSON writes one JSON error object to stderr, shaped like
// the other typed open errors (handleSchemaSkewJSON): buildJSONError plus a
// database_locked member with the machine-readable details. waiter_pid is
// the pid of the process that waited, not of the holder, which bd cannot see
// in another process.
func handleLockTimeoutJSON(e *embeddeddolt.LockTimeoutError) {
	outer := buildJSONError(e.Error(), e.Hint())
	if m, ok := outer.(map[string]interface{}); ok {
		m["database_locked"] = map[string]interface{}{
			"lock_path":      e.LockPath,
			"data_dir":       e.DataDir,
			"waited_seconds": e.Waited.Seconds(),
			"limit_seconds":  e.Limit.Seconds(),
			"canceled":       e.Canceled,
			"waiter_pid":     e.Pid,
			"self_handles":   e.SelfHandles,
		}
	}
	encoder := json.NewEncoder(os.Stderr)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(outer)
}
