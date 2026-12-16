package schema

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// These tests pin the boundaries of revertFailedStep (gastownhall/beads#8818)
// on the per-step-commit path. sqlmock matches statements in order and refuses
// anything unexpected, so each expectation list is the whole statement
// sequence the step may send.

// newFailedStepMock returns a sqlmock with stderr, the large-rig counter and
// the updated_at guard stubbed, so runMigrations over main 0035 sends only
// the per-step snapshot, the body, and what follows.
func newFailedStepMock(t *testing.T) (DBConn, sqlmock.Sqlmock) {
	t.Helper()
	quietStderr(t)
	zeroIssueRowCounter(t)
	stubUpdatedAtGuard(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}

// TestRunMigrationsDoesNotRevertACursorInsertFailure pins where the revert
// window closes: a step whose body and updated_at restore succeeded and whose
// cursor INSERT then failed returns the recording error unchanged and issues
// no revert. A client-side cancel can fail that INSERT after the server applied
// the row, and a reverted body beside a surviving cursor row would let
// findStrandedStep record the step as applied without its changes.
func TestRunMigrationsDoesNotRevertACursorInsertFailure(t *testing.T) {
	db, mock := newFailedStepMock(t)
	injected := errors.New("context deadline exceeded")
	mock.ExpectQuery(guardDirtyStatusQuery).
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "staged"}))
	mock.ExpectExec(regexp.QuoteMeta(migrationBody(t, migration0035))).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`INSERT IGNORE INTO schema_migrations`).WithArgs(35, sqlmock.AnyArg()).
		WillReturnError(injected)

	applied, err := runMigrations(context.Background(), db, mainSource, 34, 35, true)
	if !errors.Is(err, injected) {
		t.Fatalf("runMigrations err = %v, want the injected INSERT failure", err)
	}
	if want := "recording " + migration0035 + " in schema_migrations: "; !strings.HasPrefix(err.Error(), want) {
		t.Errorf("runMigrations err = %q, want it to start %q", err, want)
	}
	if strings.Contains(err.Error(), "reverting") {
		t.Errorf("runMigrations err = %q: a cursor INSERT failure was reverted", err)
	}
	if applied != 0 {
		t.Errorf("applied = %d, want 0", applied)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// TestRunMigrationsDoesNotRevertADriftStop is AC-7: a step that fails on a
// schema-encoding-drift signature comes back as the drift refusal and issues
// no revert. Recovery from drift (gastownhall/beads#5699) starts from the
// working set as the pass left it, and a revert there would read and rewrite
// the very tables whose encoding the engine cannot decode.
func TestRunMigrationsDoesNotRevertADriftStop(t *testing.T) {
	db, mock := newFailedStepMock(t)
	cause := errors.New("Error 1105 (HY000): panic recovered: invalid hash length: 19")
	mock.ExpectQuery(guardDirtyStatusQuery).
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "staged"}))
	mock.ExpectExec(regexp.QuoteMeta(migrationBody(t, migration0035))).
		WillReturnError(cause)

	applied, err := runMigrations(context.Background(), db, mainSource, 34, 35, true)

	assertDriftRefusal(t, err, cause, migration0035, 35, "schema_migrations")
	var drift *SchemaEncodingDriftError
	if errors.As(err, &drift) && strings.Contains(drift.Cause.Error(), "reverting") {
		t.Errorf("drift refusal cause = %q: the drifted step was reverted", drift.Cause)
	}
	if applied != 0 {
		t.Errorf("applied = %d, want 0", applied)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}
