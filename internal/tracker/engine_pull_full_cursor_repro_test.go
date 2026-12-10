package tracker

import (
	"context"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// TestEngineSelectivePullDoesNotMoveFullPullCursor reproduces #8699: a pull
// filtered by --state closed must not move the cursor the next full pull
// fetches from, or remote changes to open issues made before the selective
// pull are never fetched.
func TestEngineSelectivePullDoesNotMoveFullPullCursor(t *testing.T) {
	ctx := context.Background()
	old := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	local := &types.Issue{
		ID:          "bd-1",
		Title:       "old title",
		Status:      types.StatusOpen,
		IssueType:   types.TypeTask,
		Priority:    2,
		ExternalRef: strPtr("https://test.test/EXT-1"),
		CreatedAt:   old,
		UpdatedAt:   old,
	}
	store := newOverlapStore(local)
	delete(store.localMetadata, "test.last_sync")

	mock := newMockTracker("test")
	mock.issues = []TrackerIssue{{
		ID: "ext-1", Identifier: "EXT-1", Title: "old title",
		State: types.StatusOpen, Priority: 2, UpdatedAt: old,
	}}
	var since *time.Time
	mock.fetchIssues = func(_ context.Context, opts FetchOptions) ([]TrackerIssue, error) {
		since = opts.Since
		if opts.State == "closed" {
			return nil, nil // the only remote issue is open
		}
		var out []TrackerIssue
		for _, issue := range mock.issues {
			if opts.Since == nil || !issue.UpdatedAt.Before(*opts.Since) {
				out = append(out, issue)
			}
		}
		return out, nil
	}
	engine := NewEngine(mock, store, "sync")

	full, err := engine.Sync(ctx, SyncOptions{Pull: true})
	if err != nil {
		t.Fatalf("full pull: %v", err)
	}
	fullCursor, err := parseSyncTime(full.LastSync)
	if err != nil {
		t.Fatalf("parse full pull cursor %q: %v", full.LastSync, err)
	}

	// Let the wall clock pass a second so a moved cursor is observable.
	time.Sleep(1100 * time.Millisecond)

	if _, err := engine.Sync(ctx, SyncOptions{Pull: true, State: "closed"}); err != nil {
		t.Fatalf("selective pull: %v", err)
	}
	if _, err := engine.Sync(ctx, SyncOptions{Pull: true}); err != nil {
		t.Fatalf("second full pull: %v", err)
	}
	want := fullCursor.Add(-pullFetchOverlap)
	if since == nil || !since.Equal(want) {
		t.Fatalf("full pull after a --state closed pull fetched Since = %v, want %s (last full pull minus overlap): the selective pull moved the incremental cursor", since, want.Format(time.RFC3339))
	}
}
