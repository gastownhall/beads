package dolt

import (
	"context"
	"database/sql"

	"github.com/steveyegge/beads/internal/storage"
	storeops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/issueops"
)

// LabelEditor returns the workspace-wide label surface for this store.
func (s *DoltStore) LabelEditor() (issueops.LabelEditor, error) {
	if s == nil {
		return nil, &storage.ErrUnsupported{Op: "LabelEditor", Backend: "nil"}
	}
	return &labelEditor{store: s}, nil
}

// labelEditor runs both label writes inside ONE write transaction through
// runIssueOperationTxWithMessage, the BatchApplier durability contract: label
// rows, events, journal and versions commit in one SQL transaction, and the
// Dolt history commit follows it (a failure there after retries is logged,
// counted as bd.db.post_tx_commit_dropped, and rides the next commit).
//
// The body is shared with the embedded store and the unit of work
// (internal/storage/issueops/label_editor.go); this file only reaches a
// transaction.
type labelEditor struct{ store *DoltStore }

var _ issueops.LabelEditor = (*labelEditor)(nil)

// RenameLabel validates before the transaction, then runs
// storeops.RenameLabelRoleInTx.
func (e *labelEditor) RenameLabel(ctx context.Context, req issueops.RenameLabelRequest) (issueops.RenameLabelResult, error) {
	req, err := storeops.ValidateRenameLabelRequest(req)
	if err != nil {
		return issueops.RenameLabelResult{}, err
	}
	var result issueops.RenameLabelResult
	if err := e.store.runIssueOperationTxWithMessage(ctx, func(tx *sql.Tx) (storeops.ChangedTables, string, error) {
		renamed, tables, err := storeops.RenameLabelRoleInTx(ctx, tx, req)
		if err != nil {
			return nil, "", err
		}
		result = renamed
		if renamed.Renamed == 0 {
			return nil, "", nil
		}
		return tables, storeops.RenameLabelCommitMessage(req, renamed.Renamed), nil
	}); err != nil {
		return issueops.RenameLabelResult{}, err
	}
	return result, nil
}

// PropagateLabel validates before the transaction, then runs
// storeops.PropagateLabelInTx, which reads the children inside it.
func (e *labelEditor) PropagateLabel(ctx context.Context, req issueops.PropagateLabelRequest) (issueops.PropagateLabelResult, error) {
	req, err := storeops.ValidatePropagateLabelRequest(req)
	if err != nil {
		return issueops.PropagateLabelResult{}, err
	}
	var result issueops.PropagateLabelResult
	if err := e.store.runIssueOperationTxWithMessage(ctx, func(tx *sql.Tx) (storeops.ChangedTables, string, error) {
		propagated, tables, added, err := storeops.PropagateLabelInTx(ctx, tx, req)
		if err != nil {
			return nil, "", err
		}
		result = propagated
		if added == 0 {
			return nil, "", nil
		}
		return tables, storeops.PropagateLabelCommitMessage(req, added), nil
	}); err != nil {
		return issueops.PropagateLabelResult{}, err
	}
	return result, nil
}
