package domain

import (
	"context"

	"github.com/steveyegge/beads/internal/types"
)

// ProvenanceSQLRepository is the transaction-bound persistence seam for the
// append-only provenance event log.
type ProvenanceSQLRepository interface {
	RecordProvenanceEvent(ctx context.Context, ev types.ProvenanceEvent) (id string, inserted bool, err error)
	GetProvenanceEvents(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error)
	GetProvenanceByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error)
}

// ProvenanceUseCase serves `bd provenance` in proxied-server mode. The method
// names and contracts match storage.Storage's provenance methods: recording is
// idempotent on a deterministic id (inserted is false for a duplicate), and the
// reads order by occurred_at (nulls last) then id. The caller owns the commit.
type ProvenanceUseCase interface {
	RecordProvenanceEvent(ctx context.Context, ev types.ProvenanceEvent) (id string, inserted bool, err error)
	GetProvenanceEvents(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error)
	GetProvenanceByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error)
}

func NewProvenanceUseCase(repo ProvenanceSQLRepository) ProvenanceUseCase {
	return &provenanceUseCase{repo: repo}
}

type provenanceUseCase struct {
	repo ProvenanceSQLRepository
}

var _ ProvenanceUseCase = (*provenanceUseCase)(nil)

func (u *provenanceUseCase) RecordProvenanceEvent(ctx context.Context, ev types.ProvenanceEvent) (string, bool, error) {
	return u.repo.RecordProvenanceEvent(ctx, ev)
}

func (u *provenanceUseCase) GetProvenanceEvents(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	return u.repo.GetProvenanceEvents(ctx, issueID, kindFilter)
}

func (u *provenanceUseCase) GetProvenanceByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error) {
	return u.repo.GetProvenanceByRef(ctx, ref)
}
