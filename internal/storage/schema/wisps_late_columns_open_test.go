package schema

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// The #8392 open-time repair, pinned statement by statement. wisps is
// dolt-ignored and therefore clone-local: a clone whose schema_migrations
// cursor arrived at 0053 or later without executing that migration can carry
// a wisps table without the late columns 0023/0027 add only when wisps
// exists when they run. The pre-0053 repair is keyed to a pending 0053 and
// never runs again, so RELEASING.md prescribes the open-time shape for stores
// already at latest: a probe as the last migrationWorkNeeded term (which
// alreadyConverged inherits) plus a heal inside the locked pass.
//
// The probe must never read INFORMATION_SCHEMA.COLUMNS/TABLES, which Dolt
// answers by scanning every database on the server (seconds where SHOW COLUMNS
// is sub-100ms on a shared server), and must never issue SHOW COLUMNS on an
// absent table: a failing statement pins the pooled Dolt session to its
// pre-statement catalog for the rest of its life (be-bv7x, the reason
// tableInCurrentDatabase exists). These tests lock both, and the SHOW-based
// statement stream, statement by statement.

// expectWispsLateColumnsHealthy mocks the wisps late-columns probe on a
// healthy clone: the session-database guard, the SHOW TABLES listing carrying
// wisps, and the SHOW COLUMNS read that lists both late columns. It is what
// every converged open pays (the migrationWorkNeeded term heals the drift,
// so alwaysConverged's fast path does not fire on a drifted clone).
func expectWispsLateColumnsHealthy(mock sqlmock.Sqlmock) {
	expectWispsLateColumnsSessionUsable(mock)
	expectShowTable(mock, "wisps", true)
	mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM wisps")).
		WillReturnRows(showColumnsRows("no_history", "started_at"))
}

// expectWispsLateColumnsAbsent mocks the probe on a clone with no local
// wisps table: the guard and the listing, and crucially NO SHOW COLUMNS,
// which would fail and pin the session (be-bv7x). An absent table reports
// "not drifted": ignored/0001 creates the full shape when it materializes.
func expectWispsLateColumnsAbsent(mock sqlmock.Sqlmock) {
	expectWispsLateColumnsSessionUsable(mock)
	expectShowTable(mock, "wisps", false)
}

// expectWispsLateColumnsSessionUsable mocks the usable-database read that
// precedes every SHOW TABLES in this package (see tableInCurrentDatabase).
func expectWispsLateColumnsSessionUsable(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = DATABASE()")).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
}

// expectAtLatestNoBackfillPreamble mocks migrationWorkNeeded's terms ahead
// of the wisps late-columns probe on an otherwise fully converged store:
// both cursors at latest, both content_hash columns present, no custom
// status/type backfill pending.
func expectAtLatestNoBackfillPreamble(mock sqlmock.Sqlmock) {
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", LatestVersion())
	expectCursorProbe(mock, "ignored_schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", LatestIgnoredVersion())
	expectIgnoredSentinelProbes(mock, true)
	expectContentHashColumnExists(mock)
	expectContentHashColumnExists(mock)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_types", "count", 1)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_statuses", "count", 1)
}

// TestMigrationWorkNeededReportsDriftedWispsLateColumns_8392 pins the gate
// term: on a store whose only drift is an existing wisps table lacking either
// late column, migrationWorkNeeded — and so alreadyConverged, and the locked
// MigrateUp pass behind it — must report work, using exactly the three
// SHOW-based statements and no more.
func TestMigrationWorkNeededReportsDriftedWispsLateColumns_8392(t *testing.T) {
	driverErr := errors.New("driver: boom")

	cases := []struct {
		name    string
		expect  func(sqlmock.Sqlmock)
		needed  bool
		wantErr error
	}{
		{
			// A healthy clone probes and reports nothing.
			name:    "both_present",
			expect:  expectWispsLateColumnsHealthy,
			needed:  false,
			wantErr: nil,
		},
		{
			// The reporter's shape: the 2026-04 WispsTableSchema, which
			// predates 0027's started_at.
			name: "started_at_missing",
			expect: func(mock sqlmock.Sqlmock) {
				expectWispsLateColumnsSessionUsable(mock)
				expectShowTable(mock, "wisps", true)
				mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM wisps")).
					WillReturnRows(showColumnsRows("no_history"))
			},
			needed: true,
		},
		{
			// The mirror shape: a wisps predating 0023's no_history.
			name: "no_history_missing",
			expect: func(mock sqlmock.Sqlmock) {
				expectWispsLateColumnsSessionUsable(mock)
				expectShowTable(mock, "wisps", true)
				mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM wisps")).
					WillReturnRows(showColumnsRows("started_at"))
			},
			needed: true,
		},
		{
			// An absent wisps table is not drift: ignored/0001 creates the
			// full shape when it materializes one, and the probe must not
			// even send the SHOW COLUMNS (expectations below end at the
			// listing, so one sent here fails the run).
			name:   "wisps_absent",
			expect: expectWispsLateColumnsAbsent,
			needed: false,
		},
		{
			name: "show_columns_error_propagates",
			expect: func(mock sqlmock.Sqlmock) {
				expectWispsLateColumnsSessionUsable(mock)
				expectShowTable(mock, "wisps", true)
				mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM wisps")).
					WillReturnError(driverErr)
			},
			needed:  false,
			wantErr: driverErr,
		},
		{
			// tableInCurrentDatabase's guard fails closed: an unreadable
			// session-database state must not read as "not drifted".
			name: "session_database_error_propagates",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta(
					"SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = DATABASE()")).
					WillReturnError(driverErr)
			},
			needed:  false,
			wantErr: driverErr,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failOnSwallowedAdvisory(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()
			expectAtLatestNoBackfillPreamble(mock)
			tc.expect(mock)

			needed, err := migrationWorkNeeded(context.Background(), db)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("migrationWorkNeeded error = %v, want it to wrap %v", err, tc.wantErr)
				}
				if needed {
					t.Fatal("migrationWorkNeeded = true alongside an error, want false")
				}
			} else {
				if err != nil {
					t.Fatalf("migrationWorkNeeded: %v", err)
				}
				if needed != tc.needed {
					t.Fatalf("migrationWorkNeeded = %t, want %t (a drifted clone must not read as converged)", needed, tc.needed)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations (a probe statement the gate did not owe, or one it failed to send): %v", err)
			}
		})
	}
}

// refusingInformationSchemaMatcher is a sqlmock query matcher that wraps the
// default regexp matcher and fails any executed statement that reads
// INFORMATION_SCHEMA.COLUMNS or INFORMATION_SCHEMA.TABLES — the scans Dolt
// answers by walking every database on the server. sqlmock surfaces a matcher
// refusal as the statement's error, so the tests using it fail loudly the
// first time the probe (or anything it shares an open with) regresses to the
// expensive form.
func refusingInformationSchemaMatcher(expectedSQL, actualSQL string) error {
	upper := strings.ToUpper(actualSQL)
	if strings.Contains(upper, "INFORMATION_SCHEMA.COLUMNS") || strings.Contains(upper, "INFORMATION_SCHEMA.TABLES") {
		return fmt.Errorf("statement reads INFORMATION_SCHEMA.COLUMNS/TABLES, forbidden on the per-open probe path: %s", actualSQL)
	}
	return sqlmock.QueryMatcherRegexp.Match(expectedSQL, actualSQL)
}

// TestMigrationWorkNeededNeverScansInformationSchema_8392 runs the whole
// migrationWorkNeeded probe against a mock that refuses
// INFORMATION_SCHEMA.COLUMNS/TABLES outright. The wisps late-columns term
// runs on every converged open, so the SHOW-based prober it shares is the
// only acceptable shape here.
func TestMigrationWorkNeededNeverScansInformationSchema_8392(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(
		sqlmock.QueryMatcherFunc(refusingInformationSchemaMatcher)))
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	expectAtLatestNoBackfillPreamble(mock)
	expectWispsLateColumnsHealthy(mock)

	needed, err := migrationWorkNeeded(context.Background(), db)
	if err != nil {
		t.Fatalf("migrationWorkNeeded: %v", err)
	}
	if needed {
		t.Fatal("migrationWorkNeeded = true on a healthy clone, want false")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// TestHealWispsLateColumnsAddsExactlyWhatIsMissing_8392 pins the heal's own
// statement stream: it re-probes with the same three SHOW-based statements
// the gate used, ALTERs exactly the missing columns in the shared list's
// order (0023's no_history before 0027's started_at), and touches nothing
// when the table is absent or already healthy.
func TestHealWispsLateColumnsAddsExactlyWhatIsMissing_8392(t *testing.T) {
	exactExec := func(sql string) string { return "^" + regexp.QuoteMeta(sql) + "$" }
	driverErr := errors.New("driver: boom")

	cases := []struct {
		name    string
		expect  func(sqlmock.Sqlmock)
		healed  bool
		wantErr error
	}{
		{
			// The reporter shape: both columns gone, both ALTERs owed in
			// list order.
			name: "both_missing",
			expect: func(mock sqlmock.Sqlmock) {
				expectWispsLateColumnsSessionUsable(mock)
				expectShowTable(mock, "wisps", true)
				mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM wisps")).
					WillReturnRows(showColumnsRows())
				mock.ExpectExec(exactExec("ALTER TABLE wisps ADD COLUMN no_history TINYINT(1) DEFAULT 0")).
					WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectExec(exactExec("ALTER TABLE wisps ADD COLUMN started_at DATETIME")).
					WillReturnResult(sqlmock.NewResult(0, 0))
			},
			healed: true,
		},
		{
			// Re-entry after a kill between the two ALTERs, and the
			// no_history_only drift: only the one missing column.
			name: "no_history_missing",
			expect: func(mock sqlmock.Sqlmock) {
				expectWispsLateColumnsSessionUsable(mock)
				expectShowTable(mock, "wisps", true)
				mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM wisps")).
					WillReturnRows(showColumnsRows("started_at"))
				mock.ExpectExec(exactExec("ALTER TABLE wisps ADD COLUMN no_history TINYINT(1) DEFAULT 0")).
					WillReturnResult(sqlmock.NewResult(0, 0))
			},
			healed: true,
		},
		{
			// The 2026-04 WispsTableSchema shape: only started_at is owed.
			name: "started_at_missing",
			expect: func(mock sqlmock.Sqlmock) {
				expectWispsLateColumnsSessionUsable(mock)
				expectShowTable(mock, "wisps", true)
				mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM wisps")).
					WillReturnRows(showColumnsRows("no_history"))
				mock.ExpectExec(exactExec("ALTER TABLE wisps ADD COLUMN started_at DATETIME")).
					WillReturnResult(sqlmock.NewResult(0, 0))
			},
			healed: true,
		},
		{
			// A healthy clone: the re-probe, and no ALTER.
			name:   "both_present",
			expect: expectWispsLateColumnsHealthy,
			healed: false,
		},
		{
			// An absent wisps table is not drift; no SHOW COLUMNS may be
			// sent to it (expectations end at the listing).
			name:   "wisps_absent",
			expect: expectWispsLateColumnsAbsent,
			healed: false,
		},
		{
			name: "alter_error_wraps_column",
			expect: func(mock sqlmock.Sqlmock) {
				expectWispsLateColumnsSessionUsable(mock)
				expectShowTable(mock, "wisps", true)
				mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM wisps")).
					WillReturnRows(showColumnsRows("no_history"))
				mock.ExpectExec(exactExec("ALTER TABLE wisps ADD COLUMN started_at DATETIME")).
					WillReturnError(driverErr)
			},
			healed:  false,
			wantErr: driverErr,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failOnSwallowedAdvisory(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()
			tc.expect(mock)

			healed, err := healWispsLateColumns(context.Background(), db)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("healWispsLateColumns error = %v, want it to wrap %v", err, tc.wantErr)
				}
				if !strings.Contains(err.Error(), "healing wisps.started_at at open") {
					t.Fatalf("healWispsLateColumns error = %q, want it to name the healed column at open", err)
				}
			} else if err != nil {
				t.Fatalf("healWispsLateColumns: %v", err)
			}
			if healed != tc.healed {
				t.Fatalf("healWispsLateColumns healed = %t, want %t (callers count this toward MigrateUp's total)", healed, tc.healed)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}
