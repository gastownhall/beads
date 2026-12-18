//go:build cgo

package embeddeddolt_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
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

// issueVersionsDDL and storeEpochDDL are 0067's CREATE TABLEs, verbatim from
// its frozen file: what a 1.4.0 pass refused on 0067's ALTER left behind.
const (
	issueVersionsDDL = `CREATE TABLE IF NOT EXISTS issue_versions (
    issue_id VARCHAR(255) NOT NULL,
    revision BIGINT NOT NULL,
    epoch INT NOT NULL,
    durable_state JSON,
    change_actor VARCHAR(255),
    change_agent VARCHAR(255),
    change_message TEXT,
    change_at DATETIME NOT NULL,
    removed_at DATETIME,
    removed_reason VARCHAR(255),
    PRIMARY KEY (issue_id, revision)
)`
	storeEpochDDL = `CREATE TABLE IF NOT EXISTS store_epoch (
    id TINYINT(1) NOT NULL DEFAULT 1,
    epoch INT NOT NULL DEFAULT 1,
    bumped_at DATETIME,
    bumped_reason VARCHAR(255),
    PRIMARY KEY (id),
    CONSTRAINT ck_store_epoch_singleton CHECK (id = 1)
)`
)

// leaveUnrecordedLeftovers creates 0067's two tables, uncommitted, on a store
// whose cursor is clean: the working set a 1.4.0 pass refused on 0067's ALTER
// left behind.
func leaveUnrecordedLeftovers(t *testing.T, ctx context.Context, conn *sql.Conn) {
	t.Helper()
	for _, ddl := range []string{issueVersionsDDL, storeEpochDDL} {
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("create leftover table: %v", err)
		}
	}
}

// captureStdLog redirects the standard logger, where the schema package
// reports what it did on the user's behalf, for the rest of the test.
func captureStdLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	origOut, origFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(origOut); log.SetFlags(origFlags) })
	return &buf
}

// TestEmbeddedMigrateDiscardsUnrecordedStepLeftovers is AC-5: a store at 66
// whose only dirt is 0067's two empty tables, absent at HEAD, with a clean
// cursor (what 1.4.0 left after a refused ALTER) converges on the next pass:
// the leftovers are discarded with a log line naming 0067 and both tables,
// 0067 re-runs, and its step commit carries both tables.
func TestEmbeddedMigrateDiscardsUnrecordedStepLeftovers(t *testing.T) {
	requireEmbedded(t)
	ctx := t.Context()
	dataDir := seedMainSchemaAt(t, ctx, failedStepVersion-1)
	conn, closeConn := openPinnedConn(t, ctx, dataDir)
	defer closeConn()
	leaveUnrecordedLeftovers(t, ctx, conn)
	logged := captureStdLog(t)

	if _, err := schema.MigrateUp(ctx, conn); err != nil {
		t.Fatalf("MigrateUp over 0067's leftovers: %v", err)
	}
	if v := headMainVersion(t, ctx, conn); v != schema.LatestVersion() {
		t.Errorf("HEAD schema version = %d, want latest %d", v, schema.LatestVersion())
	}
	if got := committableDirtyTables(t, ctx, conn); len(got) != 0 {
		t.Errorf("committable dirty tables after the pass = %v, want none", got)
	}
	step := stepCommitTables(t, ctx, conn, failedStepVersion)
	for _, table := range []string{"issue_versions", "store_epoch", "issues"} {
		if !slices.Contains(step, table) {
			t.Errorf("0067's step commit changed %v, want it to include %s", step, table)
		}
	}
	var line string
	for _, l := range strings.Split(logged.String(), "\n") {
		if strings.Contains(l, "never recorded it") {
			line = l
		}
	}
	for _, want := range []string{"0067", "issue_versions", "store_epoch"} {
		if !strings.Contains(line, want) {
			t.Errorf("discard log line %q lacks %q; log:\n%s", line, want, logged.String())
		}
	}
}

// leave0067Leftovers is leaveUnrecordedLeftovers that returns the tables it
// left.
func leave0067Leftovers(t *testing.T, ctx context.Context, conn *sql.Conn) []string {
	t.Helper()
	leaveUnrecordedLeftovers(t, ctx, conn)
	return []string{"issue_versions", "store_epoch"}
}

// seedFreshDatabase creates the embedded database testdb with no schema at
// all (main schema v0) and returns its data directory.
func seedFreshDatabase(t *testing.T, ctx context.Context) string {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), ".beads", "embeddeddolt")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	boot, bootCleanup, err := embeddeddolt.OpenSQL(ctx, dataDir, "", "")
	if err != nil {
		t.Fatalf("OpenSQL boot: %v", err)
	}
	defer func() { _ = bootCleanup() }()
	if _, err := boot.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS testdb"); err != nil {
		t.Fatalf("CREATE DATABASE: %v", err)
	}
	return dataDir
}

// TestEmbeddedMigrateKeepsLeftoversItCannotProve is AC-6: AC-5's leftover
// store changed in exactly one way is no longer provably one step's own
// debris, so the pass discards nothing and refuses with today's
// *DirtyTablesError, and the leftovers are still there, uncommitted. The same
// holds on a fresh database (schema v0) for an empty table 0001 creates: that
// dirt belongs to the fresh-bootstrap heal (gastownhall/beads#5012), which
// only the open that created the database may run.
func TestEmbeddedMigrateKeepsLeftoversItCannotProve(t *testing.T) {
	requireEmbedded(t)
	for _, tc := range []struct {
		name string
		// seed is the main schema version the store is committed at. 0 is a
		// fresh database with no schema (seedMainSchemaAt would migrate it
		// to the latest).
		seed int
		// leave creates the leftovers and returns their names; nil leaves
		// 0067's two tables.
		leave func(t *testing.T, ctx context.Context, conn *sql.Conn) []string
		// alter changes the leftover store in one way, after the leftovers exist.
		alter func(t *testing.T, ctx context.Context, conn *sql.Conn)
		want  []string
	}{
		{
			name: "a leftover holds a row",
			seed: failedStepVersion - 1,
			alter: func(t *testing.T, ctx context.Context, conn *sql.Conn) {
				mustExecOn(t, ctx, conn, "INSERT INTO store_epoch (id, epoch) VALUES (1, 1)")
			},
			want: []string{"issue_versions", "store_epoch"},
		},
		{
			name: "issues is also modified",
			seed: failedStepVersion - 1,
			alter: func(t *testing.T, ctx context.Context, conn *sql.Conn) {
				mustExecOn(t, ctx, conn,
					"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) "+
						"VALUES ('bd-user1', 'user row', '', '', '', '', 'open', 2, 'task')")
			},
			want: []string{"issue_versions", "issues", "store_epoch"},
		},
		{
			name:  "0067 is not the next step",
			seed:  failedStepVersion - 2,
			alter: func(*testing.T, context.Context, *sql.Conn) {},
			want:  []string{"issue_versions", "store_epoch"},
		},
		{
			name: "the cursor holds a row findStrandedStep rejects",
			seed: failedStepVersion - 1,
			alter: func(t *testing.T, ctx context.Context, conn *sql.Conn) {
				mustExecOn(t, ctx, conn, "INSERT INTO schema_migrations (version, content_hash) VALUES (?, ?)",
					failedStepVersion, strings.Repeat("0", 64))
			},
			// The working cursor now reads 67, so only 0068 onward is
			// pending, and of the leftovers only issue_versions is theirs.
			want: []string{"issue_versions"},
		},
		{
			name: "the ignored series also refuses",
			seed: failedStepVersion - 1,
			alter: func(t *testing.T, ctx context.Context, conn *sql.Conn) {
				// child_counters is committable and touched by the pending
				// ignored series (0002), and by no pending main migration.
				mustExecOn(t, ctx, conn,
					"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) "+
						"VALUES ('bd-parent', 'parent', '', '', '', '', 'open', 2, 'task')")
				mustExecOn(t, ctx, conn, "CALL DOLT_ADD('issues')")
				mustExecOn(t, ctx, conn, "CALL DOLT_COMMIT('-m', 'test: parent issue')")
				mustExecOn(t, ctx, conn, "INSERT INTO child_counters (parent_id, last_child) VALUES ('bd-parent', 3)")
			},
			want: []string{"child_counters", "issue_versions", "store_epoch"},
		},
		{
			// Another actor's empty, uncommitted issues table, not 0001's
			// schema, in a database this open did not create: 0001 creates
			// issues, so the table passes every check but the version's.
			name: "the database is fresh (schema v0)",
			seed: 0,
			leave: func(t *testing.T, ctx context.Context, conn *sql.Conn) []string {
				mustExecOn(t, ctx, conn, "CREATE TABLE issues (id INT PRIMARY KEY)")
				return []string{"issues"}
			},
			alter: func(*testing.T, context.Context, *sql.Conn) {},
			want:  []string{"issues"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var dataDir string
			if tc.seed == 0 {
				dataDir = seedFreshDatabase(t, ctx)
			} else {
				dataDir = seedMainSchemaAt(t, ctx, tc.seed)
			}
			conn, closeConn := openPinnedConn(t, ctx, dataDir)
			defer closeConn()
			leave := tc.leave
			if leave == nil {
				leave = leave0067Leftovers
			}
			leftovers := leave(t, ctx, conn)
			tc.alter(t, ctx, conn)
			logged := captureStdLog(t)

			_, err := schema.MigrateUp(ctx, conn)
			var dirty *schema.DirtyTablesError
			if !errors.As(err, &dirty) {
				t.Fatalf("MigrateUp err = %v, want *DirtyTablesError", err)
			}
			if !slices.Equal(dirty.Tables, tc.want) {
				t.Errorf("DirtyTablesError tables = %v, want %v", dirty.Tables, tc.want)
			}
			// Still an uncommitted new table: a discard the step then
			// re-created would pass a plain existence check.
			for _, table := range leftovers {
				if n := scalarInt(t, ctx, conn,
					"SELECT COUNT(*) FROM dolt_status WHERE table_name = ? AND status = 'new table'", table); n == 0 {
					t.Errorf("leftover %s is no longer an uncommitted new table: it was discarded", table)
				}
			}
			if strings.Contains(logged.String(), "never recorded it") {
				t.Errorf("the pass logged a discard:\n%s", logged.String())
			}
		})
	}
}
