package uow

import (
	"context"
	"fmt"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	storagememoryops "github.com/steveyegge/beads/internal/storage/memoryops"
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
// ONE history entry: the issue rows through the SAME batch-upsert engine the
// classic stores run (internal/storage/issueops.CreateIssuesInTxWithResult —
// conditional row upsert, idempotent label/comment/dependency merge, child
// counters, blocked recompute), the memory records, and the optional
// issue_prefix reconciliation. A request-level failure rolls all of it back.
//
// The engine's callbacks land in the result instead of being exposed on the
// request: RunTxResult retries the whole attempt on a serialization failure,
// and result state declared inside the attempt cannot leak between retries
// the way a caller's callback accumulator would.
//
// The request's issue structs are NOT attempt-local: the engine mints
// Issue.ID, Dependency.IssueID and Comment.ID onto them in place. The fields
// the caller left empty are snapshotted once, before the retry loop, and
// cleared at the top of every attempt, so a replay mints again instead of
// reading the rolled-back attempt's ids as caller-supplied and upserting under
// them (bd-8qq0ho, GH#8455). The committed attempt's ids stay on the structs:
// the proxied `bd import` builds ImportedIDs from them.
func (o *importer) ImportBatch(ctx context.Context, request publicops.ImportBatchRequest) (publicops.ImportBatchResult, error) {
	if request.Actor == "" {
		return publicops.ImportBatchResult{}, fmt.Errorf("import batch: actor must not be empty")
	}
	resetMintedIDs := storageissueops.SnapshotUnsetCreateIDs(request.Issues)
	return RunTxResult(ctx, o.provider, func(ctx context.Context, uw UnitOfWork) (publicops.ImportBatchResult, string, error) {
		resetMintedIDs()
		var result publicops.ImportBatchResult

		// Seed issue_prefix before CreateIssuesInTxWithResult needs it (via
		// NewBatchContext -> ReadConfigPrefix), for the same reason the sync
		// below exists: an externally-provisioned database's config table can
		// be missing the row config.yaml already carries. Seeding only when
		// the table is empty — never overwriting an existing prefix — keeps
		// this a pure precondition for the sync 40 lines down, not a second,
		// conflicting writer.
		//
		// PrefixSynced is set HERE and not left to the sync: once the seed has
		// written the value, the sync's `stored != request.SyncIssuePrefix`
		// test is false and it reports nothing, so a batch that lands no rows
		// and no memories would build an empty commit message and RunTxResult
		// would roll the seeded row back (tx.go, importBatchCommitMessage).
		// The seed IS the prefix write in that case and has to say so.
		//
		// Unlike the sync, a failure here does NOT degrade to "not synced":
		// this write is the precondition for the very next statement, so
		// swallowing it would surface as the `issue_prefix config is missing`
		// error this seed exists to prevent, and would hide a serialization
		// failure from RunTxResult's retry classifier.
		if request.SyncIssuePrefix != "" {
			if stored, _ := uw.ConfigUseCase().GetConfig(ctx, "issue_prefix"); stored == "" {
				if err := uw.ConfigUseCase().SetConfig(ctx, "issue_prefix", request.SyncIssuePrefix); err != nil {
					return publicops.ImportBatchResult{}, "", fmt.Errorf("seed issue_prefix: %w", err)
				}
				result.PrefixSynced = true
			}
		}

		if len(request.Issues) > 0 {
			runner, err := importStatementRunner(uw)
			if err != nil {
				return publicops.ImportBatchResult{}, "", err
			}
			staleRejected := make(map[string]struct{})
			retired := make(map[string]struct{})
			skippedSeen := make(map[string]struct{})
			opts := storage.BatchCreateOptions{
				SkipPrefixValidation:           request.SkipPrefixValidation,
				RejectStaleUpserts:             !request.AllowStale,
				SkipDependencyValidationErrors: true,
				OnSkippedDependency: func(issueID, dependsOnID, reason string) {
					key := issueID + "\x00" + dependsOnID + "\x00" + reason
					if _, ok := skippedSeen[key]; ok {
						return
					}
					skippedSeen[key] = struct{}{}
					result.SkippedDependencies = append(result.SkippedDependencies, publicops.SkippedDependency{
						IssueID:     issueID,
						DependsOnID: dependsOnID,
						Reason:      reason,
					})
				},
				OnStaleRejected: func(issueID string) {
					if _, ok := staleRejected[issueID]; ok {
						return
					}
					staleRejected[issueID] = struct{}{}
					result.StaleRejectedIDs = append(result.StaleRejectedIDs, issueID)
				},
				// An import never resurrects a row a retaining sweep retired:
				// the row is skipped and reported.
				OnRetiredID: func(issueID string) {
					if _, ok := retired[issueID]; ok {
						return
					}
					retired[issueID] = struct{}{}
					result.RetiredIDs = append(result.RetiredIDs, issueID)
				},
			}
			if _, err := storageissueops.CreateIssuesInTxWithResult(ctx, runner, request.Issues, request.Actor, opts); err != nil {
				return publicops.ImportBatchResult{}, "", err
			}
			// A retired id is skipped on every row that carries it, so Created
			// drops each such row, not each distinct id: a request may carry
			// an id more than once. The set is the committed attempt's, so a
			// replayed hook does not count twice.
			retiredRows := 0
			for _, issue := range request.Issues {
				if _, ok := retired[issue.ID]; ok {
					retiredRows++
				}
			}
			result.Created = len(request.Issues) - len(staleRejected) - retiredRows
		}

		// An imported memory is journaled as the remember it is: `bd import`
		// documents a memory line as equivalent to `bd remember`, so a
		// consumer following the journal must see it. The record is written
		// in this unit of work, beside the row, with the payload
		// memories.Remember builds: the previous value when the key existed.
		// The probe is one GetAllConfig for the batch, kept current as the
		// loop writes, so a key the batch carries twice records its second
		// write as a replacement of its first. A memory whose row already
		// holds the line's value writes nothing and records nothing: the same
		// file is imported again on every merge, and a record per unchanged
		// line would be all the journal gained from it. A key the batch
		// carries twice with two values is the exception, and records both
		// lines every time. The line is still counted, so a re-import reports
		// what it always has. A key outside the memory plane (the request's
		// keys are full config keys) is written every time and records
		// nothing, as any other config write records nothing.
		var memoryRows map[string]string
		if len(request.Memories) > 0 {
			all, err := uw.ConfigUseCase().GetAllConfig(ctx)
			if err != nil {
				return publicops.ImportBatchResult{}, "", fmt.Errorf("import memories: %w", err)
			}
			memoryRows = all
		}
		for _, memory := range request.Memories {
			userKey, isMemory := storagememoryops.UserKey(memory.Key)
			previous, replaced := memoryRows[memory.Key]
			if isMemory && replaced && previous == memory.Value {
				result.MemoriesImported++
				continue
			}
			if err := uw.ConfigUseCase().SetConfig(ctx, memory.Key, memory.Value); err != nil {
				return publicops.ImportBatchResult{}, "", fmt.Errorf("import memory %q: %w", memory.Key, err)
			}
			if isMemory {
				content := memory.Value
				entry := domain.MemoryJournalEntry{Key: userKey, Content: &content, Actor: request.Actor}
				if replaced {
					entry.Previous = &previous
				}
				if err := uw.EventsJournalUseCase().RecordMemoryEvent(ctx, entry); err != nil {
					return publicops.ImportBatchResult{}, "", fmt.Errorf("import memory %q: %w", memory.Key, err)
				}
			}
			memoryRows[memory.Key] = memory.Value
			result.MemoriesImported++
		}

		// config.yaml is authoritative for issue_prefix on the import flow
		// (be-llaf); a read or write failure here degrades to "not synced"
		// rather than failing the batch, matching the classic path.
		if request.SyncIssuePrefix != "" {
			stored, _ := uw.ConfigUseCase().GetConfig(ctx, "issue_prefix")
			if stored != request.SyncIssuePrefix {
				if err := uw.ConfigUseCase().SetConfig(ctx, "issue_prefix", request.SyncIssuePrefix); err == nil {
					result.PrefixSynced = true
				}
			}
		}

		return result, importBatchCommitMessage(request, result), nil
	})
}

// importBatchCommitMessage names what LANDED, in the exact shape the classic
// `bd import` has always committed. A batch that landed no issue rows and no
// memories but did reconcile the prefix commits under the sync message the
// classic path used for its separate config commit; a batch that landed
// nothing at all returns "" and commits nothing.
func importBatchCommitMessage(request publicops.ImportBatchRequest, result publicops.ImportBatchResult) string {
	if result.Created > 0 || result.MemoriesImported > 0 {
		msg := fmt.Sprintf("bd import: %d issues", result.Created)
		if result.MemoriesImported > 0 {
			msg += fmt.Sprintf(", %d memories", result.MemoriesImported)
		}
		return msg + fmt.Sprintf(" from %s", request.Source)
	}
	if result.PrefixSynced {
		return "bd import: sync issue_prefix from config.yaml"
	}
	return ""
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
