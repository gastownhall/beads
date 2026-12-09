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
	// Events returns an issue's events ordered by occurred_at (nulls last)
	// then id; a non-empty kindFilter keeps only that kind.
	Events(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error)
	// ByRef returns every event bound to the opaque ref, ordered like Events.
	ByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error)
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
	Events(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error)
	ByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error)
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

func (u *provenanceUseCase) Events(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	return u.repo.Events(ctx, issueID, kindFilter)
}

func (u *provenanceUseCase) ByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error) {
	return u.repo.ByRef(ctx, ref)
}
