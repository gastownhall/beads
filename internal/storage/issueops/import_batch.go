// Contributed by gascity from bd-enterprise (internal/storage/issueops/import_batch.go@b5794e35)
// to OSS beads under the MIT license.
package issueops

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dberrors"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// ImportStorageBounds are the column widths ONE backend's schema imposes on
// import rows beyond the portable bounds every front door already enforces
// (issueops.ImportRowRefusal on the wire edge). A zero field is "unbounded on
// this backend".
//
// WHY PER BACKEND AND NOT AT THE EDGE. The Dolt schema stores a comment id in
// CHAR(36) and an issue's payload and waiters in TEXT (65535 bytes); the
// PostgreSQL schema stores all three as unbounded text. A portable edge bound
// would refuse data the Postgres arm stores, so each accessor names the
// schema it writes and ImportBatchInTx refuses an overflowing row up front,
// named by index, instead of letting the column refuse it mid-transaction as
// an anonymous driver error the wire would answer with a 500.
type ImportStorageBounds struct {
	// CommentIDChars bounds an explicit comment id (comments.id,
	// wisp_comments.id), in characters.
	CommentIDChars int
	// PayloadBytes bounds issue.payload, in encoded bytes.
	PayloadBytes int
	// WaitersBytes bounds issue.waiters as stored (its JSON array encoding,
	// FormatJSONStringArray), in encoded bytes.
	WaitersBytes int
}

// DoltImportStorageBounds are the Dolt schema's widths (migrations 0001,
// 0004, 0020, 0021, 0037): comments.id/wisp_comments.id CHAR(36), and
// issues/wisps payload and waiters TEXT. The embedded and server Dolt stores
// and the unit-of-work provider (which runs on Dolt) pass them;
// TestDoltImportStorageBoundsMatchTheSchema pins them to information_schema.
var DoltImportStorageBounds = ImportStorageBounds{
	CommentIDChars: 36,
	PayloadBytes:   types.MaxTextBytes,
	WaitersBytes:   types.MaxTextBytes,
}

// PostgresImportStorageBounds are the PostgreSQL schema's: every column the
// Dolt bounds name is unbounded text there.
var PostgresImportStorageBounds = ImportStorageBounds{}

// ErrImportDryRunRollback is the sentinel a store accessor returns from its
// transaction closure to force the rollback a DryRun import asks for. It never
// reaches a caller: every accessor recognizes it with errors.Is, discards it,
// and returns the result the rolled-back attempt captured. It is not a
// serialization failure, so no retry classifier replays it.
var ErrImportDryRunRollback = errors.New("import dry run: rolled back by request")

// CloneImportBatchRequest returns a deep copy of request's rows (and its
// memory list), so ONE transaction attempt normalizes its own copy — the UTC
// timestamps, the content hash, and above all the id it mints for an id-less
// row — instead of writing through to the caller's rows.
//
// Every Importer accessor replays a whole attempt that lost a serialization
// race or a deadlock, and a replay is an attempt after a rolled-back one. An
// attempt that normalized the caller's rows in place would hand the replay
// the id the rolled-back attempt minted, which is no longer reserved (the
// counter or collision check that picked it rolled back with it): the replay
// would carry it as an explicit id and upsert over whatever row took that id
// in between. Cloning per attempt makes each attempt start from the rows the
// caller sent; AdoptImportedRows hands the landed attempt's rows back once
// the transaction has committed.
func CloneImportBatchRequest(request publicops.ImportBatchRequest) publicops.ImportBatchRequest {
	clone := request
	clone.Issues = make([]*publicops.Issue, len(request.Issues))
	for i, issue := range request.Issues {
		clone.Issues[i] = clonePublicIssue(issue)
	}
	clone.Memories = append([]publicops.ImportMemory(nil), request.Memories...)
	return clone
}

// AdoptImportedRows writes the rows of the attempt that LANDED back over the
// caller's rows, position by position: the in-place normalization the classic
// import has always left on its rows (a minted id, UTC timestamps, the content
// hash), which callers read after the batch — the proxied `bd import` report
// names an id-less row by the id it was minted. An accessor calls it only once
// its transaction has committed; a refused batch, a failed one and a dry run
// leave the caller's rows exactly as sent.
func AdoptImportedRows(callerRows, landedRows []*publicops.Issue) {
	for i, landed := range landedRows {
		if i >= len(callerRows) || callerRows[i] == nil || landed == nil {
			continue
		}
		*callerRows[i] = *landed
	}
}

// ValidateImportBatchRequest refuses a request no transaction should open for:
// an empty actor, a nil row, or a row carrying a nil dependency or comment
// (each attributed to its row). It is the part of the role contract that needs
// no database, so every accessor runs it before its transaction — and
// ImportBatchInTx runs it again for callers that reach the body directly.
//
// The nil dependency and comment refusals are what keep a malformed row from
// panicking the engine mid-transaction: its dependency pass and its comment
// merge dereference every entry. A decoded `"dependencies": [null]` is exactly
// such a row, so a wire caller must get the row's refusal, not a crash.
func ValidateImportBatchRequest(request publicops.ImportBatchRequest) error {
	if request.Actor == "" {
		return fmt.Errorf("%w: import batch: actor must not be empty", publicops.ErrValidation)
	}
	for i, issue := range request.Issues {
		if issue == nil {
			return &publicops.ImportRowError{
				Index: i,
				Err:   fmt.Errorf("%w: import row %d is nil", publicops.ErrValidation, i),
			}
		}
		for j, dep := range issue.Dependencies {
			if dep == nil {
				return &publicops.ImportRowError{
					Index:   i,
					IssueID: issue.ID,
					Err:     fmt.Errorf("%w: import row %d: dependency %d is nil", publicops.ErrValidation, i, j),
				}
			}
		}
		for j, comment := range issue.Comments {
			if comment == nil {
				return &publicops.ImportRowError{
					Index:   i,
					IssueID: issue.ID,
					Err:     fmt.Errorf("%w: import row %d: comment %d is nil", publicops.ErrValidation, i, j),
				}
			}
		}
	}
	return nil
}

// ImportBatchInTx is the ONE transaction body every Importer accessor runs:
// sqlkit (Postgres), the embedded and server Dolt stores, and the unit-of-work
// provider. It lands the whole batch on tx — the issue rows through the SAME
// batch-upsert engine the classic stores run (CreateIssuesInTxWithContext:
// conditional row upsert, idempotent label/comment/dependency merge, child
// counters, blocked recompute), the memory records, and the optional
// issue_prefix reconciliation — and reports what landed plus the tables it
// changed (for the Dolt accessors' staging).
//
// It neither commits nor rolls back. DryRun is honored by the CALLER: an
// accessor whose request is a dry run returns ErrImportDryRunRollback from its
// transaction closure after this body succeeds, and hands back the captured
// result.
//
// Every row is validated up front, after the batch context is read and before
// any row is written, so a row the role refuses on its content is named by
// index (*publicops.ImportRowError matching ErrValidation) rather than
// surfacing from the middle of the engine as an anonymous error.
//
// Two refusals the engine itself would raise only mid-batch are decided in that
// same up-front pass, also by index: outside ConflictSkip, an explicit id the
// OTHER plane already holds (or that an earlier row of the batch routes to
// the other plane) — the engine's cross-plane collision, read here with one
// batched IN query per plane; and a value wider than the backend's own column
// (bounds, see ImportStorageBounds). A column overflow that still reaches the
// engine is typed as ErrValidation without the value it carried, so no
// caller-caused refusal surfaces as an internal failure.
//
// The callbacks' dedup state lives inside this call, so a caller that replays
// the whole attempt on a serialization failure starts each attempt clean.
//
// Like the classic import, the body normalizes the rows of the request it is
// handed in place (UTC timestamps, content hash, a minted id for an id-less
// row). That is why an accessor hands it a per-attempt copy
// (CloneImportBatchRequest) and adopts the landed attempt's rows only after
// its transaction commits (AdoptImportedRows): a replay must start from the
// caller's rows, never from a rolled-back attempt's.
func ImportBatchInTx(ctx context.Context, tx DBTX, request publicops.ImportBatchRequest, bounds ImportStorageBounds) (publicops.ImportBatchResult, ChangedTables, error) {
	if err := ValidateImportBatchRequest(request); err != nil {
		return publicops.ImportBatchResult{}, nil, err
	}
	var result publicops.ImportBatchResult
	tables := ChangedTables{}

	// Seed issue_prefix before NewBatchContext needs it (ReadConfigPrefix):
	// an externally-provisioned database's config table can be missing the
	// row config.yaml already carries. Seeding only when the stored value is
	// empty — never overwriting one — keeps this a pure precondition for the
	// sync below rather than a second, conflicting writer. PrefixSynced is set
	// HERE because once the seed has written the value the sync's comparison
	// is false and reports nothing, and a batch that lands no rows would then
	// build an empty commit message and lose the seeded row. A failure here is
	// NOT degraded to "not synced": the very next statement needs the row.
	if request.SyncIssuePrefix != "" {
		if stored, _ := GetConfigInTx(ctx, tx, "issue_prefix"); stored == "" {
			if err := SetConfigInTx(ctx, tx, "issue_prefix", request.SyncIssuePrefix); err != nil {
				return publicops.ImportBatchResult{}, nil, fmt.Errorf("seed issue_prefix: %w", err)
			}
			tables.Add("config")
			result.PrefixSynced = true
		}
	}

	if len(request.Issues) > 0 {
		staleRejected := make(map[string]struct{})
		retired := make(map[string]struct{})
		skippedSeen := make(map[string]struct{})
		opts := storage.BatchCreateOptions{
			SkipPrefixValidation:           request.SkipPrefixValidation,
			RejectStaleUpserts:             !request.AllowStale,
			SkipDependencyValidationErrors: true,
			ConflictSkip:                   request.ConflictSkip,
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
		}
		// An import never resurrects a row a retaining sweep retired: the row
		// is skipped and reported. Under ConflictSkip the engine skips it
		// anyway, and the hook stays off so the skip is silent: the
		// conflict_skip passes of a chunked import carry edges-only copies of
		// rows its phase 1 already wrote or reported, so a report from them
		// would misattribute a row a sweep retired after that write landed.
		if !request.ConflictSkip {
			opts.OnRetiredID = func(issueID string) {
				if _, ok := retired[issueID]; ok {
					return
				}
				retired[issueID] = struct{}{}
				result.RetiredIDs = append(result.RetiredIDs, issueID)
			}
		}
		bc, err := NewBatchContext(ctx, tx, opts)
		if err != nil {
			return publicops.ImportBatchResult{}, nil, err
		}
		if err := prevalidateImportRows(ctx, tx, bc, request, bounds); err != nil {
			return publicops.ImportBatchResult{}, nil, err
		}
		created, err := CreateIssuesInTxWithContext(ctx, tx, bc, request.Issues, request.Actor)
		if err != nil {
			return publicops.ImportBatchResult{}, nil, typeImportEngineError(err, request.Issues)
		}
		tables.Merge(CreateIssuesDirtyTables(ctx, request.Issues, created))
		// A retired id is skipped on every row that carries it, so Created
		// drops each such row, not each distinct id: a request may carry an
		// id more than once. The set is the committed attempt's, so a replayed
		// hook does not count twice.
		retiredRows := 0
		for _, issue := range request.Issues {
			if _, ok := retired[issue.ID]; ok {
				retiredRows++
			}
		}
		result.Created = len(request.Issues) - len(staleRejected) - retiredRows
	}

	for _, memory := range request.Memories {
		if err := SetConfigInTx(ctx, tx, memory.Key, memory.Value); err != nil {
			return publicops.ImportBatchResult{}, nil, fmt.Errorf("import memory %q: %w", memory.Key, err)
		}
		synced, err := SyncConfigTables(ctx, tx, memory.Key, memory.Value)
		if err != nil {
			return publicops.ImportBatchResult{}, nil, fmt.Errorf("import memory %q: %w", memory.Key, err)
		}
		tables.Add("config", synced)
		result.MemoriesImported++
	}

	// config.yaml is authoritative for issue_prefix on the import flow
	// (be-llaf); a read or write failure here degrades to "not synced" rather
	// than failing the batch, matching the classic path. That degrade holds
	// on the Dolt backends only: on Postgres a failed statement aborts the
	// whole transaction, so the batch then fails at commit instead — the safe
	// direction (nothing lands), and a path the wire never reaches (the import
	// op carries no SyncIssuePrefix).
	if request.SyncIssuePrefix != "" {
		stored, _ := GetConfigInTx(ctx, tx, "issue_prefix")
		if stored != request.SyncIssuePrefix {
			if err := SetConfigInTx(ctx, tx, "issue_prefix", request.SyncIssuePrefix); err == nil {
				tables.Add("config")
				result.PrefixSynced = true
			}
		}
	}
	return result, tables, nil
}

// prevalidateImportRows runs the engine's own per-row preparation
// (PrepareIssueForInsert: metadata, timestamps, status/type/priority against
// the workspace's vocabulary), the explicit-id prefix rule when the batch
// validates prefixes, the backend's column bounds, and — outside ConflictSkip
// — the cross-plane id collision, before anything is written, so a refusal
// names its row. Rows are checked in order, so the refusal reported is the
// first row the batch would have failed on. The engine repeats preparation
// and the collision check on the same rows; preparation is idempotent.
func prevalidateImportRows(ctx context.Context, tx DBTX, bc *BatchContext, request publicops.ImportBatchRequest, bounds ImportStorageBounds) error {
	var otherPlane map[string]map[string]bool
	if !bc.Opts.ConflictSkip {
		var err error
		if otherPlane, err = importOtherPlaneHolders(ctx, tx, request.Issues); err != nil {
			return err
		}
	}
	// plane is id -> the table an EARLIER row of this batch routes it to: the
	// engine writes that row first, so a later row routing the same id to the
	// other table collides with it exactly as with a stored row.
	plane := map[string]string{}
	for i, issue := range request.Issues {
		if err := PrepareIssueForInsert(issue, bc.CustomStatuses, bc.CustomTypes); err != nil {
			return importRowValidationError(i, issue.ID, err)
		}
		if issue.ID != "" && !bc.Opts.SkipPrefixValidation {
			if err := ValidateIssueIDPrefix(issue.ID, bc.ConfigPrefix, bc.AllowedPrefixes); err != nil {
				return importRowValidationError(i, issue.ID, fmt.Errorf("prefix validation failed for %s: %w", issue.ID, err))
			}
		}
		if err := checkImportStorageBounds(issue, bounds); err != nil {
			return importRowValidationError(i, issue.ID, err)
		}
		if issue.ID == "" || bc.Opts.ConflictSkip {
			continue
		}
		table, _ := TableRouting(issue)
		sibling := importSiblingTable(table)
		earlier, seen := plane[issue.ID]
		if otherPlane[sibling][issue.ID] || (seen && earlier == sibling) {
			return importRowValidationError(i, issue.ID, crossPlaneCollisionError(issue.ID, sibling))
		}
		if !seen {
			plane[issue.ID] = table
		}
	}
	return nil
}

// importOtherPlaneHolders reads, with one batched IN query per plane, which of
// the batch's explicit ids are already held by the plane OPPOSITE the one
// each row routes to: result[table][id] is true when table holds id and some
// row of the batch routes id to the other table.
func importOtherPlaneHolders(ctx context.Context, tx DBTX, issues []*types.Issue) (map[string]map[string]bool, error) {
	probe := map[string][]string{}
	queued := map[string]map[string]bool{"issues": {}, "wisps": {}}
	for _, issue := range issues {
		if issue == nil || issue.ID == "" {
			continue
		}
		table, _ := TableRouting(issue)
		sibling := importSiblingTable(table)
		if !queued[sibling][issue.ID] {
			queued[sibling][issue.ID] = true
			probe[sibling] = append(probe[sibling], issue.ID)
		}
	}
	held := map[string]map[string]bool{}
	for _, table := range []string{"issues", "wisps"} {
		if len(probe[table]) == 0 {
			continue
		}
		found, err := idSetInTx(ctx, tx, table, probe[table])
		if err != nil {
			return nil, fmt.Errorf("failed to check cross-table ID collision for import batch: %w", err)
		}
		held[table] = found
	}
	return held, nil
}

func importSiblingTable(table string) string {
	if table == "wisps" {
		return "issues"
	}
	return "wisps"
}

// crossPlaneCollisionError is the engine's own cross-plane refusal text
// (checkCrossTableIDCollision), additionally matching ErrAlreadyExists: the
// id is occupied, on the other plane.
func crossPlaneCollisionError(id, siblingTable string) error {
	return fmt.Errorf("cannot create %q: ID already exists in the %s table (issues and wisps share one ID space)%.0w",
		id, siblingTable, publicops.ErrAlreadyExists)
}

// checkImportStorageBounds refuses a row carrying a value wider than the
// backend's own column (ImportStorageBounds). The message names the member
// and the bound, never the value.
func checkImportStorageBounds(issue *types.Issue, bounds ImportStorageBounds) error {
	if bounds.PayloadBytes > 0 && len(issue.Payload) > bounds.PayloadBytes {
		return fmt.Errorf("%w: payload is %d bytes; this backend stores at most %d", publicops.ErrValidation, len(issue.Payload), bounds.PayloadBytes)
	}
	if bounds.WaitersBytes > 0 {
		if n := len(FormatJSONStringArray(issue.Waiters)); n > bounds.WaitersBytes {
			return fmt.Errorf("%w: waiters encode to %d bytes; this backend stores at most %d", publicops.ErrValidation, n, bounds.WaitersBytes)
		}
	}
	if bounds.CommentIDChars > 0 {
		for j, comment := range issue.Comments {
			if n := utf8.RuneCountInString(comment.ID); n > bounds.CommentIDChars {
				return fmt.Errorf("%w: comments[%d].id is %d characters; this backend stores at most %d", publicops.ErrValidation, j, n, bounds.CommentIDChars)
			}
		}
	}
	return nil
}

// typeImportEngineError types the caller-caused refusals the engine can still
// raise past the up-front pass, so none of them surfaces as an internal
// failure.
//
// A comment id a DIFFERENT comment already holds (commentIDConflictError) is
// attributed to its row, which the engine names by the very pointer it was
// handed from rows: it matches ErrValidation and ErrAlreadyExists. Only the
// engine knows whether the collision happens — the content probe in front of
// the INSERT absorbs a re-import of the same comment, a stale-rejected row
// writes none, and an earlier comment of the batch may be what holds the id —
// so it is typed where it is raised rather than predicted up front.
//
// A value its backend's column cannot hold (a width no ImportStorageBounds
// names) cannot be attributed the same way and is refused on the request. The
// driver's text QUOTES the value (Dolt: "string '…' is too large for column
// 'id'"), so it is replaced rather than wrapped — the replacement names only
// the column — and it matches ErrValidation: the caller's own input, refused
// whole, nothing written.
//
// Every other engine error passes through unchanged.
func typeImportEngineError(err error, rows []*types.Issue) error {
	var clash *commentIDConflictError
	if errors.As(err, &clash) {
		refusal := fmt.Errorf("comments[%d].id %q of %s is already held by a different comment (stored, or written earlier in this batch): one id names one comment%.0w",
			clash.index, clash.commentID, clash.issue.ID, publicops.ErrAlreadyExists)
		for i, row := range rows {
			if row == clash.issue {
				return importRowValidationError(i, row.ID, refusal)
			}
		}
		return fmt.Errorf("%w: import batch: %w", publicops.ErrValidation, refusal)
	}
	column, ok := dberrors.ValueTooLongColumn(err)
	if !ok {
		return err
	}
	if column == "" {
		return fmt.Errorf("%w: import batch: a value is wider than its storage column on this backend", publicops.ErrValidation)
	}
	return fmt.Errorf("%w: import batch: a value is wider than storage column %q on this backend", publicops.ErrValidation, column)
}

// importRowValidationError attributes err to row index, keeping its text
// verbatim while making it match ErrValidation.
func importRowValidationError(index int, issueID string, err error) error {
	if !errors.Is(err, publicops.ErrValidation) {
		err = fmt.Errorf("%w%.0w", err, publicops.ErrValidation)
	}
	return &publicops.ImportRowError{Index: index, IssueID: issueID, Err: err}
}

// ImportBatchCommitMessage names what LANDED, in the exact shape the classic
// `bd import` has always committed. A batch that landed no issue rows and no
// memories but did reconcile the prefix commits under the sync message the
// classic path used for its separate config commit; a batch that landed
// nothing at all returns "" (the unit-of-work backend reads that as "roll
// back", and the Dolt stores record no entry).
func ImportBatchCommitMessage(request publicops.ImportBatchRequest, result publicops.ImportBatchResult) string {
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
