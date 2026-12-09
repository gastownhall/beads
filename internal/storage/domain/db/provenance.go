package db

import (
	"context"

	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// NewProvenanceSQLRepository binds the issueops provenance helpers (the same
// SQL the direct DoltStore and embedded routes run) to a unit of work's runner.
func NewProvenanceSQLRepository(runner Runner) domain.ProvenanceSQLRepository {
	return &provenanceSQLRepository{runner: runner}
}

type provenanceSQLRepository struct {
	runner Runner
}

var _ domain.ProvenanceSQLRepository = (*provenanceSQLRepository)(nil)

func (r *provenanceSQLRepository) RecordProvenanceEvent(ctx context.Context, ev types.ProvenanceEvent) (string, bool, error) {
	return issueops.RecordProvenanceEventInTx(ctx, r.runner, ev)
}

func (r *provenanceSQLRepository) GetProvenanceEvents(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	return issueops.GetProvenanceEventsInTx(ctx, r.runner, issueID, kindFilter)
}

func (r *provenanceSQLRepository) GetProvenanceByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error) {
	return issueops.GetProvenanceByRefInTx(ctx, r.runner, ref)
}
