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

// TestWispsLateColumnsMissing pins the #8392 open-time probe: drift only when
// an existing wisps table lacks no_history or started_at, with column names
// compared case-insensitively.
func TestWispsLateColumnsMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exists  bool
		columns []string
		want    bool
	}{
		{name: "wisps absent", exists: false, want: false},
		{name: "both late columns present", exists: true, columns: []string{"id", "no_history", "started_at"}, want: false},
		{name: "late columns in upper case", exists: true, columns: []string{"id", "NO_HISTORY", "Started_At"}, want: false},
		{name: "started_at missing", exists: true, columns: []string{"id", "no_history"}, want: true},
		{name: "no_history missing", exists: true, columns: []string{"id", "started_at"}, want: true},
		{name: "both late columns missing", exists: true, columns: []string{"id"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()
			expectWispsLateColumnsProbe(mock, tc.exists, tc.columns...)

			got, err := wispsLateColumnsMissing(context.Background(), db)
			if err != nil {
				t.Fatalf("wispsLateColumnsMissing: %v", err)
			}
			if got != tc.want {
				t.Errorf("wispsLateColumnsMissing(exists=%t, columns=%v) = %t, want %t", tc.exists, tc.columns, got, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}

	t.Run("probe errors", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			expect func(sqlmock.Sqlmock, error)
		}{
			{name: "database probe", expect: func(mock sqlmock.Sqlmock, err error) {
				mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = DATABASE()")).
					WillReturnError(err)
			}},
			{name: "column listing", expect: func(mock sqlmock.Sqlmock, err error) {
				expectCursorProbe(mock, "wisps", true)
				mock.ExpectQuery(`^SHOW COLUMNS FROM wisps$`).WillReturnError(err)
			}},
			{name: "second table probe", expect: func(mock sqlmock.Sqlmock, err error) {
				expectCursorProbe(mock, "wisps", false)
				mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = DATABASE()")).
					WillReturnError(err)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatalf("sqlmock.New: %v", err)
				}
				defer db.Close()
				driverErr := errors.New("probe failed")
				tc.expect(mock, driverErr)

				_, err = wispsLateColumnsMissing(context.Background(), db)
				if !errors.Is(err, driverErr) || !strings.Contains(err.Error(), "checking wisps late columns") {
					t.Fatalf("wispsLateColumnsMissing error = %v, want it to wrap %v", err, driverErr)
				}
			})
		}
	})
}

// TestHealWispsLateColumns pins the pass half of #8392: no statement past the
// probe on a healthy wisps table, the 0023/0027 DDL for exactly the missing
// column otherwise.
func TestHealWispsLateColumns(t *testing.T) {
	t.Run("nothing missing", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		expectWispsLateColumnsProbe(mock, true, "id", "no_history", "started_at")

		if err := healWispsLateColumns(context.Background(), db); err != nil {
			t.Fatalf("healWispsLateColumns: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("started_at missing", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		expectWispsLateColumnsProbe(mock, true, "id", "no_history")
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.TABLES`).WithArgs("wisps").
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.COLUMNS`).WithArgs("wisps", "no_history").
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.COLUMNS`).WithArgs("wisps", "started_at").
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectExec(`ALTER TABLE wisps ADD COLUMN started_at DATETIME`).
			WillReturnResult(sqlmock.NewResult(0, 0))

		if err := healWispsLateColumns(context.Background(), db); err != nil {
			t.Fatalf("healWispsLateColumns: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

// catalogRefusingMatcher is the regexp matcher, except that it refuses any
// statement reading INFORMATION_SCHEMA.COLUMNS or INFORMATION_SCHEMA.TABLES,
// whichever expectation it is offered to. Dolt does not push their predicates
// down, so each such read walks every database on the server.
func catalogRefusingMatcher() sqlmock.QueryMatcher {
	return sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		lower := strings.ToLower(actual)
		if strings.Contains(lower, "information_schema.columns") || strings.Contains(lower, "information_schema.tables") {
			return fmt.Errorf("sent a server-wide catalog read: %s", actual)
		}
		re, err := regexp.Compile(expected)
		if err != nil {
			return err
		}
		if !re.MatchString(actual) {
			return fmt.Errorf("%q does not match %q", actual, expected)
		}
		return nil
	})
}

// TestMigrationWorkNeededWhenWispsLateColumnsMissing pins the gate: a store
// with both cursors at latest, content_hash columns and custom tables in
// place still needs a pass when its wisps table lacks a late column (#8392).
// alreadyConverged inherits the answer, so the server fast path declines too.
// Every store open asks this, so the whole check runs under a matcher that
// refuses INFORMATION_SCHEMA.COLUMNS and INFORMATION_SCHEMA.TABLES reads.
func TestMigrationWorkNeededWhenWispsLateColumnsMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exists  bool
		columns []string
		want    bool
	}{
		{name: "healthy", exists: true, columns: []string{"id", "no_history", "started_at"}, want: false},
		{name: "wisps absent", exists: false, want: false},
		{name: "started_at missing", exists: true, columns: []string{"id", "no_history"}, want: true},
		{name: "both late columns missing", exists: true, columns: []string{"id"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(catalogRefusingMatcher()))
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()
			expectCursorProbe(mock, "schema_migrations", true)
			expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", LatestVersion())
			expectCursorProbe(mock, "ignored_schema_migrations", true)
			expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", LatestIgnoredVersion())
			expectIgnoredSentinelProbes(mock, true)
			expectContentHashColumnExists(mock)
			expectContentHashColumnExists(mock)
			expectScalar(mock, "SELECT COUNT(*) FROM custom_types", "count", 1)
			expectScalar(mock, "SELECT COUNT(*) FROM custom_statuses", "count", 1)
			expectWispsLateColumnsProbe(mock, tc.exists, tc.columns...)

			needed, err := migrationWorkNeeded(context.Background(), db)
			if err != nil {
				t.Fatalf("migrationWorkNeeded: %v", err)
			}
			if needed != tc.want {
				t.Errorf("migrationWorkNeeded = %t, want %t", needed, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}
