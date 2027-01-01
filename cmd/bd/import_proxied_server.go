package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// proxiedImporter hands back the guarded bulk-import surface for the
// proxied-server provider, through the provider's OWN capability accessor —
// the same two-step proxiedIssueReader and proxiedBatchCloser perform, and
// for the same reason: the accessor is where each layer is added, so a
// command that reached for the constructor would get an unlayered importer.
func proxiedImporter() (publicops.Importer, error) {
	if uowProvider == nil {
		return nil, errors.New("proxied-server UOW provider not initialized")
	}
	src, ok := uowProvider.(uow.ImporterSource)
	if !ok {
		return nil, fmt.Errorf("proxied-server provider %T does not offer the import surface", uowProvider)
	}
	return src.Importer()
}

// runImportRecordsProxied is the proxied-server import pipeline over the
// parsed records. It mirrors runImportRecordsClassic stage for stage — dedup,
// dry-run classification, stale pre-filter, batch write, issue_prefix
// reconciliation — through the SAME classification and reporting code, with
// two deliberate structural differences:
//
//   - ONE COMMIT PER INVOCATION. The classic path chunks a large import into
//     bounded transactions (a SQLite write-lock fairness measure) and commits
//     the issue_prefix sync separately; the proxied path has no PostRun
//     auto-commit and the whole import — rows, memories, prefix sync — lands
//     in ONE unit of work with ONE history entry, the Importer capability's
//     contract.
//
//   - The stale guard keeps its classic two-half shape: the pre-filter runs in
//     its own read (reporting StaleSkippedIDs and keeping stale rows' aux data
//     out of the batch), and RejectStaleUpserts re-checks updated_at inside
//     the write transaction, closing the same race the classic path closes.
func runImportRecordsProxied(ctx context.Context, issues []*types.Issue, memories []memoryRecord, source string) error {
	if uowProvider == nil {
		return fmt.Errorf("proxied-server UOW provider not initialized")
	}

	// Dedup: skip issues whose title matches an existing open issue.
	dedupHits := 0
	if importDedup && len(issues) > 0 {
		type dedupOutcome struct {
			kept []*types.Issue
			hits int
		}
		out, err := uow.RunTxRead(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) (dedupOutcome, error) {
			kept, hits := filterDuplicatesByTitle(ctx, uowImportTitleSearcher{uw: uw}, issues)
			return dedupOutcome{kept: kept, hits: hits}, nil
		})
		if err != nil {
			return err
		}
		issues = out.kept
		dedupHits = out.hits
	}

	result := importResultJSON{
		Source:    source,
		DedupHits: dedupHits,
		DryRun:    importDryRun,
	}

	if importDryRun {
		result.Memories = len(memories)
		result.Skipped = dedupHits

		classification, err := uow.RunTxRead(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) (*ImportResult, error) {
			return classifyDryRunImport(ctx, uw.IssueUseCase(), issues, importAllowStale)
		})
		if err != nil {
			return fmt.Errorf("dry-run: %w", err)
		}
		applyImportDryRunClassification(&result, classification)
		return renderImportDryRun(result, len(memories), source, dedupHits)
	}

	// Pre-filter half of the stale guard (bd-pkim8): report rows already
	// known stale and keep their labels/comments/dependencies out of the
	// batch entirely. A local update racing between this read and the batch
	// write is caught by RejectStaleUpserts inside the write transaction.
	var staleSkippedIDs []string
	var changePlan importChangePlan
	if !importAllowStale && len(issues) > 0 {
		type staleOutcome struct {
			filtered []*types.Issue
			skipped  []string
			plan     importChangePlan
		}
		out, err := uow.RunTxRead(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) (staleOutcome, error) {
			filtered, skipped, plan, err := filterStaleImportIssues(ctx, uowImportLookup{uw: uw}, issues)
			if err != nil {
				return staleOutcome{}, err
			}
			return staleOutcome{filtered: filtered, skipped: skipped, plan: plan}, nil
		})
		if err != nil {
			return err
		}
		issues = out.filtered
		staleSkippedIDs = out.skipped
		changePlan = out.plan
	}

	memoryEntries := make([]publicops.ImportMemory, 0, len(memories))
	for _, mem := range memories {
		memoryEntries = append(memoryEntries, publicops.ImportMemory{
			Key:   kvPrefix + memoryPrefix + mem.Key,
			Value: mem.Value,
		})
	}

	importer, err := proxiedImporter()
	if err != nil {
		return err
	}

	// The ONE resolver both import paths share for config.yaml's issue_prefix
	// (importSyncPrefix, import.go): the --global exclusion, the single trim,
	// validatePrefix, the warning that names BOTH effects, and "" meaning
	// "reconcile nothing". Calling it instead of restating its rules here is
	// what keeps the two modes from drifting — a second hand-maintained copy
	// of this policy is the very divergence one resolver exists to prevent,
	// and the resolver's table test then covers this route too.
	//
	// Accepted boundary: a --global import against an externally-provisioned
	// GLOBAL database that is itself missing config.issue_prefix stays
	// unseedable and still fails with "issue_prefix config is missing" — that
	// row is `bd init --global`'s to write, and config.yaml cannot speak for
	// the shared store.
	syncPrefix := importSyncPrefix()

	// THE BATCH: rows, memories and the issue_prefix reconciliation in one
	// transaction, one history entry. The prefix sync runs even when the
	// batch is otherwise empty, exactly as the classic path's post-commit
	// sync does (be-llaf; config.yaml is authoritative, not a rename) — and
	// so does the seed, which reports itself through the same PrefixSynced
	// result so an otherwise-empty batch still commits it.
	batch, err := importer.ImportBatch(ctx, publicops.ImportBatchRequest{
		Actor:                getActorWithGit(),
		Issues:               issues,
		Memories:             memoryEntries,
		AllowStale:           importAllowStale,
		SkipPrefixValidation: true,
		SyncIssuePrefix:      syncPrefix,
		Source:               filepath.Base(source),
	})
	if err != nil {
		return fmt.Errorf("import failed: %w", err)
	}
	result.Memories = batch.MemoriesImported

	// The outcome is assembled even when the pre-filter left no row to write,
	// because the rows it proved unchanged are reported from changePlan: the
	// classic path reports them from its own early return (importIssuesCore).
	staleRejectedSet := make(map[string]struct{}, len(batch.StaleRejectedIDs))
	for _, id := range batch.StaleRejectedIDs {
		staleRejectedSet[id] = struct{}{}
	}
	retiredSet := make(map[string]struct{}, len(batch.RetiredIDs))
	for _, id := range batch.RetiredIDs {
		retiredSet[id] = struct{}{}
	}
	var skippedDependencies []string
	for _, dep := range batch.SkippedDependencies {
		skippedDependencies = append(skippedDependencies, fmt.Sprintf("%s -> %s: %s", dep.IssueID, dep.DependsOnID, dep.Reason))
	}
	applyImportOutcome(&result, assembleImportResult(issues, staleSkippedIDs, changePlan, staleRejectedSet, retiredSet, skippedDependencies))

	return renderImportOutcome(result, source, dedupHits)
}

// uowImportLookup is the read seam the import pre-filter takes over a proxied
// unit of work: issues by id with their labels, and the bulk comment and
// dependency loaders. The issue use case alone returns rows without labels and
// has no bulk loaders, so the pre-filter could prove no row unchanged
// (proveUnchangedImportRows) and every import of a file rewrote each row
// already stored: with the events journal on, that recorded the issue's create
// again on every import, and the report counted the row as created.
//
// Each read is of the durable tables, as the issue use case's GetIssuesByIDs
// is, so a wisp row is never proved and is rewritten as before.
type uowImportLookup struct {
	uw uow.UnitOfWork
}

func (l uowImportLookup) GetIssuesByIDs(ctx context.Context, ids []string) ([]*types.Issue, error) {
	issues, err := l.uw.IssueUseCase().GetIssuesByIDs(ctx, ids)
	if err != nil || len(issues) == 0 {
		return issues, err
	}
	stored := make([]string, 0, len(issues))
	for _, issue := range issues {
		if issue != nil && issue.ID != "" {
			stored = append(stored, issue.ID)
		}
	}
	labels, err := l.uw.LabelUseCase().GetLabelsForIssues(ctx, stored) //nolint:forbidigo // bulk relation load; no role answers labels-for-N-ids
	if err != nil {
		return nil, err
	}
	for _, issue := range issues {
		if issue != nil {
			issue.Labels = labels[issue.ID]
		}
	}
	return issues, nil
}

func (l uowImportLookup) GetCommentsForIssues(ctx context.Context, issueIDs []string) (map[string][]*types.Comment, error) {
	return l.uw.CommentUseCase().GetCommentsForIssues(ctx, issueIDs)
}

func (l uowImportLookup) GetDependencyRecordsForIssues(ctx context.Context, issueIDs []string) (map[string][]*types.Dependency, error) {
	return l.uw.DependencyUseCase().GetIssueDependencyRecords(ctx, issueIDs)
}
