package schema

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/debug"
)

// freshBootstrapHealMaxResets bounds the destructive resets one logical open
// may run under fresh-bootstrap heal authority, for the CREATE-winner (#5012)
// and the observed (#8681) capability alike. It is a budget, not a one-shot:
// an init under load can lose several attempts in a row, each leaving debris
// the next attempt must discard again, and a single-use authority would wedge
// exactly the open it was issued to rescue. Three absorbs a burst without
// turning a misbehaving server into an unbounded reset loop; the attempts the
// budget cannot cover still fail with the guard's typed refusal.
const freshBootstrapHealMaxResets = 3

// ObserveUnclaimedBootstrapHealCapability issues fresh-bootstrap heal
// authority to an open that did NOT create the database but observes it as an
// abandoned, unclaimed bd bootstrap (gastownhall/beads#8681): the shape `bd
// init --server --external` finds when the operator pre-created the database
// and the init's first pass died under load mid-step.
//
// Unlike CaptureFreshBootstrapHealCapability, whose authority is winning the
// bare CREATE DATABASE, this authority is earned by proving the database
// holds nothing anyone would miss when the working set is reset:
//
//   - (u) unclaimed: no `_project_id` row in metadata, no `issue_prefix` row
//     in config, and zero rows in issues and wisps. A missing table counts as
//     absent, so a pristine database (cursor 0) qualifies. Init writes its
//     identity only after the open completes, so a database a finished init
//     has claimed never qualifies.
//   - (r) no dolt_remotes rows (the #4259 fork risk does not depend on row
//     counts).
//   - (w) migration work is pending.
//
// The returned capability re-proves (u) and (r) under the migration lock
// before every reset it authorizes (authorizeReset), so a concurrent claim or
// remote added between observation and reset still blocks it. The caller must
// be `bd init` itself — the dolt.Config.InitBootstrapAuthority flag — never a
// library, doctor or bootstrap open.
//
// A database that fails any condition yields (nil, nil): the open continues
// exactly as it would today. A probe error is returned, and the caller logs it
// and drops the capability rather than failing the open (fail closed to
// today's behavior).
func ObserveUnclaimedBootstrapHealCapability(
	ctx context.Context,
	conn *sql.Conn,
	endpoint string,
	expectedDatabase string,
) (*FreshBootstrapHealCapability, error) {
	if endpoint == "" {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap: empty endpoint")
	}
	if expectedDatabase == "" {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap: empty database name")
	}

	// Claimed first: a database a finished init has used fails on the first
	// marker probe, so re-runs of a healthy init pay for little more than the
	// identity read.
	unclaimed, err := unclaimedBootstrapProbes(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !unclaimed {
		return nil, nil
	}
	needed, err := migrationWorkNeeded(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !needed {
		return nil, nil
	}

	var databaseName, serverUUID, initialHead string
	if err := conn.QueryRowContext(ctx,
		"SELECT DATABASE(), @@server_uuid, DOLT_HASHOF('HEAD')",
	).Scan(&databaseName, &serverUUID, &initialHead); err != nil {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: %w", err)
	}
	if databaseName != expectedDatabase {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: database is %q, want %q", databaseName, expectedDatabase)
	}
	if serverUUID == "" {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: empty server UUID")
	}
	if initialHead == "" {
		return nil, fmt.Errorf("schema: observe unclaimed bootstrap identity: empty HEAD")
	}

	return &FreshBootstrapHealCapability{
		endpoint:     endpoint,
		serverUUID:   serverUUID,
		databaseName: databaseName,
		initialHead:  initialHead,
		observed:     true,
	}, nil
}

// unclaimedBootstrapProbes re-reads the (u) and (r) conditions of
// ObserveUnclaimedBootstrapHealCapability on the session it is given. It runs
// at observation time on the open's pool and again under the migration lock
// before every reset an observed capability authorizes. Existence is probed
// with the SHOW TABLES form before any row is read, because a SELECT against
// a table a pristine database does not have yet would pin the session's
// catalog to its pre-statement snapshot (be-bv7x).
func unclaimedBootstrapProbes(ctx context.Context, db DBConn) (bool, error) {
	claimedMarker := func(table, key string) (bool, error) {
		present, err := sentinelTableExists(ctx, db, table)
		if err != nil || !present {
			return false, err
		}
		var marked int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE `key` = ?", key,
		).Scan(&marked); err != nil {
			return false, err
		}
		return marked > 0, nil
	}
	emptyTable := func(table string) (bool, error) {
		present, err := sentinelTableExists(ctx, db, table)
		if err != nil || !present {
			return true, err
		}
		var rows int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&rows); err != nil {
			return false, err
		}
		return rows == 0, nil
	}
	// (u): identity markers absent and no issue or wisp rows.
	if claimed, err := claimedMarker("metadata", "_project_id"); err != nil || claimed {
		return false, err
	}
	if claimed, err := claimedMarker("config", "issue_prefix"); err != nil || claimed {
		return false, err
	}
	if empty, err := emptyTable("issues"); err != nil || !empty {
		return false, err
	}
	if empty, err := emptyTable("wisps"); err != nil || !empty {
		return false, err
	}
	// (r): no remotes. dolt_remotes is a system table and always exists on a
	// session with the database selected.
	var remotes int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_remotes").Scan(&remotes); err != nil {
		return false, err
	}
	return remotes == 0, nil
}

// firstPendingMainMigrationSQL returns the SQL text of the first main
// migration this binary still owes the database, the step an interrupted pass
// was in the middle of when it died and the step a retry runs first.
func firstPendingMainMigrationSQL(ctx context.Context, db DBConn) (string, bool, error) {
	current, err := mainSource.currentVersion(ctx, db)
	if err != nil {
		return "", false, err
	}
	for _, mf := range mainSource.list() {
		if mf.version > current {
			data, err := mainSource.files.ReadFile(mainSource.dir + "/" + mf.name)
			if err != nil {
				return "", false, fmt.Errorf("reading migration %s: %w", mf.name, err)
			}
			return string(data), true, nil
		}
	}
	return "", false, nil
}

// dirtyTablesExplainedByRemainingWork reports whether every table in dirty is
// named by work this pass would still run: a pending main or ignored
// migration that touches it, or the aux row-id re-key on a lineage that still
// owes it. This is condition (d) of the observed capability's reset
// authorization — debris the remaining work cannot account for is someone
// else's, and a foreign dirty table refuses the reset (gastownhall/beads#8681
// AC-5).
func dirtyTablesExplainedByRemainingWork(ctx context.Context, db DBConn, dirty map[string]dirtyTableState) (bool, error) {
	if len(dirty) == 0 {
		return true, nil
	}
	named := make(map[string]bool, len(dirty))
	mainTouched, err := mainSource.pendingMigrationDirtyTables(ctx, db, dirty)
	if err != nil {
		return false, err
	}
	ignoredTouched, err := ignoredSource.pendingMigrationDirtyTables(ctx, db, dirty)
	if err != nil {
		return false, err
	}
	for _, table := range mainTouched {
		named[table] = true
	}
	for _, table := range ignoredTouched {
		named[table] = true
	}
	if version, err := mainSource.currentVersion(ctx, db); err == nil {
		if exempt, err := auxRekeyExemptTables(ctx, db, version); err == nil {
			for table := range exempt {
				named[table] = true
			}
		}
	}
	for table := range dirty {
		if !named[table] {
			return false, nil
		}
	}
	return true, nil
}

// healUnclaimedBootstrapDebris is the guard's own fallback for callers that
// hold no fresh-bootstrap capability at all (gastownhall/beads#8681): bare
// MigrateUp on an embedded session, or a harness that grants consent
// directly. It is deliberately narrower than the capability paths, because it
// has no incarnation to bind to — its whole authority is that the database
// still proves it is nobody's:
//
//   - unclaimedBootstrapProbes holds ((u) and (r)): no identity markers, no
//     issue or wisp rows, no remote;
//   - every committable dirty table is touched by the FIRST pending main
//     migration, re-read fresh (not the guard's exemption-filtered set), so
//     the debris is exactly the work of the step the interrupted pass was
//     in the middle of, and the pass this one is about to run repeats that
//     step first.
//
// A database whose debris came from a later step, a foreign write, or a
// pre-existing dirty table fails the second condition (the first pending
// migration does not touch it) and keeps today's refusal — the
// aux-rekey-exempt tables included, which is why the check re-reads the
// committable set instead of trusting dirtyBefore. A probe error fails closed
// to the refusal as well.
//
// When both conditions hold it discards the debris (DOLT_RESET('--hard'),
// then DOLT_CLEAN for new-table debris) and reports healed so the pass runs
// as if the working set had been clean.
func healUnclaimedBootstrapDebris(ctx context.Context, db DBConn) (healed bool, err error) {
	unclaimed, probeErr := unclaimedBootstrapProbes(ctx, db)
	if probeErr != nil || !unclaimed {
		debug.Logf("schema: interrupted-bootstrap fallback not taken (unclaimed probes: %v, %v)\n", unclaimed, probeErr)
		return false, nil
	}
	sqlText, ok, sqlErr := firstPendingMainMigrationSQL(ctx, db)
	if sqlErr != nil || !ok {
		debug.Logf("schema: interrupted-bootstrap fallback not taken (first pending main migration: %v, %v)\n", ok, sqlErr)
		return false, nil
	}
	dirty, dirtyErr := committableDirtyTables(ctx, db)
	if dirtyErr != nil {
		debug.Logf("schema: interrupted-bootstrap fallback not taken (working-set read: %v)\n", dirtyErr)
		return false, nil
	}
	if len(dirty) == 0 {
		return false, nil
	}
	for _, table := range sortedDirtyTableNames(dirty) {
		if !migrationSQLTouchesTable(sqlText, table) {
			debug.Logf("schema: interrupted-bootstrap fallback not taken (dirty table %s is not the first pending migration's own work)\n", table)
			return false, nil
		}
	}

	fmt.Fprintf(stderr, "Discarding the interrupted first pass's working set (%s) on this unclaimed bootstrap and re-running migrations…\n",
		strings.Join(sortedDirtyTableNames(dirty), ", "))
	if resetErr := drainFreshBootstrapReset(ctx, db); resetErr != nil {
		return false, fmt.Errorf("schema: interrupted-bootstrap reset: %w", resetErr)
	}
	if cleanErr := cleanUntrackedBootstrapTables(ctx, db, dirty); cleanErr != nil {
		return false, cleanErr
	}
	return true, nil
}

// cleanUntrackedBootstrapTables removes new-table debris a DOLT_RESET('--hard')
// leaves behind, the way `git reset --hard` leaves untracked files: a table
// the dying step CREATEd but never committed can survive the reset as an
// untracked working table, and the migration that recreates it would then
// collide with it. Only tables named in authorized — the set the reset was
// authorized to discard — are cleaned, each by explicit name, so ignored and
// foreign tables are never touched. A table that is still dirty afterwards
// and was NOT in the authorized set means someone wrote to the database
// between the reset and this read: that fails the heal rather than discarding
// their rows.
func cleanUntrackedBootstrapTables(ctx context.Context, db DBConn, authorized map[string]dirtyTableState) error {
	remaining, err := committableDirtyTables(ctx, db)
	if err != nil {
		return fmt.Errorf("schema: reading the working set after the bootstrap reset: %w", err)
	}
	var untracked []string
	for _, table := range sortedDirtyTableNames(remaining) {
		if _, ok := authorized[table]; !ok {
			return fmt.Errorf("schema: bootstrap reset left dirty table %q it was not authorized to discard", table)
		}
		untracked = append(untracked, table)
	}
	for _, table := range untracked {
		// Names come from dolt_status, not user input; validate anyway so the
		// CALL can never carry an injection through a forged status row.
		if !doltStatusTableNameRE.MatchString(table) {
			return fmt.Errorf("schema: bootstrap clean refused table name %q", table)
		}
		if err := DrainCall(ctx, db, "CALL DOLT_CLEAN(?)", table); err != nil {
			return fmt.Errorf("schema: bootstrap clean %s: %w", table, err)
		}
	}
	if len(untracked) > 0 {
		debug.Logf("schema: cleaned untracked new-table bootstrap debris: %s\n", strings.Join(untracked, ", "))
	}
	return nil
}
