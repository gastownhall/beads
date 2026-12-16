//go:build cgo

package embeddeddolt_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// seedAtWithIgnoredPlane seeds a store whose main schema is migrated to `at`
// and committed clean, with the canonical clone-local dolt_ignore patterns
// asserted BEFORE the baseline commit — the shape a real pass leaves, where
// seedDoltIgnorePatterns runs before any migration and the commits never
// track the ignored plane. seedMainSchemaAt alone cannot give that shape:
// MigrateUpTo never seeds the patterns, so its blanket baseline commit tracks
// leases, wisps and the wisp aux tables at HEAD, and the ignored series'
// guarded replay of its leases steps then shows up as tracked-plane churn in
// dolt_status on every later pass.
func seedAtWithIgnoredPlane(t *testing.T, ctx context.Context, at int) string {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), ".beads", "embeddeddolt")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	boot, bootCleanup, err := embeddeddolt.OpenSQL(ctx, dataDir, "", "")
	if err != nil {
		t.Fatalf("OpenSQL boot: %v", err)
	}
	if _, err := boot.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS testdb"); err != nil {
		t.Fatalf("CREATE DATABASE: %v", err)
	}
	_ = bootCleanup()

	conn, closeConn := openPinnedConn(t, ctx, dataDir)
	defer closeConn()
	if _, err := schema.MigrateUpTo(ctx, conn, at); err != nil {
		t.Fatalf("MigrateUpTo(%d): %v", at, err)
	}
	// The canonical patterns (doltIgnorePatterns plus the events flip, whose
	// version gate a v66 seed passes), asserted the way the pass asserts them.
	for _, pattern := range []string{
		"__temp__%",
		"bd_events_journal",
		"bd_events_seq",
		"ignored_schema_migrations",
		"leases",
		"local_metadata",
		"repo_mtimes",
		"wisp_%",
		"wisps",
		"events",
	} {
		if _, err := conn.ExecContext(ctx, "INSERT IGNORE INTO dolt_ignore VALUES (?, true)", pattern); err != nil {
			t.Fatalf("seed dolt_ignore %s: %v", pattern, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_ADD('dolt_ignore')"); err != nil {
		t.Fatalf("DOLT_ADD dolt_ignore: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		"CALL DOLT_COMMIT('-m', 'test: seed ignore patterns', '--skip-empty')"); err != nil {
		t.Fatalf("commit ignore patterns: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_ADD('-A')"); err != nil {
		t.Fatalf("DOLT_ADD -A: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		"CALL DOLT_COMMIT('-m', 'test: seed baseline schema')"); err != nil {
		t.Fatalf("DOLT_COMMIT baseline: %v", err)
	}
	return dataDir
}

// TestEmbeddedFailedStepRevertsItsOwnTables is AC-4 of
// gastownhall/beads#8818: a main step that fails after its body created
// tables and altered one has exactly the tables it newly dirtied checked out
// to HEAD — the created tables are deleted, the altered table is restored
// without the step's column, the session's branch never moves — while an
// unrelated uncommitted change on a table no pending migration touches stays
// in the working set, unchanged.
//
// The step is sabotaged without touching any frozen migration: the seed's
// real wisps table is replaced by a VIEW of the same name, because 0067's
// wisps guard probes INFORMATION_SCHEMA.TABLES, where a view counts as the
// table, so the guard runs its PREPARE'd ALTER TABLE wisps and Dolt refuses
// to alter a view — after the two CREATE TABLEs and the issues ALTER already
// succeeded. The commit is --skip-empty so it also lands cleanly if wisps is
// dolt-ignored on this seed (its working-set replacement needs no commit);
// either way the ALTER meets the view.
func TestEmbeddedFailedStepRevertsItsOwnTables(t *testing.T) {
	requireEmbedded(t)
	ctx := t.Context()
	dataDir := seedAtWithIgnoredPlane(t, ctx, 66)

	conn, closeConn := openPinnedConn(t, ctx, dataDir)
	defer closeConn()

	for _, stmt := range []string{
		// wisps carries foreign keys from the wisp aux tables, so the drop
		// needs the session's FK checks off; they come back on before the
		// migration pass runs.
		"SET SESSION foreign_key_checks = 0",
		"DROP TABLE wisps",
		"CREATE VIEW wisps AS SELECT 1 AS id",
		"SET SESSION foreign_key_checks = 1",
		"CALL DOLT_ADD('-A')",
		"CALL DOLT_COMMIT('-m', 'test: sabotage view named wisps', '--skip-empty')",
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	// config is touched by no pending migration, so this row is the user's
	// own uncommitted change while the step fails.
	const dirtKey = "user-dirt-while-step-fails"
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO config (`key`, value) VALUES (?, '1')", dirtKey); err != nil {
		t.Fatalf("insert user dirt into config: %v", err)
	}
	var branchBefore string
	if err := conn.QueryRowContext(ctx, "SELECT active_branch()").Scan(&branchBefore); err != nil {
		t.Fatalf("read active branch: %v", err)
	}

	_, err := schema.MigrateUp(ctx, conn)
	if err == nil {
		t.Fatal("MigrateUp = nil; the sabotaged wisps ALTER must stop the pass")
	}
	t.Logf("MigrateUp error: %v", err)
	var dirty *schema.DirtyTablesError
	if errors.As(err, &dirty) {
		t.Fatalf("err is *DirtyTablesError %v; the failing statement's own error was masked (the #8818 wedge)", dirty.Tables)
	}
	if !strings.Contains(err.Error(), "0067_add_versioned_beads_schema.up.sql") {
		t.Errorf("err does not name migration 0067: %v", err)
	}

	// The created tables are gone.
	for _, table := range []string{"issue_versions", "store_epoch"} {
		var n int
		if err := conn.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?",
			table).Scan(&n); err != nil {
			t.Fatalf("count tables named %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s survived the failed step; the revert must delete what the step created", table)
		}
	}
	// The altered table is back at HEAD: issues lost the step's column.
	var col int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'issues' AND column_name = 'current_revision'",
	).Scan(&col); err != nil {
		t.Fatalf("count issues.current_revision: %v", err)
	}
	if col != 0 {
		t.Error("issues still carries current_revision; the revert must restore the altered table to HEAD")
	}
	// The unrelated user change survived, still uncommitted.
	var working int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM config WHERE `key` = ?", dirtKey).Scan(&working); err != nil {
		t.Fatalf("count config dirt: %v", err)
	}
	if working != 1 {
		t.Error("the user's uncommitted config row was lost")
	}
	dirtyTables := dirtyTableNames(t, ctx, conn)
	if !contains(dirtyTables, "config") {
		t.Errorf("dirty tables = %v; the user's config change must still be dirty", dirtyTables)
	}
	for _, table := range []string{"issue_versions", "store_epoch", "issues"} {
		if contains(dirtyTables, table) {
			t.Errorf("dirty tables = %v; the step's own %s must be clean again", dirtyTables, table)
		}
	}
	// The session's branch never moved.
	var branchAfter string
	if err := conn.QueryRowContext(ctx, "SELECT active_branch()").Scan(&branchAfter); err != nil {
		t.Fatalf("read active branch after the pass: %v", err)
	}
	if branchAfter != branchBefore {
		t.Errorf("active branch moved from %q to %q", branchBefore, branchAfter)
	}
}
