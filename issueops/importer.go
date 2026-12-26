// Contributed by gascity from bd-enterprise (issueops/importer.go@b5794e35)
// to OSS beads under the MIT license.
package issueops

import (
	"context"
	"fmt"
)

// ImportRowError attributes an import refusal to ONE row of the request: Index
// is the row's position in ImportBatchRequest.Issues and IssueID its id as the
// caller sent it ("" for an id-less row). Error() is the wrapped refusal's text
// verbatim and Unwrap returns it, so errors.Is(err, ErrValidation) holds for a
// row the role refused on its content. A refused row refuses the whole batch:
// nothing is written.
type ImportRowError struct {
	Index   int
	IssueID string
	Err     error
}

// Error is the wrapped refusal's text verbatim. A row error built without a
// refusal (a zero value, or a client decoding an answer that named no cause)
// still names its row rather than panicking.
func (e *ImportRowError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("import row %d refused", e.Index)
	}
	return e.Err.Error()
}

// Unwrap makes ImportRowError match the refusal it carries.
func (e *ImportRowError) Unwrap() error { return e.Err }

// ImportBatchRequest is one whole `bd import` invocation's write: every issue
// row that survived the caller's pre-filters, every memory record, and the
// optional issue_prefix reconciliation, landed in ONE transaction and ONE
// history entry. The request is the transaction: there is no handle to hold
// open, and a request-level failure rolls the whole import back.
type ImportBatchRequest struct {
	// Actor is recorded as the creator/mutator on every row the batch writes.
	Actor string
	// Issues are the parsed import rows, in file order. Row semantics are the
	// import's standing upsert contract: a new ID inserts, an existing ID is
	// conditionally rewritten (see AllowStale), and labels, comments and
	// dependencies merge idempotently.
	//
	// A batch that LANDS hands its normalization back on these rows — the id
	// minted for an id-less row, UTC timestamps, the content hash — as the
	// classic import always has. A batch that is refused, fails, or is a
	// DryRun leaves them exactly as sent, so a caller can re-send the same
	// rows and a replayed transaction never inherits an id a rolled-back
	// attempt minted.
	Issues []*Issue
	// Memories are the memory records, in file order, imported alongside the
	// issues in the same transaction. Keys are full config keys (the caller
	// applies its kv prefixes); a duplicated key writes twice and the later
	// record wins, which is the classic import's sequential behavior.
	Memories []ImportMemory
	// AllowStale imports rows even when their updated_at is older than the
	// stored issue's. When false, the engine's conditional upsert rejects the
	// stale row inside the transaction and reports it in StaleRejectedIDs —
	// the in-transaction half of the import's two-half stale guard.
	AllowStale bool
	// SkipPrefixValidation admits rows whose ID prefix differs from the
	// workspace's configured issue prefix, which is what an explicit
	// `bd import` has always done.
	SkipPrefixValidation bool
	// SyncIssuePrefix, when non-empty, is the caller's authoritative issue
	// prefix (config.yaml); if it differs from the stored issue_prefix the
	// batch rewrites the stored value in the same transaction. Existing issue
	// IDs are intentionally left unchanged: this is the import/migration
	// reconciliation, not a rename.
	SyncIssuePrefix string
	// Source names where the rows came from (a file basename or "stdin") and
	// appears in the history entry's message.
	Source string
	// ConflictSkip makes every row insert-if-new: a stored row is never
	// rewritten (and so is never stale-rejected), while the row's labels,
	// comments and dependencies still merge. It is how a caller wires edges
	// it deferred until their targets exist (the chunked import's final
	// edges-only pass). A row whose id the OTHER plane holds (a durable row on
	// a wisp's id, or the reverse) is not written and its labels and comments
	// do not merge, but its dependency edges are still wired, from the row
	// that holds the id; without ConflictSkip that collision refuses the batch.
	ConflictSkip bool
	// DryRun applies the whole batch inside its transaction and rolls it
	// back. The result reports what would have landed — the same counts,
	// stale rejections and skipped edges a real run reports — while nothing
	// is written, no history entry is made and the request's rows are left
	// as sent. Row refusals are reported exactly as a real run reports them.
	DryRun bool
}

// ImportMemory is one memory record ('bd remember') carried by an import.
type ImportMemory struct {
	Key   string
	Value string
}

// SkippedDependency reports one dependency edge the import dropped rather
// than failing the batch: its target is missing, invalid, or would form a
// disallowed edge.
type SkippedDependency struct {
	IssueID     string
	DependsOnID string
	Reason      string
}

// ImportBatchResult reports what one import batch landed.
type ImportBatchResult struct {
	// Created counts the rows the batch wrote — inserts and rewrites alike —
	// excluding stale-rejected and retired rows. Under ConflictSkip it counts
	// every row the batch carried: an existing row is kept while its labels,
	// comments and dependencies merge, and a row whose id the other plane
	// holds, or whose id a retaining sweep retired, is counted although it is
	// not written (see ConflictSkip and RetiredIDs). Under DryRun it is the
	// count that would have landed.
	Created int
	// MemoriesImported counts the memory records written.
	MemoriesImported int
	// StaleRejectedIDs lists rows the in-transaction stale guard rejected: a
	// locally-newer row kept every stored column. Deduplicated by ID.
	StaleRejectedIDs []string
	// SkippedDependencies lists the edges dropped by the batch, deduplicated.
	SkippedDependencies []SkippedDependency
	// RetiredIDs lists rows the batch did not write because a retaining
	// retention sweep retired their id (SweepRequest.RetainIDs): an import
	// never resurrects a swept row. Deduplicated, in the order the batch
	// carried them. Created does not count them. Under ConflictSkip they are
	// still never written, but they are skipped silently: not listed here,
	// and counted in Created like every other row ConflictSkip carried.
	RetiredIDs []string
	// PrefixSynced reports that the batch wrote the stored issue_prefix to
	// SyncIssuePrefix — either seeding it, when the config table carried no
	// prefix at all, or rewriting a stored value that disagreed.
	PrefixSynced bool
}

// Importer lands one whole import batch in one transaction with one history
// entry. It is the sanctioned bulk-upsert door: Create refuses an occupied
// ID, and this role is where re-importing an exported snapshot converges
// instead of colliding.
//
// Errors: an empty Actor is ErrValidation. A nil row, a row carrying a nil
// dependency or comment, and a row the role refuses on its content (an invalid
// status, type or priority, malformed metadata, a prefix it may not carry) are
// each an *ImportRowError naming the row and matching ErrValidation, and
// nothing is written.
type Importer interface {
	ImportBatch(ctx context.Context, request ImportBatchRequest) (ImportBatchResult, error)
}
