package uow

import (
	"context"

	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

type provenanceRecordResult struct {
	id       string
	inserted bool
}

// RecordProvenanceEvent appends a provenance event through the unit of work's
// ProvenanceUseCase, the proxied-server twin of DoltStore.RecordProvenanceEvent.
// An inserted event is committed as the DoltStore commits it: only
// provenance_events is staged (RunTxScoped's ScopedCommitter, never
// DOLT_COMMIT('-Am'), so another writer's uncommitted change does not ride
// along), under issueops.ProvenanceCommitMessage. An event already recorded
// makes no Dolt commit. Replaying a serialization loser is safe: the id is
// content-addressed and the insert is INSERT IGNORE.
func RecordProvenanceEvent(ctx context.Context, p UnitOfWorkProvider, ev types.ProvenanceEvent) (id string, inserted bool, err error) {
	r, err := RunTxScoped(ctx, p, func(ctx context.Context, uw UnitOfWork) (provenanceRecordResult, []string, string, error) {
		id, inserted, err := uw.ProvenanceUseCase().Record(ctx, ev)
		if err != nil {
			return provenanceRecordResult{}, nil, "", err
		}
		if !inserted {
			return provenanceRecordResult{id: id}, nil, "", nil
		}
		return provenanceRecordResult{id: id, inserted: true},
			[]string{issueops.ProvenanceTable}, issueops.ProvenanceCommitMessage(ev), nil
	})
	if err != nil {
		return "", false, err
	}
	return r.id, r.inserted, nil
}

// GetProvenanceEvents reads an issue's provenance events (a non-empty
// kindFilter keeps one kind), ordered as the DoltStore orders them.
func GetProvenanceEvents(ctx context.Context, p UnitOfWorkProvider, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	return RunTxRead(ctx, p, func(ctx context.Context, uw UnitOfWork) ([]types.ProvenanceEvent, error) {
		return uw.ProvenanceUseCase().Events(ctx, issueID, kindFilter)
	})
}

// GetProvenanceByRef reads every provenance event bound to the opaque ref,
// ordered as the DoltStore orders them.
func GetProvenanceByRef(ctx context.Context, p UnitOfWorkProvider, ref string) ([]types.ProvenanceEvent, error) {
	return RunTxRead(ctx, p, func(ctx context.Context, uw UnitOfWork) ([]types.ProvenanceEvent, error) {
		return uw.ProvenanceUseCase().ByRef(ctx, ref)
	})
}
