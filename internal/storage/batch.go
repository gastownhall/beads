// Package storage defines the interface for issue storage backends.
package storage

// BatchCreateOptions contains options for batch issue creation.
// This is a backend-agnostic type that can be used by any storage implementation.
type BatchCreateOptions struct {
	// CreateOnly uses strict insert semantics after the caller has reserved the
	// issue ID. It is for guarded public creates; import behavior is unchanged.
	CreateOnly bool
	// SkipPrefixValidation skips prefix validation for existing IDs (used during import)
	SkipPrefixValidation bool
	// ConflictSkip makes batch creation insert-if-new instead of UPSERT: an
	// issue whose ID already exists is left untouched rather than overwritten.
	// Used only by the auto-import upgrade-recovery fallback (GH#3955), so
	// that if the emptiness guard in maybeAutoImportJSONL ever regresses
	// again (cf. PR #3630), auto-import degrades to a harmless no-op instead
	// of clobbering live rows. Explicit `bd import` keeps UPSERT semantics.
	ConflictSkip bool
	// RejectStaleUpserts makes the issue-row UPSERT conditional on updated_at:
	// the incoming row only rewrites the stored columns when it is strictly
	// newer. A stored row that is strictly newer is rejected outright
	// (OnStaleRejected fires, aux data skipped); an equal-timestamp row keeps
	// every stored column but still merges its aux data — updated_at has
	// second granularity, so a tie may be two distinct same-second updates
	// and the local row wins it (bd-hj85c). This is the transactional half
	// of the import stale guard (bd-pkim8): cmd/bd's filterStaleImportIssues
	// reads local updated_at before the batch write, so a local update
	// committing in between would otherwise be silently overwritten (the
	// PR 4204 race). Set by `bd import` unless --allow-stale; create paths
	// leave it false.
	RejectStaleUpserts bool
	// RewriteSchedulingFields makes the issue-row UPSERT also rewrite due_at,
	// defer_until, spec_id and pinned on an existing issue (GH#8891). A
	// non-empty incoming value is written. An empty one clears the stored value
	// only when types.Issue.ImportKeys says the row carried that key; otherwise
	// the stored value stays. Under RejectStaleUpserts an equal-timestamp row
	// keeps these stored values like every other column, empty ones included.
	// Only the JSONL import sets it. Every other batch write, `bd repo sync`
	// among them, leaves it false and keeps the stored values.
	RewriteSchedulingFields bool
	// SkipDependencyValidationErrors skips dependency validation failures that
	// legacy imports tolerated: typed refusals of an edge (a cycle, a
	// self-dependency, or a blocker in the issue's own hierarchy). An error
	// from the validation queries themselves is still returned, never recorded
	// as a skipped edge.
	SkipDependencyValidationErrors bool
	// OnSkippedDependency records dependency edges skipped during batch create.
	OnSkippedDependency func(issueID, dependsOnID, reason string)
	// OnStaleRejected records issues whose row the RejectStaleUpserts guard
	// kept (stored row strictly newer than the incoming one). Rejected issues
	// also skip label/comment/dependency persistence, so callers can count
	// them as skipped rather than created. May fire more than once per issue
	// if the enclosing transaction retries; callers should dedup by ID.
	OnStaleRejected func(issueID string)
	// OnRetiredID, when set, makes an UPSERT-mode batch (CreateOnly false)
	// skip a row whose explicit id a retaining retention sweep retired and
	// report it here instead of refusing the batch with
	// *issueops.IdempotencyExpiredError. The skipped row writes nothing — no
	// row, labels, comments or edges — and an edge into it is reported
	// through OnSkippedDependency. ConflictSkip skips such rows too, and
	// still reports each one here when this is set, so a ConflictSkip caller
	// that counts the rows it wrote can leave out the retired ones. It is how
	// an import reports a swept row rather than resurrecting it. May fire more
	// than once per issue if the enclosing transaction retries; callers
	// should dedup by ID.
	OnRetiredID func(issueID string)
}
