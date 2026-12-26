package dolt

import (
	"context"
	"database/sql"

	"github.com/steveyegge/beads/internal/storage"
	storeops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/issueops"
)

// IssueHistory returns the issue-history surface for this store: the audit
// trail and the committed snapshots `bd history` prints.
func (s *DoltStore) IssueHistory() (issueops.IssueHistory, error) {
	if s == nil {
		return nil, &storage.ErrUnsupported{Op: "IssueHistory", Backend: "nil"}
	}
	return &issueHistoryRole{store: s}, nil
}

// issueHistoryRole answers both reads around the shared bodies in
// internal/storage/issueops (issue_history.go).
type issueHistoryRole struct{ store *DoltStore }

var _ issueops.IssueHistory = (*issueHistoryRole)(nil)

func (h *issueHistoryRole) Events(ctx context.Context, req issueops.IssueEventsRequest) (issueops.IssueEventsPage, error) {
	if err := storeops.ValidateIssueEventsRequest(req); err != nil {
		return issueops.IssueEventsPage{}, err
	}
	var page issueops.IssueEventsPage
	err := h.store.withReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		page, err = storeops.IssueEventsPageInTx(ctx, tx, req)
		return err
	})
	if err != nil {
		return issueops.IssueEventsPage{}, err
	}
	return page, nil
}

// Snapshots runs under withReadTxLongTimeout, as History does: the
// dolt_history_issues scan can outlast the shared pool's read timeout
// (ga-ahnxx).
func (h *issueHistoryRole) Snapshots(ctx context.Context, req issueops.IssueHistoryRequest) ([]issueops.IssueSnapshot, error) {
	if err := storeops.ValidateIssueHistoryRequest(req); err != nil {
		return nil, err
	}
	var out []issueops.IssueSnapshot
	err := h.store.withReadTxLongTimeout(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = storeops.IssueSnapshotsInTx(ctx, tx, req)
		if err != nil {
			return wrapQueryError("get issue history", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
