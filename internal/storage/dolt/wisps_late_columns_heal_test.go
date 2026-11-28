package dolt

import (
	"context"
	"fmt"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// TestDoltNew_WispsLateColumnsSelfHealAtLatestCursor_RealDolt is the
// regression test for gastownhall/beads#8392. The #6080 repair from #8389
// (ensureWispsLateColumns) adds wisps.no_history and wisps.started_at only
// while migration 0053 is pending. wisps is clone-local, so a follower clone
// can pull a main cursor that another clone already advanced past 0053 while
// its own wisps table still lacks those columns. Nothing pending then reaches
// the repair, and every wisp write or read that names either column fails
// with Error 1054. The test builds that end state directly: both cursors at
// latest, both columns dropped from wisps. It then asserts that a reopen
// restores them and that a wisp round trip over both columns works.
func TestDoltNew_WispsLateColumnsSelfHealAtLatestCursor_RealDolt(t *testing.T) {
	skipIfNoDolt(t)

	ctx, cancel := testContext(t)
	defer cancel()

	tmpDir := t.TempDir()
	dbName := uniqueTestDBName(t)

	cfg := &Config{
		Path:            tmpDir,
		Database:        dbName,
		CreateIfMissing: true,
		MaxOpenConns:    1,
	}

	store, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New (create): %v", err)
	}
	defer func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), testTimeout)
		defer dropCancel()
		_, _ = store.db.ExecContext(dropCtx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbName))
		store.Close()
	}()
	if err := store.SetConfig(ctx, "issue_prefix", "w8392"); err != nil {
		t.Fatalf("SetConfig issue_prefix: %v", err)
	}

	count := func(stage, query string) int {
		t.Helper()
		// wisps is dolt-ignored: close any read view predating the ALTER.
		_, _ = store.db.ExecContext(ctx, "COMMIT")
		var n int
		if err := store.db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		return n
	}
	lateColumns := func(stage string) int {
		return count(stage, `SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
			WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps'
			AND COLUMN_NAME IN ('no_history', 'started_at')`)
	}
	cursor := func(stage, table string) int {
		return count(stage, "SELECT COALESCE(MAX(version), 0) FROM "+table)
	}

	if got := lateColumns("fresh workspace"); got != 2 {
		t.Fatalf("fresh workspace: wisps has %d of no_history/started_at, want 2", got)
	}
	mainBefore := cursor("main cursor", "schema_migrations")
	ignoredBefore := cursor("ignored cursor", "ignored_schema_migrations")

	// The #8392 shape: a wisps table without either late column while both
	// cursors sit at latest, so migration 0053 and its repair are not pending.
	for _, stmt := range []string{
		"ALTER TABLE wisps DROP COLUMN started_at",
		"ALTER TABLE wisps DROP COLUMN no_history",
	} {
		if _, err := store.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if got := lateColumns("after break"); got != 0 {
		t.Fatalf("test setup left %d late wisps columns, want 0", got)
	}
	store.Close()

	store, err = New(ctx, cfg)
	if err != nil {
		t.Fatalf("New (reopen): %v", err)
	}
	if got := lateColumns("after reopen"); got != 2 {
		t.Fatalf("after reopen wisps has %d of no_history/started_at, want 2: a clone past migration 0053 without them stays broken (#8392)", got)
	}
	if got := cursor("main cursor after reopen", "schema_migrations"); got != mainBefore {
		t.Errorf("main cursor after reopen = %d, want unchanged %d", got, mainBefore)
	}
	if got := cursor("ignored cursor after reopen", "ignored_schema_migrations"); got != ignoredBefore {
		t.Errorf("ignored cursor after reopen = %d, want unchanged %d", got, ignoredBefore)
	}

	// A wisp round trip over both columns: create writes no_history, the
	// in_progress update stamps started_at, and the read selects both.
	wisp := &types.Issue{ID: "w8392-wisp", Title: "wisp 8392", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, Ephemeral: true}
	if err := store.CreateIssue(ctx, wisp, "tester"); err != nil {
		t.Fatalf("CreateIssue (wisp) after heal: %v", err)
	}
	if err := store.UpdateIssue(ctx, wisp.ID, map[string]interface{}{"status": string(types.StatusInProgress)}, "tester"); err != nil {
		t.Fatalf("UpdateIssue (wisp in_progress) after heal: %v", err)
	}
	got, err := store.GetIssue(ctx, wisp.ID)
	if err != nil {
		t.Fatalf("GetIssue (wisp) after heal: %v", err)
	}
	if got.StartedAt == nil {
		t.Errorf("wisp %s started_at = nil after the in_progress update, want a stamp", wisp.ID)
	}

	// Idempotence: another open with both columns present must not error or
	// change them.
	store.Close()
	store, err = New(ctx, cfg)
	if err != nil {
		t.Fatalf("New (third open, idempotence): %v", err)
	}
	if got := lateColumns("after third open"); got != 2 {
		t.Fatalf("after third open wisps has %d of no_history/started_at, want 2", got)
	}
}
