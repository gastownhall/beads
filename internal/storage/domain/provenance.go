package domain

import (
	"context"

	"github.com/steveyegge/beads/internal/types"
)

// ProvenanceRepository is the transaction-bound persistence seam for the
// append-only provenance event log (issueops, migration 0063).
type ProvenanceRepository interface {
	// Record appends ev idempotently: the id is content-addressed, so a
	// duplicate of an event already recorded inserts nothing and reports
	// inserted=false with the existing id.
	Record(ctx context.Context, ev types.ProvenanceEvent) (id string, inserted bool, err error)
}

// ProvenanceUseCase serves `bd provenance` on the unit-of-work plumbing. It
// adds no policy: the repository runs the same issueops functions the two
// store backends call, so every route accepts, refuses and orders the same
// events. The use case exists so the proxied-server route reaches the log
// through the unit of work's own surface, without peeling the notifying
// decorator: provenance fires no hook on any plumbing (the parity reason is
// recorded in uow's notifying_parity_test.go).
type ProvenanceUseCase interface {
	Record(ctx context.Context, ev types.ProvenanceEvent) (id string, inserted bool, err error)
}

func NewProvenanceUseCase(repo ProvenanceRepository) ProvenanceUseCase {
	return &provenanceUseCase{repo: repo}
}

type provenanceUseCase struct {
	repo ProvenanceRepository
}

var _ ProvenanceUseCase = (*provenanceUseCase)(nil)

func (u *provenanceUseCase) Record(ctx context.Context, ev types.ProvenanceEvent) (string, bool, error) {
	return u.repo.Record(ctx, ev)
}
