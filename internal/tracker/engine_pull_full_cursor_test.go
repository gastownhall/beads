package tracker

import (
	"context"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// TestEngineFullPullCursorMovesOnlyOnFullPull pins that a selective pull or a
// push moves only last_sync.
func TestEngineFullPullCursorMovesOnlyOnFullPull(t *testing.T) {
	stored := overlapLastSync.Format(time.RFC3339)
	for _, test := range []struct {
		name  string
		opts  SyncOptions
		moved bool
	}{
		{name: "full_pull", opts: SyncOptions{Pull: true}, moved: true},
		{name: "selective_pull", opts: SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}},
		{name: "push", opts: SyncOptions{Push: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newOverlapStore(nil)
			mock, _ := newOverlapTracker()
			if _, err := NewEngine(mock, store, "sync").Sync(context.Background(), test.opts); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			lastSync := store.localMetadata["test.last_sync"]
			if lastSync == stored {
				t.Fatalf("last_sync = %q, want it moved", lastSync)
			}
			want := stored
			if test.moved {
				want = lastSync
			}
			if got := store.localMetadata["test.last_full_pull"]; got != want {
				t.Fatalf("last_full_pull = %q, want %q", got, want)
			}
		})
	}
}

// TestEnginePullFetchesSinceLastFullPull pins that a selective pull doesn't
// hide a remote change from the next pull.
func TestEnginePullFetchesSinceLastFullPull(t *testing.T) {
	const ref = "https://test.test/EXT-1"
	for _, test := range []struct {
		name          string
		localTitle    string
		localUpdated  time.Duration // relative to the last full pull
		remoteUpdated time.Duration // relative to the last full pull
		wantTitle     string
	}{
		{
			name:       "remote_rename",
			localTitle: "old title", localUpdated: -time.Hour,
			remoteUpdated: time.Minute,
			wantTitle:     "renamed remotely",
		},
		{
			name:       "unpushed_local_edit",
			localTitle: "edited locally", localUpdated: 2 * time.Minute,
			remoteUpdated: time.Minute,
			wantTitle:     "edited locally",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			linkedRef := ref
			local := &types.Issue{
				ID:          "bd-1",
				Title:       test.localTitle,
				Description: "body",
				Status:      types.StatusOpen,
				Priority:    2,
				IssueType:   types.TypeTask,
				ExternalRef: &linkedRef,
				CreatedAt:   overlapLastSync.Add(-2 * time.Hour),
				UpdatedAt:   overlapLastSync.Add(test.localUpdated),
			}
			store := newOverlapStore(local)
			store.previousRefs[local.ID] = ref
			mock, since := newOverlapTracker(TrackerIssue{
				ID:          "EXT-1",
				Identifier:  "EXT-1",
				Title:       "renamed remotely",
				Description: "body",
				UpdatedAt:   overlapLastSync.Add(test.remoteUpdated),
			})
			engine := NewEngine(mock, store, "sync")

			if _, err := engine.Sync(ctx, SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}); err != nil {
				t.Fatalf("selective Sync: %v", err)
			}
			if _, err := engine.Sync(ctx, SyncOptions{Pull: true}); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if local.Title != test.wantTitle {
				t.Fatalf("local title = %q, want %q", local.Title, test.wantTitle)
			}
			want := overlapLastSync.Add(-pullFetchOverlap)
			if *since == nil || !(*since).Equal(want) {
				t.Fatalf("FetchOptions.Since = %v, want %s (the last full pull minus 5m)", *since, want.Format(time.RFC3339))
			}
		})
	}
}
