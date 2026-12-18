// Contributed by gascity from bd-enterprise (internal/storage/dolt/importer.go@b5794e35)
// to OSS beads under the MIT license.
package dolt

import (
	"context"
	"database/sql"
	"errors"

	"github.com/steveyegge/beads/internal/storage"
	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/issueops"
)

// Importer returns the bulk-import surface for this store. It is reached by
// assertion on uow.ImporterSource rather than through storage.DoltStorage, the
// journal accessor's precedent: no interface change, so no hook or telemetry
// decorator has to learn it (imports fire no hooks by design).
func (s *DoltStore) Importer() (issueops.Importer, error) {
	if s == nil {
		return nil, &storage.ErrUnsupported{Op: "Importer", Backend: "nil"}
	}
	return &importer{store: s}, nil
}

type importer struct{ store *DoltStore }

var _ issueops.Importer = (*importer)(nil)

// ImportBatch lands the whole batch in ONE transaction with ONE history entry
// through the shared body (storageissueops.ImportBatchInTx). withRetryTx
// replays the whole attempt on a serialization failure, and nothing leaks
// between attempts: the body's result state is declared per attempt, and each
// attempt normalizes its own copy of the rows
// (storageissueops.CloneImportBatchRequest), so a replay never carries an id
// a rolled-back attempt minted. The landed attempt's rows are handed back to
// the caller only after the transaction commits. A DryRun returns the
// rollback sentinel from the closure after the body succeeds, so the
// transaction rolls back, no history entry is made and the caller's rows are
// left as sent.
//
// The memories are config writes, so once they have committed the store's
// config caches are invalidated for their keys, the invariant
// invalidateConfigCaches states for every config-writing path.
func (o *importer) ImportBatch(ctx context.Context, request issueops.ImportBatchRequest) (issueops.ImportBatchResult, error) {
	if err := storageissueops.ValidateImportBatchRequest(request); err != nil {
		return issueops.ImportBatchResult{}, err
	}
	var result issueops.ImportBatchResult
	var landed []*issueops.Issue
	err := o.store.runIssueOperationTxWithMessage(ctx, func(tx *sql.Tx) (storageissueops.ChangedTables, string, error) {
		attempt := storageissueops.CloneImportBatchRequest(request)
		attemptResult, tables, err := storageissueops.ImportBatchInTx(ctx, tx, attempt, storageissueops.DoltImportStorageBounds)
		if err != nil {
			return nil, "", err
		}
		result, landed = attemptResult, attempt.Issues
		if request.DryRun {
			return nil, "", storageissueops.ErrImportDryRunRollback
		}
		return tables, storageissueops.ImportBatchCommitMessage(request, attemptResult), nil
	})
	if request.DryRun && errors.Is(err, storageissueops.ErrImportDryRunRollback) {
		return result, nil
	}
	if err != nil {
		return issueops.ImportBatchResult{}, err
	}
	storageissueops.AdoptImportedRows(request.Issues, landed)
	for _, memory := range request.Memories {
		o.store.invalidateConfigCaches(memory.Key)
	}
	return result, nil
}
