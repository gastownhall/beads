package db

import (
	"context"

	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// NewProvenanceRepository runs the provenance SQL the DoltStore runs
// (issueops) on the unit of work's statement runner, so every mode shares one
// copy of it. Errors pass through unchanged, as the direct stores pass them.
func NewProvenanceRepository(runner Runner) domain.ProvenanceRepository {
	return &provenanceRepositoryImpl{runner: runner}
}

type provenanceRepositoryImpl struct {
	runner Runner
}

var _ domain.ProvenanceRepository = (*provenanceRepositoryImpl)(nil)

func (r *provenanceRepositoryImpl) Record(ctx context.Context, ev types.ProvenanceEvent) (string, bool, error) {
	return issueops.RecordProvenanceEventInTx(ctx, r.runner, ev)
}

func (r *provenanceRepositoryImpl) Events(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	return issueops.GetProvenanceEventsInTx(ctx, r.runner, issueID, kindFilter)
}

func (r *provenanceRepositoryImpl) ByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error) {
	return issueops.GetProvenanceByRefInTx(ctx, r.runner, ref)
}
