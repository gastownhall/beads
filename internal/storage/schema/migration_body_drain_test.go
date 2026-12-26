package schema

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// expectDrainedBody stages what execMigrationBody issues for a body on the
// drained apply path (#8818): one QueryContext per split statement, each
// returning a drained-empty result set.
func expectDrainedBody(mock sqlmock.Sqlmock, body string) {
	for _, stmt := range splitMigrationBody(body) {
		mock.ExpectQuery(regexp.QuoteMeta(stmt)).WillReturnRows(sqlmock.NewRows([]string{"status"}))
	}
}

// expectDrainedBodyFailingOnFirstStatement stages the body's first statement
// to fail with err. The pass aborts at it, so no later statement is staged.
func expectDrainedBodyFailingOnFirstStatement(mock sqlmock.Sqlmock, body string, err error) {
	stmts := splitMigrationBody(body)
	if len(stmts) == 0 {
		panic("expectDrainedBodyFailingOnFirstStatement: body splits to nothing")
	}
	mock.ExpectQuery(regexp.QuoteMeta(stmts[0])).WillReturnError(err)
}

// newDrainedBodyDB returns a *sql.DB whose every QueryContext answers with an
// empty, fully drained result set — the shape each statement of a split body
// produces on the drained apply path (#8818). It exists because *sql.Rows
// has no constructor outside a real driver, so mockDB-based fakes (which
// cannot fabricate rows) delegate body statements here instead of staging
// per-statement expectations. ExecContext, prepares and transactions stay
// errors: anything but a body statement reaching this DB fails loudly.
func newDrainedBodyDB(t *testing.T) *sql.DB {
	t.Helper()
	db := sql.OpenDB(drainedBodyConnector{})
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type drainedBodyConnector struct{}

func (drainedBodyConnector) Connect(context.Context) (driver.Conn, error) {
	return drainedBodyConn{}, nil
}

func (drainedBodyConnector) Driver() driver.Driver { return drainedBodyDriver{} }

type drainedBodyDriver struct{}

func (drainedBodyDriver) Open(string) (driver.Conn, error) { return drainedBodyConn{}, nil }

type drainedBodyConn struct{}

func (drainedBodyConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("drainedBodyConn: prepare not expected")
}

func (drainedBodyConn) Close() error { return nil }

func (drainedBodyConn) Begin() (driver.Tx, error) {
	return nil, errors.New("drainedBodyConn: begin not expected")
}

func (drainedBodyConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return drainedBodyRows{}, nil
}

type drainedBodyRows struct{}

func (drainedBodyRows) Columns() []string         { return []string{"status"} }
func (drainedBodyRows) Close() error              { return nil }
func (drainedBodyRows) Next([]driver.Value) error { return io.EOF }

// TestFrozenNonIdempotentMigrationsHaveRepairs guards the second half of the
// shared-server brick fix (ahdr-ovz / hq-oi0db). The init retry loop re-runs a
// whole migration after a transient, so any migration that writes the
// dolt_nonlocal_tables system table and commits it with CALL DOLT_COMMIT must
// survive replay. Two shapes are non-idempotent:
//
//   - a bare INSERT INTO dolt_nonlocal_tables (not INSERT IGNORE) replays into
//     "duplicate primary key given: [wisps]" (migration 0040), and
//   - a CALL DOLT_COMMIT without --skip-empty replays into "nothing to commit"
//     after an idempotent no-op DELETE/INSERT (migrations 0040 and 0041).
//
// The shipped bytes of 0040/0041 are frozen and content-hashed
// (scripts/check-migration-hygiene.sh check C), so they are NOT rewritten to be
// idempotent — that would fork every already-upgraded clone via the recorded
// content_hash. Instead each such migration must have a pre-migration repair
// registered in preMigrationRepairs that normalises state so the frozen body
// replays cleanly. This test tracks the embedded migrations rather than a
// hard-coded list, so a future non-idempotent nonlocal-table migration either
// gets a repair or fails here.
func TestFrozenNonIdempotentMigrationsHaveRepairs(t *testing.T) {
	for _, src := range []migrationSource{mainSource, ignoredSource} {
		for _, mf := range src.list() {
			data, err := fs.ReadFile(src.files, src.dir+"/"+mf.name)
			if err != nil {
				t.Fatalf("reading migration %s: %v", mf.name, err)
			}
			body := string(data)
			upper := strings.ToUpper(body)
			if !strings.Contains(upper, "DOLT_NONLOCAL_TABLES") {
				continue
			}

			nonIdempotent := false
			// Bare "INSERT INTO dolt_nonlocal_tables" — the dup-key shape.
			// "INSERT IGNORE INTO ..." does not contain this substring.
			if strings.Contains(upper, "INSERT INTO DOLT_NONLOCAL_TABLES") {
				nonIdempotent = true
			}
			// A self-commit without --skip-empty — the nothing-to-commit shape.
			for _, line := range strings.Split(body, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "--") {
					continue // SQL comment, not an executed statement
				}
				u := strings.ToUpper(trimmed)
				if strings.Contains(u, "CALL DOLT_COMMIT") && !strings.Contains(u, "--SKIP-EMPTY") {
					nonIdempotent = true
				}
			}
			if !nonIdempotent {
				continue
			}

			if _, ok := preMigrationRepairs[repairKey{src.cursorTable, mf.version}]; !ok {
				t.Errorf("%s (%s v%d) is a frozen non-idempotent dolt_nonlocal_tables migration but has no pre-migration repair registered in preMigrationRepairs; a retry replay will brick the database. Register a repair keyed to {%q, %d} rather than editing the shipped SQL.",
					mf.name, src.cursorTable, mf.version, src.cursorTable, mf.version)
			}
		}
	}
}
