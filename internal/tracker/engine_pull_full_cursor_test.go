package tracker

import (
	"context"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// TestEngineFullPullCursorMovesOnlyOnFullPull pins that last_sync moves on
// every non-dry-run sync while last_full_pull moves, to the same stamp, only
// when the sync pulled with no IssueIDs and a State of exactly "" or "all".
// Push-only filters (TypeFilter) do not narrow the fetch, so they still move
// it. Each row runs from a store that predates last_full_pull (it falls back
// to last_sync) and from one that already holds it.
func TestEngineFullPullCursorMovesOnlyOnFullPull(t *testing.T) {
	stored := overlapLastSync.Format(time.RFC3339)
	for _, test := range []struct {
		name   string
		opts   SyncOptions
		moved  bool
		dryRun bool
	}{
		{name: "full_pull", opts: SyncOptions{Pull: true}, moved: true},
		{name: "state_all", opts: SyncOptions{Pull: true, State: "all"}, moved: true},
		{name: "state_open", opts: SyncOptions{Pull: true, State: "open"}},
		{name: "selective_pull", opts: SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}},
		{name: "push", opts: SyncOptions{Push: true}},
		{name: "dry_run", opts: SyncOptions{Pull: true, DryRun: true}, dryRun: true},
		{name: "state_padded_all", opts: SyncOptions{Pull: true, State: " ALL "}},
		{name: "type_filter", opts: SyncOptions{Pull: true, TypeFilter: []types.IssueType{types.TypeBug}}, moved: true},
		{name: "bidirectional", opts: SyncOptions{}, moved: true},
	} {
		for _, storedFull := range []string{"", overlapLastSync.Add(-time.Hour).Format(time.RFC3339)} {
			name := test.name + "/legacy"
			if storedFull != "" {
				name = test.name + "/stored"
			}
			t.Run(name, func(t *testing.T) {
				store := newOverlapStore(nil)
				if storedFull != "" {
					store.localMetadata["test.last_full_pull"] = storedFull
				}
				mock, _ := newOverlapTracker()
				if _, err := NewEngine(mock, store, "sync").Sync(context.Background(), test.opts); err != nil {
					t.Fatalf("Sync: %v", err)
				}
				lastSync := store.localMetadata["test.last_sync"]
				gotFull, hasFull := store.localMetadata["test.last_full_pull"]
				if test.dryRun {
					if lastSync != stored {
						t.Fatalf("last_sync = %q after a dry run, want it unchanged at %q", lastSync, stored)
					}
					if gotFull != storedFull || hasFull != (storedFull != "") {
						t.Fatalf("last_full_pull = %q (set %v) after a dry run, want it unchanged at %q", gotFull, hasFull, storedFull)
					}
					return
				}
				if lastSync == stored {
					t.Fatalf("last_sync = %q, want it moved", lastSync)
				}
				want := storedFull
				if want == "" {
					want = stored
				}
				if test.moved {
					want = lastSync
				}
				if gotFull != want {
					t.Fatalf("last_full_pull = %q, want %q", gotFull, want)
				}
			})
		}
	}
}

// TestEnginePullFetchesSinceLastFullPull pins that a selective pull doesn't
// hide a remote change from the next pull.
func TestEnginePullFetchesSinceLastFullPull(t *testing.T) {
	const ref = "https://test.test/EXT-1"
	for _, test := range []struct {
		name, localTitle, wantTitle string
		localUpdated, remoteUpdated time.Duration // relative to the last full pull
		hooks                       *PushHooks
		remoteTitle                 string // "" for "renamed remotely"
		wantSkipped                 int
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
			wantSkipped:   1,
		},
		{
			name:       "remote_newer_than_local_edit",
			localTitle: "edited locally", localUpdated: time.Minute,
			remoteUpdated: 2 * time.Minute,
			wantTitle:     "renamed remotely",
		},
		{
			// The remote row holds exactly what the local issue would push,
			// so it is the echo of an earlier push, not a remote change.
			name:       "pushed_echo",
			localTitle: "pushed title", localUpdated: time.Minute,
			remoteTitle: "pushed title", remoteUpdated: 2 * time.Minute,
			hooks:       overlapTitleHooks,
			wantTitle:   "pushed title",
			wantSkipped: 1,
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
			remoteTitle := test.remoteTitle
			if remoteTitle == "" {
				remoteTitle = "renamed remotely"
			}
			mock, since := newOverlapTracker(TrackerIssue{
				ID:          "EXT-1",
				Identifier:  "EXT-1",
				Title:       remoteTitle,
				Description: "body",
				UpdatedAt:   overlapLastSync.Add(test.remoteUpdated),
			})
			engine := NewEngine(mock, store, "sync")
			engine.PushHooks = test.hooks

			if _, err := engine.Sync(ctx, SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}); err != nil {
				t.Fatalf("selective Sync: %v", err)
			}
			result, err := engine.Sync(ctx, SyncOptions{Pull: true})
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if local.Title != test.wantTitle {
				t.Fatalf("local title = %q, want %q", local.Title, test.wantTitle)
			}
			if result.PullStats.Skipped != test.wantSkipped {
				t.Fatalf("PullStats = %+v, want Skipped %d", result.PullStats, test.wantSkipped)
			}
			want := overlapLastSync.Add(-pullFetchOverlap)
			if *since == nil || !(*since).Equal(want) {
				t.Fatalf("FetchOptions.Since = %v, want %s (the last full pull minus 5m)", *since, want.Format(time.RFC3339))
			}
		})
	}
}

// stateFilteredTracker wraps an overlap tracker so a State "open" or
// "closed" fetch returns nothing: the issues it serves sit outside that
// filter, as a remote change a state-filtered pull never sees.
func stateFilteredTracker(mock *mockTracker) *mockTracker {
	fetch := mock.fetchIssues
	mock.fetchIssues = func(ctx context.Context, opts FetchOptions) ([]TrackerIssue, error) {
		if opts.State == "open" || opts.State == "closed" {
			return nil, nil
		}
		return fetch(ctx, opts)
	}
	return mock
}

// TestEnginePullFetchesSinceLastFullPullAfterAnyNonFullSync pins #8699 for
// every kind of sync that does not cover the whole fetch scope: the next full
// pull still fetches from last_full_pull minus 5m and imports a remote rename
// that landed after the last full pull.
func TestEnginePullFetchesSinceLastFullPullAfterAnyNonFullSync(t *testing.T) {
	const ref = "https://test.test/EXT-1"
	for _, test := range []struct {
		name string
		opts SyncOptions
	}{
		{name: "selective_pull", opts: SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}},
		{name: "push_only", opts: SyncOptions{Push: true}},
		{name: "state_open", opts: SyncOptions{Pull: true, State: "open"}},
		{name: "state_closed", opts: SyncOptions{Pull: true, State: "closed"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			linkedRef := ref
			local := &types.Issue{
				ID:          "bd-1",
				Title:       "old title",
				Description: "body",
				Status:      types.StatusOpen,
				Priority:    2,
				IssueType:   types.TypeTask,
				ExternalRef: &linkedRef,
				CreatedAt:   overlapLastSync.Add(-2 * time.Hour),
				UpdatedAt:   overlapLastSync.Add(-time.Hour),
			}
			store := newOverlapStore(local)
			store.previousRefs[local.ID] = ref
			// An earlier non-full sync already moved last_sync past the
			// last full pull.
			store.localMetadata["test.last_full_pull"] = overlapLastSync.Format(time.RFC3339)
			store.localMetadata["test.last_sync"] = overlapLastSync.Add(10 * time.Minute).Format(time.RFC3339)
			mock, since := newOverlapTracker(TrackerIssue{
				ID:          "EXT-1",
				Identifier:  "EXT-1",
				Title:       "renamed remotely",
				Description: "body",
				UpdatedAt:   overlapLastSync.Add(time.Minute),
			})
			engine := NewEngine(stateFilteredTracker(mock), store, "sync")

			if _, err := engine.Sync(ctx, test.opts); err != nil {
				t.Fatalf("intervening Sync: %v", err)
			}
			if local.Title != "old title" {
				t.Fatalf("local title after the intervening sync = %q, want it untouched", local.Title)
			}
			if _, err := engine.Sync(ctx, SyncOptions{Pull: true}); err != nil {
				t.Fatalf("full Sync: %v", err)
			}
			want := overlapLastSync.Add(-pullFetchOverlap)
			if *since == nil || !(*since).Equal(want) {
				t.Fatalf("FetchOptions.Since = %v, want %s (last_full_pull minus 5m)", *since, want.Format(time.RFC3339))
			}
			if local.Title != "renamed remotely" {
				t.Fatalf("local title = %q, want %q", local.Title, "renamed remotely")
			}
		})
	}
}

// createRecordingStore is an overlapStore that accepts the issues a pull
// creates outside a transaction.
type createRecordingStore struct {
	*overlapStore
	created []*types.Issue
}

func (s *createRecordingStore) CreateIssue(_ context.Context, issue *types.Issue, _ string) error {
	s.created = append(s.created, issue)
	return nil
}

// TestEnginePullFullFetchWhenNoFullPullYet pins that a store whose first
// sync is not a full pull still imports the tracker's existing backlog: the
// first full pull fetches with no Since, then both cursors match.
func TestEnginePullFullFetchWhenNoFullPullYet(t *testing.T) {
	for _, test := range []struct {
		name string
		opts SyncOptions
	}{
		{name: "push_only", opts: SyncOptions{Push: true}},
		{name: "selective_pull", opts: SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}},
		{name: "state_open", opts: SyncOptions{Pull: true, State: "open"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			store := &createRecordingStore{overlapStore: newOverlapStore(nil)}
			delete(store.localMetadata, "test.last_sync")
			mock, since := newOverlapTracker(TrackerIssue{
				ID:         "ext-old",
				Identifier: "EXT-OLD",
				Title:      "in the tracker before bd ever synced",
				Priority:   2,
				UpdatedAt:  overlapLastSync,
			})
			engine := NewEngine(stateFilteredTracker(mock), store, "sync")

			if _, err := engine.Sync(ctx, test.opts); err != nil {
				t.Fatalf("first Sync: %v", err)
			}
			result, err := engine.Sync(ctx, SyncOptions{Pull: true})
			if err != nil {
				t.Fatalf("full Sync: %v", err)
			}
			if *since != nil {
				t.Fatalf("FetchOptions.Since = %s, want nil: no full pull has run yet", (*since).Format(time.RFC3339))
			}
			if result.PullStats.Created != 1 || len(store.created) != 1 {
				t.Fatalf("PullStats = %+v (%d stored), want the pre-existing tracker issue created", result.PullStats, len(store.created))
			}
			lastSync := store.localMetadata["test.last_sync"]
			if got := store.localMetadata["test.last_full_pull"]; got != lastSync {
				t.Fatalf("last_full_pull = %q after the full pull, want last_sync %q", got, lastSync)
			}
		})
	}
}

// TestEngineFullPullCursorSeedsFromLegacyLastSync pins the upgrade path: a
// store an older bd wrote has last_sync but no last_full_pull, so a pull by id
// pins last_full_pull at the old last_sync and the next full pull fetches
// from it, the window the older bd would have used.
func TestEngineFullPullCursorSeedsFromLegacyLastSync(t *testing.T) {
	ctx := context.Background()
	store := newOverlapStore(nil)
	legacy := store.localMetadata["test.last_sync"]
	mock, since := newOverlapTracker()
	engine := NewEngine(mock, store, "sync")

	if _, err := engine.Sync(ctx, SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}); err != nil {
		t.Fatalf("selective Sync: %v", err)
	}
	if got := store.localMetadata["test.last_full_pull"]; got != legacy {
		t.Fatalf("last_full_pull = %q after the pull by id, want the old last_sync %q", got, legacy)
	}
	if got := store.localMetadata["test.last_sync"]; got == legacy {
		t.Fatalf("last_sync = %q, want it moved by the pull by id", got)
	}
	if _, err := engine.Sync(ctx, SyncOptions{Pull: true}); err != nil {
		t.Fatalf("full Sync: %v", err)
	}
	want := overlapLastSync.Add(-pullFetchOverlap)
	if *since == nil || !(*since).Equal(want) {
		t.Fatalf("FetchOptions.Since = %v, want %s (the old last_sync minus 5m)", *since, want.Format(time.RFC3339))
	}
}
