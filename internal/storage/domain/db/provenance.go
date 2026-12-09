package db

import (
	"context"

	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// NewProvenanceRepository binds the provenance event log to a transaction's
// runner. The SQL lives in issueops, shared with the two store backends, so
// the routes cannot drift on it (GH#8694).
func NewProvenanceRepository(runner Runner) domain.ProvenanceRepository {
	return &provenanceRepository{runner: runner}
}

type provenanceRepository struct {
	runner Runner
}

var _ domain.ProvenanceRepository = (*provenanceRepository)(nil)

func (r *provenanceRepository) Record(ctx context.Context, ev types.ProvenanceEvent) (string, bool, error) {
	return issueops.RecordProvenanceEventInTx(ctx, r.runner, ev)
}

func (r *provenanceRepository) Events(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	return issueops.GetProvenanceEventsInTx(ctx, r.runner, issueID, kindFilter)
}

func (r *provenanceRepository) ByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error) {
	return issueops.GetProvenanceByRefInTx(ctx, r.runner, ref)
}
