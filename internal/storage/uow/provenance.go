package uow

import (
	"context"
	"fmt"

	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// Provenance through a unit of work (GH#8694).
//
// The provenance log has no use case: both store backends run the
// internal/storage/issueops …InTx functions on their own transaction. These run
// the SAME functions on the unit of work's statement runner, which satisfies
// the issueops DBTX seam the way the importer's does, so the proxied-server
// route records and reads exactly what the other two routes do instead of a
// second copy of the SQL. They run inside the caller's unit of work and do not
// commit; the caller chooses the commit message.

// RecordProvenanceEventInUOW validates and appends ev in uw. inserted is false
// when an event with the same deterministic id was already recorded.
func RecordProvenanceEventInUOW(ctx context.Context, uw UnitOfWork, ev types.ProvenanceEvent) (id string, inserted bool, err error) {
	runner, err := provenanceStatementRunner(uw)
	if err != nil {
		return "", false, err
	}
	return storageissueops.RecordProvenanceEventInTx(ctx, runner, ev)
}

// GetProvenanceEventsInUOW returns issueID's provenance events in uw, optionally
// only those of kindFilter.
func GetProvenanceEventsInUOW(ctx context.Context, uw UnitOfWork, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	runner, err := provenanceStatementRunner(uw)
	if err != nil {
		return nil, err
	}
	return storageissueops.GetProvenanceEventsInTx(ctx, runner, issueID, kindFilter)
}

// GetProvenanceByRefInUOW returns every provenance event bound to ref in uw.
func GetProvenanceByRefInUOW(ctx context.Context, uw UnitOfWork, ref string) ([]types.ProvenanceEvent, error) {
	runner, err := provenanceStatementRunner(uw)
	if err != nil {
		return nil, err
	}
	return storageissueops.GetProvenanceByRefInTx(ctx, runner, ref)
}

// provenanceStatementRunner is importStatementRunner for the provenance log:
// the unit of work is unwrapped past any decorator before its statement runner
// is taken. A provenance write therefore fires no hook, as on the two store
// backends, where RecordProvenanceEvent fires none either.
func provenanceStatementRunner(uw UnitOfWork) (storageissueops.DBTX, error) {
	b, ok := unwrapUOW(uw).(*baseUOW)
	if !ok {
		return nil, fmt.Errorf("uow: provenance: %T does not expose a statement runner", uw)
	}
	return b.tx.Runner(), nil
}
