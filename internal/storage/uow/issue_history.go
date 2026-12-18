package uow

import (
	"context"
	"fmt"

	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	publicops "github.com/steveyegge/beads/issueops"
)

// IssueHistorySource is the capability accessor a unit-of-work provider
// offers for the issue-history role.
type IssueHistorySource interface {
	IssueHistory() (publicops.IssueHistory, error)
}

// issueHistory reads an issue's audit trail and committed snapshots through a
// unit of work.
type issueHistory struct {
	provider UnitOfWorkProvider
}

// IssueHistory returns the issue-history surface for this provider.
func (p *doltSQLProvider) IssueHistory() (publicops.IssueHistory, error) {
	return NewIssueHistory(p)
}

// NewIssueHistory constructs a public IssueHistory backed by provider.
func NewIssueHistory(provider UnitOfWorkProvider) (publicops.IssueHistory, error) {
	if isNilUnitOfWorkProvider(provider) {
		return nil, fmt.Errorf("new issue history: unit-of-work provider must not be nil")
	}
	return &issueHistory{provider: provider}, nil
}

var _ publicops.IssueHistory = (*issueHistory)(nil)

// Events answers one page inside one read-only unit of work, through the use
// case: the same body the store legs run
// (storageissueops.IssueEventsPageInTx).
func (h *issueHistory) Events(ctx context.Context, req publicops.IssueEventsRequest) (publicops.IssueEventsPage, error) {
	if err := storageissueops.ValidateIssueEventsRequest(req); err != nil {
		return publicops.IssueEventsPage{}, err
	}
	return RunTxRead(ctx, h.provider, func(ctx context.Context, uw UnitOfWork) (publicops.IssueEventsPage, error) {
		return uw.IssueUseCase().IssueEventsPage(ctx, req)
	})
}

// Snapshots answers the committed snapshots inside one read-only unit of work,
// through the use case's History (storageissueops.HistoryInTx).
func (h *issueHistory) Snapshots(ctx context.Context, req publicops.IssueHistoryRequest) ([]publicops.IssueSnapshot, error) {
	if err := storageissueops.ValidateIssueHistoryRequest(req); err != nil {
		return nil, err
	}
	return RunTxRead(ctx, h.provider, func(ctx context.Context, uw UnitOfWork) ([]publicops.IssueSnapshot, error) {
		entries, err := uw.IssueUseCase().History(ctx, req.IssueID)
		if err != nil {
			return nil, err
		}
		return storageissueops.IssueSnapshotsOf(entries, req.Limit), nil
	})
}
