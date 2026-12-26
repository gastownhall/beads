package issueops

import (
	"context"
	"errors"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// ErrHistoryUnavailable is returned by IssueHistory.Snapshots on a backend
// whose engine keeps no commit history, so there is no snapshot to answer
// with and never will be. It is a statement about the BACKEND, not about the
// issue: every id is refused the same way. The audit trail (Events) is still
// available there.
var ErrHistoryUnavailable = errors.New("issue history unavailable: this backend keeps no commit history")

// MaxIssueEventsPage is the largest page Events answers in one call when the
// request names a limit. A request over it is a validation error, never a
// silently shortened page.
const MaxIssueEventsPage = 1000

// IssueEventPosition is a keyset position in an issue's audit trail: the
// (created_at, id) of the last event a caller has already seen.
type IssueEventPosition struct {
	CreatedAt time.Time
	ID        string
}

// IssueEventsRequest asks for one issue's audit events.
type IssueEventsRequest struct {
	// IssueID names the issue. Required.
	IssueID string
	// Limit bounds the page: 1..MaxIssueEventsPage, or 0 for every event
	// after After. Negative or over the maximum is ErrValidation.
	Limit int
	// After, when set, answers only the events strictly after this position
	// in the trail's order.
	After *IssueEventPosition
}

// IssueEventsPage is one page of an issue's audit trail.
type IssueEventsPage struct {
	// Events are ordered created_at DESCENDING, then id DESCENDING. Never nil:
	// an empty trail is an empty slice.
	Events []*types.Event
	// More reports that at least one event follows the last one in Events.
	// It is false whenever Limit was 0.
	More bool
}

// IssueHistoryRequest asks for one issue's committed snapshots.
type IssueHistoryRequest struct {
	// IssueID names the issue. Required.
	IssueID string
	// Limit keeps only the newest Limit snapshots; 0 keeps every one.
	// Negative is ErrValidation.
	Limit int
}

// IssueSnapshot is the issue as it stood at one version-control commit.
type IssueSnapshot struct {
	CommitHash string
	Committer  string
	CommitDate time.Time
	// Issue holds the columns a commit records; nothing is joined in (no
	// labels, dependencies or comments).
	Issue *types.Issue
}

// IssueHistory reads what `bd history <id>` prints: an issue's audit trail
// (`--events`) and its committed snapshots (the default). A new capability
// gets a new role interface and its own accessor; never append a method here.
//
// BOTH ARE READS. Nothing here records a history entry, fires a hook or
// changes a row.
//
// EVENTS reads the per-issue audit table the issue's plane routes to: a live
// wisp's id reads the wisp-plane table, any other id the durable one. The
// order is pinned: created_at descending, then id descending, so events
// written in one instant come back in one deterministic order and a keyset
// page boundary never drops or repeats a row. An id that names nothing is an
// empty page, never ErrNotFound: the trail can outlive the row it describes.
//
// SNAPSHOTS reads the issue's committed versions, newest commit first, from
// the durable plane only (a wisp id is an empty answer, as is an id that names
// nothing). A backend whose engine keeps no commit history returns
// ErrHistoryUnavailable for every request. The read may be slow (a commit
// history scan), and a backend runs it under its long-timeout read.
//
// An empty IssueID, a negative Limit or an Events Limit over
// MaxIssueEventsPage is ErrValidation, refused before any read. Result values
// are unspecified when error is non-nil.
type IssueHistory interface {
	// Events answers one page of an issue's audit trail.
	Events(ctx context.Context, req IssueEventsRequest) (IssueEventsPage, error)
	// Snapshots answers an issue's committed snapshots, newest first.
	Snapshots(ctx context.Context, req IssueHistoryRequest) ([]IssueSnapshot, error)
}
