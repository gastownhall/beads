package tracker

// Tests for the <tracker>.last_full_pull fetch cursor (#8699): only a full
// pull moves the cursor an incremental pull fetches from, so a selective
// (IssueIDs), state-filtered or push-only sync cannot advance the fetch
// window past remote changes it never fetched.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// fullPullStore routes each write to the issue it names and counts it via
// missingHistoryStore, and answers the issue_prefix config the selective
// pull path reads.
type fullPullStore struct {
	*missingHistoryStore
}

func (s *fullPullStore) GetConfig(_ context.Context, _ string) (string, error) {
	return "bd", nil
}

// fullPullFixture is a store whose two linked issues (bd-1/EXT-1,
// bd-2/EXT-2) were last written before a full pull at t0, plus a tracker
// serving remotes that honours and records FetchOptions.Since. Both stored
// cursors start at t0, two hours ago.
type fullPullFixture struct {
	store *fullPullStore
	mock  *mockTracker
	since **time.Time
	t0    time.Time
	bd1   *types.Issue
	bd2   *types.Issue
}

func newFullPullFixture(remotes ...TrackerIssue) *fullPullFixture {
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-2 * time.Hour)
	bd1 := linkedIssue("bd-1", "EXT-1", "old title", t0.Add(-time.Hour), t0.Add(-time.Minute))
	bd2 := linkedIssue("bd-2", "EXT-2", "old title 2", t0.Add(-2*time.Hour), t0.Add(-time.Hour))
	store := &fullPullStore{missingHistoryStore: newMissingHistoryStore(bd1, bd2)}
	store.previousRefs["bd-1"] = *bd1.ExternalRef
	store.previousRefs["bd-2"] = *bd2.ExternalRef
	store.localMetadata["test.last_sync"] = t0.Format(time.RFC3339)
	store.localMetadata["test.last_full_pull"] = t0.Format(time.RFC3339)
	mock, since := newOverlapTracker(remotes...)
	return &fullPullFixture{store: store, mock: mock, since: since, t0: t0, bd1: bd1, bd2: bd2}
}

// unchangedRemote returns EXT-2 as bd-2 last pulled it.
func unchangedRemote(updated time.Time) TrackerIssue {
	return TrackerIssue{
		ID:          "ext-2",
		Identifier:  "EXT-2",
		Title:       "old title 2",
		Description: "old title 2 body",
		UpdatedAt:   updated,
	}
}

// TestEnginePullFetchesSinceLastFullPull is the #8699 repro: a remote row
// renamed after the last full pull is still fetched and applied once a
// selective pull has moved last_sync past it.
func TestEnginePullFetchesSinceLastFullPull(t *testing.T) {
	ctx := context.Background()

	t.Run("renamed_after_last_full_pull", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		t0 := now.Add(-2 * time.Hour)
		renamed := TrackerIssue{
			ID:          "ext-1",
			Identifier:  "EXT-1",
			Title:       "renamed remotely",
			Description: "renamed remotely body",
			UpdatedAt:   now.Add(-time.Hour),
		}
		fx := newFullPullFixture(renamed, unchangedRemote(t0.Add(-time.Hour)))
		engine := NewEngine(fx.mock, fx.store, "sync")

		// A selective pull of another bead must not move the fetch cursor.
		if _, err := engine.Sync(ctx, SyncOptions{Pull: true, IssueIDs: []string{"bd-2"}}); err != nil {
			t.Fatalf("selective pull: %v", err)
		}
		if got := fx.store.localMetadata["test.last_full_pull"]; got != t0.Format(time.RFC3339) {
			t.Fatalf("last_full_pull after selective pull = %q, want the seeded %s", got, t0.Format(time.RFC3339))
		}

		result, err := engine.Sync(ctx, SyncOptions{Pull: true})
		if err != nil {
			t.Fatalf("full pull: %v", err)
		}
		wantSince := t0.Add(-pullFetchOverlap)
		if *fx.since == nil || !(*fx.since).Equal(wantSince) {
			t.Fatalf("full pull fetched Since = %v, want %s (last full pull minus overlap)", *fx.since, wantSince.Format(time.RFC3339))
		}
		if fx.bd1.Title != "renamed remotely" {
			t.Fatalf("local title = %q, want %q", fx.bd1.Title, "renamed remotely")
		}
		if got, last := fx.store.localMetadata["test.last_full_pull"], fx.store.localMetadata["test.last_sync"]; got != result.LastSync || last != result.LastSync {
			t.Fatalf("after full pull last_full_pull/last_sync = %q/%q, want both %q", got, last, result.LastSync)
		}
	})

	t.Run("older_remote_keeps_unpushed_local_edit", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		t0 := now.Add(-2 * time.Hour)
		renamed := TrackerIssue{
			ID:          "ext-1",
			Identifier:  "EXT-1",
			Title:       "renamed remotely",
			Description: "renamed remotely body",
			UpdatedAt:   now.Add(-time.Hour),
		}
		fx := newFullPullFixture(renamed, unchangedRemote(t0.Add(-time.Hour)))
		engine := NewEngine(fx.mock, fx.store, "sync")

		// A local edit newer than the remote's last change, older than the
		// selective pull that follows it.
		fx.bd1.Title = "edited locally"
		fx.bd1.UpdatedAt = now.Add(-30 * time.Minute)

		if _, err := engine.Sync(ctx, SyncOptions{Pull: true, IssueIDs: []string{"bd-2"}}); err != nil {
			t.Fatalf("selective pull: %v", err)
		}
		if _, err := engine.Sync(ctx, SyncOptions{Pull: true, Push: true}); err != nil {
			t.Fatalf("bidirectional sync: %v", err)
		}
		if fx.bd1.Title != "edited locally" {
			t.Fatalf("local title = %q, want the unpushed edit %q kept", fx.bd1.Title, "edited locally")
		}
		if fx.store.updates["bd-1"] != 0 {
			t.Fatalf("pull wrote bd-1 %d time(s), want 0", fx.store.updates["bd-1"])
		}
		if pushed := fx.mock.updated["EXT-1"]; pushed == nil || pushed.Title != "edited locally" {
			t.Fatalf("push of EXT-1 = %+v, want the local edit sent", pushed)
		}
	})

	t.Run("engine_written_row_takes_later_remote_change", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Second)
		t0 := now.Add(-2 * time.Hour)
		ext2 := TrackerIssue{
			ID:          "ext-2",
			Identifier:  "EXT-2",
			Title:       "remote edit",
			Description: "remote edit body",
			UpdatedAt:   now.Add(-10 * time.Minute),
		}
		unchanged := TrackerIssue{
			ID:          "ext-1",
			Identifier:  "EXT-1",
			Title:       "old title",
			Description: "old title body",
			UpdatedAt:   t0.Add(-time.Hour),
		}
		fx := newFullPullFixture(unchanged, ext2)
		engine := NewEngine(fx.mock, fx.store, "sync")

		// The selective pull writes bd-2 from the changed remote; the
		// engine's own write lands at or before the stamped last_sync (the
		// +1s stamp rounding), which the pure test transaction does not
		// model, so stamp it here.
		if _, err := engine.Sync(ctx, SyncOptions{Pull: true, IssueIDs: []string{"bd-2"}}); err != nil {
			t.Fatalf("selective pull: %v", err)
		}
		if fx.bd2.Title != "remote edit" {
			t.Fatalf("bd-2 title after selective pull = %q, want %q", fx.bd2.Title, "remote edit")
		}
		stamped, err := parseSyncTime(fx.store.localMetadata["test.last_sync"])
		if err != nil {
			t.Fatalf("parse stamped last_sync %q: %v", fx.store.localMetadata["test.last_sync"], err)
		}
		fx.bd2.UpdatedAt = stamped.Add(-500 * time.Millisecond)

		// The remote changes again, after the selective pull stamped last_sync.
		fx.mock.issues = []TrackerIssue{unchanged, {
			ID:          "ext-2",
			Identifier:  "EXT-2",
			Title:       "renamed after selective pull",
			Description: "renamed after selective pull body",
			UpdatedAt:   stamped.Add(time.Minute),
		}}

		if _, err := engine.Sync(ctx, SyncOptions{Pull: true}); err != nil {
			t.Fatalf("full pull: %v", err)
		}
		if fx.bd2.Title != "renamed after selective pull" {
			t.Fatalf("bd-2 title = %q, want the later remote change applied", fx.bd2.Title)
		}
	})
}

// TestEngineSyncMovesLastFullPullOnlyOnFullPull pins which syncs move
// <tracker>.last_full_pull: only an unfiltered bulk pull (state "" or
// "all", no IssueIDs, including the bidirectional default) sets it, every
// other successful non-dry-run sync moves only last_sync, and a dry run, a
// failed pull or a push error leaves both keys where they were.
func TestEngineSyncMovesLastFullPullOnlyOnFullPull(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name        string
		opts        SyncOptions
		fullStays   bool // last_full_pull stays at the seeded T0
		lastStays   bool // last_sync stays at the seeded T0 too
		syncErr     bool
		fetchErr    bool
		pushHookErr bool
	}{
		{name: "selective pull", opts: SyncOptions{Pull: true, IssueIDs: []string{"bd-2"}}, fullStays: true},
		{name: "state filtered open", opts: SyncOptions{Pull: true, State: "open"}, fullStays: true},
		{name: "state filtered closed", opts: SyncOptions{Pull: true, State: "closed"}, fullStays: true},
		{name: "push only", opts: SyncOptions{Push: true}, fullStays: true},
		{name: "selective bidirectional", opts: SyncOptions{Pull: true, Push: true, IssueIDs: []string{"bd-2"}}, fullStays: true},
		{name: "full pull", opts: SyncOptions{Pull: true}},
		{name: "full pull state all", opts: SyncOptions{Pull: true, State: "all"}},
		{name: "bidirectional default", opts: SyncOptions{}},
		{name: "dry run", opts: SyncOptions{Pull: true, DryRun: true}, fullStays: true, lastStays: true},
		{name: "failed pull", opts: SyncOptions{Pull: true}, fullStays: true, lastStays: true, syncErr: true, fetchErr: true},
		{name: "push error after pull", opts: SyncOptions{Pull: true, Push: true}, fullStays: true, lastStays: true, syncErr: true, pushHookErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			t0 := now.Add(-2 * time.Hour)
			unchanged1 := TrackerIssue{
				ID:          "ext-1",
				Identifier:  "EXT-1",
				Title:       "old title",
				Description: "old title body",
				UpdatedAt:   t0.Add(-time.Minute),
			}
			fx := newFullPullFixture(unchanged1, unchangedRemote(t0.Add(-time.Hour)))
			if test.fetchErr {
				fx.mock.fetchErr = errors.New("fetch failed")
			}
			engine := NewEngine(fx.mock, fx.store, "sync")
			if test.pushHookErr {
				engine.PushHooks = &PushHooks{BuildStateCache: func(context.Context) (interface{}, error) {
					return nil, errors.New("state cache failed")
				}}
			}

			result, err := engine.Sync(ctx, test.opts)
			if test.syncErr && err == nil {
				t.Fatal("Sync succeeded, want an error")
			}
			if !test.syncErr && err != nil {
				t.Fatalf("Sync: %v", err)
			}

			seeded := t0.Format(time.RFC3339)
			wantFull, wantLast := result.LastSync, result.LastSync
			if test.fullStays {
				wantFull = seeded
			}
			if test.lastStays {
				wantLast = seeded
			}
			if got := fx.store.localMetadata["test.last_full_pull"]; got != wantFull {
				t.Fatalf("last_full_pull = %q, want %q", got, wantFull)
			}
			if got := fx.store.localMetadata["test.last_sync"]; got != wantLast {
				t.Fatalf("last_sync = %q, want %q", got, wantLast)
			}
		})
	}
}

// TestEnginePullFetchCursorFallsBackToLastSync pins the fallback: with no
// usable last_full_pull (missing, unparseable, or not before last_sync) a
// full pull fetches since last_sync exactly as before the cursor existed,
// and a missing key is backfilled by the full pull.
func TestEnginePullFetchCursorFallsBackToLastSync(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name         string
		lastFullPull func(l time.Time) string // nil means the key is absent
	}{
		{name: "missing"},
		{name: "unparseable", lastFullPull: func(time.Time) string { return "garbage" }},
		{name: "not before last_sync", lastFullPull: func(l time.Time) string { return l.Add(time.Hour).Format(time.RFC3339) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			l := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			fx := newFullPullFixture()
			fx.store.localMetadata["test.last_sync"] = l.Format(time.RFC3339)
			delete(fx.store.localMetadata, "test.last_full_pull")
			if test.lastFullPull != nil {
				fx.store.localMetadata["test.last_full_pull"] = test.lastFullPull(l)
			}

			result, err := NewEngine(fx.mock, fx.store, "sync").Sync(ctx, SyncOptions{Pull: true})
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			want := l.Add(-pullFetchOverlap)
			if *fx.since == nil || !(*fx.since).Equal(want) {
				t.Fatalf("full pull fetched Since = %v, want %s (last_sync minus overlap)", *fx.since, want.Format(time.RFC3339))
			}
			if test.lastFullPull == nil {
				if got := fx.store.localMetadata["test.last_full_pull"]; got != result.LastSync {
					t.Fatalf("last_full_pull after first full pull = %q, want the backfilled %q", got, result.LastSync)
				}
			}
		})
	}
}
