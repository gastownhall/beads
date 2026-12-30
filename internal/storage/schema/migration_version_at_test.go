package schema

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

const versionAtRef = "remotes/origin/main"

func expectVersionAtShape(mock sqlmock.Sqlmock, hasTable, hasHash bool) {
	tables := sqlmock.NewRows([]string{"Tables"})
	if hasTable {
		tables.AddRow("schema_migrations")
	}
	mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES AS OF '" + versionAtRef + "' LIKE 'schema_migrations'")).
		WillReturnRows(tables)
	if !hasTable {
		return
	}
	cols := sqlmock.NewRows([]string{"Field"})
	if hasHash {
		cols.AddRow("content_hash")
	}
	mock.ExpectQuery(regexp.QuoteMeta("SHOW COLUMNS FROM schema_migrations AS OF '" + versionAtRef + "' LIKE 'content_hash'")).
		WillReturnRows(cols)
}

// TestMigrationVersionAt pins the three answers the proxied pre-merge schema
// guard acts on: a version (compare it), ok=false (unknown: merge as before),
// and an error (fail the pull). Only a genuine query failure is an error; a
// ref with no readable cursor is "unknown", or every pre-1.4 remote would be
// refused.
func TestMigrationVersionAt(t *testing.T) {
	selectRows := regexp.QuoteMeta("SELECT version, content_hash FROM schema_migrations AS OF '" + versionAtRef + "'")

	t.Run("highest hashed version", func(t *testing.T) {
		db, mock := newMockDB(t)
		expectVersionAtShape(mock, true, true)
		mock.ExpectQuery(selectRows).WillReturnRows(sqlmock.NewRows([]string{"version", "content_hash"}).
			AddRow(73, "h73").AddRow(75, "h75").AddRow(74, "h74").AddRow(76, nil).AddRow(77, ""))
		v, ok, err := MigrationVersionAt(context.Background(), db, versionAtRef)
		if err != nil || !ok || v != 75 {
			t.Fatalf("MigrationVersionAt = (%d, %v, %v), want (75, true, nil): unhashed rows do not count", v, ok, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	unknown := []struct {
		name   string
		expect func(sqlmock.Sqlmock)
	}{
		{"ref absent", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(regexp.QuoteMeta("SHOW TABLES AS OF '" + versionAtRef + "'")).
				WillReturnError(errors.New("Error 1105 (HY000): branch not found: remotes/origin/main"))
		}},
		{"no schema_migrations at ref", func(m sqlmock.Sqlmock) { expectVersionAtShape(m, false, false) }},
		{"pre-content_hash schema_migrations", func(m sqlmock.Sqlmock) { expectVersionAtShape(m, true, false) }},
		{"no hashed rows", func(m sqlmock.Sqlmock) {
			expectVersionAtShape(m, true, true)
			m.ExpectQuery(selectRows).WillReturnRows(sqlmock.NewRows([]string{"version", "content_hash"}).AddRow(1, nil))
		}},
		{"empty table", func(m sqlmock.Sqlmock) {
			expectVersionAtShape(m, true, true)
			m.ExpectQuery(selectRows).WillReturnRows(sqlmock.NewRows([]string{"version", "content_hash"}))
		}},
	}
	for _, tc := range unknown {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newMockDB(t)
			tc.expect(mock)
			v, ok, err := MigrationVersionAt(context.Background(), db, versionAtRef)
			if err != nil || ok || v != 0 {
				t.Fatalf("MigrationVersionAt = (%d, %v, %v), want (0, false, nil)", v, ok, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("query error is returned", func(t *testing.T) {
		db, mock := newMockDB(t)
		mock.ExpectQuery(regexp.QuoteMeta("SHOW TABLES AS OF '" + versionAtRef + "'")).WillReturnError(sql.ErrConnDone)
		_, ok, err := MigrationVersionAt(context.Background(), db, versionAtRef)
		if !errors.Is(err, sql.ErrConnDone) || ok {
			t.Fatalf("MigrationVersionAt = (ok=%v, %v), want the query error", ok, err)
		}
	})

	t.Run("empty ref is refused before any query", func(t *testing.T) {
		db, mock := newMockDB(t)
		if _, ok, err := MigrationVersionAt(context.Background(), db, ""); err == nil || ok {
			t.Fatalf("MigrationVersionAt(\"\") = (ok=%v, %v), want an error", ok, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("malformed ref is an error", func(t *testing.T) {
		db, _ := newMockDB(t)
		if _, ok, err := MigrationVersionAt(context.Background(), db, "x'; DROP TABLE issues; --"); err == nil || ok {
			t.Fatalf("MigrationVersionAt(malformed) = (ok=%v, %v), want an error", ok, err)
		}
	})
}
