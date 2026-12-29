package storage

import (
	"context"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// HistoryViewer provides time-travel queries and diffs.
type HistoryViewer interface {
	History(ctx context.Context, issueID string) ([]*HistoryEntry, error)
	AsOf(ctx context.Context, issueID string, ref string) (*types.Issue, error)
	Diff(ctx context.Context, fromRef, toRef string) ([]*DiffEntry, error)
}

// ExternalRefHistoryQuerier is implemented by history-capable Dolt storage
// backends that can resolve what a given issue's external_ref was as of a
// point in time, by querying Dolt's dolt_history_issues system table.
//
// This is intentionally a separate capability from RawDBAccessor
// (storage.go): a backend can have Dolt's history tables without exposing a
// raw *sql.DB (EmbeddedDoltStore executes all SQL through its own
// transaction-scoped connection helper rather than a pooled *sql.DB), and a
// hypothetical non-Dolt SQL backend could conceivably expose a *sql.DB
// (e.g. for diagnostics) without ever having dolt_history_issues. Gating
// dolt_history_issues queries on this capability -- rather than on DB()
// presence -- keeps the fast path tied to the thing it actually depends on.
type ExternalRefHistoryQuerier interface {
	HistoryViewer

	// PreviousExternalRef returns the external_ref value recorded for
	// issueID as of the most recent commit at or before asOf.
	//
	// found is false when no comparable history entry exists for issueID
	// at or before asOf: the issue may have been created after asOf, or
	// the history that held it may have been compacted, flattened or
	// otherwise rewritten (#7294). It says nothing about whether the ref
	// changed; callers decide how to treat it. ref is the empty string,
	// with found true, when the historical row's external_ref column was
	// NULL. A query failure returns err, never found=false.
	PreviousExternalRef(ctx context.Context, issueID string, asOf time.Time) (ref string, found bool, err error)
}

// ExternalRefChangeLister is an optional capability of an
// ExternalRefHistoryQuerier: it narrows the issues worth a
// PreviousExternalRef lookup in one read.
type ExternalRefChangeLister interface {
	// ExternalRefsChangedSince returns the IDs of issues whose external_ref
	// differs from the most recent commit at or before asOf, including issues
	// that commit does not hold. ok is false when there is no such commit.
	ExternalRefsChangedSince(ctx context.Context, asOf time.Time) (ids map[string]struct{}, ok bool, err error)
}
