package schema

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"sort"
	"strings"
)

// discardUnrecordedStepTables recognizes and discards the one leftover shape a
// main migration step that never recorded its cursor row can have left in the
// working set: every table the #4566 guard refuses is an empty table absent at
// HEAD (only 'new table' rows in dolt_status), and each of them is created by
// the frozen SQL of the next pending main migration, with the main cursor
// table clean. 1.4.0 left exactly that on a least-privilege account whose
// denied ALTER stopped a step after its CREATE TABLEs ran (#8818), and so does
// a kill mid-body or a revert that failed; the guard then mislabeled the
// tables "pre-existing dirty" and its 'bd dolt commit' advice would have
// checkpointed half a schema. With every condition below holding, the tables
// are provably a single step's own debris, so the pass discards them
// (CALL DOLT_CHECKOUT returns them to HEAD, which deletes them) and re-runs
// the step from the top; if it fails again, the failing pass reverts it
// (revertFailedStep).
//
// Every other dirty set returns discarded=false untouched — a modified table,
// a table holding a row, a table a later step (not the next one) creates, a
// dirty or unreadable cursor, an unsafe table name, or an ignored-series
// refusal (checked by the caller) — and the caller's *DirtyTablesError stands
// exactly as before. The runs happen inside a consented pass, under the
// migration lock (server) or the file locks (embedded), like the rest of the
// pass.
//
// Because of the empty rule this never discards a row: the worst misrecognition
// is an empty user table that shares a pending migration's created-table name,
// and the re-run step then re-creates that table.
func (m migrationSource) discardUnrecordedStepTables(ctx context.Context, db DBConn, cursorDirty bool, refused []string, mainVersionBefore int) (bool, error) {
	if cursorDirty || len(refused) == 0 {
		return false, nil
	}
	for _, table := range refused {
		if !doltStatusTableNameRE.MatchString(table) {
			return false, nil
		}
	}

	// Absent at HEAD: every dolt_status row of a refused table must read
	// 'new table' (the same status read findStrandedStep makes; a modified,
	// deleted or renamed table is not this shape).
	rows, err := db.QueryContext(ctx, "SELECT table_name, status FROM dolt_status")
	if err != nil {
		return false, fmt.Errorf("reading dolt_status for leftover tables: %w", err)
	}
	defer rows.Close()
	seen := make(map[string]bool, len(refused))
	newTable := make(map[string]bool, len(refused))
	for rows.Next() {
		var table, status string
		if err := rows.Scan(&table, &status); err != nil {
			return false, fmt.Errorf("reading dolt_status for leftover tables: %w", err)
		}
		for _, refusedTable := range refused {
			if table == refusedTable {
				seen[table] = true
				newTable[table] = status == "new table"
			}
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("reading dolt_status for leftover tables: %w", err)
	}
	for _, table := range refused {
		if !seen[table] || !newTable[table] {
			return false, nil
		}
	}

	// Empty: no row may ever be discarded. The name passed the pattern check
	// above, so the backticks cannot escape the identifier.
	for _, table := range refused {
		var one int
		err := db.QueryRowContext(ctx, "SELECT 1 FROM `"+table+"` LIMIT 1").Scan(&one)
		if !errors.Is(err, sql.ErrNoRows) {
			// A row, or a read that did not prove emptiness: not this shape.
			return false, nil
		}
	}

	// One step's own debris: every refused table must be created by the next
	// pending main migration, the only step an unrecorded leftover can belong
	// to on a store whose cursor is clean.
	var next *migrationFile
	files := m.list()
	for i := range files {
		if files[i].version > mainVersionBefore {
			next = &files[i]
			break
		}
	}
	if next == nil {
		return false, nil
	}
	data, err := fs.ReadFile(m.files, m.dir+"/"+next.name)
	if err != nil {
		return false, fmt.Errorf("reading migration %s: %w", next.name, err)
	}
	sqlText := string(data)
	for _, table := range refused {
		if !migrationSQLCreatesTable(sqlText, table) {
			return false, nil
		}
	}

	// Logged rather than written to the TTY-gated stderr: this moves the
	// working set on the user's behalf, so it must leave a trace under bd
	// serve, agents and CI too, as finishStrandedStep's finish is.
	sort.Strings(refused)
	log.Printf("schema migration: an earlier pass created %s for migration %s but never recorded it; discarding them and re-running the step",
		strings.Join(refused, ", "), next.name)
	query, args := doltCheckoutTablesSQL(refused)
	if err := DrainCall(ctx, db, query, args...); err != nil {
		return false, fmt.Errorf("discarding leftover tables %s: %w", strings.Join(refused, ", "), err)
	}
	return true, nil
}
