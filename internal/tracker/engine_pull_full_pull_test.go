package tracker

// Regression tests for #8699: only an unfiltered bulk pull may move the
// incremental fetch cursor (<tracker>.last_full_pull). A selective pull, a
// --state open|closed pull or a push-only sync still moves last_sync, which
// the conflict guard and DetectConflicts keep using, but must not move the
// point the next bulk pull fetches from.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// fullPullStore is a missingHistoryStore that answers the issue prefix the
// selective pull path reads, and whose transactions stamp updated_at on the
// issue they write, as the real store does.
type fullPullStore struct {
	*missingHistoryStore
}

// newFullPullStore returns a store holding issues, with every issue's
// current ref recorded as its ref at last_sync (none is a pre-linked stub)
// and both cursors set to cursor.
func newFullPullStore(cursor time.Time, issues ...*types.Issue) *fullPullStore {
	s := &fullPullStore{missingHistoryStore: newMissingHistoryStore(issues...)}
	for _, issue := range issues {
		if issue.ExternalRef != nil {
			s.previousRefs[issue.ID] = *issue.ExternalRef
		}
	}
	s.localMetadata["test.last_sync"] = cursor.Format(time.RFC3339)
	s.localMetadata["test.last_full_pull"] = cursor.Format(time.RFC3339)
	return s
}

func (s *fullPullStore) GetConfig(_ context.Context, key string) (string, error) {
	if key == "issue_prefix" {
		return "bd", nil
	}
	return "", nil
}

func (s *fullPullStore) RunInTransaction(_ context.Context, _ string, fn func(storage.Transaction) error) error {
	return fn(&fullPullTx{missingHistoryTx: &missingHistoryTx{store: s.missingHistoryStore}})
}

func (s *fullPullStore) RunInIssueLifecycleTransaction(_ context.Context, _ string, fn func(storage.IssueLifecycleTransaction) error) error {
	return fn(&fullPullTx{missingHistoryTx: &missingHistoryTx{store: s.missingHistoryStore}})
}

// fullPullTx stamps updated_at with the wall clock on every issue update.
type fullPullTx struct {
	*missingHistoryTx
}

func (t *fullPullTx) UpdateIssue(ctx context.Context, id string, updates map[string]interface{}, actor string) error {
	if err := t.missingHistoryTx.UpdateIssue(ctx, id, updates, actor); err != nil {
		return err
	}
	t.on(id).issue.UpdatedAt = time.Now().UTC()
	return nil
}

// fullPullFixture is the #8699 setup: bd-1 and bd-2 linked to EXT-1 and
// EXT-2, both cursors at t0, EXT-1 renamed remotely an hour ago (after t0)
// and EXT-2 holding what bd-2 holds.
type fullPullFixture struct {
	t0    time.Time
	bd1   *types.Issue
	bd2   *types.Issue
	store *fullPullStore
	mock  *mockTracker
	since **time.Time
}

func newFullPullFixture() *fullPullFixture {
	now := time.Now().UTC()
	t0 := now.Add(-2 * time.Hour).Truncate(time.Second)
	bd1 := linkedIssue("bd-1", "EXT-1", "old title", t0.Add(-24*time.Hour), t0.Add(-time.Minute))
	bd2 := linkedIssue("bd-2", "EXT-2", "second", t0.Add(-24*time.Hour), t0.Add(-time.Hour))
	mock, since := newOverlapTracker(
		TrackerIssue{
			ID: "EXT-1", Identifier: "EXT-1",
			Title: "renamed remotely", Description: bd1.Description,
			UpdatedAt: now.Add(-time.Hour),
		},
		TrackerIssue{
			ID: "EXT-2", Identifier: "EXT-2",
			Title: bd2.Title, Description: bd2.Description,
			UpdatedAt: t0.Add(-time.Hour),
		},
	)
	return &fullPullFixture{
		t0:    t0,
		bd1:   bd1,
		bd2:   bd2,
		store: newFullPullStore(t0, bd1, bd2),
		mock:  mock,
		since: since,
	}
}

func (f *fullPullFixture) cursors() (lastSync, lastFullPull string) {
	return f.store.localMetadata["test.last_sync"], f.store.localMetadata["test.last_full_pull"]
}

// TestEngineSyncMovesLastFullPullOnlyOnFullPull pins AC-2 of #8699: every
// completed non-dry-run sync moves last_sync, only an unfiltered bulk pull
// moves last_full_pull, and a sync that fails or is a dry run moves neither.
func TestEngineSyncMovesLastFullPullOnlyOnFullPull(t *testing.T) {
	errStateCache := errors.New("state cache unavailable")
	for _, test := range []struct {
		name      string
		opts      SyncOptions
		fetchErr  bool
		pushErr   bool
		wantFull  bool // last_full_pull moves with last_sync
		wantMoved bool // last_sync moves
	}{
		{name: "selective_pull", opts: SyncOptions{Pull: true, IssueIDs: []string{"bd-2"}}, wantMoved: true},
		{name: "state_open_pull", opts: SyncOptions{Pull: true, State: "open"}, wantMoved: true},
		{name: "state_closed_pull", opts: SyncOptions{Pull: true, State: "closed"}, wantMoved: true},
		{name: "push_only", opts: SyncOptions{Push: true}, wantMoved: true},
		{name: "selective_bidirectional", opts: SyncOptions{Pull: true, Push: true, IssueIDs: []string{"bd-2"}}, wantMoved: true},
		{name: "full_pull", opts: SyncOptions{Pull: true}, wantFull: true, wantMoved: true},
		{name: "state_all_pull", opts: SyncOptions{Pull: true, State: "all"}, wantFull: true, wantMoved: true},
		{name: "bidirectional_default", opts: SyncOptions{}, wantFull: true, wantMoved: true},
		{name: "dry_run_full_pull", opts: SyncOptions{Pull: true, DryRun: true}},
		{name: "failed_pull", opts: SyncOptions{Pull: true}, fetchErr: true},
		{name: "full_pull_failed_push", opts: SyncOptions{Pull: true, Push: true}, pushErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFullPullFixture()
			if test.fetchErr {
				f.mock.fetchErr = errors.New("tracker unavailable")
			}
			engine := NewEngine(f.mock, f.store, "sync")
			if test.pushErr {
				// An error doPush itself returns, after a successful pull.
				engine.PushHooks = &PushHooks{BuildStateCache: func(context.Context) (interface{}, error) {
					return nil, errStateCache
				}}
			}

			result, err := engine.Sync(context.Background(), test.opts)
			if test.fetchErr || test.pushErr {
				if err == nil {
					t.Fatalf("Sync succeeded, want an error")
				}
			} else if err != nil {
				t.Fatalf("Sync: %v", err)
			}

			t0 := f.t0.Format(time.RFC3339)
			lastSync, lastFullPull := f.cursors()
			wantSync, wantFull := t0, t0
			if test.wantMoved {
				if result == nil || result.LastSync == "" {
					t.Fatalf("result.LastSync is empty, want the stamped cursor")
				}
				wantSync = result.LastSync
				if test.wantFull {
					wantFull = result.LastSync
				}
			}
			if lastSync != wantSync || lastFullPull != wantFull {
				t.Fatalf("last_sync/last_full_pull = %q/%q, want %q/%q", lastSync, lastFullPull, wantSync, wantFull)
			}
		})
	}
}

// TestEnginePullFetchesSinceLastFullPull pins #8699: a full pull fetches
// from the last full pull, not from the last sync of any kind, and the rows
// the wider window returns keep the overlap rules for local edits.
func TestEnginePullFetchesSinceLastFullPull(t *testing.T) {
	ctx := context.Background()
	selectiveBD2 := SyncOptions{Pull: true, IssueIDs: []string{"bd-2"}}

	// AC-1: EXT-1 was renamed after the last full pull and well before a
	// selective pull of bd-2; the next full pull still fetches and applies it.
	t.Run("renamed_after_last_full_pull", func(t *testing.T) {
		f := newFullPullFixture()
		engine := NewEngine(f.mock, f.store, "sync")

		if _, err := engine.Sync(ctx, selectiveBD2); err != nil {
			t.Fatalf("selective pull: %v", err)
		}
		if _, lastFullPull := f.cursors(); lastFullPull != f.t0.Format(time.RFC3339) {
			t.Fatalf("last_full_pull after a selective pull = %q, want %s", lastFullPull, f.t0.Format(time.RFC3339))
		}

		result, err := engine.Sync(ctx, SyncOptions{Pull: true})
		if err != nil {
			t.Fatalf("full pull: %v", err)
		}
		want := f.t0.Add(-pullFetchOverlap)
		if *f.since == nil || !(*f.since).Equal(want) {
			t.Fatalf("FetchOptions.Since = %v, want %s (last full pull minus overlap)", *f.since, want.Format(time.RFC3339))
		}
		if f.bd1.Title != "renamed remotely" {
			t.Fatalf("local title = %q, want %q", f.bd1.Title, "renamed remotely")
		}
		if lastSync, lastFullPull := f.cursors(); lastSync != result.LastSync || lastFullPull != result.LastSync {
			t.Fatalf("last_sync/last_full_pull = %q/%q, want both %q", lastSync, lastFullPull, result.LastSync)
		}
	})

	// AC-4: bd-1 was edited locally after EXT-1's last change; a selective
	// pull then moved last_sync past that edit. The bidirectional sync's
	// wider fetch returns the older EXT-1, which must not replace the edit,
	// and the push sends the edit.
	t.Run("older_remote_keeps_unpushed_local_edit", func(t *testing.T) {
		f := newFullPullFixture()
		f.bd1.Title = "edited locally"
		f.bd1.UpdatedAt = time.Now().UTC().Add(-30 * time.Minute)
		engine := NewEngine(f.mock, f.store, "sync")
		engine.PushHooks = overlapTitleHooks

		if _, err := engine.Sync(ctx, selectiveBD2); err != nil {
			t.Fatalf("selective pull: %v", err)
		}
		if _, err := engine.Sync(ctx, SyncOptions{Pull: true, Push: true}); err != nil {
			t.Fatalf("bidirectional sync: %v", err)
		}
		want := f.t0.Add(-pullFetchOverlap)
		if *f.since == nil || !(*f.since).Equal(want) {
			t.Fatalf("FetchOptions.Since = %v, want %s (last full pull minus overlap)", *f.since, want.Format(time.RFC3339))
		}
		if f.bd1.Title != "edited locally" || f.store.updates["bd-1"] != 0 {
			t.Fatalf("local title = %q after %d pull write(s), want %q and none", f.bd1.Title, f.store.updates["bd-1"], "edited locally")
		}
		pushed := ""
		if issue := f.mock.updated["EXT-1"]; issue != nil {
			pushed = issue.Title
		}
		if pushed != "edited locally" {
			t.Fatalf("title pushed to EXT-1 = %q, want %q", pushed, "edited locally")
		}
	})

	// AC-5: a selective pull wrote bd-2 (no user edit since), so bd-2's
	// updated_at lies between last_full_pull and the stamped last_sync. A
	// remote change after that pull must still reach bd-2 on the next full
	// pull: the conflict guard stays on last_sync and does not read the
	// engine's own write as a local edit.
	t.Run("engine_written_row_takes_later_remote_change", func(t *testing.T) {
		f := newFullPullFixture()
		f.mock.issues[1].Title = "second, retitled remotely"
		f.mock.issues[1].UpdatedAt = time.Now().UTC().Add(-90 * time.Minute)
		engine := NewEngine(f.mock, f.store, "sync")

		selective, err := engine.Sync(ctx, selectiveBD2)
		if err != nil {
			t.Fatalf("selective pull: %v", err)
		}
		stamped, err := parseSyncTime(selective.LastSync)
		if err != nil {
			t.Fatalf("parse last_sync %q: %v", selective.LastSync, err)
		}
		if f.bd2.Title != "second, retitled remotely" || !f.bd2.UpdatedAt.After(f.t0) || f.bd2.UpdatedAt.After(stamped) {
			t.Fatalf("after the selective pull bd-2 = %q updated %s, want the remote title written between %s and %s",
				f.bd2.Title, f.bd2.UpdatedAt.Format(time.RFC3339Nano), f.t0.Format(time.RFC3339), selective.LastSync)
		}

		f.mock.issues[1].Title = "renamed after selective pull"
		f.mock.issues[1].UpdatedAt = stamped.Add(time.Second)

		if _, err := engine.Sync(ctx, SyncOptions{Pull: true}); err != nil {
			t.Fatalf("full pull: %v", err)
		}
		if f.bd2.Title != "renamed after selective pull" {
			t.Fatalf("local title = %q, want %q", f.bd2.Title, "renamed after selective pull")
		}
	})
}

// TestEnginePullFetchCursorFallsBackToLastSync pins AC-3 of #8699: when
// last_full_pull is missing, unparseable, or not before last_sync, a full
// pull fetches from last_sync minus the overlap, as before last_full_pull
// existed.
func TestEnginePullFetchCursorFallsBackToLastSync(t *testing.T) {
	for _, test := range []struct {
		name         string
		lastFullPull func(lastSync time.Time) (string, bool) // value, present
	}{
		{name: "missing", lastFullPull: func(time.Time) (string, bool) { return "", false }},
		{name: "garbage", lastFullPull: func(time.Time) (string, bool) { return "garbage", true }},
		{name: "later_than_last_sync", lastFullPull: func(l time.Time) (string, bool) {
			return l.Add(time.Hour).Format(time.RFC3339), true
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFullPullFixture()
			lastSync := f.t0
			delete(f.store.localMetadata, "test.last_full_pull")
			if value, ok := test.lastFullPull(lastSync); ok {
				f.store.localMetadata["test.last_full_pull"] = value
			}

			result, err := NewEngine(f.mock, f.store, "sync").Sync(context.Background(), SyncOptions{Pull: true})
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			want := lastSync.Add(-pullFetchOverlap)
			if *f.since == nil || !(*f.since).Equal(want) {
				t.Fatalf("FetchOptions.Since = %v, want %s (last_sync minus overlap)", *f.since, want.Format(time.RFC3339))
			}
			if result.PullStats.SyncedSince != lastSync.Format(time.RFC3339) {
				t.Fatalf("PullStats.SyncedSince = %q, want %q", result.PullStats.SyncedSince, lastSync.Format(time.RFC3339))
			}
			if gotSync, gotFull := f.cursors(); gotSync != result.LastSync || gotFull != result.LastSync {
				t.Fatalf("last_sync/last_full_pull after the full pull = %q/%q, want both %q", gotSync, gotFull, result.LastSync)
			}
		})
	}
}
