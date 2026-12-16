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
// A step stopped by schema-encoding drift is not reverted: #5699 and the
// recovery runbook promise that its partial changes stay in the working set as
// evidence. The revert runs on a context detached from ctx's cancellation, so
// a pass that failed on a cancel or deadline still cleans up.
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
	return errors.Join(stepErr, &FailedStepRevertError{Migration: migrationName, Err: revertErr})
}

// FailedStepRevertError is joined to a failed step's error when undoing the
// step failed too, so its changes may still be in the working set. On Dolt
// sql-server a statement refused part-way through a multi-statement body can
// leave the session unusable (the driver finds unread bytes and drops it), so
// the revert cannot run where the step failed. A caller with a connection
// pool then runs DiscardFailedStepLeftovers on a fresh session.
type FailedStepRevertError struct {
	Migration string
	Err       error
}

func (e *FailedStepRevertError) Error() string {
	return fmt.Sprintf("reverting migration %s: %v", e.Migration, e.Err)
}

func (e *FailedStepRevertError) Unwrap() error { return e.Err }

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
