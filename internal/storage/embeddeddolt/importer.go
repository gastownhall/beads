//go:build cgo

// Contributed by gascity from bd-enterprise (internal/storage/embeddeddolt/importer.go@b5794e35)
// to OSS beads under the MIT license.
package embeddeddolt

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
func (s *EmbeddedDoltStore) Importer() (issueops.Importer, error) {
	if s == nil {
		return nil, &storage.ErrUnsupported{Op: "Importer", Backend: "nil"}
	}
	return &importer{store: s}, nil
}

type importer struct{ store *EmbeddedDoltStore }

var _ issueops.Importer = (*importer)(nil)

// ImportBatch lands the whole batch in ONE transaction with ONE history entry
// through the shared body (storageissueops.ImportBatchInTx); embedded
// transactions serialize in-process, so there is no conflict to replay. The
// attempt still normalizes its own copy of the rows
// (storageissueops.CloneImportBatchRequest) and hands it back only once the
// transaction has committed, so a refused or dry-run batch leaves the
// caller's rows as sent on this leg exactly as on the replaying ones. A DryRun
// returns the rollback sentinel from the closure after the body succeeds, so
// the transaction rolls back and no history entry is made. This accessor is
// what the served test tier's embedded `bd serve` hands its import handler.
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
	return result, nil
}
