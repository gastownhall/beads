package schema

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"regexp"
	"strings"
)

// discardUnrecordedStep recognizes the one leftover shape a later pass can
// prove is a single main step's own debris and discards it, so the step can
// re-run (gastownhall/beads#8818). A pass that stopped inside a step's body
// before its cursor row, and could not undo it (a 1.4.0 binary, a kill, or a
// failed revertFailedStep), leaves the tables that step created in the working
// set, and the dirty-table guard would refuse them on every later pass.
//
// tables are the dirty tables the guard is about to refuse, and current is
// the main cursor read before the pass. It returns the migration whose
// leftovers it discarded, or nil, with nothing discarded, unless all of these
// hold:
//
//   - every name is a plain identifier;
//   - every table is created, as CREATE TABLE [IF NOT EXISTS], by the frozen
//     SQL of the next pending main migration (the first above current);
//   - every table is new in the working set (absent at HEAD): its only
//     dolt_status rows read 'new table';
//   - every table is empty.
//
// The caller has already checked that the cursor table is clean and that the
// ignored series refuses nothing. Because the tables are empty, no row is ever
// discarded: the worst case is an empty user table that shares a name with
// one the step creates, which the step then re-creates. The discard is the
// CALL DOLT_CHECKOUT('--', ...) revertFailedStep uses, which deletes a table
// absent at HEAD and needs only EXECUTE.
//
// who and then name the pass that left the leftovers and what follows the
// discard, for the log line.
func (m migrationSource) discardUnrecordedStep(ctx context.Context, db DBConn, current int, tables []string, who, then string) (*migrationFile, error) {
	if len(tables) == 0 {
		return nil, nil
	}
	for _, table := range tables {
		if !doltStatusTableNameRE.MatchString(table) {
			return nil, nil
		}
	}
	var next *migrationFile
	for _, mf := range m.list() {
		if mf.version > current {
			next = &mf
			break
		}
	}
	if next == nil {
		return nil, nil
	}
	data, err := fs.ReadFile(m.files, m.dir+"/"+next.name)
	if err != nil {
		return nil, fmt.Errorf("reading migration %s: %w", next.name, err)
	}
	for _, table := range tables {
		if !migrationSQLCreatesTable(string(data), table) {
			return nil, nil
		}
	}
	for _, table := range tables {
		isNew, err := tableIsNewInWorkingSet(ctx, db, table)
		if err != nil {
			return nil, err
		}
		if !isNew {
			return nil, nil
		}
	}
	for _, table := range tables {
		var one int
		err := db.QueryRowContext(ctx, "SELECT 1 FROM `"+table+"` LIMIT 1").Scan(&one)
		if err == nil {
			return nil, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("reading %s: %w", table, err)
		}
	}

	// Logged rather than written to the TTY-gated stderr: this drops tables
	// from the user's working set, so it must leave a trace under bd serve,
	// agents and CI too, as finishStrandedStep does.
	log.Printf("schema migration: %s created %s for migration %04d but never recorded it; discarding them%s",
		who, strings.Join(tables, ", "), next.version, then)
	if err := checkoutTablesFromHead(ctx, db, tables); err != nil {
		return nil, fmt.Errorf("discarding the leftovers of migration %s: %w", next.name, err)
	}
	return next, nil
}

// DiscardFailedStepLeftovers discards, on a fresh session conn, the tables a
// failed main step created when MigrateUpWithLock could not undo them on its
// own session (its error carries a *FailedStepRevertError). It takes the
// migration lock first, so it never touches a pass in progress on another
// session, and discards only what discardUnrecordedStep proves is the next
// pending step's own debris, with the cursor table clean and nothing the
// ignored series would refuse. Anything else is left for the next pass's
// dirty-table guard. It reports whether it discarded anything.
func DiscardFailedStepLeftovers(ctx context.Context, conn *sql.Conn, databaseName string) (discarded bool, err error) {
	lockName := MigrationLockName(databaseName)
	if err := AcquireMigrationLock(ctx, conn, lockName); err != nil {
		return false, err
	}
	defer func() {
		if releaseErr := ReleaseMigrationLock(conn, lockName); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	dirty, err := dirtyTables(ctx, conn, true)
	if err != nil {
		return false, fmt.Errorf("reading dirty tables: %w", err)
	}
	if _, cursorDirty := dirty[mainSource.cursorTable]; cursorDirty || len(dirty) == 0 {
		return false, nil
	}
	current, err := mainSource.currentVersion(ctx, conn)
	if err != nil {
		return false, fmt.Errorf("reading schema version: %w", err)
	}
	touched, err := mainSource.pendingMigrationDirtyTables(ctx, conn, dirty)
	if err != nil {
		return false, fmt.Errorf("checking dirty tables against pending migrations: %w", err)
	}
	touchedIgnored, err := ignoredSource.pendingMigrationDirtyTables(ctx, conn, dirty)
	if err != nil {
		return false, fmt.Errorf("checking dirty tables against pending ignored migrations: %w", err)
	}
	if len(touchedIgnored) > 0 {
		return false, nil
	}
	mf, err := mainSource.discardUnrecordedStep(ctx, conn, current, touched, "the failed pass", "")
	return mf != nil, err
}

// tableIsNewInWorkingSet reports whether every dolt_status row for table
// reads 'new table', and there is at least one.
func tableIsNewInWorkingSet(ctx context.Context, db DBConn, table string) (bool, error) {
	var total, notNew int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*), COALESCE(SUM(CASE WHEN status <> 'new table' THEN 1 ELSE 0 END), 0) FROM dolt_status WHERE table_name = ?",
		table).Scan(&total, &notNew); err != nil {
		return false, fmt.Errorf("reading %s status: %w", table, err)
	}
	return total > 0 && notNew == 0, nil
}

// migrationSQLCreatesTable reports whether sqlText creates table with CREATE
// TABLE [IF NOT EXISTS], the narrow form of migrationSQLTouchesTable that
// discardUnrecordedStep needs.
func migrationSQLCreatesTable(sqlText, table string) bool {
	return regexp.MustCompile(`(?i)\bcreate\s+table(?:\s+if\s+not\s+exists)?\s+` +
		"`?" + regexp.QuoteMeta(table) + "`?" + `(?:\s|\(|;|$)`).MatchString(sqlText)
}
