package dolt

import (
	"context"
	"fmt"
	"testing"
)

// TestDoltNew_WispsLateColumnsSelfHealAtLatest_RealDolt reproduces #8392:
// wisps is clone-local, so a clone whose cursors are already past 0053 can
// keep a wisps table without started_at/no_history. The 0053 pre-repair
// (ensureWispsLateColumns) never runs again, so the expected behaviour is that
// a reopen heals both columns. Both cursors stay at latest here.
func TestDoltNew_WispsLateColumnsSelfHealAtLatest_RealDolt(t *testing.T) {
	skipIfNoDolt(t)

	ctx, cancel := testContext(t)
	defer cancel()

	tmpDir := t.TempDir()
	dbName := uniqueTestDBName(t)
	cfg := &Config{
		Path:            tmpDir,
		CommitterName:   "test",
		CommitterEmail:  "test@example.com",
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

	present := func(stage string) int {
		t.Helper()
		_, _ = store.db.ExecContext(ctx, "COMMIT")
		var n int
		if err := store.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
			   WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps'
			     AND COLUMN_NAME IN ('started_at', 'no_history')`).Scan(&n); err != nil {
			t.Fatalf("%s: probe wisps late columns: %v", stage, err)
		}
		return n
	}

	if n := present("fresh"); n != 2 {
		t.Fatalf("fresh workspace: %d of 2 wisps late columns present", n)
	}
	for _, col := range []string{"started_at", "no_history"} {
		if _, err := store.db.ExecContext(ctx, "ALTER TABLE wisps DROP COLUMN "+col); err != nil {
			t.Fatalf("drop wisps.%s: %v", col, err)
		}
	}
	if n := present("after break"); n != 0 {
		t.Fatalf("setup: %d late columns still present", n)
	}
	store.Close()

	store, err = New(ctx, cfg)
	if err != nil {
		t.Fatalf("New (reopen): %v", err)
	}
	if n := present("after reopen"); n != 2 {
		t.Fatalf("after reopen at latest cursors: %d of 2 wisps late columns (started_at, no_history) restored; want 2 (#8392)", n)
	}
}
