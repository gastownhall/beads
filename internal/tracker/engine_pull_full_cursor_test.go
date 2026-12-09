package tracker

import (
	"context"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// newFullCursorTracker returns a mock tracker serving remote whose
// FetchIssues honours Since the way GitHub's ?since= list does and State the
// way a real tracker's list endpoint does, and records the Since of the last
// bulk call.
func newFullCursorTracker(remote ...TrackerIssue) (*mockTracker, **time.Time) {
	mock := newMockTracker("test")
	mock.issues = remote
	since := new(*time.Time)
	mock.fetchIssues = func(_ context.Context, opts FetchOptions) ([]TrackerIssue, error) {
		*since = opts.Since
		var out []TrackerIssue
		for _, issue := range mock.issues {
			if opts.Since != nil && issue.UpdatedAt.Before(*opts.Since) {
				continue
			}
			switch opts.State {
			case "open":
				if issue.State != types.StatusOpen {
					continue
				}
			case "closed":
				if issue.State != types.StatusClosed {
					continue
				}
			}
			out = append(out, issue)
		}
		return out, nil
	}
	return mock, since
}

func skippedWant(n int) *int { return &n }

func TestEngineFullPullCursorMovesOnlyOnFullPull(t *testing.T) {
	stored := overlapLastSync.Format(time.RFC3339)
	for _, test := range []struct {
		name   string
		opts   SyncOptions
		moved  bool // last_full_pull advances to the new last_sync stamp
		dryRun bool // neither cursor is written at all
	}{
		{name: "full_pull", opts: SyncOptions{Pull: true}, moved: true},
		{name: "bidirectional", opts: SyncOptions{}, moved: true},
		{name: "state_all", opts: SyncOptions{Pull: true, State: "all"}, moved: true},
		// TypeFilter narrows only the push (shouldPushIssue), never the
		// fetch, so it must not hold the fetch cursor back either.
		{name: "type_filter", opts: SyncOptions{Pull: true, TypeFilter: []types.IssueType{types.TypeTask}}, moved: true},
		{name: "state_open", opts: SyncOptions{Pull: true, State: "open"}},
		// A padded spelling is not "all": it can only cost a wider next
		// fetch, never a gap.
		{name: "state_padded_all", opts: SyncOptions{Pull: true, State: " ALL "}},
		{name: "selective_pull", opts: SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}},
		{name: "push", opts: SyncOptions{Push: true}},
		{name: "dry_run", opts: SyncOptions{Pull: true, DryRun: true}, dryRun: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newOverlapStore(nil)
			mock, _ := newOverlapTracker()
			if _, err := NewEngine(mock, store, "sync").Sync(context.Background(), test.opts); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			lastSync := store.localMetadata["test.last_sync"]
			want := stored
			if test.dryRun {
				if lastSync != stored {
					t.Fatalf("last_sync = %q, want it unchanged at %q", lastSync, stored)
				}
				// A dry run writes nothing, so last_full_pull stays unset.
				want = ""
			} else {
				if lastSync == stored {
					t.Fatalf("last_sync = %q, want it moved", lastSync)
				}
				if test.moved {
					want = lastSync
				}
			}
			if got := store.localMetadata["test.last_full_pull"]; got != want {
				t.Fatalf("last_full_pull = %q, want %q", got, want)
			}
		})
	}
}

// TestEnginePullFetchesSinceLastFullPull pins that nothing but a full pull
// moves the incremental fetch window: a selective pull, a push-only sync or
// a state-filtered pull in between must not hide a remote change from the
// next full pull (#8699).
func TestEnginePullFetchesSinceLastFullPull(t *testing.T) {
	const ref = "https://test.test/EXT-1"
	selective := SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}
	for _, test := range []struct {
		name string
		// Intervening sync that must leave the fetch cursor alone.
		intervening SyncOptions
		// Scenario, timed relative to the stored cursor (the last full pull).
		localTitle, remoteTitle     string
		wantTitle                   string
		localUpdated, remoteUpdated time.Duration
		wantSkipped                 *int // full pull's Skipped, when pinned
	}{
		{
			name:        "remote_rename/selective_pull",
			intervening: selective,
			localTitle:  "old title", remoteTitle: "renamed remotely", localUpdated: -time.Hour,
			remoteUpdated: time.Minute,
			wantTitle:     "renamed remotely",
		},
		{
			name:        "remote_rename/push_only",
			intervening: SyncOptions{Push: true},
			localTitle:  "old title", remoteTitle: "renamed remotely", localUpdated: -time.Hour,
			remoteUpdated: time.Minute,
			wantTitle:     "renamed remotely",
		},
		{
			// The rename sits on a closed issue, so a State:"open" pull
			// cannot even see it: the full pull must.
			name:        "remote_rename/state_open",
			intervening: SyncOptions{Pull: true, State: "open"},
			localTitle:  "old title", remoteTitle: "renamed remotely", localUpdated: -time.Hour,
			remoteUpdated: time.Minute,
			wantTitle:     "renamed remotely",
		},
		{
			name:        "remote_rename/state_closed",
			intervening: SyncOptions{Pull: true, State: "closed"},
			localTitle:  "old title", remoteTitle: "renamed remotely", localUpdated: -time.Hour,
			remoteUpdated: time.Minute,
			wantTitle:     "renamed remotely",
		},
		{
			name:        "unpushed_local_edit/selective_pull",
			intervening: selective,
			localTitle:  "edited locally", remoteTitle: "renamed remotely", localUpdated: 2 * time.Minute,
			remoteUpdated: time.Minute,
			wantTitle:     "edited locally",
			wantSkipped:   skippedWant(1),
		},
		{
			name:        "remote_newer_than_local_edit/selective_pull",
			intervening: selective,
			localTitle:  "edited locally", remoteTitle: "renamed remotely", localUpdated: time.Minute,
			remoteUpdated: 2 * time.Minute,
			wantTitle:     "renamed remotely",
			wantSkipped:   skippedWant(0),
		},
		{
			// The row holds what a push of the local issue sends (title and
			// description; the priority differs, so content is not equal):
			// the wider window must not let it rewrite the local issue.
			name:        "pushed_echo/selective_pull",
			intervening: selective,
			localTitle:  "pushed echo", remoteTitle: "pushed echo", localUpdated: -30 * time.Minute,
			remoteUpdated: time.Minute,
			wantTitle:     "pushed echo",
			wantSkipped:   skippedWant(1),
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
			mock, since := newFullCursorTracker(TrackerIssue{
				ID:          "EXT-1",
				Identifier:  "EXT-1",
				Title:       test.remoteTitle,
				Description: "body",
				State:       types.StatusClosed,
				Priority:    1,
				UpdatedAt:   overlapLastSync.Add(test.remoteUpdated),
			})
			engine := NewEngine(mock, store, "sync")
			engine.PushHooks = overlapTitleHooks

			if _, err := engine.Sync(ctx, test.intervening); err != nil {
				t.Fatalf("intervening Sync: %v", err)
			}
			result, err := engine.Sync(ctx, SyncOptions{Pull: true})
			if err != nil {
				t.Fatalf("full Sync: %v", err)
			}
			if local.Title != test.wantTitle {
				t.Fatalf("local title = %q, want %q", local.Title, test.wantTitle)
			}
			want := overlapLastSync.Add(-pullFetchOverlap)
			if *since == nil || !(*since).Equal(want) {
				t.Fatalf("FetchOptions.Since = %v, want %s (the last full pull minus 5m)", *since, want.Format(time.RFC3339))
			}
			if test.wantSkipped != nil && result.PullStats.Skipped != *test.wantSkipped {
				t.Fatalf("full pull Skipped = %d, want %d", result.PullStats.Skipped, *test.wantSkipped)
			}
		})
	}
}

// TestEnginePullFullFetchWhenNoFullPullYet pins the "none" sentinel: a store
// whose first-ever sync is not a full pull must not pin the next full pull's
// window to the stamp that sync wrote, or the tracker's whole pre-existing
// backlog is never imported (#8699).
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
			// A real store: the import this test pins goes through
			// CreateIssue, which the pure overlap store does not implement.
			store := newTestStore(t)
			defer store.Close()
			mock, since := newFullCursorTracker(TrackerIssue{
				ID:         "ext-old",
				Identifier: "EXT-OLD",
				Title:      "created on the tracker before this store's first sync",
				State:      types.StatusClosed,
				Priority:   2,
				UpdatedAt:  overlapLastSync.Add(-2 * time.Hour),
			})
			engine := NewEngine(mock, store, "sync")

			if _, err := engine.Sync(ctx, test.opts); err != nil {
				t.Fatalf("first Sync: %v", err)
			}
			result, err := engine.Sync(ctx, SyncOptions{Pull: true})
			if err != nil {
				t.Fatalf("full Sync: %v", err)
			}
			if *since != nil {
				t.Fatalf("full pull fetched since %s, want no Since: nothing has covered the tracker's backlog yet", (*since).Format(time.RFC3339))
			}
			if result.PullStats.Created != 1 {
				t.Fatalf("PullStats = %+v, want the pre-existing tracker issue imported by the full pull", result.PullStats)
			}
			got, err := store.GetLocalMetadata(ctx, "test.last_full_pull")
			if err != nil {
				t.Fatalf("reading last_full_pull: %v", err)
			}
			lastSync, err := store.GetLocalMetadata(ctx, "test.last_sync")
			if err != nil {
				t.Fatalf("reading last_sync: %v", err)
			}
			if got == "" || got != lastSync {
				t.Fatalf("last_full_pull = %q, want it advanced to last_sync %q by the full pull", got, lastSync)
			}
		})
	}
}

// TestEngineFullPullCursorSeedsFromLegacyLastSync pins the fallback for a
// store written by an older bd: the first sync that is not a full pull
// seeds last_full_pull from the stored last_sync instead of leaving it
// unset, so the next full pull fetches the window today's bd would use
// (#8699).
func TestEngineFullPullCursorSeedsFromLegacyLastSync(t *testing.T) {
	ctx := context.Background()
	store := newOverlapStore(nil) // test.last_sync set, no last_full_pull
	mock, since := newFullCursorTracker()
	engine := NewEngine(mock, store, "sync")

	if _, err := engine.Sync(ctx, SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}); err != nil {
		t.Fatalf("selective Sync: %v", err)
	}
	if got, want := store.localMetadata["test.last_full_pull"], overlapLastSync.Format(time.RFC3339); got != want {
		t.Fatalf("last_full_pull after the selective pull = %q, want it seeded from the legacy last_sync %q", got, want)
	}
	if _, err := engine.Sync(ctx, SyncOptions{Pull: true}); err != nil {
		t.Fatalf("full Sync: %v", err)
	}
	wantSince := overlapLastSync.Add(-pullFetchOverlap)
	if *since == nil || !(*since).Equal(wantSince) {
		t.Fatalf("FetchOptions.Since = %v, want %s (the legacy last_sync minus 5m)", *since, wantSince.Format(time.RFC3339))
	}
}
