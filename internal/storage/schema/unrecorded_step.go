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
//   - current is above 0. Dirt in a fresh database (schema v0) is the
//     fresh-bootstrap heal's (FreshBootstrapHealCapability,
//     gastownhall/beads#5012), which only the open that created the
//     database may discard; 0001 creates tables by common names such as
//     issues, so another actor's table there keeps the #4566 refusal;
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
func (m migrationSource) discardUnrecordedStep(ctx context.Context, db DBConn, current int, tables []string) (*migrationFile, error) {
	if len(tables) == 0 || current <= 0 {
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
	log.Printf("schema migration: an earlier pass created %s for migration %04d but never recorded it; discarding them and re-running the step",
		strings.Join(tables, ", "), next.version)
	if err := checkoutTablesFromHead(ctx, db, tables); err != nil {
		return nil, fmt.Errorf("discarding the leftovers of migration %s: %w", next.name, err)
	}
	return next, nil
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
