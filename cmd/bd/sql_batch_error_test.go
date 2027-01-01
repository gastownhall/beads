//go:build cgo

package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
)

// closeErrDriver returns one result set whose Close fails, the way
// go-sql-driver/mysql reports a statement that fails after the first
// result set of a batch.
type closeErrDriver struct{ columns []string }

func (d closeErrDriver) Open(string) (driver.Conn, error) { return closeErrConn(d), nil }

type closeErrConn struct{ columns []string }

func (closeErrConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unsupported") }
func (closeErrConn) Close() error                        { return nil }
func (closeErrConn) Begin() (driver.Tx, error)           { return nil, errors.New("unsupported") }
func (c closeErrConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return closeErrRows(c), nil
}

type closeErrRows struct{ columns []string }

func (r closeErrRows) Columns() []string { return r.columns }
func (closeErrRows) Close() error        { return errors.New("Error 1062: duplicate primary key") }
func (closeErrRows) Next([]driver.Value) error {
	return io.EOF
}

type rawDBStore struct {
	storage.DoltStorage
	db *sql.DB
}

func (s rawDBStore) DB() *sql.DB           { return s.db }
func (s rawDBStore) UnderlyingDB() *sql.DB { return s.db }

func TestSqlBatchReportsErrorAfterFirstResultSet(t *testing.T) {
	for _, tc := range []struct {
		name    string
		query   string
		columns []string
	}{
		{"select then failing insert", "SELECT 1; INSERT INTO t VALUES (1)", []string{"1"}},
		{"call then failing call", "CALL DOLT_ADD('t'); CALL DOLT_ADD('no_such_table')", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql.Register("bd-close-err-"+t.Name(), closeErrDriver{columns: tc.columns})
			db, err := sql.Open("bd-close-err-"+t.Name(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			oldStore, oldCtx, oldJSON := store, rootCtx, jsonOutput
			oldServerMode, oldProxied := serverMode, proxiedServerMode
			defer func() {
				store, rootCtx, jsonOutput = oldStore, oldCtx, oldJSON
				serverMode, proxiedServerMode = oldServerMode, oldProxied
			}()
			store = rawDBStore{db: db}
			rootCtx = context.Background()
			jsonOutput = false
			serverMode, proxiedServerMode = true, false

			_, err = captureStdoutWithError(t, func() error {
				return sqlCmd.RunE(sqlCmd, []string{tc.query})
			})
			if err == nil {
				t.Fatalf("bd sql %q returned nil, want the error of the failing statement", tc.query)
			}
		})
	}
}
