package workapi

import (
	"github.com/steveyegge/beads/internal/types"
)

// MRWispLabel identifies merge-request wisp beads (the label the
// merge-request queue stamps on them, gastown internal/cmd/mq_submit.go).
// MR wisps are the durable queue record for open merge requests;
// destroying them loses merge state the refinery still depends on.
// Unscoped wisp GC destroyed live MR wisps (ga-g2o: ga-wisp-32g live queue
// entry, ga-wisp-0e1 closed evidence cited by an MR), and wisps are
// dolt_ignore, so the loss was unrecoverable.
//
// Labels live in wisp_labels and persist past close, so every destructive
// cleanup path (wisp gc abandoned mode, wisp gc --closed, and the shared
// sweep recheck behind bd purge / bd prune / bd gc decay) skips labeled
// beads — live AND closed. The skip direction is fail-safe: cleanup
// deletes less, never more.
const MRWispLabel = "gt:merge-request"

// HasMRWispLabel reports whether the issue carries the merge-request
// protection label. Nil-safe. Callers must hydrate labels (the default
// SearchIssues behavior — labels are always hydrated unless the filter
// sets SkipLabels); an unhydrated issue reads as unprotected.
func HasMRWispLabel(issue *types.Issue) bool {
	if issue == nil {
		return false
	}
	for _, label := range issue.Labels {
		if label == MRWispLabel {
			return true
		}
	}
	return false
}
