// Contributed by gascity from bd-enterprise (internal/storage/uow/importer.go@b5794e35)
// to OSS beads under the MIT license.
package uow

import (
	"context"
	"fmt"

	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	publicops "github.com/steveyegge/beads/issueops"
)

// ImporterSource is the capability accessor a unit-of-work provider offers
// for the import role, the sibling of BatchCloserSource and IssueReaderSource.
type ImporterSource interface {
	Importer() (publicops.Importer, error)
}

// Importer returns the guarded bulk-import surface for this provider.
func (p *doltSQLProvider) Importer() (publicops.Importer, error) {
	return NewImporter(p)
}

// NewImporter constructs a public importer backed by provider.
func NewImporter(provider UnitOfWorkProvider) (publicops.Importer, error) {
	if isNilUnitOfWorkProvider(provider) {
		return nil, fmt.Errorf("new importer: unit-of-work provider must not be nil")
	}
	return &importer{provider: provider}, nil
}

// importer lands one whole import batch through one unit of work.
type importer struct {
	provider UnitOfWorkProvider
}

var _ publicops.Importer = (*importer)(nil)

// ImportBatch writes the whole batch in ONE unit of work and commits it as
// ONE history entry, through the shared transaction body every Importer
// accessor runs (internal/storage/issueops.ImportBatchInTx: the batch-upsert
// engine for the rows, the memory records, and the optional issue_prefix
// reconciliation). A request-level failure rolls all of it back.
//
// The engine's callbacks land in the result instead of being exposed on the
// request: RunTxResult retries the whole attempt on a serialization failure,
// and result state declared inside the attempt cannot leak between retries
// the way a caller's callback accumulator would. The ROWS are per attempt for
// the same reason: each attempt normalizes its own copy
// (storageissueops.CloneImportBatchRequest), so a retry after a lost commit
// never carries an id the rolled-back attempt minted, and the landed
// attempt's rows are handed back to the caller only once RunTxResult has
// committed it.
//
// DryRun returns an empty commit message, which RunTxResult reads as "close
// the unit of work without committing": the attempt's writes are discarded,
// its captured result is returned, and the caller's rows are left as sent.
func (o *importer) ImportBatch(ctx context.Context, request publicops.ImportBatchRequest) (publicops.ImportBatchResult, error) {
	if err := storageissueops.ValidateImportBatchRequest(request); err != nil {
		return publicops.ImportBatchResult{}, err
	}
	var landed []*publicops.Issue
	result, err := RunTxResult(ctx, o.provider, func(ctx context.Context, uw UnitOfWork) (publicops.ImportBatchResult, string, error) {
		runner, err := importStatementRunner(uw)
		if err != nil {
			return publicops.ImportBatchResult{}, "", err
		}
		attempt := storageissueops.CloneImportBatchRequest(request)
		result, _, err := storageissueops.ImportBatchInTx(ctx, runner, attempt, storageissueops.DoltImportStorageBounds)
		if err != nil {
			return publicops.ImportBatchResult{}, "", err
		}
		landed = attempt.Issues
		if request.DryRun {
			return result, "", nil
		}
		return result, storageissueops.ImportBatchCommitMessage(request, result), nil
	})
	if err != nil {
		return publicops.ImportBatchResult{}, err
	}
	if !request.DryRun {
		storageissueops.AdoptImportedRows(request.Issues, landed)
	}
	return result, nil
}

// importStatementRunner exposes the unit of work's statement runner to the
// batch-upsert engine. The import role is deliberately NOT a use-case loop:
// upsert semantics, aux-data merge, child counters and the blocked recompute
// already live in internal/storage/issueops behind the DBTX seam, and the
// domain/db Runner satisfies that seam, so the proxied path runs the SAME
// code the classic stores run instead of mirroring it in parallel SQL.
//
// The unit of work is UNWRAPPED first because a decorated one is still the
// caller's unit of work: the hook-notifying wrapper stands in front of the use
// cases (notifying.go), and asserting on the concrete type through it would
// fail every import in a workspace that has hooks. Reaching the runner past a
// decorator is exactly what unwrapUOW is for, and it is why an import fires no
// hooks on this plumbing — the statements never pass a use case for the
// recorder to see. Same on the DoltStorage plumbing, where import runs through
// the batch engine rather than the hook-firing store methods.
func importStatementRunner(uw UnitOfWork) (storageissueops.DBTX, error) {
	b, ok := unwrapUOW(uw).(*baseUOW)
	if !ok {
		return nil, fmt.Errorf("uow: importer: %T does not expose a statement runner", uw)
	}
	return b.tx.Runner(), nil
}
