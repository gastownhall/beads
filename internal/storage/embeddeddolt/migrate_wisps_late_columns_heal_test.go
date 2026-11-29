//go:build cgo

package embeddeddolt_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestEmbeddedMigrateHealsWispsLateColumnsAtLatest_8392 pins #8392's
// open-time repair on the embedded engine: a clone whose schema_migrations
// cursor arrived at 0053 or later without executing that migration keeps its
// dolt-ignored, clone-local wisps table without the late columns 0023/0027
// add, the pre-0053 repair never runs again, and every wisp write dies with
// Error 1054. The heal is a migrationWorkNeeded term (so alreadyConverged
// inherits it) plus a SHOW-based probe and ALTER inside the locked pass, and
// it counts toward MigrateUp's return so a real open rebuilds its pool
// (mirrors the healTrackedIgnoredCursorTable count).
//
// The fresh fixture is brought to latest with the full schema.MigrateUp —
// not seedMainSchemaAt, whose DOLT_ADD('-A') baseline runs before the
// dolt_ignore seed — so the clone-local tables arrive by the same path a real
// first open takes. The pull is modeled by dropping both columns with both
// cursors at latest, not replayed. wisps is dolt-ignored, so the drift and
// its heal must both leave Dolt HEAD byte-identical: the pass reaches its
// commit stage with nothing committable staged and a second MigrateUp issues
// no DDL at all.
func TestEmbeddedMigrateHealsWispsLateColumnsAtLatest_8392(t *testing.T) {
	requireEmbedded(t)
	ctx := t.Context()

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

	// Bring the fresh store to latest through the real full pass, so both
	// cursors and the ignored lane's clone-local tables (wisps included) are
	// exactly what production's first open produces.
	freshConn, closeFresh := openPinnedConn(t, ctx, dataDir)
	if _, err := schema.MigrateUp(ctx, freshConn); err != nil {
		closeFresh()
		t.Fatalf("initial MigrateUp to latest: %v", err)
	}
	if v := currentMainVersion(t, ctx, freshConn); v != schema.LatestVersion() {
		closeFresh()
		t.Fatalf("fresh main schema version = %d, want latest %d", v, schema.LatestVersion())
	}

	// The freshly migrated shapes of the late columns are the reference
	// (0023/0027's definitions) the heal must reproduce.
	freshShape := map[string]string{}
	for _, col := range []string{"no_history", "started_at"} {
		freshShape[col] = wispsLateColumnShape8392(t, ctx, freshConn, col)
	}

	// Model the drifted clone: both late columns gone, cursors untouched.
	for _, col := range []string{"no_history", "started_at"} {
		if _, err := freshConn.ExecContext(ctx, "ALTER TABLE wisps DROP COLUMN "+col); err != nil {
			closeFresh()
			t.Fatalf("model drift: drop wisps.%s: %v", col, err)
		}
	}
	var headBefore string
	if err := freshConn.QueryRowContext(ctx, "SELECT HASHOF('HEAD')").Scan(&headBefore); err != nil {
		closeFresh()
		t.Fatalf("record HEAD before heal: %v", err)
	}
	closeFresh()

	// The drift is the only work pending, so MigrateUp must report exactly
	// the heal: 1, with HEAD and both restored columns byte-identical to a
	// fresh store. A count of 0 here (missing applied++ in the pass) is the
	// pool-rebuild bug: callers key rebuilds on this total.
	conn, closeConn := openPinnedConn(t, ctx, dataDir)
	defer closeConn()
	applied, err := schema.MigrateUp(ctx, conn)
	if err != nil {
		t.Fatalf("MigrateUp over wisps late-columns drift: %v", err)
	}
	if applied != 1 {
		t.Fatalf("MigrateUp over wisps late-columns drift applied = %d, want 1 (the heal, counted so callers rebuild their pool)", applied)
	}
	for _, col := range []string{"no_history", "started_at"} {
		if got, want := wispsLateColumnShape8392(t, ctx, conn, col), freshShape[col]; got != want {
			t.Errorf("wisps.%s shape after heal = %q, want the fresh-store %q", col, got, want)
		}
	}
	var headAfter string
	if err := conn.QueryRowContext(ctx, "SELECT HASHOF('HEAD')").Scan(&headAfter); err != nil {
		t.Fatalf("read HEAD after heal: %v", err)
	}
	if headAfter != headBefore {
		t.Errorf("HEAD changed across the heal: before=%s after=%s (wisps is dolt-ignored, the heal must not commit)", headBefore, headAfter)
	}

	// A second pass finds nothing: the gate term is false, so MigrateUp
	// short-circuits with 0 and issues no DDL.
	applied, err = schema.MigrateUp(ctx, conn)
	if err != nil {
		t.Fatalf("second MigrateUp: %v", err)
	}
	if applied != 0 {
		t.Fatalf("second MigrateUp applied = %d, want 0 (a converged open must issue no DDL)", applied)
	}
}

// wispsLateColumnShape8392 describes wisps.col as the freshly migrated chain
// defines it, so a healed column can be compared against its original
// 0023/0027 definition without the test restating the DDL.
func wispsLateColumnShape8392(t *testing.T, ctx context.Context, conn *sql.Conn, col string) string {
	t.Helper()
	var colType, nullable, def string
	if err := conn.QueryRowContext(ctx, `
		SELECT COLUMN_TYPE, IS_NULLABLE, COALESCE(COLUMN_DEFAULT, '<NULL>')
		FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND COLUMN_NAME = ?
	`, col).Scan(&colType, &nullable, &def); err != nil {
		t.Fatalf("read wisps.%s shape: %v", col, err)
	}
	return fmt.Sprintf("type=%s nullable=%s default=%s", colType, nullable, def)
}
