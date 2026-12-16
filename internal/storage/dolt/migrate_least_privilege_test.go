package dolt

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// leastPrivilegeGrants are the reporter's grants in gastownhall/beads#8818:
// everything a bd client needs to read and write issues, but not ALTER (nor
// DROP or TRIGGER), so 0067's CREATE TABLEs succeed and its ALTER TABLE issues
// is refused.
const leastPrivilegeGrants = "SELECT, INSERT, UPDATE, DELETE, CREATE, REFERENCES, INDEX, EXECUTE"

// failedMigration0067 is the step the reporter's account cannot finish.
const failedMigration0067 = "0067_add_versioned_beads_schema.up.sql"

// leastPrivilegeStore is a server database committed clean at main schema 66,
// with a connection pool for the server's admin, one for an account holding
// leastPrivilegeGrants on it, and a pinned admin session for reads.
type leastPrivilegeStore struct {
	name         string
	adminDB      *sql.DB
	restrictedDB *sql.DB
	admin        *sql.Conn
}

// newLeastPrivilegeStore creates a fresh database at main schema 66, committed
// clean by the server's admin, and an account with the reporter's grants.
func newLeastPrivilegeStore(t *testing.T, ctx context.Context) *leastPrivilegeStore {
	t.Helper()
	root, err := sql.Open("mysql", doltutil.ServerDSN{
		Host: "127.0.0.1", Port: testServerPort, User: "root", Timeout: 10 * time.Second,
	}.String())
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	t.Cleanup(func() { root.Close() })

	name := uniqueTestDBName(t)
	user := "least_priv_" + strings.TrimPrefix(name, "testdb_")
	const password = "least-priv-pw"
	if _, err := root.ExecContext(ctx, "CREATE DATABASE `"+name+"`"); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_, _ = root.ExecContext(dropCtx, "DROP DATABASE IF EXISTS `"+name+"`")
		_, _ = root.ExecContext(dropCtx, "DROP USER IF EXISTS '"+user+"'@'%'")
	})

	open := func(dsn doltutil.ServerDSN) *sql.DB {
		t.Helper()
		db, err := sql.Open("mysql", dsn.String())
		if err != nil {
			t.Fatalf("open %s as %s: %v", name, dsn.User, err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	adminDB := open(doltutil.ServerDSN{Host: "127.0.0.1", Port: testServerPort, User: "root", Database: name, Timeout: 10 * time.Second})
	admin, err := adminDB.Conn(ctx)
	if err != nil {
		t.Fatalf("pin %s as root: %v", name, err)
	}
	t.Cleanup(func() { admin.Close() })
	if _, err := schema.MigrateUpTo(ctx, admin, 66); err != nil {
		t.Fatalf("migrate to v66: %v", err)
	}
	if _, err := admin.ExecContext(ctx,
		"CALL DOLT_COMMIT('-Am', 'test: v66 baseline', '--author', 'Beads Test <beads@example.com>')"); err != nil {
		t.Fatalf("commit v66 baseline: %v", err)
	}

	for _, stmt := range []string{
		"CREATE USER '" + user + "'@'%' IDENTIFIED BY '" + password + "'",
		"GRANT " + leastPrivilegeGrants + " ON `" + name + "`.* TO '" + user + "'@'%'",
	} {
		if _, err := root.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	restrictedDB := open(doltutil.ServerDSN{Host: "127.0.0.1", Port: testServerPort, User: user, Password: password, Database: name, Timeout: 10 * time.Second})
	s := &leastPrivilegeStore{name: name, adminDB: adminDB, restrictedDB: restrictedDB, admin: admin}
	if status := s.status(t, ctx); len(status) != 0 {
		t.Fatalf("dolt_status of the v66 baseline = %v, want no table", status)
	}
	return s
}

// status returns the working set's dolt_status rows as "table (status)".
func (s *leastPrivilegeStore) status(t *testing.T, ctx context.Context) []string {
	t.Helper()
	return s.statusRows(t, ctx, "SELECT table_name, status FROM dolt_status ORDER BY table_name")
}

// committableStatus is status without the tables dolt_ignore matches (the
// ignored series' leases, events, wisps), which a migrated store keeps dirty.
func (s *leastPrivilegeStore) committableStatus(t *testing.T, ctx context.Context) []string {
	t.Helper()
	return s.statusRows(t, ctx, `SELECT s.table_name, s.status FROM dolt_status s
		WHERE NOT EXISTS (
			SELECT 1 FROM dolt_ignore di WHERE di.ignored = 1 AND s.table_name LIKE di.pattern
		) ORDER BY s.table_name`)
}

func (s *leastPrivilegeStore) statusRows(t *testing.T, ctx context.Context, query string) []string {
	t.Helper()
	rows, err := s.admin.QueryContext(ctx, query)
	if err != nil {
		t.Fatalf("read dolt_status: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name, status string
		if err := rows.Scan(&name, &status); err != nil {
			t.Fatalf("scan dolt_status: %v", err)
		}
		out = append(out, name+" ("+status+")")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read dolt_status: %v", err)
	}
	return out
}

func (s *leastPrivilegeStore) scalar(t *testing.T, ctx context.Context, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.admin.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// assertAsFound is AC-2: the failed pass left the store as it found it.
func (s *leastPrivilegeStore) assertAsFound(t *testing.T, ctx context.Context) {
	t.Helper()
	if status := s.status(t, ctx); len(status) != 0 {
		t.Errorf("dolt_status after the failed pass = %v, want no table", status)
	}
	if v := s.scalar(t, ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations"); v != 66 {
		t.Errorf("working schema version = %d, want 66", v)
	}
	if v := s.scalar(t, ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations AS OF 'HEAD'"); v != 66 {
		t.Errorf("HEAD schema version = %d, want 66", v)
	}
	for _, table := range []string{"issue_versions", "store_epoch"} {
		if n := s.scalar(t, ctx,
			"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?", s.name, table); n != 0 {
			t.Errorf("table %s exists after the failed pass", table)
		}
	}
}

// assertDenied is AC-1 for one pass: the error names 0067 and carries the
// server's refusal, and is not the dirty-table guard's.
func assertDenied(t *testing.T, pass string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: migrating without ALTER = nil, want 0067 to fail", pass)
	}
	var dirty *schema.DirtyTablesError
	if errors.As(err, &dirty) {
		t.Errorf("%s: err is a *DirtyTablesError %v, want the denied statement: %v", pass, dirty.Tables, err)
	}
	for _, want := range []string{failedMigration0067, "command denied to user"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err lacks %q: %v", pass, want, err)
		}
	}
}

// TestMigrateWithoutAlterRevertsTheFailedStep reproduces
// gastownhall/beads#8818 on a real server. An account that may CREATE but not
// ALTER runs two consented passes (what one `bd migrate schema` does), each
// the way a server-mode open runs it (initSchemaOnDB: a session pinned from
// the account's pool, schema.MigrateUpWithLock, MigrateUp). Both must report
// 0067's refused ALTER, not "pre-existing dirty tables", and leave the store
// as they found it, so an account with full rights then converges (AC-1,
// AC-2, AC-3). Migration bodies run one statement at a time, so the refused
// ALTER leaves its session usable and the tables 0067 created are reverted on
// that same session. The
// wedged_by_1_4_0 subtest starts from the leftovers a 1.4.0 pass left behind
// and proves one pass by the same account discards them, re-runs 0067, and
// cleans up after it again.
func TestMigrateWithoutAlterRevertsTheFailedStep(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)
	schema.SetLocalMigrateConsent(true)
	t.Cleanup(func() { schema.SetLocalMigrateConsent(false) })

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	t.Run("two_passes_then_admin", func(t *testing.T) {
		s := newLeastPrivilegeStore(t, ctx)
		for _, pass := range []string{"first pass", "second pass"} {
			_, err := initSchemaOnDB(ctx, s.restrictedDB)
			assertDenied(t, pass, err)
		}
		s.assertAsFound(t, ctx)

		if _, err := initSchemaOnDB(ctx, s.adminDB); err != nil {
			t.Fatalf("MigrateUp with full rights after the failed passes: %v", err)
		}
		if v := s.scalar(t, ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations AS OF 'HEAD'"); v != schema.LatestVersion() {
			t.Errorf("HEAD schema version after the admin pass = %d, want latest %d", v, schema.LatestVersion())
		}
		if status := s.committableStatus(t, ctx); len(status) != 0 {
			t.Errorf("committable dolt_status after the admin pass = %v, want a clean working set", status)
		}
	})

	t.Run("wedged_by_1_4_0", func(t *testing.T) {
		s := newLeastPrivilegeStore(t, ctx)
		for _, ddl := range []string{
			"CREATE TABLE IF NOT EXISTS issue_versions (issue_id VARCHAR(255) NOT NULL, revision BIGINT NOT NULL, epoch INT NOT NULL, durable_state JSON, change_actor VARCHAR(255), change_agent VARCHAR(255), change_message TEXT, change_at DATETIME NOT NULL, removed_at DATETIME, removed_reason VARCHAR(255), PRIMARY KEY (issue_id, revision))",
			"CREATE TABLE IF NOT EXISTS store_epoch (id TINYINT(1) NOT NULL DEFAULT 1, epoch INT NOT NULL DEFAULT 1, bumped_at DATETIME, bumped_reason VARCHAR(255), PRIMARY KEY (id), CONSTRAINT ck_store_epoch_singleton CHECK (id = 1))",
		} {
			if _, err := s.admin.ExecContext(ctx, ddl); err != nil {
				t.Fatalf("leave 0067's leftover: %v", err)
			}
		}
		_, err := initSchemaOnDB(ctx, s.restrictedDB)
		assertDenied(t, "pass over the leftovers", err)
		s.assertAsFound(t, ctx)
	})
}
