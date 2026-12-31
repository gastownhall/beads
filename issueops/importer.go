package issueops

import "context"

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
	// On an existing ID, an empty DueAt, DeferUntil, SpecID or Pinned keeps
	// the stored value unless the row's ImportKeys marks that field as given;
	// only then does it clear it. A row with the stored updated_at keeps every
	// stored column, except that it fills these four where the stored row has
	// them empty.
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
	// excluding stale-rejected and retired rows.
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
	// carried them. Created does not count them.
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
type Importer interface {
	ImportBatch(ctx context.Context, request ImportBatchRequest) (ImportBatchResult, error)
}
