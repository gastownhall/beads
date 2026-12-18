package schema

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
)

// revertFailedStep undoes the working-set changes of a numbered main
// migration that failed before its cursor INSERT was attempted
// (gastownhall/beads#8818), and returns stepErr, with any revert failure
// joined after it.
//
// The tables reverted are the ones dirty now that were not dirty in
// dirtyBeforeStep, the same committable set commitMigrationStep would have
// committed had the step succeeded, minus the cursor table. Each goes back to
// HEAD through CALL DOLT_CHECKOUT('--', ...): a table the step created is
// deleted and a table it altered or wrote is restored. MigrateUp unstaged
// every pre-existing table before the pass and each earlier step committed
// what it staged, so the staged state the checkout restores from is HEAD.
// The call needs only EXECUTE, which a least-privilege account that may not
// DROP still holds. The '--' keeps a table named like a branch from switching
// the session's branch. Tables dirty before the step are user (or earlier)
// changes and are never touched.
//
// Like commitMigrationStep, it takes every table newly dirtied while the step
// ran to be the step's own, so it assumes no other session writes to the
// branch's working set during the step. A writer that holds no migration
// lock (an older bd already at its own latest schema, on a shared server)
// breaks that: a table it first dirties inside the step's window is checked
// out with the step's tables, and its uncommitted changes there are lost.
//
// A step stopped by schema-encoding drift is not reverted: #5699 and the
// recovery runbook promise that its partial changes stay in the working set as
// evidence. The revert runs on a context detached from ctx's cancellation,
// which helps only while the session survives the cancel: embedded, or a
// server cancel that lands between statements. A cancel during a statement
// on a server closes the pinned connection (go-sql-driver's cancel), so the
// revert cannot run and the tables stay for the next pass, which discards
// them only in discardUnrecordedStep's shape and otherwise refuses them at
// the dirty-table guard. The revert does not move to a fresh session: the
// session-scoped migration lock (GET_LOCK) ends with the old one.
func revertFailedStep(ctx context.Context, db DBConn, cursorTable, migrationName string, dirtyBeforeStep map[string]dirtyTableState, stepErr error) error {
	if isMigrationEncodingDriftErr(stepErr) {
		return stepErr
	}
	revertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationLockCleanupTimeout)
	defer cancel()

	tables, revertErr := failedStepTables(revertCtx, db, cursorTable, dirtyBeforeStep)
	if revertErr == nil && len(tables) > 0 {
		revertErr = checkoutTablesFromHead(revertCtx, db, tables)
	}
	if revertErr == nil {
		return stepErr
	}
	left := "unknown (the working set could not be read)"
	if tables != nil {
		left = strings.Join(tables, ", ")
	}
	// Logged as well as returned: autoMigrateOnVersionBump swallows the
	// returned error, and these tables now block every later pass at the
	// dirty-table guard.
	log.Printf("schema migration: %s failed (%v) and undoing its changes also failed (%v); left in the working set: %s",
		migrationName, stepErr, revertErr, left)
	return errors.Join(stepErr, fmt.Errorf("reverting migration %s: %w", migrationName, revertErr))
}

// failedStepTables returns, sorted, the committable tables dirty now that were
// not in dirtyBeforeStep, without the cursor table.
func failedStepTables(ctx context.Context, db DBConn, cursorTable string, dirtyBeforeStep map[string]dirtyTableState) ([]string, error) {
	dirtyAfter, err := dirtyTables(ctx, db, true)
	if err != nil {
		return nil, fmt.Errorf("reading dirty tables: %w", err)
	}
	tables := []string{}
	for table := range dirtyAfter {
		if _, wasDirty := dirtyBeforeStep[table]; wasDirty || table == cursorTable {
			continue
		}
		tables = append(tables, table)
	}
	sort.Strings(tables)
	return tables, nil
}

// checkoutTablesFromHead returns each table to its staged (here: HEAD) state
// with one CALL DOLT_CHECKOUT('--', ...). Every name must be a plain
// identifier; none is checked out otherwise.
func checkoutTablesFromHead(ctx context.Context, db DBConn, tables []string) error {
	args := make([]any, 0, len(tables))
	for _, table := range tables {
		if !doltStatusTableNameRE.MatchString(table) {
			return fmt.Errorf("refusing to check out table %q: not a plain identifier", table)
		}
		args = append(args, table)
	}
	query := "CALL DOLT_CHECKOUT('--'" + strings.Repeat(", ?", len(tables)) + ")"
	if err := DrainCall(ctx, db, query, args...); err != nil {
		return fmt.Errorf("dolt checkout %s: %w", strings.Join(tables, ", "), err)
	}
	return nil
}

// migrateStepBodyFaultHook is a test-only seam. When non-nil it runs right
// after a numbered step's body succeeds and before its updated_at restore and
// cursor row; an error it returns fails the step as a body error would,
// emulating a statement the server refused part-way through the body.
// Production leaves it nil.
var migrateStepBodyFaultHook func(ctx context.Context, db DBConn, version int) error

// SetMigrateStepBodyFaultHookForTest installs fn as the post-body fault hook
// and returns a function that restores the previous value. Test-only.
func SetMigrateStepBodyFaultHookForTest(fn func(ctx context.Context, db DBConn, version int) error) func() {
	prev := migrateStepBodyFaultHook
	migrateStepBodyFaultHook = fn
	return func() { migrateStepBodyFaultHook = prev }
}
