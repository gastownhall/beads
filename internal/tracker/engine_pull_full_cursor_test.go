package tracker

import (
	"context"
	"errors"
	"strings"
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
// hide a remote change from the next pull, and how that pull settles a
// remote change against a local edit made since the last full pull that no
// sync has sent, which the selective pull's last_sync no longer guards: a
// remote change older than the edit is skipped, and a newer one is a
// conflict the strategy settles.
// ConflictLocal keeps the edit, and the push sends it; any other strategy
// writes the remote change. A remote change to an issue unchanged since the
// last full pull is written under every strategy.
func TestEnginePullFetchesSinceLastFullPull(t *testing.T) {
	const ref = "https://test.test/EXT-1"
	for _, test := range []struct {
		name, localTitle, wantTitle string
		localUpdated, remoteUpdated time.Duration // relative to the last full pull
		hooks                       *PushHooks
		remoteTitle                 string // "" for "renamed remotely"
		push                        bool   // the full pull is a bidirectional sync
		strategy                    ConflictResolution
		wantSkipped, wantConflicts  int
		wantPushed                  string // title pushed to EXT-1, "" for none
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
			wantConflicts: 1,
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
		{
			// No PushFieldsEqual: the local issue holds what the remote does,
			// as after an earlier pull wrote it, so it is no conflict.
			name:       "content_equal",
			localTitle: "renamed remotely", localUpdated: time.Minute,
			remoteUpdated: 2 * time.Minute,
			wantTitle:     "renamed remotely",
			wantSkipped:   1,
		},
		{
			name:       "prefer_local",
			localTitle: "edited locally", localUpdated: time.Minute,
			remoteUpdated: 2 * time.Minute,
			hooks:         overlapTitleHooks, push: true, strategy: ConflictLocal,
			wantTitle:   "edited locally",
			wantSkipped: 1, wantConflicts: 1, wantPushed: "edited locally",
		},
		{
			name:       "prefer_local_pull_only",
			localTitle: "edited locally", localUpdated: time.Minute,
			remoteUpdated: 2 * time.Minute,
			hooks:         overlapTitleHooks, strategy: ConflictLocal,
			wantTitle:   "edited locally",
			wantSkipped: 1, wantConflicts: 1,
		},
		{
			name:       "prefer_external",
			localTitle: "edited locally", localUpdated: time.Minute,
			remoteUpdated: 2 * time.Minute,
			hooks:         overlapTitleHooks, push: true, strategy: ConflictExternal,
			wantTitle:     "renamed remotely",
			wantConflicts: 1,
		},
		{
			name:       "prefer_newer",
			localTitle: "edited locally", localUpdated: time.Minute,
			remoteUpdated: 2 * time.Minute,
			hooks:         overlapTitleHooks, push: true, strategy: ConflictTimestamp,
			wantTitle:     "renamed remotely",
			wantConflicts: 1,
		},
		{
			name:       "prefer_local_no_local_edit",
			localTitle: "old title", localUpdated: -time.Hour,
			remoteUpdated: time.Minute,
			hooks:         overlapTitleHooks, push: true, strategy: ConflictLocal,
			wantTitle: "renamed remotely",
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
			result, err := engine.Sync(ctx, SyncOptions{Pull: true, Push: test.push, ConflictResolution: test.strategy})
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if local.Title != test.wantTitle {
				t.Fatalf("local title = %q, want %q", local.Title, test.wantTitle)
			}
			if result.PullStats.Skipped != test.wantSkipped || result.Stats.Conflicts != test.wantConflicts {
				t.Fatalf("PullStats = %+v, Conflicts = %d, want Skipped %d and %d conflict(s)", result.PullStats, result.Stats.Conflicts, test.wantSkipped, test.wantConflicts)
			}
			pushed := ""
			if issue := mock.updated["EXT-1"]; issue != nil {
				pushed = issue.Title
			}
			if pushed != test.wantPushed || len(mock.created) != 0 {
				t.Fatalf("pushed title = %q (creates %d), want %q", pushed, len(mock.created), test.wantPushed)
			}
			want := overlapLastSync.Add(-pullFetchOverlap)
			if *since == nil || !(*since).Equal(want) {
				t.Fatalf("FetchOptions.Since = %v, want %s (the last full pull minus 5m)", *since, want.Format(time.RFC3339))
			}
		})
	}
}

// TestEnginePullFetchesSinceLastFullPullOverSyncedCopies pins that a remote
// change from between the last full pull and the last sync is no conflict
// over a copy bd itself synced since the last full pull, though that copy's
// updated_at is past the last full pull: an update push leaves updated_at at
// the edit it sent, and a create push, or a pull by id or by state, stamps
// it. Every strategy, ConflictLocal too, takes the remote change, and the
// push sends nothing back. A local edit made after that sync is still a
// conflict that ConflictLocal keeps and pushes.
func TestEnginePullFetchesSinceLastFullPullOverSyncedCopies(t *testing.T) {
	const ref = "https://test.test/EXT-1"
	const createdRef = "https://test.test/EXT-bd-1" // mockTracker.CreateIssue's URL for bd-1
	for _, test := range []struct {
		name          string
		intervening   SyncOptions // the sync that syncs bd-1 after the last full pull
		create        bool        // bd-1 starts unlinked, so that push creates it
		batch         bool        // the tracker pushes in batches, as Linear and Notion do
		hooks         *PushHooks
		editAfter     bool // bd-1 is edited locally after that sync
		strategy      ConflictResolution
		wantTitle     string
		wantConflicts int
		wantPushed    string // title the last sync pushed, "" for none
	}{
		{name: "pushed_edit", intervening: SyncOptions{Push: true}, hooks: overlapTitleHooks, strategy: ConflictLocal, wantTitle: "renamed remotely"},
		{name: "pushed_edit_no_hooks", intervening: SyncOptions{Push: true}, strategy: ConflictLocal, wantTitle: "renamed remotely"},
		{name: "pushed_edit_default_strategy", intervening: SyncOptions{Push: true}, hooks: overlapTitleHooks, wantTitle: "renamed remotely"},
		{name: "batch_pushed_edit", intervening: SyncOptions{Push: true}, batch: true, hooks: overlapTitleHooks, strategy: ConflictLocal, wantTitle: "renamed remotely"},
		{name: "pushed_create", intervening: SyncOptions{Push: true}, create: true, hooks: overlapTitleHooks, strategy: ConflictLocal, wantTitle: "renamed remotely"},
		{name: "pulled_by_id", intervening: SyncOptions{Pull: true, IssueIDs: []string{"EXT-1"}}, hooks: overlapTitleHooks, strategy: ConflictLocal, wantTitle: "renamed remotely"},
		{name: "pulled_state_open", intervening: SyncOptions{Pull: true, Push: true, State: "open"}, hooks: overlapTitleHooks, strategy: ConflictLocal, wantTitle: "renamed remotely"},
		{
			name: "edited_after_push", intervening: SyncOptions{Push: true}, hooks: overlapTitleHooks, editAfter: true, strategy: ConflictLocal,
			wantTitle: "edited again", wantConflicts: 1, wantPushed: "edited again",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			// Both sides hold "synced title" after the intervening sync: a
			// push sends the local issue's, a pull writes the remote's.
			localTitle, localUpdated := "synced title", time.Minute
			remoteTitle, remoteUpdated := "old title", -time.Hour
			if test.intervening.Pull {
				localTitle, localUpdated, remoteTitle, remoteUpdated = remoteTitle, remoteUpdated, localTitle, localUpdated
			}
			local := &types.Issue{
				ID:          "bd-1",
				Title:       localTitle,
				Description: "body",
				Status:      types.StatusOpen,
				Priority:    2,
				IssueType:   types.TypeTask,
				CreatedAt:   overlapLastSync.Add(-2 * time.Hour),
				UpdatedAt:   overlapLastSync.Add(localUpdated),
			}
			remote := TrackerIssue{ID: "EXT-1", Identifier: "EXT-1", Title: remoteTitle, Description: "body", UpdatedAt: overlapLastSync.Add(remoteUpdated)}
			linkedRef := ref
			if test.create {
				linkedRef = createdRef
				remote = TrackerIssue{ID: "ext-bd-1", Identifier: "EXT-bd-1", URL: createdRef, Description: "body"}
			} else {
				local.ExternalRef = &linkedRef
			}
			store := newOverlapStore(local)
			store.previousRefs[local.ID] = linkedRef
			mock, since := newOverlapTracker()
			if !test.create {
				mock.issues = []TrackerIssue{remote}
			}
			batch := &mockBatchTracker{mockTracker: mock, batchResult: &BatchPushResult{Updated: []BatchPushItem{{LocalID: "bd-1", ExternalRef: ref}}}}
			var tr IssueTracker = mock
			if test.batch {
				tr = batch
			}
			engine := NewEngine(tr, store, "sync")
			engine.PushHooks = test.hooks

			if _, err := engine.Sync(ctx, test.intervening); err != nil {
				t.Fatalf("intervening Sync: %v", err)
			}
			synced := local.Title == "synced title"
			if !test.intervening.Pull {
				synced = len(mock.updated)+len(mock.created)+batch.batchCalls == 1
			}
			if !synced {
				t.Fatalf("the intervening sync did not sync bd-1: local title %q, updates %v, creates %d, batches %d", local.Title, mock.updated, len(mock.created), batch.batchCalls)
			}
			// The store stamps the row a pull or the ref write of a create
			// writes; a later local edit stamps it too.
			if test.intervening.Pull || test.create {
				local.UpdatedAt = overlapLastSync.Add(90 * time.Second)
			}
			if test.editAfter {
				local.Title, local.UpdatedAt = "edited again", overlapLastSync.Add(90*time.Second)
			}
			remote.Title, remote.UpdatedAt = "renamed remotely", overlapLastSync.Add(2*time.Minute)
			mock.issues = []TrackerIssue{remote}
			mock.updated, mock.created, batch.batchCalls = make(map[string]*types.Issue), nil, 0

			result, err := engine.Sync(ctx, SyncOptions{Pull: true, Push: true, ConflictResolution: test.strategy})
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if local.Title != test.wantTitle {
				t.Fatalf("local title = %q, want %q", local.Title, test.wantTitle)
			}
			if result.Stats.Conflicts != test.wantConflicts || (test.wantConflicts == 0 && result.PullStats.Updated != 1) {
				t.Fatalf("PullStats = %+v, Conflicts = %d, want %d conflict(s)", result.PullStats, result.Stats.Conflicts, test.wantConflicts)
			}
			pushed := ""
			for _, issue := range mock.updated {
				pushed = issue.Title
			}
			if pushed != test.wantPushed || len(mock.created) != 0 || batch.batchCalls != 0 {
				t.Fatalf("pushed title = %q (creates %d, batches %d), want %q", pushed, len(mock.created), batch.batchCalls, test.wantPushed)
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

// failingCursorStore fails the next failures reads of key, as a store that
// cannot answer does, and answers every other read.
type failingCursorStore struct {
	*createRecordingStore
	key      string
	failures int
}

func (s *failingCursorStore) GetLocalMetadata(ctx context.Context, key string) (string, error) {
	if key == s.key && s.failures > 0 {
		s.failures--
		return "", context.DeadlineExceeded
	}
	return s.createRecordingStore.GetLocalMetadata(ctx, key)
}

// TestEngineSyncStopsWhenTheFetchCursorCannotBeRead pins that a failed read
// of the fetch cursor never moves it. Whatever kind of sync it is, the sync
// fails before it fetches, pushes or writes either cursor, so the next full
// pull still fetches from the last full pull (on a store an older bd wrote,
// from its last_sync) and imports a remote change made after it.
func TestEngineSyncStopsWhenTheFetchCursorCannotBeRead(t *testing.T) {
	full := overlapLastSync.Format(time.RFC3339)
	for _, test := range []struct {
		name   string
		legacy bool // the store predates last_full_pull, so last_sync is the cursor
		opts   SyncOptions
	}{
		{name: "push_only", opts: SyncOptions{Push: true}},
		{name: "selective_pull", opts: SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}},
		{name: "state_open", opts: SyncOptions{Pull: true, State: "open"}},
		{name: "full_pull", opts: SyncOptions{Pull: true}},
		{name: "bidirectional", opts: SyncOptions{}},
		{name: "legacy_push_only", legacy: true, opts: SyncOptions{Push: true}},
		{name: "legacy_full_pull", legacy: true, opts: SyncOptions{Pull: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			// An unlinked local issue, which any push that ran would create.
			local := &types.Issue{ID: "bd-local", Title: "never pushed", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
			store := &failingCursorStore{createRecordingStore: &createRecordingStore{overlapStore: newOverlapStore(local)}, failures: 1}
			lastSync := overlapLastSync.Add(time.Hour).Format(time.RFC3339)
			store.key = "test.last_full_pull"
			if test.legacy {
				lastSync, store.key = full, "test.last_sync"
			} else {
				store.localMetadata["test.last_full_pull"] = full
			}
			store.localMetadata["test.last_sync"] = lastSync
			mock, since := newOverlapTracker(TrackerIssue{
				ID:         "ext-gap",
				Identifier: "EXT-GAP",
				Title:      "changed after the last full pull",
				Priority:   2,
				UpdatedAt:  overlapLastSync.Add(time.Minute),
			})
			engine := NewEngine(mock, store, "sync")

			result, err := engine.Sync(ctx, test.opts)
			if !errors.Is(err, context.DeadlineExceeded) || result == nil || result.Success {
				t.Fatalf("Sync = %+v, %v; want it to fail with the read error", result, err)
			}
			if *since != nil || len(store.created) != 0 || len(mock.created) != 0 {
				t.Fatalf("the failed sync fetched (Since %v) or created %d local and %d remote issue(s), want none", *since, len(store.created), len(mock.created))
			}
			gotFull, hasFull := store.localMetadata["test.last_full_pull"]
			if store.localMetadata["test.last_sync"] != lastSync || hasFull == test.legacy || (hasFull && gotFull != full) {
				t.Fatalf("after the failed sync last_sync = %q, last_full_pull = %q (set %v); want both unchanged", store.localMetadata["test.last_sync"], gotFull, hasFull)
			}

			result, err = engine.Sync(ctx, SyncOptions{Pull: true})
			if err != nil {
				t.Fatalf("full Sync: %v", err)
			}
			want := overlapLastSync.Add(-pullFetchOverlap)
			if *since == nil || !(*since).Equal(want) {
				t.Fatalf("FetchOptions.Since = %v, want %s (the last full pull minus 5m)", *since, want.Format(time.RFC3339))
			}
			if result.PullStats.Created != 1 || len(store.created) != 1 {
				t.Fatalf("PullStats = %+v (%d stored), want the remote change made after the last full pull created", result.PullStats, len(store.created))
			}
		})
	}
}

// failingCursorWriteStore fails the next failures writes of key, as a store
// that cannot write does, and accepts every other write.
type failingCursorWriteStore struct {
	*createRecordingStore
	key      string
	failures int
}

func (s *failingCursorWriteStore) SetLocalMetadata(ctx context.Context, key, value string) error {
	if key == s.key && s.failures > 0 {
		s.failures--
		return context.DeadlineExceeded
	}
	return s.createRecordingStore.SetLocalMetadata(ctx, key, value)
}

// TestEngineSyncStopsWhenTheFetchCursorCannotBeRecorded pins that a store
// that does not hold last_full_pull yet records it before the sync changes
// anything: "none" on a store that never synced, the last_sync of one an
// older bd wrote. When that write fails, the sync fails before it fetches,
// pushes or moves last_sync, so the next full pull still fetches the whole
// tracker, or from the old last_sync, and imports a remote change no pull has
// fetched.
func TestEngineSyncStopsWhenTheFetchCursorCannotBeRecorded(t *testing.T) {
	legacy := overlapLastSync.Format(time.RFC3339)
	for _, test := range []struct {
		name     string
		lastSync string // "" for a store that never synced
		opts     SyncOptions
	}{
		{name: "fresh_push_only", opts: SyncOptions{Push: true}},
		{name: "fresh_selective_pull", opts: SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}},
		{name: "fresh_state_open", opts: SyncOptions{Pull: true, State: "open"}},
		{name: "fresh_full_pull", opts: SyncOptions{Pull: true}},
		{name: "legacy_push_only", lastSync: legacy, opts: SyncOptions{Push: true}},
		{name: "legacy_selective_pull", lastSync: legacy, opts: SyncOptions{Pull: true, IssueIDs: []string{"EXT-GONE"}}},
		{name: "legacy_bidirectional", lastSync: legacy, opts: SyncOptions{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			// An unlinked local issue, which any push that ran would create.
			local := &types.Issue{ID: "bd-local", Title: "never pushed", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
			store := &failingCursorWriteStore{createRecordingStore: &createRecordingStore{overlapStore: newOverlapStore(local)}, key: "test.last_full_pull", failures: 1}
			delete(store.localMetadata, "test.last_sync")
			if test.lastSync != "" {
				store.localMetadata["test.last_sync"] = test.lastSync
			}
			mock, since := newOverlapTracker(TrackerIssue{
				ID:         "ext-gap",
				Identifier: "EXT-GAP",
				Title:      "changed after the last sync",
				Priority:   2,
				UpdatedAt:  overlapLastSync.Add(time.Minute),
			})
			fetches := 0
			fetch := mock.fetchIssues
			mock.fetchIssues = func(ctx context.Context, opts FetchOptions) ([]TrackerIssue, error) {
				fetches++
				return fetch(ctx, opts)
			}
			engine := NewEngine(mock, store, "sync")

			result, err := engine.Sync(ctx, test.opts)
			if !errors.Is(err, context.DeadlineExceeded) || result == nil || result.Success {
				t.Fatalf("Sync = %+v, %v; want it to fail with the write error", result, err)
			}
			if fetches+mock.fetchCalls != 0 || len(store.created) != 0 || len(mock.created) != 0 {
				t.Fatalf("the failed sync fetched %d time(s) or created %d local and %d remote issue(s), want none", fetches+mock.fetchCalls, len(store.created), len(mock.created))
			}
			gotFull, hasFull := store.localMetadata["test.last_full_pull"]
			if store.localMetadata["test.last_sync"] != test.lastSync || hasFull {
				t.Fatalf("after the failed sync last_sync = %q, last_full_pull = %q (set %v); want last_sync %q and no last_full_pull", store.localMetadata["test.last_sync"], gotFull, hasFull, test.lastSync)
			}

			result, err = engine.Sync(ctx, SyncOptions{Pull: true})
			if err != nil {
				t.Fatalf("full Sync: %v", err)
			}
			if test.lastSync == "" {
				if *since != nil {
					t.Fatalf("FetchOptions.Since = %s, want nil: no full pull has run yet", (*since).Format(time.RFC3339))
				}
			} else if want := overlapLastSync.Add(-pullFetchOverlap); *since == nil || !(*since).Equal(want) {
				t.Fatalf("FetchOptions.Since = %v, want %s (the old last_sync minus 5m)", *since, want.Format(time.RFC3339))
			}
			if result.PullStats.Created != 1 || len(store.created) != 1 {
				t.Fatalf("PullStats = %+v (%d stored), want the remote change no pull has fetched created", result.PullStats, len(store.created))
			}
		})
	}
}

// TestEngineFullPullKeepsItsCursorWhenItsStampCannotBeWritten pins the safe
// direction: a full pull that cannot write its new stamp keeps the cursor it
// started from, which only makes the next pull fetch more, so it warns and
// succeeds.
func TestEngineFullPullKeepsItsCursorWhenItsStampCannotBeWritten(t *testing.T) {
	ctx := context.Background()
	full := overlapLastSync.Format(time.RFC3339)
	store := &failingCursorWriteStore{createRecordingStore: &createRecordingStore{overlapStore: newOverlapStore(nil)}, key: "test.last_full_pull", failures: 1}
	store.localMetadata["test.last_full_pull"] = full
	store.localMetadata["test.last_sync"] = overlapLastSync.Add(time.Hour).Format(time.RFC3339)
	mock, since := newOverlapTracker()
	engine := NewEngine(mock, store, "sync")

	result, err := engine.Sync(ctx, SyncOptions{Pull: true})
	if err != nil || !result.Success || !strings.Contains(strings.Join(result.Warnings, "\n"), "Failed to update last_full_pull") {
		t.Fatalf("Sync = %+v, %v; want success with a last_full_pull warning", result, err)
	}
	if got := store.localMetadata["test.last_full_pull"]; got != full {
		t.Fatalf("last_full_pull = %q after the failed write, want it kept at %q", got, full)
	}
	if _, err := engine.Sync(ctx, SyncOptions{Pull: true}); err != nil {
		t.Fatalf("second full Sync: %v", err)
	}
	if want := overlapLastSync.Add(-pullFetchOverlap); *since == nil || !(*since).Equal(want) {
		t.Fatalf("FetchOptions.Since = %v, want %s (the kept cursor minus 5m)", *since, want.Format(time.RFC3339))
	}
}
