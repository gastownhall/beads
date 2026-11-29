//go:build cgo

package embeddeddolt_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestEmbeddedMigrateHealsWispsLateColumnsAtLatest_8392 pins the open-time
// heal for gastownhall/beads#8392 on the migration runner itself. A store
// whose cursors are both at latest but whose clone-local wisps table lacks
// no_history and started_at (a clone that pulled a cursor past 0053) must be
// healed by MigrateUp, which must report the heal (applied 1, so
// DoltStore.Open rebuilds its pool) without moving HEAD: wisps is ignored,
// so there is nothing to commit. A second pass finds nothing to do.
//
// The store is brought to latest with MigrateUp rather than seedMainSchemaAt
// so that the dolt_ignore seed is in place, as on a real clone.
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

	conn, closeConn := openPinnedConn(t, ctx, dataDir)
	defer closeConn()
	if _, err := schema.MigrateUp(ctx, conn); err != nil {
		t.Fatalf("MigrateUp (fresh): %v", err)
	}
	if v := currentMainVersion(t, ctx, conn); v != schema.LatestVersion() {
		t.Fatalf("main schema version = %d, want latest %d", v, schema.LatestVersion())
	}
	freshShape := map[string]string{}
	for _, col := range []string{"no_history", "started_at"} {
		freshShape[col] = wispsColumnShape6080(t, ctx, conn, col)
	}

	for _, col := range []string{"no_history", "started_at"} {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE wisps DROP COLUMN "+col); err != nil {
			t.Fatalf("model drift: drop wisps.%s: %v", col, err)
		}
	}
	headBefore := headHash8392(t, ctx, conn)

	applied, err := schema.MigrateUp(ctx, conn)
	if err != nil {
		t.Fatalf("MigrateUp at latest with wisps lacking its late columns: %v", err)
	}
	if applied != 1 {
		t.Errorf("MigrateUp healing wisps applied = %d, want 1", applied)
	}
	for _, col := range []string{"no_history", "started_at"} {
		if got, want := wispsColumnShape6080(t, ctx, conn, col), freshShape[col]; got != want {
			t.Errorf("wisps.%s shape after heal = %q, want the fresh-store %q", col, got, want)
		}
	}
	if got := headHash8392(t, ctx, conn); got != headBefore {
		t.Errorf("HEAD moved from %s to %s; healing ignored wisps must not commit", headBefore, got)
	}

	applied, err = schema.MigrateUp(ctx, conn)
	if err != nil {
		t.Fatalf("re-run MigrateUp: %v", err)
	}
	if applied != 0 {
		t.Errorf("re-run MigrateUp applied = %d, want 0", applied)
	}
	if got := headHash8392(t, ctx, conn); got != headBefore {
		t.Errorf("HEAD moved from %s to %s on the no-op re-run", headBefore, got)
	}
}

func headHash8392(t *testing.T, ctx context.Context, conn *sql.Conn) string {
	t.Helper()
	var h string
	if err := conn.QueryRowContext(ctx, "SELECT HASHOF('HEAD')").Scan(&h); err != nil {
		t.Fatalf("read HEAD: %v", err)
	}
	return h
}
