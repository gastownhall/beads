package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// handleLockTimeoutJSON renders a *embeddeddolt.LockTimeoutError for --json
// the way handleSchemaSkewJSON renders its typed refusal: one JSON error
// object on stderr, with a database_locked member carrying the structured
// facts (lock path, data dir, waited, limit, self handles) an agent can
// branch on without scraping prose.
func handleLockTimeoutJSON(e *embeddeddolt.LockTimeoutError) {
	outer := buildJSONError(e.Error(), lockTimeoutJSONHint(e))
	if m, ok := outer.(map[string]interface{}); ok {
		m["database_locked"] = map[string]interface{}{
			"lock_path":      e.LockPath,
			"data_dir":       e.DataDir,
			"waited_seconds": e.Waited.Seconds(),
			"limit_seconds":  e.Limit.Seconds(),
			"self_handles":   e.SelfHandles,
		}
	}
	encoder := json.NewEncoder(os.Stderr)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(outer)
}

func lockTimeoutJSONHint(e *embeddeddolt.LockTimeoutError) string {
	if e.SelfHandles > 0 {
		return fmt.Sprintf("this bd process already holds %d other open handle(s) on the same data directory — a bd bug, please report it", e.SelfHandles)
	}
	return "another process holds the lock; find it from the host with lslocks or fuser -v <lock path>"
}
