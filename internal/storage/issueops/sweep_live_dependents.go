package issueops

import (
	"context"
	"database/sql"

	"github.com/steveyegge/beads/internal/types"
)

// LiveDependentsInTx returns which of the candidates a live row depends on
// through a protecting edge, directly or through another candidate, on the
// caller's transaction. It is the walk the Sweeper role runs under
// issueops.SweepRequest.ProtectLiveDependents, run over the caller's own
// candidates, so its answer follows from those candidates and is not promised
// to match what a sweep of the same workspace holds back.
//
// It is the body of storage.LiveDependentsReader on both Dolt-backed stores,
// for the retention doors that delete closed beads outside the role: `bd gc`'s
// decay, `bd admin cleanup` and the stale-closed-issues `bd doctor --fix`. It
// calls the role's own sweepLiveDependentsInTx rather than repeating it, so a
// door and the role cannot come to walk the edges differently, and a change
// to that walk reaches every door at once.
func LiveDependentsInTx(ctx context.Context, tx *sql.Tx, candidates []*types.Issue) (map[string]bool, error) {
	return sweepLiveDependentsInTx(ctx, tx, candidates)
}
