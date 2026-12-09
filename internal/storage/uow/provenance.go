package uow

import (
	"context"

	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// Provenance through a unit of work (GH#8694): the proxied-server route for
// `bd provenance`. The verbs run the SAME issueops functions the two store
// backends call, through the unit of work's own use case, so nothing peels a
// decorator and the routes cannot drift on SQL, validation or ordering. A
// provenance write fires no hook on any plumbing; the notifying wrapper passes
// the use case through and records nothing.

// RecordProvenanceEvent appends ev through ONE unit of work, committing like
// the direct store does: an inserted event commits exactly the
// provenance_events table under the shared "bd: provenance <kind> <issue>"
// message — a scoped commit (ScopedCommitter), never DOLT_COMMIT('-Am'), so
// another writer's uncommitted change to any other table stays where it was —
// and an event that was already recorded inserts nothing and makes no Dolt
// commit at all. The id is content-addressed and the insert is INSERT IGNORE,
// so a replayed serialization loser is harmless.
func RecordProvenanceEvent(ctx context.Context, p UnitOfWorkProvider, ev types.ProvenanceEvent) (string, bool, error) {
	type outcome struct {
		id       string
		inserted bool
	}
	out, err := RunTxScoped(ctx, p, func(ctx context.Context, uw UnitOfWork) (outcome, []string, string, error) {
		id, inserted, err := uw.ProvenanceUseCase().Record(ctx, ev)
		if err != nil {
			return outcome{}, nil, "", err
		}
		if !inserted {
			// Already recorded: a plain SQL COMMIT, no Dolt commit (the
			// direct route commits nothing for a duplicate either).
			return outcome{id: id}, nil, "", nil
		}
		return outcome{id: id, inserted: true},
			[]string{storageissueops.ProvenanceTable}, storageissueops.ProvenanceCommitMessage(ev), nil
	})
	if err != nil {
		return "", false, err
	}
	return out.id, out.inserted, nil
}

// GetProvenanceEvents returns an issue's provenance events through one read
// unit of work: the same rows, order and kind filter the store backends'
// GetProvenanceEvents return.
func GetProvenanceEvents(ctx context.Context, p UnitOfWorkProvider, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	return RunTxRead(ctx, p, func(ctx context.Context, uw UnitOfWork) ([]types.ProvenanceEvent, error) {
		return uw.ProvenanceUseCase().Events(ctx, issueID, kindFilter)
	})
}

// GetProvenanceByRef returns every event bound to ref through one read unit
// of work: the same rows and order the store backends' GetProvenanceByRef
// returns. An unknown ref is an empty list, never an error and never a panic.
func GetProvenanceByRef(ctx context.Context, p UnitOfWorkProvider, ref string) ([]types.ProvenanceEvent, error) {
	return RunTxRead(ctx, p, func(ctx context.Context, uw UnitOfWork) ([]types.ProvenanceEvent, error) {
		return uw.ProvenanceUseCase().ByRef(ctx, ref)
	})
}
