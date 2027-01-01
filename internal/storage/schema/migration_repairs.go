package schema

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/steveyegge/beads/internal/storage/depid"
)

// Pre-migration repairs run immediately before a specific pending migration
// file is applied. Shipped migration files are frozen (see
// scripts/check-migration-hygiene.sh): editing one forks fresh clones from
// upgraded clones via the recorded content hash, and a bug that makes a
// migration FAIL on drifted databases cannot be fixed forward with a new
// migration either — the failing file aborts the pass before any later
// version runs. Repairing the drift in code, keyed to the pending version,
// is the only path that heals affected databases without touching shipped
// SQL. Precedent: ensureContentHashColumn, the aux row-id backfill.

// repairKey identifies a pre-migration repair by its migration source cursor
// table and the pending version it runs before.
type repairKey struct {
	cursorTable string
	version     int
}

// preMigrationRepairs is the registry of repairs that must run immediately
// before a specific migration file is applied. It is keyed rather than a switch
// so TestFrozenNonIdempotentMigrationsHaveRepairs can assert that every shipped
// migration whose frozen body cannot replay on its own (0040/0041, which write
// dolt_nonlocal_tables and self-commit) has a repair registered here.
var preMigrationRepairs = map[repairKey]func(context.Context, DBConn) error{
	{"schema_migrations", 40}:         repairPartial0040NonlocalInsert,
	{"schema_migrations", 41}:         repairPartial0041NonlocalDelete,
	{"schema_migrations", 47}:         ensureWispTablesForMixedBlockedRecompute,
	{"schema_migrations", 53}:         repairV53RigAndSplitTargets,
	{"schema_migrations", 58}:         repairWispDependenciesForwardShape,
	{"schema_migrations", 75}:         recordIsBlockedRepairOwed,
	{"ignored_schema_migrations", 7}:  ensureWispIsBlockedForRecompute,
	{"ignored_schema_migrations", 15}: ensureWispIsBlockedForRecompute,
	{"ignored_schema_migrations", 31}: seedEventsFromPreflipHistory,
	{"ignored_schema_migrations", 32}: repairIsBlockedFlags,
}

// preMigrationRepair dispatches any repair registered for (source, version).
func (m migrationSource) preMigrationRepair(ctx context.Context, db DBConn, version int) error {
	if repair, ok := preMigrationRepairs[repairKey{m.cursorTable, version}]; ok {
		return repair(ctx, db)
	}
	return nil
}

// repairV53RigAndSplitTargets is the pre-0053 repair: it backfills the issues
// rig/agent columns (#4502), the wisps late columns 0053 copies into issues
// (#6080), the wisp_dependencies split-target columns (#4555), and the
// dependencies id column that 0053 reads.
func repairV53RigAndSplitTargets(ctx context.Context, db DBConn) error {
	if err := ensureIssuesRigColumns(ctx, db); err != nil {
		return err
	}
	if err := ensureWispsLateColumns(ctx, db); err != nil {
		return err
	}
	if err := ensureWispDependenciesSplitTargets(ctx, db); err != nil {
		return err
	}
	return ensureDependenciesIDColumn(ctx, db)
}

// The four dolt_nonlocal_tables rows migration 0040 inserts (and migration 0041
// clears). Kept as a single source of truth for the version-40/41 replay
// repairs, which normalise the table to the exact state each shipped
// (content-hashed, un-editable) migration body expects before it runs.
const nonlocalTablesName = "dolt_nonlocal_tables"
const nonlocalFrozenRowsInList = "('wisps', 'wisp_*', 'repo_mtimes', 'local_metadata')"
const nonlocalFrozenRowsValues = "('wisps', 'main', 'immediate'), ('wisp_*', 'main', 'immediate'), " +
	"('repo_mtimes', 'main', 'immediate'), ('local_metadata', 'main', 'immediate')"

// commitNonlocalRepair commits a version-40/41 repair's edit to
// dolt_nonlocal_tables, staging that table BY NAME rather than with
// DOLT_COMMIT('-Am', ...). The scoping is load-bearing: on the bounded-migrate
// path (upTo != 0, where per-step commit is off) migrations 1..upTo sit
// uncommitted in the working set while the repair runs, and an "add all"
// commit here would sweep all of them into a repair-labeled commit. Staging
// only the table the repair touched leaves the rest of the working set exactly
// as the pass expects to find it. --skip-empty keeps the commit a clean no-op
// if the edit staged nothing.
func commitNonlocalRepair(ctx context.Context, db DBConn, message string) error {
	return commitScopedTableChange(ctx, db, nonlocalTablesName, message)
}

// commitScopedTableChange stages exactly one table by name and commits it.
// Both the version-40/41 repairs and the #4356 untrack reconcile need the same
// thing — a labeled commit that carries their table and nothing else — for the
// same two reasons, so the recipe lives here rather than in each of them:
// DOLT_COMMIT('-Am', …) would sweep an unrelated working set into a
// repair-labeled commit, and --skip-empty keeps a replay a clean no-op instead
// of dying on "nothing to commit".
//
// It does NOT clear the staging area; a caller with anything possibly staged
// must unstage first (see unstagePreExistingTables).
//
// The unforced DOLT_ADD is the right default — it keeps a clone-local table
// out of a repair-labeled commit — but it is WRONG for a table whose own name
// matches a seeded dolt_ignore pattern; such a caller must use
// commitScopedIgnoredTableChange instead.
func commitScopedTableChange(ctx context.Context, db DBConn, table, message string) error {
	return stageAndCommitScoped(ctx, db, "CALL DOLT_ADD(?)", message, table)
}

// commitScopedTablesChange is commitScopedTableChange for a repair whose change
// spans several tables that must land in one commit: it stages each named
// table, unforced, and commits them together.
func commitScopedTablesChange(ctx context.Context, db DBConn, message string, tables ...string) error {
	return stageAndCommitScoped(ctx, db, "CALL DOLT_ADD(?)", message, tables...)
}

// commitScopedIgnoredTableChange is commitScopedTableChange for the one caller
// whose table name matches a pattern in doltIgnorePatterns: the #4356 untrack
// scratch, which "__temp__%" covers.
//
// Forcing is not optional there. Unforced staging filters ignore-matched names
// out of the staging list SILENTLY (no error), and the filter classifies purely
// by pattern without ever consulting HEAD — so a table that IS committed at HEAD
// is dropped exactly like a fresh one. --skip-empty then turns the empty staged
// diff into a successful no-op, and the caller's uncommitted delete delta
// survives forever: dolt refuses a pull on any non-add unstaged delta whether or
// not it is ignore-matched, so the store stays wedged while dolt_status hides
// the cause.
//
// Scoping still holds: '-f' widens WHICH names may be staged, never HOW MANY,
// so this stages exactly the one table named. Like its unforced twin it does not
// clear the staging area.
func commitScopedIgnoredTableChange(ctx context.Context, db DBConn, table, message string) error {
	return stageAndCommitScoped(ctx, db, "CALL DOLT_ADD('-f', ?)", message, table)
}

// stageAndCommitScoped is the shared body of the scoped-commit helpers.
// They differ only in whether stageSQL forces past the dolt_ignore filter.
func stageAndCommitScoped(ctx context.Context, db DBConn, stageSQL, message string, tables ...string) error {
	for _, table := range tables {
		if err := DrainCall(ctx, db, stageSQL, table); err != nil {
			return fmt.Errorf("staging %s: %w", table, err)
		}
	}
	return DrainCall(ctx, db, "CALL DOLT_COMMIT('-m', ?, '--skip-empty')", message)
}

// anyNonlocalFrozenRowPresent reports whether any of 0040's four
// dolt_nonlocal_tables rows currently exists (in the working set), the signal
// the version-40/41 repairs use to decide whether a heal is needed. Guarding on
// it keeps both repairs a strict no-op on the common (non-partial) path, so a
// fresh init reaches 0040/0041 having done no repair work at all — the repairs
// only ever touch a database that actually took the partial-apply brick.
func anyNonlocalFrozenRowPresent(ctx context.Context, db DBConn) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM dolt_nonlocal_tables WHERE table_name IN "+nonlocalFrozenRowsInList).Scan(&count); err != nil {
		return false, fmt.Errorf("counting nonlocal frozen rows: %w", err)
	}
	return count > 0, nil
}

// repairPartial0040NonlocalInsert heals a partially-applied migration 0040 so
// its shipped body can replay. 0040 bare-INSERTs four dolt_nonlocal_tables rows,
// each paired with its own CALL DOLT_COMMIT. Over a shared sql-server a transient
// ("busy buffer" -> "bad connection") can leave some rows committed while the
// schema_migrations version row never records, so the init retry loop re-runs
// 0040 from the top and the bare INSERT dies on "duplicate primary key given:
// [wisps]", bricking the database. 0040 is a shipped, content-hashed migration
// and cannot be edited (see the file header), so instead clear any of those four
// rows before the replay and commit the removal, leaving 0040's INSERT+COMMIT
// pairs a clean, real diff. No-op when 0040 never partially applied.
func repairPartial0040NonlocalInsert(ctx context.Context, db DBConn) error {
	present, err := anyNonlocalFrozenRowPresent(ctx, db)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if _, err := db.ExecContext(ctx,
		"DELETE FROM dolt_nonlocal_tables WHERE table_name IN "+nonlocalFrozenRowsInList); err != nil {
		return fmt.Errorf("clearing partial 0040 nonlocal rows: %w", err)
	}
	if err := commitNonlocalRepair(ctx, db,
		"repair: clear partial 0040 nonlocal rows before replay"); err != nil {
		return fmt.Errorf("committing 0040 nonlocal repair: %w", err)
	}
	return nil
}

// repairPartial0041NonlocalDelete heals a partially-applied migration 0041 so
// its shipped body can replay. 0041 begins by clearing dolt_nonlocal_tables and
// committing ("disable nonlocal tables for fk migrations"). If a transient
// interrupts 0041 after that commit but before its version row records, the
// retry re-runs 0041 against an already-empty table: the DELETE stages nothing
// and the paired DOLT_COMMIT (no --skip-empty in the shipped bytes) fails with
// "nothing to commit". Restore the pre-0041 invariant — the four rows 0040
// leaves — so the frozen DELETE+COMMIT has a real diff again. No-op when those
// rows are already present (the common path).
func repairPartial0041NonlocalDelete(ctx context.Context, db DBConn) error {
	present, err := anyNonlocalFrozenRowPresent(ctx, db)
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	if _, err := db.ExecContext(ctx,
		"INSERT IGNORE INTO dolt_nonlocal_tables (table_name, target_ref, options) VALUES "+nonlocalFrozenRowsValues); err != nil {
		return fmt.Errorf("restoring pre-0041 nonlocal rows: %w", err)
	}
	if err := commitNonlocalRepair(ctx, db,
		"repair: restore pre-0041 nonlocal rows before replay"); err != nil {
		return fmt.Errorf("committing 0041 nonlocal repair: %w", err)
	}
	return nil
}

// ensureWispTablesForMixedBlockedRecompute repairs #4695 (and the identical
// #4176 clone-skew shape): migration 0047's final recompute block joins
// wisps/wisp_dependencies unconditionally in a WITH RECURSIVE UPDATE. Those
// tables are dolt_ignore'd (0019_wisps_dolt_ignore,
// 0040_ignored_tables_also_nonlocal_tables), so they never sync to a clone,
// and MigrateUp runs the main sequence (which reaches 0047) before the
// ignored sequence that (re)creates them locally. Any clone whose
// schema_migrations cursor arrives below the binary's latest -- the normal
// window right after a schema bump, before every producer has re-pushed, and
// also how a pre-1.0 database's stale cursor numbering can treat the main
// 0020/0021 wisp-creating migrations as already applied -- reaches 0047 with
// the wisp tables altogether missing: "Error 1146: table not found: wisps".
//
// 0047's own SQL is frozen (already shipped, content-hashed); create the
// tables here if they are entirely missing. An empty wisps/wisp_dependencies
// pair makes 0047's recompute a correct no-op (there are no wisps yet to
// consider), and the ignored sequence that runs after all main migrations
// complete simply finds the tables already present. If wisp_dependencies
// already exists (e.g. a local ignored-migration cursor that has not yet
// caught up) but lacks the split target columns 0047 also reads, reuse
// ensureWispDependenciesSplitTargets -- the same repair migration 0053
// already relies on.
//
// The created shape must be forward-canonical, not the original 0020/0021
// content: this repair fires at v47, but the SAME empty tables then ride
// through every later main migration in the same pass, including 0053 --
// which INSERTs wisps.no_history/started_at into issues (added by 0023/0027,
// after 0020) and, on a database whose local wisp_dependencies predates
// 0022, expects idx_wisp_dep_type to already exist. Creating the 0020/0021-era
// shape here is exactly the #4695 bug shape one migration later: a real
// production repro hit "table not found: wisps" at 0047 and "unknown column
// no_history" at 0053 back to back (see the failed-workaround log in #4695).
// wispsTableDDLForMigration0047 / wispDependenciesTableDDLForMigration0047
// below are therefore the full shape as of immediately before 0053 runs --
// every column/index any main migration <=52 adds to these tables -- verified
// by building a bounded fresh chain (migrations 1..52 only) and comparing
// against SHOW CREATE TABLE, not by manual inspection. Nothing from 54/55
// (lease columns added then removed again) or 56 belongs here.
func ensureWispTablesForMixedBlockedRecompute(ctx context.Context, db DBConn) error {
	hasWisps, err := schemaTableExists(ctx, db, "wisps")
	if err != nil {
		return fmt.Errorf("checking wisps table: %w", err)
	}
	if !hasWisps {
		if _, err := db.ExecContext(ctx, wispsTableDDLForMigration0047); err != nil {
			return fmt.Errorf("creating wisps for migration 0047: %w", err)
		}
	}

	hasWispDeps, err := schemaTableExists(ctx, db, "wisp_dependencies")
	if err != nil {
		return fmt.Errorf("checking wisp_dependencies table: %w", err)
	}
	if !hasWispDeps {
		if _, err := db.ExecContext(ctx, wispDependenciesTableDDLForMigration0047); err != nil {
			return fmt.Errorf("creating wisp_dependencies for migration 0047: %w", err)
		}
		return nil
	}

	return ensureWispDependenciesSplitTargets(ctx, db)
}

// ensureWispIsBlockedForRecompute repairs a drift shape in ignored/0006's own
// guard: it no-ops (SELECT 1) when wisps does not exist yet at the moment it
// runs, and once the ignored cursor advances past 6 that migration is never
// pending again (pending = version > MAX(cursor); a missing low-numbered row
// does not lower the high-water mark). wisps can be materialized without
// is_blocked several ways -- ignored/0001's own CREATE-then-RENAME leaves an
// existing wisps table untouched, and the main-side 0047 repair above
// creates wisps at the wispsTableDDLForMigration0047 shape, which has no
// is_blocked column, whenever the main pass reaches version 47 with wisps
// entirely missing. Whichever path, a clone that ends up there permanently
// lacks the column, and BOTH ignored/0007 and ignored/0015's frozen
// recomputes (each an UPDATE against wisps.is_blocked) hard-fail with
// "column 'is_blocked' could not be found in any table in scope", masking
// the real defect behind a generic-looking SQL error.
//
// A cursor-6 clone is the sharper case: it reaches 0007 first, and 0007's
// hard-fail aborts the pass before any later file -- including 0015 -- ever
// runs. Registering this repair only at {ignored_schema_migrations, 15}
// left such a clone permanently unrecoverable: every pass re-hits 0007's
// hard-fail before it can advance far enough to reach the version-15 entry
// at all. Both 0007 and 0015's shipped bodies are frozen and content-hashed
// like the repairs above, so neither can be fixed forward with a new
// migration either. Registering this same function at BOTH
// {ignored_schema_migrations, 7} and {ignored_schema_migrations, 15} runs it
// immediately before either frozen file's own SQL, self-healing a clone
// stuck at either cursor position. The repair is idempotent -- each of its
// two steps re-probes the live schema and no-ops once its target already
// exists -- so hitting it twice in one pass (once before 0007, again before
// 0015) or on a later already-healed pass merely re-confirms the column and
// index are present rather than re-adding them. It mirrors ignored/0006's
// own two statements so a clone that never ran 0006 to completion still
// ends up in the shape 0006 would have produced.
func ensureWispIsBlockedForRecompute(ctx context.Context, db DBConn) error {
	hasWisps, err := schemaTableExists(ctx, db, "wisps")
	if err != nil {
		return fmt.Errorf("checking wisps table: %w", err)
	}
	if !hasWisps {
		return nil
	}
	if err := ensureWispIsBlockedColumn(ctx, db); err != nil {
		return err
	}
	return ensureWispIsBlockedIndex(ctx, db)
}

// ensureWispIsBlockedColumn is ignored/0006's ADD COLUMN statement,
// translated to Go for a clone that reached this repair without it.
func ensureWispIsBlockedColumn(ctx context.Context, db DBConn) error {
	hasColumn, err := schemaColumnExists(ctx, db, "wisps", "is_blocked")
	if err != nil {
		return fmt.Errorf("checking wisps.is_blocked column: %w", err)
	}
	if hasColumn {
		return nil
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE wisps ADD COLUMN is_blocked TINYINT(1) NOT NULL DEFAULT 0"); err != nil {
		return fmt.Errorf("adding wisps.is_blocked: %w", err)
	}
	return nil
}

// ensureWispIsBlockedIndex is ignored/0006's CREATE INDEX statement,
// translated to Go alongside ensureWispIsBlockedColumn above.
func ensureWispIsBlockedIndex(ctx context.Context, db DBConn) error {
	hasIndex, err := schemaIndexExists(ctx, db, "wisps", "idx_wisps_is_blocked")
	if err != nil {
		return fmt.Errorf("checking idx_wisps_is_blocked index: %w", err)
	}
	if hasIndex {
		return nil
	}
	if _, err := db.ExecContext(ctx, "CREATE INDEX idx_wisps_is_blocked ON wisps(is_blocked, status)"); err != nil {
		return fmt.Errorf("creating idx_wisps_is_blocked: %w", err)
	}
	return nil
}

// wispsTableDDLForMigration0047 is 0020_create_wisps.up.sql's shape plus every
// column a main migration <=52 subsequently adds to wisps: no_history (0023)
// and started_at (0027). wisps is dolt_ignore'd (never replicated), so
// creating it here when it is missing cannot fork any synced clone: the
// table itself is always clone-local by design, and the ignored sequence's
// own guarded create (ignored/0001: CREATE a __temp__wisps, then RENAME it
// to wisps only if wisps does not already exist, else DROP the temp table)
// simply takes the DROP branch once this has run.
const wispsTableDDLForMigration0047 = `CREATE TABLE IF NOT EXISTS wisps (
    id VARCHAR(255) PRIMARY KEY,
    content_hash VARCHAR(64),
    title VARCHAR(500) NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    design TEXT NOT NULL DEFAULT '',
    acceptance_criteria TEXT NOT NULL DEFAULT '',
    notes TEXT NOT NULL DEFAULT '',
    status VARCHAR(32) NOT NULL DEFAULT 'open',
    priority INT NOT NULL DEFAULT 2,
    issue_type VARCHAR(32) NOT NULL DEFAULT 'task',
    assignee VARCHAR(255),
    estimated_minutes INT,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    created_by VARCHAR(255) DEFAULT '',
    owner VARCHAR(255) DEFAULT '',
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    closed_at DATETIME,
    closed_by_session VARCHAR(255) DEFAULT '',
    external_ref VARCHAR(255),
    spec_id VARCHAR(1024),
    compaction_level INT DEFAULT 0,
    compacted_at DATETIME,
    compacted_at_commit VARCHAR(64),
    original_size INT,
    sender VARCHAR(255) DEFAULT '',
    ephemeral TINYINT(1) DEFAULT 0,
    wisp_type VARCHAR(32) DEFAULT '',
    pinned TINYINT(1) DEFAULT 0,
    is_template TINYINT(1) DEFAULT 0,
    mol_type VARCHAR(32) DEFAULT '',
    work_type VARCHAR(32) DEFAULT 'mutex',
    source_system VARCHAR(255) DEFAULT '',
    metadata JSON DEFAULT (JSON_OBJECT()),
    source_repo VARCHAR(512) DEFAULT '',
    close_reason TEXT DEFAULT '',
    event_kind VARCHAR(32) DEFAULT '',
    actor VARCHAR(255) DEFAULT '',
    target VARCHAR(255) DEFAULT '',
    payload TEXT DEFAULT '',
    await_type VARCHAR(32) DEFAULT '',
    await_id VARCHAR(255) DEFAULT '',
    timeout_ns BIGINT DEFAULT 0,
    waiters TEXT DEFAULT '',
    hook_bead VARCHAR(255) DEFAULT '',
    role_bead VARCHAR(255) DEFAULT '',
    agent_state VARCHAR(32) DEFAULT '',
    last_activity DATETIME,
    role_type VARCHAR(32) DEFAULT '',
    rig VARCHAR(255) DEFAULT '',
    due_at DATETIME,
    defer_until DATETIME,
    no_history TINYINT(1) DEFAULT 0,
    started_at DATETIME,
    INDEX idx_wisps_status (status),
    INDEX idx_wisps_priority (priority),
    INDEX idx_wisps_issue_type (issue_type),
    INDEX idx_wisps_assignee (assignee),
    INDEX idx_wisps_created_at (created_at),
    INDEX idx_wisps_spec_id (spec_id),
    INDEX idx_wisps_external_ref (external_ref)
);`

// wispDependenciesTableDDLForMigration0047 is the wisp_dependencies portion of
// 0021_create_wisp_auxiliary.up.sql's shape (the split-target shape, matching
// what 0047's own SQL reads: depends_on_issue_id / depends_on_wisp_id /
// depends_on_external) plus idx_wisp_dep_type (0022), the one index a main
// migration <=52 subsequently adds. Like wisps, wisp_dependencies is
// dolt_ignore'd and always clone-local.
const wispDependenciesTableDDLForMigration0047 = `CREATE TABLE IF NOT EXISTS wisp_dependencies (
    id CHAR(36) NOT NULL DEFAULT (UUID()) PRIMARY KEY,
    issue_id VARCHAR(255) NOT NULL,
    depends_on_issue_id VARCHAR(255) NULL,
    depends_on_wisp_id VARCHAR(255) NULL,
    depends_on_external VARCHAR(255) NULL,
    type VARCHAR(32) NOT NULL DEFAULT 'blocks',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    created_by VARCHAR(255) DEFAULT '',
    metadata JSON DEFAULT (JSON_OBJECT()),
    thread_id VARCHAR(255) DEFAULT '',
    UNIQUE KEY uk_wisp_dep_issue_target (issue_id, depends_on_issue_id),
    UNIQUE KEY uk_wisp_dep_wisp_target (issue_id, depends_on_wisp_id),
    UNIQUE KEY uk_wisp_dep_external_target (issue_id, depends_on_external),
    INDEX idx_wisp_dep_type (type),
    INDEX idx_wisp_dep_type_issue (type, depends_on_issue_id),
    INDEX idx_wisp_dep_type_wisp (type, depends_on_wisp_id),
    INDEX idx_wisp_dep_type_external (type, depends_on_external),
    CONSTRAINT fk_wisp_dep_issue FOREIGN KEY (issue_id) REFERENCES wisps(id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT fk_wisp_dep_wisp_target FOREIGN KEY (depends_on_wisp_id) REFERENCES wisps(id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT fk_wisp_dep_issue_target FOREIGN KEY (depends_on_issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT ck_wisp_dep_one_target CHECK ((depends_on_issue_id IS NOT NULL) + (depends_on_wisp_id IS NOT NULL) + (depends_on_external IS NOT NULL) = 1)
);`

// ensureDependenciesIDColumn repairs #4690: on a database where
// dependencies.id was never added (a different historical migration path
// than this repo's 0043_drop_dependencies_generated_column, which adds it --
// the same class of cross-clone content drift #4259's audit epic targets),
// migration 0053's rig-wisp repair blocks reference "dependencies(id, ...)"
// and "d.id" unconditionally and fail with "Unknown column 'id'" even with
// zero rig wisps to migrate.
//
// Restore the column and its key to 0043's exact canonical end state --
// "id CHAR(36) NOT NULL ... PRIMARY KEY" -- not just a plain NOT NULL column.
// 0053's own "REPLACE INTO dependencies (id, ...)" matches rows on the
// uk_dep_* natural-identity unique keys; an unkeyed id lets a REPLACE that
// hits a row whose old depends_on_wisp_id is NULL (so uk_dep_wisp_target
// doesn't match) fall through to INSERT, duplicating the edge under a new id
// while the stale row survives. Restoring id as the PRIMARY KEY is what makes
// REPLACE's own conflict detection do its job.
//
// This is deliberately re-entrant rather than a single "column present ->
// nil" gate: preMigrationRepair's mutations to a synced table like
// dependencies land in the same atomic per-step commit as migration 0053
// (see runMigrations' dirty-table-snapshot ordering), but a process killed
// mid-repair -- after ADD COLUMN, before the backfill or the key finishes --
// still needs the NEXT open's repair call to finish the job rather than
// short-circuit on "column exists". Every step below re-verifies its own
// target state instead of trusting an earlier step ran to completion.
func ensureDependenciesIDColumn(ctx context.Context, db DBConn) error {
	hasID, err := schemaColumnExists(ctx, db, "dependencies", "id")
	if err != nil {
		return fmt.Errorf("checking dependencies.id: %w", err)
	}
	if !hasID {
		if _, err := db.ExecContext(ctx, "ALTER TABLE dependencies ADD COLUMN id CHAR(36) NULL"); err != nil {
			return fmt.Errorf("adding dependencies.id for migration 0053: %w", err)
		}
	}

	if err := backfillDependenciesID(ctx, db); err != nil {
		return err
	}
	return ensureDependenciesIDPrimaryKey(ctx, db)
}

// backfillDependenciesID fills in any dependencies.id still NULL with
// depid.New(issue_id, target) -- the same deterministic id every insert path
// and the post-migration rekeyDependencyIDs pass use (dep_id_backfill.go) --
// so rows with real edges get a real, cross-clone-stable id rather than a
// throwaway placeholder, and rekeyDependencyIDs finds nothing left to correct
// afterwards. The `WHERE id IS NULL` scope (rather than every row) is what
// makes re-entry after a partial prior run cheap and idempotent: a row this
// function already backfilled, or one that already had an id, is untouched.
func backfillDependenciesID(ctx context.Context, db DBConn) error {
	rows, err := db.QueryContext(ctx, `
		SELECT issue_id, depends_on_issue_id, depends_on_wisp_id, depends_on_external
		FROM dependencies
		WHERE id IS NULL
	`)
	if err != nil {
		return fmt.Errorf("reading dependencies rows for migration 0053 id backfill: %w", err)
	}
	type edge struct {
		issueID                                              string
		dependsOnIssueID, dependsOnWispID, dependsOnExternal sql.NullString
	}
	var edges []edge
	for rows.Next() {
		var e edge
		if err := rows.Scan(&e.issueID, &e.dependsOnIssueID, &e.dependsOnWispID, &e.dependsOnExternal); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning dependencies row for migration 0053 id backfill: %w", err)
		}
		edges = append(edges, e)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating dependencies rows for migration 0053 id backfill: %w", err)
	}
	_ = rows.Close()

	for _, e := range edges {
		target := firstNonNullString(e.dependsOnIssueID, e.dependsOnWispID, e.dependsOnExternal)
		if target == "" {
			// ck_dep_one_target (0041) should make a targetless row
			// unreachable; if one exists anyway, leave its id NULL here --
			// ensureDependenciesIDPrimaryKey below checks for exactly this
			// and fails loudly with an actionable count instead of letting a
			// blind MODIFY ... NOT NULL hard-fail on it, or silently keying
			// the table while pretending the row doesn't exist.
			continue
		}
		id := depid.New(e.issueID, target)
		if _, err := db.ExecContext(ctx, `
			UPDATE dependencies SET id = ?
			WHERE issue_id = ?
			  AND depends_on_issue_id <=> ?
			  AND depends_on_wisp_id <=> ?
			  AND depends_on_external <=> ?
		`, id, e.issueID, e.dependsOnIssueID, e.dependsOnWispID, e.dependsOnExternal); err != nil {
			return fmt.Errorf("backfilling dependencies.id for migration 0053: %w", err)
		}
	}
	return nil
}

// ensureDependenciesIDPrimaryKey finishes restoring dependencies.id to 0043's
// canonical shape: NOT NULL and the table's PRIMARY KEY. It re-verifies both
// independently of whether this pass just backfilled anything, so a re-entry
// after a crash between the backfill and the key (or between MODIFY NOT NULL
// and ADD PRIMARY KEY) finishes the remaining step(s) instead of re-running
// ones already done -- MODIFY COLUMN restating an identical definition and
// re-adding an already-present PRIMARY KEY are otherwise either redundant or
// outright rejected as a duplicate key.
func ensureDependenciesIDPrimaryKey(ctx context.Context, db DBConn) error {
	var remainingNull int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dependencies WHERE id IS NULL").Scan(&remainingNull); err != nil {
		return fmt.Errorf("counting unbackfilled dependencies.id rows for migration 0053: %w", err)
	}
	if remainingNull > 0 {
		// Fail with an actionable count now rather than let a subsequent
		// MODIFY COLUMN ... NOT NULL below abort with a generic "column
		// cannot be null" error, or silently key the table while leaving
		// NULL-id rows behind it.
		return fmt.Errorf("migration 0053: %d dependencies row(s) have no depends_on_issue_id/depends_on_wisp_id/depends_on_external target and cannot be assigned an id (ck_dep_one_target should prevent this); repair manually before retrying", remainingNull)
	}

	idIsPrimaryKey, err := schemaColumnInPrimaryKey(ctx, db, "dependencies", "id")
	if err != nil {
		return fmt.Errorf("checking dependencies.id primary key: %w", err)
	}
	if idIsPrimaryKey {
		return nil
	}

	if _, err := db.ExecContext(ctx, "ALTER TABLE dependencies MODIFY COLUMN id CHAR(36) NOT NULL"); err != nil {
		return fmt.Errorf("finalizing dependencies.id for migration 0053: %w", err)
	}

	hasAnyPrimaryKey, err := schemaHasPrimaryKey(ctx, db, "dependencies")
	if err != nil {
		return fmt.Errorf("checking dependencies for an existing primary key: %w", err)
	}
	if hasAnyPrimaryKey {
		// The #4690 drifted shape has dependencies keyed some other way (or
		// keyless): a table can carry only one PRIMARY KEY, so whatever is
		// there must go before id can become it. The uk_dep_* natural-identity
		// unique keys (0043) enforce the real uniqueness independently of
		// whatever this was, so dropping it is safe.
		if err := replaceDependenciesPrimaryKeyWithID(ctx, db); err != nil {
			return err
		}
		return refreshStatisticsAfterRekey(ctx, db, "dependencies")
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE dependencies ADD PRIMARY KEY (id)"); err != nil {
		return fmt.Errorf("keying dependencies.id for migration 0053: %w", err)
	}
	return nil
}

// refreshStatisticsAfterRekey re-collects table's statistics after a statement
// replaced its primary key, when the engine collects statistics.
//
// A Dolt sql-server collects statistics in the background, and for some
// seconds after an ALTER TABLE replaces a primary key it still plans with what
// it collected for the old key (dolthub/dolt#13098, seen on 2.3.5 to 2.9.1).
// Until its next collection a filter on a column of the old key is planned
// against the new one, and the query fails:
//
//	Error 1105 (HY000): the expression `dependencies.type` could not be found
//	from the index `PRIMARY`
//
// or, in other shapes, returns no rows and no error. Migration 0059 filters
// dependencies on type, a column of the key the #4690 drifted shape carries,
// so a migrate that ran the swap stopped there with every is_blocked flag
// already cleared. ANALYZE TABLE collects the table's statistics again in the
// foreground, for the key it has now, and the server drops the result of a
// background collection it began before the ANALYZE. The bare ADD PRIMARY KEY
// (id) on a table that carried no key needs none: a fixture in that shape
// migrated without it.
//
// It runs when the engine's statistics collector is running, which CALL
// dolt_stats_info reports as "active":true. What dolt_statistics holds is no
// test of that. A server that started seconds ago has published nothing, and a
// collection it began before the swap publishes the old key after it: the
// first migrate after a server start stopped at 0059 that way, with
// dolt_statistics empty when it was read (#9007). The table's own rows are no
// test either: an empty table has none, and the server still plans a filter on
// it against the old key.
//
// The embedded engine has a collector that was never started and reports
// "active":false. ANALYZE TABLE there is a nil-pointer panic in that collector
// (StatsController.AnalyzeTable); the embedded key-swap tests meet the panic
// if the condition goes. A server with statistics off refuses the call, and
// ANALYZE TABLE does nothing there. When the collector is not running,
// dolt_statistics is still read and a row there runs the ANALYZE, so a server
// whose collector was stopped with statistics held is treated as before.
//
// A dolt_statistics that cannot be read is logged and treated as holding
// nothing, because the swap itself succeeded. ANALYZE TABLE reports a failed
// collection as a result row whose Msg_type is Error, not as a statement
// error, so the rows are read.
func refreshStatisticsAfterRekey(ctx context.Context, db DBConn, table string) error {
	if !engineCollectsStatistics(ctx, db) {
		var held int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_statistics").Scan(&held); err != nil {
			log.Printf("schema: %s statistics not refreshed after replacing its primary key: reading dolt_statistics: %v", table, err)
			return nil
		}
		if held == 0 {
			return nil
		}
	}
	rows, err := db.QueryContext(ctx, "ANALYZE TABLE `"+table+"`")
	if err != nil {
		return fmt.Errorf("refreshing %s statistics after replacing its primary key: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return fmt.Errorf("refreshing %s statistics after replacing its primary key: %w", table, err)
	}
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return fmt.Errorf("refreshing %s statistics after replacing its primary key: %w", table, err)
		}
		var msgType, msgText string
		for i, col := range cols {
			switch strings.ToLower(col) {
			case "msg_type":
				msgType = vals[i].String
			case "msg_text":
				msgText = vals[i].String
			}
		}
		if strings.EqualFold(msgType, "error") {
			return fmt.Errorf("refreshing %s statistics after replacing its primary key: ANALYZE TABLE reported %q", table, msgText)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("refreshing %s statistics after replacing its primary key: %w", table, err)
	}
	return nil
}

// engineCollectsStatistics reports whether the statistics collector of the
// engine behind db is running: CALL dolt_stats_info answers one row of JSON
// whose "active" member says so. A Dolt sql-server with statistics on reports
// true from its start, before it has published anything. The embedded engine
// reports false, and a server with statistics off refuses the call ("provider
// does not implement ExtendedStatsProvider"). An answer that cannot be read
// counts as not running.
func engineCollectsStatistics(ctx context.Context, db DBConn) bool {
	var answer sql.NullString
	if err := db.QueryRowContext(ctx, "CALL dolt_stats_info('--short')").Scan(&answer); err != nil {
		return false
	}
	var info struct {
		Active bool `json:"active"`
	}
	if err := json.Unmarshal([]byte(answer.String), &info); err != nil {
		return false
	}
	return info.Active
}

// dependenciesForeignKey is one of the foreign keys dependencies declares.
type dependenciesForeignKey struct {
	name       string
	definition string // as migration 0043 re-adds it
	column     string // the column it constrains
	// rejected deletes the rows the key refuses: those whose column names an
	// issue that does not exist.
	rejected string
}

// dependenciesForeignKeys are the foreign keys dependencies declares. The
// deletes are versioncontrolops.fkCascadeRepairDeletes["dependencies"], one
// per key.
var dependenciesForeignKeys = []dependenciesForeignKey{
	{
		name:       "fk_dep_issue",
		definition: "FOREIGN KEY (issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE",
		column:     "issue_id",
		rejected:   "DELETE FROM dependencies WHERE issue_id NOT IN (SELECT id FROM issues)",
	},
	{
		name:       "fk_dep_issue_target",
		definition: "FOREIGN KEY (depends_on_issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE",
		column:     "depends_on_issue_id",
		rejected:   "DELETE FROM dependencies WHERE depends_on_issue_id IS NOT NULL AND depends_on_issue_id NOT IN (SELECT id FROM issues)",
	},
}

// replaceDependenciesPrimaryKeyWithID replaces the primary key dependencies
// carries with one on id. The foreign keys come off before DROP PRIMARY KEY
// and go back after ADD PRIMARY KEY (id), as migrations/README.md says ("A
// foreign key holds its backing index hostage").
//
// 0043 re-adds fk_dep_issue and fk_dep_issue_target with FOREIGN_KEY_CHECKS
// off, so Dolt has recorded no backing index for them, and it refuses DROP
// PRIMARY KEY on a table that declares a key in that state:
//
//	Error 1553 (HY000): can't drop index 'PRIMARY': needed in foreign key
//	constraint fk_dep_issue
//
// A bare drop passed wherever something had recorded the index first. On the
// 2.6.0 engine any UPDATE of issues or dependencies records it: a store in
// which a 2.6.0-era bd updated an issue or an edge has it, and
// backfillDependenciesID's own UPDATE records it whenever the backfill has a
// row to fill. From 2.8.0 an UPDATE records it only when it changes a column
// the key names, and the backfill sets only id, so a store whose keys are
// still as 0043 left them fails.
//
// It is one ALTER TABLE so that the repair stays restartable. Dolt applies all
// of the statement or none of it, also when a clause fails, so a kill or an
// error leaves the old key with its foreign keys or the id key with them. A
// foreign key dropped by one statement and re-added by a later one would be
// lost to a kill in between: the next open could not tell the table from one
// that never declared the key.
//
// Only the foreign keys present are dropped, and exactly those are re-added,
// with 0043's definitions. FOREIGN_KEY_CHECKS stays on, as in the pre-0058
// repair, so the re-add checks every row and leaves the keys recorded. A key
// re-added with checks off would be left as 0043 left it, and the next
// primary-key swap would meet Error 1553 again.
//
// A checked re-add refuses the whole statement over one row the key rejects,
// so those rows are deleted first: an edge whose issue_id or
// depends_on_issue_id names an issue that does not exist. That is what the
// key's ON DELETE CASCADE does when the issue is deleted, and what the pre-0058
// repair (deleteWispDepRowsRejectedByFinalShape) and the merge settle
// (versioncontrolops.TryRepairFKCascadeViolations) do. Such edges can be there
// because a key is checked only while it is in force, and Dolt merges skip a
// key nothing has recorded. The bare drop kept them: it left the keys in place
// and checked no row. Only the rows a present key refuses are deleted, and the
// count is logged.
func replaceDependenciesPrimaryKeyWithID(ctx context.Context, db DBConn) error {
	var present []dependenciesForeignKey
	for _, fk := range dependenciesForeignKeys {
		exists, err := schemaConstraintExists(ctx, db, "dependencies", fk.name)
		if err != nil {
			return err
		}
		if exists {
			present = append(present, fk)
		}
	}
	for _, fk := range present {
		res, err := db.ExecContext(ctx, fk.rejected)
		if err != nil {
			return fmt.Errorf("deleting the dependencies rows %s refuses for migration 0053: %w", fk.name, err)
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			log.Printf("schema: migration 0053: deleted %d dependencies row(s) whose %s names an issue that does not exist, which %s refuses (its ON DELETE CASCADE deletes them with the issue)",
				n, fk.column, fk.name)
		}
	}
	if _, err := db.ExecContext(ctx, dependenciesRekeySQL(present)); err != nil {
		return fmt.Errorf("replacing dependencies' existing primary key with id for migration 0053: %w", err)
	}
	return nil
}

// dependenciesRekeySQL is the ALTER TABLE replaceDependenciesPrimaryKeyWithID
// runs: drop the foreign keys in present and the primary key, add the primary
// key on id, then re-add those foreign keys.
func dependenciesRekeySQL(present []dependenciesForeignKey) string {
	clauses := make([]string, 0, 2*len(present)+2)
	for _, fk := range present {
		clauses = append(clauses, "DROP FOREIGN KEY "+fk.name)
	}
	clauses = append(clauses, "DROP PRIMARY KEY", "ADD PRIMARY KEY (id)")
	for _, fk := range present {
		clauses = append(clauses, "ADD CONSTRAINT "+fk.name+" "+fk.definition)
	}
	return "ALTER TABLE dependencies " + strings.Join(clauses, ", ")
}

// firstNonNullString returns the first valid (non-NULL) value among cols, or
// "" if all are NULL.
func firstNonNullString(cols ...sql.NullString) string {
	for _, c := range cols {
		if c.Valid {
			return c.String
		}
	}
	return ""
}

// ensureIssuesRigColumns repairs #4502: the rig/agent columns were only ever
// added to the squashed bootstrap 0001_create_issues, so a database
// bootstrapped before they existed reaches schema v52 without them, and
// migration 0053 — which copies exactly these columns from wisps into
// issues — fails with "Unknown column" even with zero rig wisps to repair.
// Databases in the wild may have some but not all six, so each is checked
// individually. Definitions mirror the current bootstrap schema.
func ensureIssuesRigColumns(ctx context.Context, db DBConn) error {
	columns := []struct{ name, definition string }{
		{"hook_bead", "VARCHAR(255) DEFAULT ''"},
		{"role_bead", "VARCHAR(255) DEFAULT ''"},
		{"agent_state", "VARCHAR(32) DEFAULT ''"},
		{"last_activity", "DATETIME"},
		{"role_type", "VARCHAR(32) DEFAULT ''"},
		{"rig", "VARCHAR(255) DEFAULT ''"},
	}
	for _, col := range columns {
		present, err := schemaColumnExists(ctx, db, "issues", col.name)
		if err != nil {
			return fmt.Errorf("checking issues.%s: %w", col.name, err)
		}
		if present {
			continue
		}
		if _, err := db.ExecContext(ctx, "ALTER TABLE issues ADD COLUMN "+col.name+" "+col.definition); err != nil {
			return fmt.Errorf("adding issues.%s for migration 0053: %w", col.name, err)
		}
	}
	return nil
}

// ensureWispsLateColumns repairs #6080: migration 0053 copies
// wisps.no_history and wisps.started_at into issues with a fixed
// INSERT ... SELECT, guarded only on wisps existing, so PREPARE fails with
// Error 1105 when either column is missing, even with no rig wisps. 0023 and
// 0027 add those columns to wisps only IF wisps exists when they run, and
// wisps is clone-local: a clone that created wisps after its main cursor
// passed 23/27 keeps its creator's shape. From 2026-04-06 to 2026-04-14 that
// creator was the WispsTableSchema constant, which lacked started_at, so such
// clones stop at v52. These are exactly the wisps columns main migrations
// <=52 add; the definitions match 0023/0027 and ignored/0001. Each column is
// probed separately, so the repair is re-entrant after a partial run. An
// absent wisps table needs nothing: 0053 skips every wisps statement then,
// and ignored/0001 later creates the full shape.
func ensureWispsLateColumns(ctx context.Context, db DBConn) error {
	exists, err := schemaTableExists(ctx, db, "wisps")
	if err != nil {
		return fmt.Errorf("checking wisps table: %w", err)
	}
	if !exists {
		return nil
	}
	columns := []struct{ name, definition string }{
		{"no_history", "TINYINT(1) DEFAULT 0"},
		{"started_at", "DATETIME"},
	}
	for _, col := range columns {
		present, err := schemaColumnExists(ctx, db, "wisps", col.name)
		if err != nil {
			return fmt.Errorf("checking wisps.%s: %w", col.name, err)
		}
		if present {
			continue
		}
		if _, err := db.ExecContext(ctx, "ALTER TABLE wisps ADD COLUMN "+col.name+" "+col.definition); err != nil {
			return fmt.Errorf("adding wisps.%s for migration 0053: %w", col.name, err)
		}
	}
	return nil
}

// ensureWispDependenciesSplitTargets repairs #4555: a mixed-vintage local
// wisp_dependencies table can have the post-0005 id column while still lacking
// one or more split target columns. Migration 0053 reads those columns when it
// repairs rig wisps, so add the missing columns and backfill them from the
// legacy depends_on_id column when that source column is still available.
//
// Column presence is not, by itself, proof the backfill below ever ran: a
// process killed after the ADD COLUMNs but before the backfill leaves all
// three target columns present but unpopulated. Re-entry must not
// short-circuit on "columns exist" -- it re-runs the backfill whenever
// depends_on_id (the legacy source the backfill reads from) is still around,
// which is itself idempotent (each statement below is scoped to the rows it
// hasn't yet filled in). Skipping this matters because a later ignored
// migration (0005) drops depends_on_id once it assumes the split is done;
// after that the source data needed to finish an interrupted backfill is
// gone for good.
func ensureWispDependenciesSplitTargets(ctx context.Context, db DBConn) error {
	table, err := schemaTableExists(ctx, db, "wisp_dependencies")
	if err != nil {
		return fmt.Errorf("checking wisp_dependencies table: %w", err)
	}
	if !table {
		return nil
	}

	for _, col := range wispDependenciesSplitTargetColumns() {
		present, err := schemaColumnExists(ctx, db, "wisp_dependencies", col.name)
		if err != nil {
			return fmt.Errorf("checking wisp_dependencies.%s: %w", col.name, err)
		}
		if !present {
			if _, err := db.ExecContext(ctx, "ALTER TABLE wisp_dependencies ADD COLUMN "+col.name+" "+col.definition); err != nil {
				return fmt.Errorf("adding wisp_dependencies.%s for migration 0053: %w", col.name, err)
			}
		}
	}

	legacyTarget, err := schemaColumnExists(ctx, db, "wisp_dependencies", "depends_on_id")
	if err != nil {
		return fmt.Errorf("checking wisp_dependencies.depends_on_id: %w", err)
	}
	if !legacyTarget {
		// Nothing left to backfill from: either a prior pass already
		// finished (depends_on_id has since been dropped) or this database
		// never had the legacy column to begin with.
		return nil
	}

	for _, repair := range wispDependenciesSplitTargetBackfillSQL() {
		if _, err := db.ExecContext(ctx, repair); err != nil {
			return fmt.Errorf("backfilling wisp_dependencies split targets for migration 0053: %w", err)
		}
	}
	return nil
}

func wispDependenciesSplitTargetColumns() []struct{ name, definition string } {
	return []struct{ name, definition string }{
		{"depends_on_issue_id", "VARCHAR(255) NULL"},
		{"depends_on_wisp_id", "VARCHAR(255) NULL"},
		{"depends_on_external", "VARCHAR(255) NULL"},
	}
}

// wispDependenciesSplitTargetBackfillSQL classifies each legacy
// depends_on_id as an external, wisp or issue target. The wisp and issue
// cases test the target with IN (SELECT id ...) rather than joining wisps or
// issues: go-mysql-server applies the ON UPDATE CURRENT_TIMESTAMP of every
// table a multi-table UPDATE joins, so a join here would stamp every wisp
// and issue a wisp dependency points at (gastownhall/beads#5981).
func wispDependenciesSplitTargetBackfillSQL() []string {
	return []string{
		"UPDATE wisp_dependencies SET depends_on_external = depends_on_id WHERE depends_on_external IS NULL AND depends_on_id LIKE 'external:%'",
		"UPDATE wisp_dependencies SET depends_on_wisp_id = depends_on_id WHERE depends_on_wisp_id IS NULL AND depends_on_external IS NULL AND depends_on_id IN (SELECT id FROM wisps)",
		"UPDATE wisp_dependencies SET depends_on_issue_id = depends_on_id WHERE depends_on_issue_id IS NULL AND depends_on_external IS NULL AND depends_on_wisp_id IS NULL AND depends_on_id IN (SELECT id FROM issues)",
		"UPDATE wisp_dependencies SET depends_on_external = depends_on_id WHERE depends_on_external IS NULL AND depends_on_wisp_id IS NULL AND depends_on_issue_id IS NULL",
	}
}

func schemaTableExists(ctx context.Context, db DBConn, table string) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?
	`, table).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func schemaColumnExists(ctx context.Context, db DBConn, table, column string) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?
	`, table, column).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// schemaHasPrimaryKey reports whether table currently carries a PRIMARY KEY
// constraint, regardless of which column(s) compose it.
func schemaHasPrimaryKey(ctx context.Context, db DBConn, table string) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND CONSTRAINT_TYPE = 'PRIMARY KEY'
	`, table).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// schemaIndexExists reports whether table carries an index (or unique key) of
// the given name. STATISTICS rather than TABLE_CONSTRAINTS because plain
// secondary indexes are not constraints and never appear in the latter.
func schemaIndexExists(ctx context.Context, db DBConn, table, index string) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ?
	`, table, index).Scan(&count); err != nil {
		return false, fmt.Errorf("checking index %s on %s: %w", index, table, err)
	}
	return count > 0, nil
}

// schemaConstraintExists reports whether table carries a named constraint --
// foreign key or check. Unlike schemaHasPrimaryKey it asks about one specific
// name, which is what an add-if-absent step needs.
func schemaConstraintExists(ctx context.Context, db DBConn, table, constraint string) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND CONSTRAINT_NAME = ?
	`, table, constraint).Scan(&count); err != nil {
		return false, fmt.Errorf("checking constraint %s on %s: %w", constraint, table, err)
	}
	return count > 0, nil
}

// schemaShowCreateTable returns a table's CREATE statement. It is the only
// place Dolt exposes generated-column shape: INFORMATION_SCHEMA.COLUMNS returns
// EXTRA and GENERATION_EXPRESSION empty for a generated column, and IS_GENERATED
// does not exist there at all.
func schemaShowCreateTable(ctx context.Context, db DBConn, table string) (string, error) {
	var name, ddl string
	// table is a package constant, never caller input; SHOW CREATE TABLE takes
	// no placeholders.
	if err := db.QueryRowContext(ctx, "SHOW CREATE TABLE `"+table+"`").Scan(&name, &ddl); err != nil {
		return "", fmt.Errorf("reading SHOW CREATE TABLE %s: %w", table, err)
	}
	return ddl, nil
}

// schemaColumnInPrimaryKey reports whether column is (one of) table's PRIMARY
// KEY column(s) specifically -- distinct from schemaHasPrimaryKey, which only
// says a primary key exists without saying which column(s) it covers.
func schemaColumnInPrimaryKey(ctx context.Context, db DBConn, table, column string) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ? AND CONSTRAINT_NAME = 'PRIMARY'
	`, table, column).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}
