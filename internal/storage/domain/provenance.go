package domain

import (
	"context"

	"github.com/steveyegge/beads/internal/types"
)

// ProvenanceRepository reads and appends the provenance event log
// (provenance_events) inside the unit of work's transaction.
type ProvenanceRepository interface {
	Record(ctx context.Context, ev types.ProvenanceEvent) (id string, inserted bool, err error)
	Events(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error)
	ByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error)
}

// ProvenanceUseCase serves `bd provenance record|log|by-ref` on a unit of
// work. Record appends idempotently (inserted is false for an event already
// recorded); it fires no hook, as the DoltStorage plumbing fires none.
type ProvenanceUseCase interface {
	Record(ctx context.Context, ev types.ProvenanceEvent) (id string, inserted bool, err error)
	Events(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error)
	ByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error)
}

func NewProvenanceUseCase(repo ProvenanceRepository) ProvenanceUseCase {
	return &provenanceUseCaseImpl{repo: repo}
}

type provenanceUseCaseImpl struct {
	repo ProvenanceRepository
}

var _ ProvenanceUseCase = (*provenanceUseCaseImpl)(nil)

func (u *provenanceUseCaseImpl) Record(ctx context.Context, ev types.ProvenanceEvent) (string, bool, error) {
	return u.repo.Record(ctx, ev)
}

func (u *provenanceUseCaseImpl) Events(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	return u.repo.Events(ctx, issueID, kindFilter)
}

func (u *provenanceUseCaseImpl) ByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error) {
	return u.repo.ByRef(ctx, ref)
}
