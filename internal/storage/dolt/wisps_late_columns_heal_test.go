package dolt

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/types"
)

// TestDoltNew_WispsLateColumnsSelfHealAtLatestCursor_RealDolt pins #8392's
// open-time repair on a real server-mode store. wisps is dolt-ignored and
// therefore clone-local, so a clone whose schema_migrations cursor arrived at
// 0053 or later without executing that migration (a pull from an upgraded
// peer) can carry a wisps table without the late columns 0023/0027 add only
// when wisps exists when they run. The pre-0053 repair (ensureWispsLateColumns,
// the #6080 fix) is keyed to a pending 0053 and never runs again on such a
// clone, and every wisp insert names started_at/no_history, so the clone reads
// fine but every wisp write dies with Error 1054. RELEASING.md prescribes an
// open-time migrationWorkNeeded term (so alreadyConverged and the locked pass
// both see the drift) plus a heal inside the pass, and the heal counts toward
// MigrateUp's return so DoltStore.Open rebuilds the pool: without it a
// connection pinned before the ALTER keeps serving a root without the columns
// and a statement that fails at analysis never advances it (be-itm5).
//
// The pull is modeled by dropping the columns with both cursors at latest,
// not replayed. Each subtest runs against its own database. The first
// statement on the reopened store is the plain read naming both columns — the
// read an un-rebuilt pool serves from the stale root — followed by the write
// path (ephemeral create, move to in_progress, GetIssue reading StartedAt)
// with no explicit COMMIT anywhere.
func TestDoltNew_WispsLateColumnsSelfHealAtLatestCursor_RealDolt(t *testing.T) {
	skipIfNoDolt(t)

	// Months in the past, far from any migration-time CURRENT_TIMESTAMP, and
	// nowhere near now: the seeded started_at must remain distinguishable
	// from anything the open itself could write.
	liveStartedAt := time.Date(2026, time.April, 8, 8, 30, 0, 0, time.UTC)
	seedStamp := time.Date(2026, time.April, 6, 10, 5, 0, 0, time.UTC)

	cases := []struct {
		name string
		drop []string
		// Seed values for the late columns that survive the modeled drift; the
		// dropped ones cannot be named in the seed insert.
		seedNoHistory int
		seedStartedAt *time.Time
	}{
		// AC-1: the reporter shape — a wisps table predating both late
		// columns. Both must come back with their original 0023/0027
		// definitions, and the healed store must accept wisp writes.
		{name: "both", drop: []string{"no_history", "started_at"}},
		// AC-4: the 2026-04 WispsTableSchema shape (no_history carried a live
		// 1) and its mirror. Only the missing column may be added; the
		// surviving one must keep its seeded value and the added one read
		// its default (0 / NULL).
		{name: "started_at_only", drop: []string{"started_at"}, seedNoHistory: 1},
		{name: "no_history_only", drop: []string{"no_history"}, seedStartedAt: &liveStartedAt},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dropsColumn := func(col string) bool {
				for _, d := range tc.drop {
					if d == col {
						return true
					}
				}
				return false
			}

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

			// Both cursors at latest is the premise of #8392: the clone is
			// already past 0053, so neither the pre-repair nor any numbered
			// migration can run again.
			assertBothCursorsAtLatest := func(stage string) {
				t.Helper()
				for _, probe := range []struct {
					table string
					want  int
				}{
					{"schema_migrations", schema.LatestVersion()},
					{"ignored_schema_migrations", schema.LatestIgnoredVersion()},
				} {
					var v int
					if err := store.db.QueryRowContext(ctx,
						"SELECT COALESCE(MAX(version), 0) FROM "+probe.table).Scan(&v); err != nil {
						t.Fatalf("%s: read %s cursor: %v", stage, probe.table, err)
					}
					if v < probe.want {
						t.Fatalf("%s: %s cursor = %d, want >= %d", stage, probe.table, v, probe.want)
					}
				}
			}
			assertBothCursorsAtLatest("fresh workspace")

			// A bare New store has no issue_prefix; CreateIssue's
			// not-initialized gate reads the database's config table, so
			// seed it the way bd init does before the drift is modeled.
			if err := store.SetConfig(ctx, "issue_prefix", "t8392"); err != nil {
				t.Fatalf("seed issue_prefix config: %v", err)
			}

			// The freshly migrated shapes of the late columns are the
			// reference (0023/0027's definitions) the heal must reproduce.
			// COMMIT first: wisps is dolt-ignored so a pooled connection can
			// hold a read view predating later statements.
			freshShape := map[string]string{}
			lateColumnShape := func(stage string, col string) string {
				t.Helper()
				_, _ = store.db.ExecContext(ctx, "COMMIT")
				var colType, nullable, def string
				if err := store.db.QueryRowContext(ctx, `
					SELECT COLUMN_TYPE, IS_NULLABLE, COALESCE(COLUMN_DEFAULT, '<NULL>')
					FROM INFORMATION_SCHEMA.COLUMNS
					WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND COLUMN_NAME = ?
				`, col).Scan(&colType, &nullable, &def); err != nil {
					t.Fatalf("%s: read wisps.%s shape: %v", stage, col, err)
				}
				return fmt.Sprintf("type=%s nullable=%s default=%s", colType, nullable, def)
			}
			for _, col := range []string{"no_history", "started_at"} {
				freshShape[col] = lateColumnShape("fresh", col)
			}

			// Seed a row holding a non-default value in the surviving late
			// columns so case 4 can prove the heal adds only what is missing.
			cols := []string{"id", "title", "description", "status", "priority", "issue_type", "ephemeral", "created_by", "created_at", "updated_at"}
			args := []any{"w8392-keep", "wisp 8392", "", "open", 2, "task", 1, "seed-8392", seedStamp, seedStamp}
			if !dropsColumn("no_history") {
				cols = append(cols, "no_history")
				args = append(args, tc.seedNoHistory)
			}
			if !dropsColumn("started_at") {
				cols = append(cols, "started_at")
				args = append(args, tc.seedStartedAt)
			}
			placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(cols)), ", ")
			if _, err := store.db.ExecContext(ctx,
				"INSERT INTO wisps ("+strings.Join(cols, ", ")+") VALUES ("+placeholders+")", args...); err != nil {
				t.Fatalf("seed wisp row: %v", err)
			}

			for _, col := range tc.drop {
				if _, err := store.db.ExecContext(ctx, "ALTER TABLE wisps DROP COLUMN "+col); err != nil {
					t.Fatalf("model drift: drop wisps.%s: %v", col, err)
				}
			}
			if n := len(tc.drop); n != 0 && lateColumnsPresent(t, ctx, store) != 2-n {
				t.Fatalf("setup: expected only %d late column(s) present after modeled drop", 2-n)
			}
			store.Close()

			// The reopen that must heal: the drifted clone's next open.
			store, err = New(ctx, cfg)
			if err != nil {
				t.Fatalf("New (reopen): %v", err)
			}
			assertBothCursorsAtLatest("reopened workspace")

			// First statement through the returned store, no COMMIT anywhere:
			// a plain read naming both columns. On the unfixed clone this is
			// the first Error 1054 (at base it fires here or at CreateIssue);
			// on a store healed but not pool-rebuilt it stale-reads.
			var keptNoHistory sql.NullBool
			var keptStartedAt sql.NullTime
			if err := store.db.QueryRowContext(ctx,
				"SELECT no_history, started_at FROM wisps LIMIT 1").Scan(&keptNoHistory, &keptStartedAt); err != nil {
				t.Fatalf("first read naming both late columns on healed store: %v", err)
			}
			if !keptNoHistory.Valid || keptNoHistory.Bool != (tc.seedNoHistory != 0 && !dropsColumn("no_history")) {
				t.Errorf("wisps.no_history after heal = %+v, want the seeded %d preserved", keptNoHistory, tc.seedNoHistory)
			}
			wantStarted := tc.seedStartedAt != nil && !dropsColumn("started_at")
			if keptStartedAt.Valid != wantStarted {
				t.Errorf("wisps.started_at after heal = %+v, want seeded=%t (a re-added column reads NULL)", keptStartedAt, wantStarted)
			} else if wantStarted && !keptStartedAt.Time.Equal(liveStartedAt) {
				t.Errorf("wisps.started_at after heal = %v, want the seeded %v preserved", keptStartedAt.Time, liveStartedAt)
			}
			for _, col := range []string{"no_history", "started_at"} {
				if got, want := lateColumnShape("healed", col), freshShape[col]; got != want {
					t.Errorf("wisps.%s shape after heal = %q, want the fresh-store %q", col, got, want)
				}
			}

			// The write path the broken clone died on: an ephemeral CreateIssue
			// (the shared issue INSERT names both late columns), a move to
			// in_progress (which writes started_at), and a GetIssue whose
			// StartedAt must be non-nil.
			wisp := &types.Issue{
				Title:     "wisp write after heal",
				Status:    types.StatusOpen,
				Priority:  2,
				IssueType: types.TypeTask,
				Ephemeral: true,
			}
			if err := store.CreateIssue(ctx, wisp, "tester"); err != nil {
				t.Fatalf("ephemeral CreateIssue on healed store: %v", err)
			}
			if err := store.UpdateIssue(ctx, wisp.ID, map[string]interface{}{
				"status": string(types.StatusInProgress),
			}, "tester"); err != nil {
				t.Fatalf("move wisp to in_progress on healed store: %v", err)
			}
			got, err := store.GetIssue(ctx, wisp.ID)
			if err != nil {
				t.Fatalf("GetIssue after in_progress move: %v", err)
			}
			if got.StartedAt == nil {
				t.Fatal("GetIssue StartedAt = nil after the move to in_progress, want non-nil")
			}

			if n := lateColumnsPresent(t, ctx, store); n != 2 {
				t.Fatalf("after reopen at latest cursors: %d of 2 wisps late columns (started_at, no_history) restored; want 2 (#8392)", n)
			}

			// The heal is per clone, so a third open must be a no-op: the
			// columns stay and a direct MigrateUp reports nothing to apply and
			// issues no DDL.
			store.Close()
			store, err = New(ctx, cfg)
			if err != nil {
				t.Fatalf("New (third open, idempotence): %v", err)
			}
			if n := lateColumnsPresent(t, ctx, store); n != 2 {
				t.Fatalf("third open: wisps late columns = %d, want 2 kept", n)
			}
			conn, err := store.db.Conn(ctx)
			if err != nil {
				t.Fatalf("pin conn for idempotence probe: %v", err)
			}
			defer conn.Close()
			applied, err := schema.MigrateUp(ctx, conn)
			if err != nil {
				t.Fatalf("MigrateUp on healed store: %v", err)
			}
			if applied != 0 {
				t.Fatalf("MigrateUp on healed store applied = %d, want 0 (a converged open must issue no DDL)", applied)
			}
		})
	}
}

// lateColumnsPresent counts the wisps late columns that exist on the current
// database, closing any open read view first (wisps is dolt-ignored, so its
// shape lives in the working set a pooled connection may not see yet).
func lateColumnsPresent(t *testing.T, ctx context.Context, store *DoltStore) int {
	t.Helper()
	_, _ = store.db.ExecContext(ctx, "COMMIT")
	var n int
	if err := store.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
		   WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps'
		     AND COLUMN_NAME IN ('started_at', 'no_history')`).Scan(&n); err != nil {
		t.Fatalf("probe wisps late columns: %v", err)
	}
	return n
}
