//go:build cgo

package embeddeddolt_test

import (
	"bytes"
	"context"
	"database/sql"
	"log"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/schema"
)

// createUnrecordedLeftovers recreates on a committed v66 store the leftover
// shape 1.4.0 left behind (gastownhall/beads#8818): empty, uncommitted tables
// named issue_versions and store_epoch that no cursor row and no commit ever
// recorded. The column shape is deliberately not 0067's: the leftovers are
// recognized by name, emptiness and dolt_status state, never by shape.
func createUnrecordedLeftovers(t *testing.T, ctx context.Context, conn *sql.Conn) {
	t.Helper()
	for _, stmt := range []string{
		"CREATE TABLE issue_versions (leftover_marker INT PRIMARY KEY)",
		"CREATE TABLE store_epoch (leftover_marker INT PRIMARY KEY)",
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// captureMigrationLogs redirects the schema package's log output for the test,
// where the discard's one-line record lands.
func captureMigrationLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })
	return &buf
}

// TestEmbeddedPassDiscardsUnrecordedStepLeftovers is AC-5 of
// gastownhall/beads#8818: on a store wedged the way 1.4.0 wedged it — clean
// cursor, only the two empty unrecorded tables dirty — a consented pass by an
// account with full rights logs one line naming 0067 and both tables,
// discards them, re-runs the step, and converges to the latest version.
func TestEmbeddedPassDiscardsUnrecordedStepLeftovers(t *testing.T) {
	requireEmbedded(t)
	ctx := t.Context()
	dataDir := seedAtWithIgnoredPlane(t, ctx, 66)

	conn, closeConn := openPinnedConn(t, ctx, dataDir)
	defer closeConn()
	createUnrecordedLeftovers(t, ctx, conn)
	logs := captureMigrationLogs(t)

	if _, err := schema.MigrateUp(ctx, conn); err != nil {
		t.Fatalf("MigrateUp over the unrecorded leftovers: %v", err)
	}

	if v := currentMainVersion(t, ctx, conn); v != schema.LatestVersion() {
		t.Errorf("working-set schema version = %d, want latest %d", v, schema.LatestVersion())
	}
	if v := headMainVersion(t, ctx, conn); v != schema.LatestVersion() {
		t.Errorf("HEAD schema version = %d, want latest %d (the re-run step must commit)", v, schema.LatestVersion())
	}
	logged := logs.String()
	for _, want := range []string{
		"0067_add_versioned_beads_schema.up.sql",
		"issue_versions",
		"store_epoch",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("migration log lacks %q:\n%s", want, logged)
		}
	}
	if dirty := dirtyTableNames(t, ctx, conn); len(dirty) != 0 {
		t.Errorf("working set after the pass = %v, want clean", dirty)
	}
	// 0067 really re-ran from the top: the table carries the migration's own
	// shape, not the leftover marker column.
	var n int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'issue_versions' AND column_name = 'issue_id'",
	).Scan(&n); err != nil {
		t.Fatalf("count issue_versions.issue_id: %v", err)
	}
	if n != 1 {
		t.Error("issue_versions lacks its migrated shape; the step did not re-run after the discard")
	}
}
