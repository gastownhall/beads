//go:build integration && !windows

package dolt

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/testutil"
	"github.com/steveyegge/beads/internal/testutil/integration"
)

// The least-privilege migration tests cover gastownhall/beads#8818. On a
// server-mode store, an account holding everything except ALTER runs the
// consented migration pass `bd migrate schema` runs: 0067's PREPARE'd
// ALTER TABLE issues is denied with Error 1142 after its two CREATE TABLEs
// already ran. 1.4.0 left those tables in the working set, so the pass's own
// retry met them at the #4566 guard, which mislabeled them "pre-existing
// dirty tables", hid the denied statement, advised a harmful bd dolt commit
// and wedged the store for every account. The failed step now reverts exactly
// the tables it newly dirtied, so both passes report the denial and the store
// is left as it was found.

// leastPrivilegeStore is a server-mode store whose main schema is migrated to
// v66 and committed clean, plus a restricted SQL account ('app') granted
// SELECT, INSERT, UPDATE, DELETE, CREATE, REFERENCES, INDEX and EXECUTE — but
// not ALTER — on the store's database. v66 leaves 0067 as the next pending
// main migration.
type leastPrivilegeStore struct {
	ctx      context.Context
	database string
	root     *sql.DB // server admin, no database selected
	admin    *sql.DB // root on database
	app      *sql.DB // the restricted account on database
}

// startLeastPrivilegeV66Store builds the store the AC-1..AC-3 scenarios share.
func startLeastPrivilegeV66Store(t *testing.T) *leastPrivilegeStore {
	t.Helper()
	integration.RequireDolt(t)
	port, err := testutil.FindFreePort()
	if err != nil {
		t.Fatalf("find free port: %v", err)
	}
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "0")
	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(port))
	t.Setenv("BEADS_DOLT_PORT", "")
	t.Setenv("BEADS_DOLT_PASSWORD", "")

	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatalf("mkdir beads dir: %v", err)
	}
	state, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("start local Dolt server: %v", err)
	}
	t.Cleanup(func() {
		if current, stateErr := doltserver.IsRunning(beadsDir); stateErr == nil && current != nil && current.Running {
			_ = doltserver.Stop(beadsDir)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)

	const database = "least_privilege"
	store := &leastPrivilegeStore{ctx: ctx, database: database}
	store.root, err = sql.Open("mysql", doltutil.ServerDSN{Host: "127.0.0.1", Port: state.Port, User: "root"}.String())
	if err != nil {
		t.Fatalf("open root connection: %v", err)
	}
	t.Cleanup(func() { _ = store.root.Close() })
	if _, err := store.root.ExecContext(ctx, "CREATE DATABASE `"+database+"`"); err != nil {
		t.Fatalf("create database: %v", err)
	}

	store.admin, err = sql.Open("mysql", doltutil.ServerDSN{Host: "127.0.0.1", Port: state.Port, User: "root", Database: database}.String())
	if err != nil {
		t.Fatalf("open %s: %v", database, err)
	}
	t.Cleanup(func() { _ = store.admin.Close() })
	conn, err := store.admin.Conn(ctx)
	if err != nil {
		t.Fatalf("pin %s: %v", database, err)
	}
	if _, err := schema.MigrateUpTo(ctx, conn, 66); err != nil {
		conn.Close()
		t.Fatalf("migrate to v66: %v", err)
	}
	// Assert the canonical clone-local ignore patterns before the baseline
	// commit, the way a real pass does (seedDoltIgnorePatterns): MigrateUpTo
	// never seeds them, so a blanket commit here would track the ignored
	// plane (leases, wisps, ...) at HEAD and the ignored series' replay would
	// show its churn in dolt_status on every later pass. The events pattern
	// is version-gated on main >= 62, which this v66 seed passes.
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
			conn.Close()
			t.Fatalf("seed dolt_ignore %s: %v", pattern, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_ADD('dolt_ignore')"); err != nil {
		conn.Close()
		t.Fatalf("DOLT_ADD dolt_ignore: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		"CALL DOLT_COMMIT('-m', 'test: seed ignore patterns', '--skip-empty')"); err != nil {
		conn.Close()
		t.Fatalf("commit ignore patterns: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		"CALL DOLT_COMMIT('-Am', 'test: v66 baseline', '--author', 'Beads Test <beads@example.com>')",
	); err != nil {
		conn.Close()
		t.Fatalf("commit v66 baseline: %v", err)
	}
	conn.Close()
	if got := lenientOpenDirtyCount(t, ctx, store.admin); got != 0 {
		t.Fatalf("baseline dolt_status rows = %d, want 0", got)
	}

	for _, stmt := range []string{
		"CREATE USER 'app'@'%' IDENTIFIED BY 'p'",
		"GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, REFERENCES, INDEX, EXECUTE ON `" + database + "`.* TO 'app'@'%'",
	} {
		if _, err := store.root.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	store.app, err = sql.Open("mysql", doltutil.ServerDSN{Host: "127.0.0.1", Port: state.Port, User: "app", Password: "p", Database: database}.String())
	if err != nil {
		t.Fatalf("open app connection: %v", err)
	}
	t.Cleanup(func() { _ = store.app.Close() })
	return store
}

// migrateAsApp runs one consented schema.MigrateUp pass as the restricted
// account, on a pinned connection the way production callers do, and returns
// the pass's error. This is the pass `bd migrate schema` runs.
func (s *leastPrivilegeStore) migrateAsApp(t *testing.T) error {
	t.Helper()
	conn, err := s.app.Conn(s.ctx)
	if err != nil {
		t.Fatalf("pin app connection: %v", err)
	}
	defer conn.Close()
	_, err = schema.MigrateUp(s.ctx, conn)
	return err
}

// TestMigrateWithoutAlterBothPassesReportTheDeniedStatement is AC-1 of
// gastownhall/beads#8818: the two consented passes one `bd migrate schema`
// runs (autoMigrateOnVersionBump's, then the store open's) must each report
// the denied statement itself — never the #4566 guard's "pre-existing dirty
// tables" mislabel of the pass's own leftovers.
func TestMigrateWithoutAlterBothPassesReportTheDeniedStatement(t *testing.T) {
	store := startLeastPrivilegeV66Store(t)

	for pass := 1; pass <= 2; pass++ {
		err := store.migrateAsApp(t)
		if err == nil {
			t.Fatalf("pass %d by the account without ALTER = nil; the denied ALTER must stop the pass", pass)
		}
		t.Logf("pass %d error: %v", pass, err)
		var dirty *schema.DirtyTablesError
		if errors.As(err, &dirty) {
			t.Errorf("pass %d masked the denial behind *DirtyTablesError %v (the #8818 wedge)", pass, dirty.Tables)
		}
		if !strings.Contains(err.Error(), "0067_add_versioned_beads_schema.up.sql") {
			t.Errorf("pass %d error does not name migration 0067:\n%v", pass, err)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "command denied to user") {
			t.Errorf("pass %d error does not carry the server's denial:\n%v", pass, err)
		}
	}
}

// leastPrivilegeHeadVersion reads max(version) from schema_migrations AS OF
// 'HEAD', the committed baseline the failed passes must never move.
func (s *leastPrivilegeStore) headVersion(t *testing.T) int {
	t.Helper()
	var version int
	if err := s.admin.QueryRowContext(s.ctx,
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations AS OF 'HEAD'").Scan(&version); err != nil {
		t.Fatalf("read schema version at HEAD: %v", err)
	}
	return version
}

// leastPrivilegeTableExists reports whether a base table or view named table
// exists in the store's current working schema.
func (s *leastPrivilegeStore) tableExists(t *testing.T, table string) bool {
	t.Helper()
	var n int
	if err := s.admin.QueryRowContext(s.ctx,
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?",
		s.database, table).Scan(&n); err != nil {
		t.Fatalf("count tables named %s: %v", table, err)
	}
	return n > 0
}
