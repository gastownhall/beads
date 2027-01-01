//go:build cgo

package embeddeddolt_test

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/depid"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestEmbeddedMigrateRepairedDependenciesIDColumnCommitsAtomicallyWithVersion53_4690
// is the atomicity regression for the migration-chain-hardening branch's
// finding #6: preMigrationRepair (registered for main-source version 53,
// see internal/storage/schema/migration_repairs.go's ensureDependenciesIDColumn,
// #4690) can itself mutate a synced table -- ALTER TABLE dependencies ADD
// COLUMN id / MODIFY ... NOT NULL / ADD PRIMARY KEY. Before the fix,
// runMigrations snapshotted the "before" dirty-table state AFTER the repair
// ran, so the repair's own mutation to `dependencies` was misclassified as
// pre-existing dirt to exclude from version 53's per-step commit: the cursor
// row for v53 would land in one Dolt commit while the repaired
// `dependencies` table sat uncommitted in the working set, picked up (if at
// all) only by MigrateUp's much-later end-of-pass catch-all commit. A
// process killed anywhere between the v53 step-commit and that later commit
// would leave committed history claiming v53 applied while
// dependencies.id was never durably recorded -- and the repair cannot
// re-run to fix it, because its version is no longer pending once the
// cursor row is committed.
//
// The fix (schema.go's runMigrations) snapshots dirty tables BEFORE calling
// preMigrationRepair, not after, so the repair's mutations are attributed to
// version 53's own step and land in the SAME atomic commit as its cursor
// row. This test proves that directly: fault-inject a "kill" immediately
// after version 53's step-commit (the same seam #4566's self-heal tests use)
// and read dependencies back AS OF HEAD -- the commit the fault fires right
// after -- to prove the repaired column is already durably there, not
// stranded in a working set the injected kill would otherwise lose.
func TestEmbeddedMigrateRepairedDependenciesIDColumnCommitsAtomicallyWithVersion53_4690(t *testing.T) {
	requireEmbedded(t)
	ctx := t.Context()
	dataDir := seedMainSchemaAt(t, ctx, 52)

	conn, closeConn := openPinnedConn(t, ctx, dataDir)
	// Reproduce #4690: dependencies already in split-target/content-derived-
	// key shape (0043 has run, so the uk_dep_* unique keys are present) but
	// its surrogate id column and primary key are gone -- a different
	// historical migration path than this repo's 0043, which adds them.
	//
	// The foreign keys come off first and go back last, as
	// migrations/README.md says ("A foreign key holds its backing index
	// hostage"). 0043 re-adds them with FOREIGN_KEY_CHECKS off, so Dolt has
	// recorded no backing index for them, and it refuses DROP PRIMARY KEY
	// while a foreign key is declared that way (Error 1553). On the 2.6.0
	// engine 0046's "UPDATE issues SET is_blocked = 0" recorded the index as a
	// side effect, which is the only reason the bare drop used to pass here;
	// on 2.8.0 an UPDATE does that only when it changes a foreign key's own
	// columns, so a store seeded at 52 and never written still has none.
	for _, stmt := range []string{
		"ALTER TABLE dependencies DROP FOREIGN KEY fk_dep_issue",
		"ALTER TABLE dependencies DROP FOREIGN KEY fk_dep_issue_target",
		"ALTER TABLE dependencies DROP PRIMARY KEY",
		"ALTER TABLE dependencies DROP COLUMN id",
		"ALTER TABLE dependencies ADD CONSTRAINT fk_dep_issue FOREIGN KEY (issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE",
		"ALTER TABLE dependencies ADD CONSTRAINT fk_dep_issue_target FOREIGN KEY (depends_on_issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE",
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			closeConn()
			t.Fatalf("reproduce #4690 (%s): %v", stmt, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_ADD('-A')"); err != nil {
		closeConn()
		t.Fatalf("stage dependencies drop: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-m', 'test: reproduce #4690 missing dependencies.id')"); err != nil {
		closeConn()
		t.Fatalf("commit dependencies drop: %v", err)
	}
	closeConn()

	const killAfter = 53
	restore := schema.SetMigrateStepFaultHookForTest(func(_ context.Context, _ schema.DBConn, version int) error {
		if version == killAfter {
			return fmt.Errorf("injected fault: process killed after migration %d", killAfter)
		}
		return nil
	})
	defer restore()

	conn2, closeConn2 := openPinnedConn(t, ctx, dataDir)
	_, err := schema.MigrateUp(ctx, conn2)
	if err == nil || !strings.Contains(err.Error(), "injected fault") {
		closeConn2()
		t.Fatalf("MigrateUp err = %v, want the injected fault after migration %d", err, killAfter)
	}

	// The repair's dependencies.id ALTER/MODIFY/ADD PRIMARY KEY ran as part
	// of version 53's pre-migration repair. Prove it committed ATOMICALLY
	// with the v53 cursor row -- not left dangling in the (possibly still
	// dirty) working set for a commit that never happens, since the process
	// was "killed" right here -- by reading it back AS OF the HEAD commit.
	rows, err := conn2.QueryContext(ctx, "SELECT * FROM dependencies AS OF 'HEAD' LIMIT 0")
	if err != nil {
		closeConn2()
		t.Fatalf("query dependencies AS OF HEAD: %v", err)
	}
	cols, err := rows.Columns()
	rows.Close()
	if err != nil {
		closeConn2()
		t.Fatalf("read dependencies columns AS OF HEAD: %v", err)
	}
	hasID := false
	for _, c := range cols {
		if c == "id" {
			hasID = true
		}
	}
	if !hasID {
		closeConn2()
		t.Fatal("dependencies.id missing AS OF HEAD after the v53 step-commit and injected fault: " +
			"the repair mutation was not committed atomically with the v53 cursor row (the #6 atomicity gap)")
	}

	var committedVersion int
	if err := conn2.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version),0) FROM schema_migrations AS OF 'HEAD'").Scan(&committedVersion); err != nil {
		closeConn2()
		t.Fatalf("read committed schema version: %v", err)
	}
	if committedVersion != killAfter {
		closeConn2()
		t.Fatalf("committed schema version AS OF HEAD = %d, want %d (the step the fault fires right after)",
			committedVersion, killAfter)
	}

	// Close this connection and restore the fault hook BEFORE opening the
	// retry connection: MigrateUp's advisory lock is scoped to the
	// connection that acquired it, and leaving conn2 open while conn3
	// attempts the same lock deadlocks the retry (matches the established
	// #4566 self-heal pattern in migrate_selfheal_test.go).
	closeConn2()
	restore()

	// A plain retry (the #4566 supervisor contract) converges with no manual
	// commit, ending fully backfilled, keyed, and clean.
	conn3, closeConn3 := openPinnedConn(t, ctx, dataDir)
	defer closeConn3()
	if _, err := schema.MigrateUp(ctx, conn3); err != nil {
		t.Fatalf("retry MigrateUp: %v", err)
	}
	if v := currentMainVersion(t, ctx, conn3); v != schema.LatestVersion() {
		t.Fatalf("schema version after retry = %d, want latest %d", v, schema.LatestVersion())
	}
	if dirty := dirtyTableNames(t, ctx, conn3); len(dirty) != 0 {
		t.Fatalf("working set after retry is dirty: %v, want clean", dirty)
	}
	var stillNull int
	if err := conn3.QueryRowContext(ctx, "SELECT COUNT(*) FROM dependencies WHERE id IS NULL").Scan(&stillNull); err != nil {
		t.Fatalf("count NULL dependencies.id after retry: %v", err)
	}
	if stillNull != 0 {
		t.Fatalf("dependencies rows with NULL id after retry = %d, want 0", stillNull)
	}
}

// TestEmbeddedMigrateRekeysDependenciesFromAnotherPrimaryKeyWithUnresolvedForeignKeys_4690
// covers the other branch of the same pre-0053 repair: dependencies keyed on
// columns other than id, whose primary key the repair has to drop before id
// can take its place.
//
// 0043 re-adds fk_dep_issue and fk_dep_issue_target with FOREIGN_KEY_CHECKS
// off. Dolt records no backing index for a key added that way until a
// statement that checks it runs, and until then it refuses DROP PRIMARY KEY on
// the table (Error 1553), however else the table is indexed. The fixture
// re-adds the keys the same way, after its last write to dependencies, and
// leaves an edge in the table so that the repair's backfill runs. On the 2.6.0
// engine any UPDATE of issues or dependencies recorded the index, the
// backfill's included, which is why the repair's bare DROP PRIMARY KEY passed
// there. On 2.8.0 the backfill's UPDATE records nothing, because it sets only
// id, and migration 0053 failed at open. The repair now drops the foreign keys
// around the primary-key swap.
//
// Two shapes: id missing, as #4690 reported, and id present but nullable and
// unset, as a repair killed right after its ADD COLUMN leaves it.
//
// The repair re-adds the keys with checks on, which refuses the whole
// statement over one edge naming an issue that does not exist, so it deletes
// those edges first. Two subtests seed one edge each key refuses: one with the
// keys as 0043 left them, and one with the keys already recorded, as a
// 2.6.0-era UPDATE leaves them. The bare drop passed on that second store and
// kept the edges, so a repair that re-adds the keys without the delete fails a
// store the bare drop migrated. An external edge, whose depends_on_issue_id is
// NULL, is refused by neither key and stays.
//
// After the migration the keys are recorded, not just declared: DROP PRIMARY
// KEY passes. An INSERT of an edge naming a missing issue cannot tell, because
// a checked INSERT refuses it whether the key is recorded or not.
func TestEmbeddedMigrateRekeysDependenciesFromAnotherPrimaryKeyWithUnresolvedForeignKeys_4690(t *testing.T) {
	requireEmbedded(t)
	idMissing := []string{"ALTER TABLE dependencies DROP COLUMN id"}
	for _, tc := range []struct {
		name    string
		reshape []string // runs once the foreign keys and the primary key are gone
		orphans bool     // seed an edge each key refuses, and an external edge
		record  bool     // record the keys' index after the unchecked re-add
	}{
		{name: "id missing", reshape: idMissing},
		{name: "id nullable and unset", reshape: []string{
			"ALTER TABLE dependencies MODIFY COLUMN id CHAR(36) NULL",
			"UPDATE dependencies SET id = NULL",
		}},
		{name: "edges naming a missing issue", reshape: idMissing, orphans: true},
		{name: "edges naming a missing issue under recorded keys", reshape: idMissing, orphans: true, record: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dataDir := seedMainSchemaAt(t, ctx, 52)

			const source, target, missing = "alt-pk-source", "alt-pk-target", "alt-pk-missing"
			conn, closeConn := openPinnedConn(t, ctx, dataDir)
			for _, id := range []string{source, target} {
				if _, err := conn.ExecContext(ctx,
					"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) "+
						"VALUES (?, ?, '', '', '', '', 'open', 2, 'task')", id, id); err != nil {
					closeConn()
					t.Fatalf("seed issue %s: %v", id, err)
				}
			}
			insertIssueEdges(t, ctx, conn, [][3]string{{source, target, "blocks"}})

			var stmts []string
			wantEdges := 1
			if tc.orphans {
				stmts = append(stmts,
					"INSERT INTO dependencies (id, issue_id, depends_on_external, type, created_by) "+
						"VALUES (UUID(), '"+source+"', 'external:alt-pk', 'related', 'fixture')",
					"SET FOREIGN_KEY_CHECKS = 0",
					"INSERT INTO dependencies (id, issue_id, depends_on_issue_id, type, created_by) "+
						"VALUES (UUID(), '"+missing+"', '"+target+"', 'blocks', 'fixture')",
					"INSERT INTO dependencies (id, issue_id, depends_on_issue_id, type, created_by) "+
						"VALUES (UUID(), '"+target+"', '"+missing+"', 'blocks', 'fixture')",
					"SET FOREIGN_KEY_CHECKS = 1",
				)
				wantEdges = 2
			}
			stmts = append(stmts,
				"ALTER TABLE dependencies DROP FOREIGN KEY fk_dep_issue",
				"ALTER TABLE dependencies DROP FOREIGN KEY fk_dep_issue_target",
				"ALTER TABLE dependencies DROP PRIMARY KEY",
			)
			stmts = append(stmts, tc.reshape...)
			stmts = append(stmts,
				"ALTER TABLE dependencies ADD PRIMARY KEY (issue_id, type)",
				"SET FOREIGN_KEY_CHECKS = 0",
				"ALTER TABLE dependencies ADD CONSTRAINT fk_dep_issue FOREIGN KEY (issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE",
				"ALTER TABLE dependencies ADD CONSTRAINT fk_dep_issue_target FOREIGN KEY (depends_on_issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE",
				"SET FOREIGN_KEY_CHECKS = 1",
			)
			if tc.record {
				// An UPDATE of the keys' columns records both keys and checks no
				// row it leaves alone. The swap the repair used to run passes
				// on the table that results, which proves the keys recorded.
				stmts = append(stmts,
					"UPDATE dependencies SET issue_id = issue_id, depends_on_issue_id = depends_on_issue_id WHERE issue_id = '"+source+"'",
					"ALTER TABLE dependencies DROP PRIMARY KEY, ADD PRIMARY KEY (issue_id, type)",
				)
			}
			for _, stmt := range stmts {
				if _, err := conn.ExecContext(ctx, stmt); err != nil {
					closeConn()
					t.Fatalf("reshape dependencies (%s): %v", stmt, err)
				}
			}
			commitFixture(t, ctx, conn, "test: dependencies keyed on (issue_id, type), foreign keys added unchecked")
			closeConn()

			conn2, closeConn2 := openPinnedConn(t, ctx, dataDir)
			defer closeConn2()
			// The repair reports what it deleted on the standard logger.
			var logged bytes.Buffer
			origLog := log.Writer()
			log.SetOutput(&logged)
			_, err := schema.MigrateUp(ctx, conn2)
			log.SetOutput(origLog)
			if err != nil {
				t.Fatalf("MigrateUp: %v\nlogged:\n%s", err, logged.String())
			}
			if v := currentMainVersion(t, ctx, conn2); v != schema.LatestVersion() {
				t.Fatalf("schema version = %d, want latest %d", v, schema.LatestVersion())
			}
			if dirty := dirtyTableNames(t, ctx, conn2); len(dirty) != 0 {
				t.Fatalf("working set after MigrateUp is dirty: %v, want clean", dirty)
			}

			rows, err := conn2.QueryContext(ctx, `
				SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE
				WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND CONSTRAINT_NAME = 'PRIMARY'
				ORDER BY ORDINAL_POSITION`)
			if err != nil {
				t.Fatalf("read the dependencies primary key: %v", err)
			}
			var pkCols []string
			for rows.Next() {
				var col string
				if err := rows.Scan(&col); err != nil {
					rows.Close()
					t.Fatalf("scan a dependencies primary key column: %v", err)
				}
				pkCols = append(pkCols, col)
			}
			if err := rows.Close(); err != nil {
				t.Fatalf("close the dependencies primary key rows: %v", err)
			}
			if strings.Join(pkCols, ",") != "id" {
				t.Fatalf("dependencies primary key = %v, want [id]", pkCols)
			}

			if n := scalarInt(t, ctx, conn2, `
				SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS
				WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND CONSTRAINT_TYPE = 'FOREIGN KEY'
				  AND CONSTRAINT_NAME IN ('fk_dep_issue', 'fk_dep_issue_target')`); n != 2 {
				t.Fatalf("dependencies declares %d of fk_dep_issue and fk_dep_issue_target, want both", n)
			}
			var gotID string
			if err := conn2.QueryRowContext(ctx,
				"SELECT id FROM dependencies WHERE issue_id = ? AND depends_on_issue_id = ?", source, target).Scan(&gotID); err != nil {
				t.Fatalf("read the seeded edge: %v", err)
			}
			if want := depid.New(source, target); gotID != want {
				t.Fatalf("seeded edge id = %q, want the deterministic %q", gotID, want)
			}
			if n := scalarInt(t, ctx, conn2, "SELECT COUNT(*) FROM dependencies"); n != wantEdges {
				t.Fatalf("dependencies rows = %d, want the %d seeded edge(s) that name existing issues", n, wantEdges)
			}
			if tc.orphans {
				if n := scalarInt(t, ctx, conn2,
					"SELECT COUNT(*) FROM dependencies WHERE issue_id = ? AND depends_on_external = 'external:alt-pk'", source); n != 1 {
					t.Fatalf("external edges from %s = %d, want the seeded one kept", source, n)
				}
				for _, notice := range []string{
					"deleted 1 dependencies row(s) whose issue_id names an issue that does not exist, which fk_dep_issue refuses",
					"deleted 1 dependencies row(s) whose depends_on_issue_id names an issue that does not exist, which fk_dep_issue_target refuses",
				} {
					if !strings.Contains(logged.String(), notice) {
						t.Fatalf("MigrateUp logged %q, want it to report %q", logged.String(), notice)
					}
				}
			}

			// The re-added keys refuse an edge naming a missing issue.
			for _, orphan := range []struct{ key, stmt string }{
				{"fk_dep_issue", "INSERT INTO dependencies (id, issue_id, depends_on_external, type, created_by) " +
					"VALUES (UUID(), '" + missing + "', 'external:alt-pk-insert', 'blocks', 'fixture')"},
				{"fk_dep_issue_target", "INSERT INTO dependencies (id, issue_id, depends_on_issue_id, type, created_by) " +
					"VALUES (UUID(), '" + source + "', '" + missing + "', 'blocks', 'fixture')"},
			} {
				_, err := conn2.ExecContext(ctx, orphan.stmt)
				if err == nil || !strings.Contains(err.Error(), "`"+orphan.key+"`") {
					t.Fatalf("insert of an edge naming a missing issue: err = %v, want %s to refuse it", err, orphan.key)
				}
			}
			// And they are recorded: a key re-added with checks off refuses this
			// with Error 1553, as it refused the repair's own swap.
			if _, err := conn2.ExecContext(ctx, "ALTER TABLE dependencies DROP PRIMARY KEY"); err != nil {
				t.Fatalf("DROP PRIMARY KEY after the repair: %v, want the re-added keys recorded", err)
			}
		})
	}
}

// TestEmbeddedMigrateRekeysDependenciesWhateverWroteLast_8931 runs the same
// pre-0053 primary-key swap over the table #8931 reports: dependencies keyed
// on (type, created_by, issue_id) with no id column and both foreign keys
// re-added with FOREIGN_KEY_CHECKS off, then one ordinary write, then the open.
//
// Which write records the keys' backing index depends on the engine, and the
// repair's bare DROP PRIMARY KEY failed with Error 1553 wherever none had. On
// the 2.6.0 engine that is the store with no write after the re-add and the
// store that only gained issues. From 2.8.0 the close of an issue records
// nothing either. The table holds no edge unless a case inserts one, so the
// repair's backfill has no row to fill and records nothing on any engine.
// Every case has to migrate, whatever wrote last.
func TestEmbeddedMigrateRekeysDependenciesWhateverWroteLast_8931(t *testing.T) {
	requireEmbedded(t)
	const seedIssues = "INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) " +
		"VALUES ('rekey-1', 'a', '', '', '', '', 'open', 2, 'task'), ('rekey-2', 'b', '', '', '', '', 'open', 2, 'task')"
	for _, tc := range []struct {
		name      string
		writes    []string // run after the unchecked re-add of the foreign keys
		wantEdges int
	}{
		{name: "no write"},
		{name: "issues inserted", writes: []string{seedIssues}},
		{name: "an issue closed", writes: []string{
			seedIssues,
			"UPDATE issues SET status = 'closed' WHERE id = 'rekey-1'",
		}},
		{name: "a dependency inserted", writes: []string{
			seedIssues,
			"INSERT INTO dependencies (issue_id, depends_on_issue_id, type, created_at, created_by, metadata) " +
				"VALUES ('rekey-1', 'rekey-2', 'blocks', NOW(), 'fixture', JSON_OBJECT())",
		}, wantEdges: 1},
		{name: "an issue deleted", writes: []string{
			seedIssues,
			"DELETE FROM issues WHERE id = 'rekey-2'",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dataDir := seedMainSchemaAt(t, ctx, 52)

			conn, closeConn := openPinnedConn(t, ctx, dataDir)
			stmts := []string{
				"ALTER TABLE dependencies DROP FOREIGN KEY fk_dep_issue",
				"ALTER TABLE dependencies DROP FOREIGN KEY fk_dep_issue_target",
				"ALTER TABLE dependencies DROP PRIMARY KEY",
				"ALTER TABLE dependencies DROP COLUMN id",
				"ALTER TABLE dependencies ADD PRIMARY KEY (type, created_by, issue_id)",
				"SET FOREIGN_KEY_CHECKS = 0",
				"ALTER TABLE dependencies ADD CONSTRAINT fk_dep_issue FOREIGN KEY (issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE",
				"ALTER TABLE dependencies ADD CONSTRAINT fk_dep_issue_target FOREIGN KEY (depends_on_issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE",
				"SET FOREIGN_KEY_CHECKS = 1",
			}
			stmts = append(stmts, tc.writes...)
			for _, stmt := range stmts {
				if _, err := conn.ExecContext(ctx, stmt); err != nil {
					closeConn()
					t.Fatalf("build the fixture (%s): %v", stmt, err)
				}
			}
			commitFixture(t, ctx, conn, "test: dependencies keyed on (type, created_by, issue_id), foreign keys added unchecked, one write")
			closeConn()

			conn2, closeConn2 := openPinnedConn(t, ctx, dataDir)
			defer closeConn2()
			if _, err := schema.MigrateUp(ctx, conn2); err != nil {
				t.Fatalf("MigrateUp: %v", err)
			}
			if v := currentMainVersion(t, ctx, conn2); v != schema.LatestVersion() {
				t.Fatalf("schema version = %d, want latest %d", v, schema.LatestVersion())
			}
			if dirty := dirtyTableNames(t, ctx, conn2); len(dirty) != 0 {
				t.Fatalf("working set after MigrateUp is dirty: %v, want clean", dirty)
			}
			const primaryKeyColumns = `
				SELECT COUNT(*) FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE
				WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND CONSTRAINT_NAME = 'PRIMARY'`
			if all, onID := scalarInt(t, ctx, conn2, primaryKeyColumns),
				scalarInt(t, ctx, conn2, primaryKeyColumns+" AND COLUMN_NAME = 'id'"); all != 1 || onID != 1 {
				t.Fatalf("dependencies primary key has %d column(s), %d of them id; want id alone", all, onID)
			}
			if n := scalarInt(t, ctx, conn2, `
				SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS
				WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND CONSTRAINT_TYPE = 'FOREIGN KEY'
				  AND CONSTRAINT_NAME IN ('fk_dep_issue', 'fk_dep_issue_target')`); n != 2 {
				t.Fatalf("dependencies declares %d of fk_dep_issue and fk_dep_issue_target, want both", n)
			}
			if n := scalarInt(t, ctx, conn2, "SELECT COUNT(*) FROM dependencies"); n != tc.wantEdges {
				t.Fatalf("dependencies rows = %d, want %d", n, tc.wantEdges)
			}
		})
	}
}
