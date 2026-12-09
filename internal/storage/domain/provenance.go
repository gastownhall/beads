package domain

import (
	"context"

	"github.com/steveyegge/beads/internal/types"
)

// ProvenanceSQLRepository is the transaction-bound persistence seam for the
// append-only provenance event log: recording an event idempotently and
// reading it back by issue or by ref.
type ProvenanceSQLRepository interface {
	RecordProvenanceEvent(ctx context.Context, ev types.ProvenanceEvent) (id string, inserted bool, err error)
	GetProvenanceEvents(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error)
	GetProvenanceByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error)
}

// ProvenanceUseCase exposes the three provenance verbs a proxied-server
// command needs — record, log, by-ref — without leaking a raw SQL connection.
// The method set is named after storage.Storage's, so both planes read the
// same operations.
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