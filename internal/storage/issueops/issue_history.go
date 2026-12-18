package issueops

import (
	"context"
	"fmt"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// ValidateIssueEventsRequest refuses what issueops.IssueHistory.Events
// promises to refuse before any read: an empty id, a negative limit, and a
// limit over publicops.MaxIssueEventsPage. Every leg calls it.
func ValidateIssueEventsRequest(req publicops.IssueEventsRequest) error {
	if req.IssueID == "" {
		return fmt.Errorf("%w: issue id is required", publicops.ErrValidation)
	}
	if req.Limit < 0 || req.Limit > publicops.MaxIssueEventsPage {
		return fmt.Errorf("%w: limit %d is outside 0..%d", publicops.ErrValidation, req.Limit, publicops.MaxIssueEventsPage)
	}
	return nil
}

// ValidateIssueHistoryRequest refuses an empty id and a negative limit for
// issueops.IssueHistory.Snapshots.
func ValidateIssueHistoryRequest(req publicops.IssueHistoryRequest) error {
	if req.IssueID == "" {
		return fmt.Errorf("%w: issue id is required", publicops.ErrValidation)
	}
	if req.Limit < 0 {
		return fmt.Errorf("%w: limit %d is negative", publicops.ErrValidation, req.Limit)
	}
	return nil
}

// IssueEventsPageInTx is the shared body of issueops.IssueHistory.Events: one
// keyset page of the issue's audit trail, from the table its plane routes to,
// in (created_at DESC, id DESC) order — GetEventsInTx's order.
//
// It reads one row past the limit to learn whether more follow, so More is
// exact for the snapshot the transaction sees.
//
//nolint:gosec // G201: the table comes from WispTableRouting and limit is a validated int.
func IssueEventsPageInTx(ctx context.Context, tx DBTX, req publicops.IssueEventsRequest) (publicops.IssueEventsPage, error) {
	if err := ValidateIssueEventsRequest(req); err != nil {
		return publicops.IssueEventsPage{}, err
	}
	_, _, eventTable, _ := WispTableRouting(IsActiveWispInTx(ctx, tx, req.IssueID))

	query := fmt.Sprintf(`
		SELECT id, issue_id, event_type, actor, old_value, new_value, comment, created_at
		FROM %s
		WHERE issue_id = ?`, eventTable)
	args := []any{req.IssueID}
	if req.After != nil {
		// Strictly after the position in DESC order: an older instant, or the
		// same instant and a smaller id.
		query += ` AND (created_at < ? OR (created_at = ? AND id < ?))`
		args = append(args, req.After.CreatedAt, req.After.CreatedAt, req.After.ID)
	}
	query += ` ORDER BY created_at DESC, id DESC`
	if req.Limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", req.Limit+1)
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return publicops.IssueEventsPage{}, fmt.Errorf("issue events page: %w", err)
	}
	defer rows.Close()
	events, err := scanEvents(rows)
	if err != nil {
		return publicops.IssueEventsPage{}, err
	}
	return IssueEventsPageOf(events, req.Limit), nil
}

// IssueEventsPageOf finishes a page for the role from rows read with one row
// of look-ahead: never-nil events, truncated to limit, and More set when the
// look-ahead row exists. limit 0 keeps every row and never reports More.
func IssueEventsPageOf(rows []*types.Event, limit int) publicops.IssueEventsPage {
	page := publicops.IssueEventsPage{Events: rows}
	if limit > 0 && len(rows) > limit {
		page.Events = rows[:limit]
		page.More = true
	}
	if page.Events == nil {
		page.Events = []*types.Event{}
	}
	return page
}

// IssueSnapshotsOf maps the commit-history rows HistoryInTx answers to the
// role's snapshots, keeping the newest limit (0 keeps every one). Never nil.
func IssueSnapshotsOf(entries []*storage.HistoryEntry, limit int) []publicops.IssueSnapshot {
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	out := make([]publicops.IssueSnapshot, 0, len(entries))
	for _, e := range entries {
		if e == nil {
			continue
		}
		out = append(out, publicops.IssueSnapshot{
			CommitHash: e.CommitHash,
			Committer:  e.Committer,
			CommitDate: e.CommitDate,
			Issue:      e.Issue,
		})
	}
	return out
}

// IssueSnapshotsInTx is the shared body of issueops.IssueHistory.Snapshots
// over a Dolt engine: HistoryInTx, newest commit first, then the limit. The
// caller supplies the transaction, and a store runs it under its long-timeout
// read (the dolt_history_issues scan can take tens of seconds).
func IssueSnapshotsInTx(ctx context.Context, tx DBTX, req publicops.IssueHistoryRequest) ([]publicops.IssueSnapshot, error) {
	if err := ValidateIssueHistoryRequest(req); err != nil {
		return nil, err
	}
	entries, err := HistoryInTx(ctx, tx, req.IssueID)
	if err != nil {
		return nil, err
	}
	return IssueSnapshotsOf(entries, req.Limit), nil
}
