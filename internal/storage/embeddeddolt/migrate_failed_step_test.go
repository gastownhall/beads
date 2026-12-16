//go:build cgo

package embeddeddolt_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/schema"
)

// These tests cover gastownhall/beads#8818: a numbered main migration that
// fails part-way through its body (a server account without ALTER runs 0067's
// two CREATE TABLEs and is refused on its ALTER TABLE issues) used to leave
// the statements that ran in the working set. The next pass then refused them
// as "pre-existing dirty tables", hid the real error, and wedged the store for
// every account.

// failedStepVersion is 0067, the step the report fails in: it creates
// issue_versions and store_epoch, then alters issues.
const failedStepVersion = 67

// committableDirtyTables returns, sorted, the dolt_status tables outside
// dolt_ignore's patterns: the set the migration runner stages and reverts.
func committableDirtyTables(t *testing.T, ctx context.Context, conn *sql.Conn) []string {
	t.Helper()
	rows, err := conn.QueryContext(ctx, `
		SELECT DISTINCT s.table_name FROM dolt_status s
		WHERE NOT EXISTS (
			SELECT 1 FROM dolt_ignore di WHERE di.ignored = 1 AND s.table_name LIKE di.pattern
		)`)
	if err != nil {
		t.Fatalf("read committable dolt_status: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan dolt_status: %v", err)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read committable dolt_status: %v", err)
	}
	sort.Strings(out)
	return out
}

// tableExists reports whether table exists in the working set.
func tableExists(t *testing.T, ctx context.Context, conn *sql.Conn, table string) bool {
	t.Helper()
	return scalarInt(t, ctx, conn,
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?", table) > 0
}

// columnExists reports whether table carries column in the working set.
func columnExists(t *testing.T, ctx context.Context, conn *sql.Conn, table, column string) bool {
	t.Helper()
	return scalarInt(t, ctx, conn,
		"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?",
		table, column) > 0
}

// TestEmbeddedMigrateRevertsAFailedStep is AC-4: a main step that fails after
// its body created one table and altered another has both undone before the
// error returns, while an unrelated uncommitted user change and the session's
// branch are left exactly as they were. A branch named like the created table
// proves the revert cannot switch branches. A retry without the fault then
// converges and the user change survives it.
func TestEmbeddedMigrateRevertsAFailedStep(t *testing.T) {
	requireEmbedded(t)
	ctx := t.Context()
	dataDir := seedMainSchemaAt(t, ctx, failedStepVersion-1)

	conn, closeConn := openPinnedConn(t, ctx, dataDir)
	defer closeConn()
	// config is committed by the seed and touched by no pending migration.
	const dirtKey = "user-dirt-beside-failed-step"
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO config (`key`, value) VALUES (?, ?)", dirtKey, "1"); err != nil {
		t.Fatalf("insert user dirt into config: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_BRANCH('issue_versions')"); err != nil {
		t.Fatalf("create branch issue_versions: %v", err)
	}
	if got := committableDirtyTables(t, ctx, conn); !slices.Equal(got, []string{"config"}) {
		t.Fatalf("committable dirty tables before the pass = %v, want [config]", got)
	}

	injected := errors.New("injected: command denied to user 'app'@'%' for table 'issues'")
	var sawBody bool
	restore := schema.SetMigrateStepBodyFaultHookForTest(func(ctx context.Context, db schema.DBConn, version int) error {
		if version != failedStepVersion {
			return nil
		}
		// The body has run: the fault fires on a half-applied step.
		var n int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'issues' AND column_name = 'current_revision'").Scan(&n); err != nil {
			return err
		}
		sawBody = n == 1
		return injected
	})
	_, err := schema.MigrateUp(ctx, conn)
	restore()
	if !errors.Is(err, injected) {
		t.Fatalf("MigrateUp err = %v, want the injected step failure", err)
	}
	if !strings.Contains(err.Error(), "0067_add_versioned_beads_schema.up.sql") {
		t.Errorf("MigrateUp err = %v, want it to name the failed migration", err)
	}
	if !sawBody {
		t.Fatal("the fault fired before 0067's body altered issues; the test does not cover a half-applied step")
	}

	if got := committableDirtyTables(t, ctx, conn); !slices.Equal(got, []string{"config"}) {
		t.Errorf("committable dirty tables after the failed step = %v, want only the user's [config]", got)
	}
	for _, table := range []string{"issue_versions", "store_epoch"} {
		if tableExists(t, ctx, conn, table) {
			t.Errorf("table %s the failed step created is still present", table)
		}
	}
	if columnExists(t, ctx, conn, "issues", "current_revision") {
		t.Error("issues still carries current_revision: the failed step's ALTER was not undone")
	}
	var branch string
	if err := conn.QueryRowContext(ctx, "SELECT active_branch()").Scan(&branch); err != nil {
		t.Fatalf("read active branch: %v", err)
	}
	if branch != "main" {
		t.Errorf("active branch after the revert = %q, want main", branch)
	}
	if n := scalarInt(t, ctx, conn, "SELECT COUNT(*) FROM config WHERE `key` = ?", dirtKey); n != 1 {
		t.Errorf("working config rows for the user change = %d, want 1", n)
	}
	if v := currentMainVersion(t, ctx, conn); v != failedStepVersion-1 {
		t.Errorf("working schema version = %d, want %d", v, failedStepVersion-1)
	}
	if v := headMainVersion(t, ctx, conn); v != failedStepVersion-1 {
		t.Errorf("HEAD schema version = %d, want %d", v, failedStepVersion-1)
	}

	if _, err := schema.MigrateUp(ctx, conn); err != nil {
		t.Fatalf("retry MigrateUp without the fault: %v", err)
	}
	if v := headMainVersion(t, ctx, conn); v != schema.LatestVersion() {
		t.Errorf("HEAD schema version after retry = %d, want latest %d", v, schema.LatestVersion())
	}
	if n := scalarInt(t, ctx, conn, "SELECT COUNT(*) FROM config WHERE `key` = ?", dirtKey); n != 1 {
		t.Errorf("working config rows for the user change after retry = %d, want 1", n)
	}
	if n := scalarInt(t, ctx, conn, "SELECT COUNT(*) FROM config AS OF 'HEAD' WHERE `key` = ?", dirtKey); n != 0 {
		t.Errorf("the user change was committed by the retry (%d HEAD rows), want it left uncommitted", n)
	}
}
