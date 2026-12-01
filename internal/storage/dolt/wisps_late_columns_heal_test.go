package dolt

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/types"
)

// TestDoltNew_WispsLateColumnsSelfHealAtLatestCursor_RealDolt is the
// regression test for gastownhall/beads#8392. wisps is dolt-ignored, so its
// shape is local to each clone, and the only code that adds wisps.no_history
// and wisps.started_at to an existing table is the pre-0053 repair. A clone
// whose schema_migrations cursor is already past 0053 (it pulled one) never
// runs that repair, so it keeps an older wisps shape and every wisp insert or
// claim fails with Error 1054 "Unknown column 'started_at' in 'wisps'". The
// fix heals the columns at the next write-intent open.
//
// The pull is modeled by dropping the columns with both cursors at latest,
// not replayed. Each case seeds an ephemeral row first, so the heal is also
// shown to keep the surviving column's values and give the re-added one its
// default.
func TestDoltNew_WispsLateColumnsSelfHealAtLatestCursor_RealDolt(t *testing.T) {
	skipIfNoDolt(t)

	cases := []struct {
		name string
		drop []string
	}{
		{name: "both", drop: []string{"no_history", "started_at"}},
		// One column missing, the other holding a non-default value: only
		// the missing one is added and the survivor keeps its value.
		{name: "started_at_only", drop: []string{"started_at"}},
		{name: "no_history_only", drop: []string{"no_history"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runWispsLateColumnsSelfHeal(t, tc.drop)
		})
	}
}

func runWispsLateColumnsSelfHeal(t *testing.T, drop []string) {
	t.Helper()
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
	if err := store.SetConfig(ctx, "issue_prefix", "test"); err != nil {
		t.Fatalf("set issue_prefix: %v", err)
	}

	// Both cursors at latest: the state a clone that pulled past 0053 is in.
	var mainVersion, ignoredVersion int
	if err := store.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&mainVersion); err != nil {
		t.Fatalf("read main cursor: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations").Scan(&ignoredVersion); err != nil {
		t.Fatalf("read ignored cursor: %v", err)
	}
	if mainVersion != schema.LatestVersion() || ignoredVersion != schema.LatestIgnoredVersion() {
		t.Fatalf("cursors = main %d, ignored %d; want latest %d, %d",
			mainVersion, ignoredVersion, schema.LatestVersion(), schema.LatestIgnoredVersion())
	}

	// The fresh shape is the reference the healed columns must match: the
	// 0023/0027 definitions, captured before the drift is modeled.
	freshShape := map[string]string{}
	for _, col := range []string{"no_history", "started_at"} {
		freshShape[col] = wispsColumnShape8392(t, ctx, store.db, col)
	}

	// Seed one ephemeral row carrying non-default values in both late
	// columns, so whichever column survives the drift is checked for value
	// preservation.
	const seededID = "wisp-8392-seed"
	seededStart := time.Date(2026, time.April, 8, 8, 30, 0, 0, time.UTC)
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO wisps (id, title, description, status, priority, issue_type, ephemeral, no_history, started_at)
		 VALUES (?, 'seeded 8392', '', 'in_progress', 2, 'task', 1, 1, ?)`,
		seededID, seededStart); err != nil {
		t.Fatalf("seed wisp: %v", err)
	}

	for _, col := range drop {
		if _, err := store.db.ExecContext(ctx, "ALTER TABLE wisps DROP COLUMN "+col); err != nil {
			t.Fatalf("model drift: drop wisps.%s: %v", col, err)
		}
	}
	store.Close()

	store, err = New(ctx, cfg)
	if err != nil {
		t.Fatalf("New (reopen at latest cursors): %v", err)
	}

	// The first statement on the reopened store, with no COMMIT to refresh
	// the pooled session: it must already see the healed shape.
	var noHistory sql.NullInt64
	var startedAt sql.NullTime
	if err := store.db.QueryRowContext(ctx,
		"SELECT no_history, started_at FROM wisps WHERE id = ?", seededID).Scan(&noHistory, &startedAt); err != nil {
		t.Fatalf("read wisps late columns after reopen (#8392): %v", err)
	}
	for _, col := range []string{"no_history", "started_at"} {
		if got, want := wispsColumnShape8392(t, ctx, store.db, col), freshShape[col]; got != want {
			t.Errorf("wisps.%s shape after heal = %q, want the fresh-store %q", col, got, want)
		}
	}
	dropped := map[string]bool{}
	for _, col := range drop {
		dropped[col] = true
	}
	if dropped["no_history"] {
		if !noHistory.Valid || noHistory.Int64 != 0 {
			t.Errorf("re-added wisps.no_history on the seeded row = %v, want its default 0", noHistory)
		}
	} else if !noHistory.Valid || noHistory.Int64 != 1 {
		t.Errorf("kept wisps.no_history on the seeded row = %v, want the seeded 1", noHistory)
	}
	if dropped["started_at"] {
		if startedAt.Valid {
			t.Errorf("re-added wisps.started_at on the seeded row = %v, want NULL", startedAt.Time)
		}
	} else if !startedAt.Valid || !startedAt.Time.Equal(seededStart) {
		t.Errorf("kept wisps.started_at on the seeded row = %v, want the seeded %v", startedAt, seededStart)
	}

	// The writes #8392 reported failing: create a wisp, claim it (the move to
	// in_progress writes started_at), and read it back.
	wisp := &types.Issue{
		Title:     "wisp after #8392 heal",
		Status:    types.StatusOpen,
		Priority:  2,
		IssueType: types.TypeTask,
		Ephemeral: true,
	}
	if err := store.CreateIssue(ctx, wisp, "tester"); err != nil {
		t.Fatalf("CreateIssue (ephemeral) after heal: %v", err)
	}
	if err := store.UpdateIssue(ctx, wisp.ID, map[string]interface{}{"status": types.StatusInProgress}, "tester"); err != nil {
		t.Fatalf("UpdateIssue to in_progress after heal: %v", err)
	}
	got, err := store.GetIssue(ctx, wisp.ID)
	if err != nil {
		t.Fatalf("GetIssue after heal: %v", err)
	}
	if got.Status != types.StatusInProgress {
		t.Errorf("wisp status = %q, want %q", got.Status, types.StatusInProgress)
	}
	if got.StartedAt == nil {
		t.Error("wisp StartedAt = nil after the move to in_progress, want it set")
	}

	// A third open finds nothing to heal.
	store.Close()
	store, err = New(ctx, cfg)
	if err != nil {
		t.Fatalf("New (third open): %v", err)
	}
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin conn: %v", err)
	}
	applied, err := schema.MigrateUp(ctx, conn)
	_ = conn.Close()
	if err != nil {
		t.Fatalf("MigrateUp after heal: %v", err)
	}
	if applied != 0 {
		t.Errorf("MigrateUp after heal applied = %d, want 0", applied)
	}
}

// wispsColumnShape8392 reads one wisps column's type, nullability and
// default from the current database.
func wispsColumnShape8392(t *testing.T, ctx context.Context, db *sql.DB, col string) string {
	t.Helper()
	var colType, nullable, def string
	if err := db.QueryRowContext(ctx, `
		SELECT COLUMN_TYPE, IS_NULLABLE, COALESCE(COLUMN_DEFAULT, '<NULL>')
		FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND COLUMN_NAME = ?
	`, col).Scan(&colType, &nullable, &def); err != nil {
		t.Fatalf("read wisps.%s shape: %v", col, err)
	}
	return fmt.Sprintf("type=%s nullable=%s default=%s", colType, nullable, def)
}
