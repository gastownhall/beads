package schema

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// These tests cover revertFailedStep (#8818): a main step that fails before
// its cursor row is attempted has the tables it newly dirtied checked out to
// HEAD, so the next pass does not meet its own debris at the #4566 guard
// mislabeled "pre-existing dirty tables".

const migration0067Name = "0067_add_versioned_beads_schema.up.sql"

// deniedErr is the server's refusal a least-privilege account meets on 0067's
// PREPARE'd ALTER (gastownhall/beads#8818).
var deniedErr = errors.New("Error 1142 (42000): command denied to user 'app'@'%'")

// failedStepExpectations stages the statements runMigrations issues up to and
// including 0067's failing body: the dirty-table snapshot (before), the body,
// and — on the paths that reach it — the re-read the revert diffs against
// (after). The body runs statement-by-statement (#8818): both CREATE TABLEs,
// the guard probes, the SET and the PREPARE succeed, and the account's
// refusal lands on the PREPARE'd ALTER's EXECUTE — the mid-body denial whose
// batched form used to strand the statement tail on the pinned connection.
func failedStepExpectations(mock sqlmock.Sqlmock, body string, before, after *sqlmock.Rows) {
	mock.ExpectQuery(guardDirtyStatusQuery).WillReturnRows(before)
	denied := false
	for _, stmt := range splitMigrationBody(body) {
		if !denied && strings.TrimSpace(stmt) == "EXECUTE stmt;" {
			mock.ExpectQuery(regexp.QuoteMeta(stmt)).WillReturnError(deniedErr)
			denied = true
			continue
		}
		if denied {
			break // the pass aborts at the denial; nothing later is staged
		}
		mock.ExpectQuery(regexp.QuoteMeta(stmt)).
			WillReturnRows(sqlmock.NewRows([]string{"status"}))
	}
	if !denied {
		panic("failedStepExpectations: body carries no EXECUTE stmt; to deny")
	}
	if after != nil {
		mock.ExpectQuery(guardDirtyStatusQuery).WillReturnRows(after)
	}
}

func statusRows(tables ...string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"table_name", "staged"})
	for _, table := range tables {
		rows.AddRow(table, false)
	}
	return rows
}

// TestRunMigrationsFailedStepRevertsWhatItNewlyDirtied: on a plain (non-drift)
// body error the runner checks out exactly the tables the step newly dirtied —
// never the ones already dirty before it — while a drift stop keeps every
// partial change and still comes back as *SchemaEncodingDriftError.
func TestRunMigrationsFailedStepRevertsWhatItNewlyDirtied(t *testing.T) {
	quietStderr(t)
	stubUpdatedAtGuard(t)
	zeroIssueRowCounter(t)

	t.Run("plain error checks out the step's new tables", func(t *testing.T) {
		body := migrationBody(t, migration0067Name)
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		failedStepExpectations(mock, body,
			statusRows(), // clean before the step
			statusRows("store_epoch", "issue_versions"))
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_CHECKOUT('--', ?, ?)")).
			WithArgs("issue_versions", "store_epoch").
			WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow(0))

		applied, err := runMigrations(context.Background(), db, mainSource, 66, 67, true)

		if applied != 0 {
			t.Errorf("applied = %d, want 0", applied)
		}
		if err == nil || !strings.Contains(err.Error(), deniedErr.Error()) {
			t.Fatalf("runMigrations err = %v, want the step's own denied error", err)
		}
		var dirty *DirtyTablesError
		if errors.As(err, &dirty) {
			t.Errorf("err is *DirtyTablesError %v; the denied statement must not be masked by the guard", dirty.Tables)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("unmet expectations (the revert did not run as expected): %v", err)
		}
	})

	t.Run("plain error spares tables dirty before the step", func(t *testing.T) {
		body := migrationBody(t, migration0067Name)
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		failedStepExpectations(mock, body,
			statusRows("config"), // the user's uncommitted row, before the step
			statusRows("config", "issue_versions", "store_epoch"))
		// The checkout names only the step's own two tables: config must stay
		// in the working set, untouched.
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_CHECKOUT('--', ?, ?)")).
			WithArgs("issue_versions", "store_epoch").
			WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow(0))

		_, err = runMigrations(context.Background(), db, mainSource, 66, 67, true)
		if err == nil || !strings.Contains(err.Error(), deniedErr.Error()) {
			t.Fatalf("runMigrations err = %v, want the step's own denied error", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("unmet expectations (pre-existing dirt must be spared): %v", err)
		}
	})
}
