package dolt

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	mysql "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/storage"
)

const wispProbeQuery = `SELECT 1 FROM wisps WHERE id = \? LIMIT 1`

// newGetIssueFixture is a doltTransaction over two sqlmock sessions, the
// regular one and the wisp (ignored) one. Cleanup rolls each transaction back
// before closing its database.
func newGetIssueFixture(t *testing.T) (*doltTransaction, sqlmock.Sqlmock, sqlmock.Sqlmock) {
	t.Helper()
	open := func(name string) (*sql.Tx, sqlmock.Sqlmock) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("new %s sqlmock: %v", name, err)
		}
		t.Cleanup(func() { _ = db.Close() })
		mock.ExpectBegin()
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("begin %s sqlmock transaction: %v", name, err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		return tx, mock
	}
	regularTx, regularMock := open("regular")
	ignoredTx, ignoredMock := open("ignored")
	return &doltTransaction{regularTx: regularTx, ignoredTx: ignoredTx}, regularMock, ignoredMock
}

// TestDoltTransactionGetIssueReturnsAFailedWispProbe (GH#8656): GetIssue picks
// the table with a probe of the wisps table on the wisp session. When that
// probe fails and the issues table does not hold the id, reading on in the
// issues table answered storage.ErrNotFound, which a --ref bond's collision
// check takes for a free ID. The probe's error is returned instead.
func TestDoltTransactionGetIssueReturnsAFailedWispProbe(t *testing.T) {
	tx, regularMock, ignoredMock := newGetIssueFixture(t)
	const id = "r-0ar.run"
	probeErr := errors.New("invalid connection")
	ignoredMock.ExpectQuery(wispProbeQuery).WithArgs(id).WillReturnError(probeErr)
	// The issues table holds no such row: what the read after a failed probe
	// used to find. GetIssue must not get that far.
	regularMock.ExpectQuery(`FROM issues`).WithArgs(id).WillReturnRows(sqlmock.NewRows([]string{"id"}))

	issue, err := tx.GetIssue(context.Background(), id)
	if err == nil {
		t.Fatalf("GetIssue = %+v, nil; want the wisp probe's error", issue)
	}
	if errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetIssue error %q wraps storage.ErrNotFound: a failed wisp probe read as an absent row", err)
	}
	if !errors.Is(err, probeErr) {
		t.Errorf("GetIssue error %q does not wrap the wisp probe's error %q", err, probeErr)
	}
	if err := ignoredMock.ExpectationsWereMet(); err != nil {
		t.Errorf("wisp session: %v", err)
	}
	if regularMock.ExpectationsWereMet() == nil {
		t.Error("GetIssue read the issues table after the wisp probe failed")
	}
}

// TestDoltTransactionGetIssueReadsAMissingWispsTableAsNoWisp: a database with
// no wisps table holds no wisp (sqlbuild.OptionalWispTable), so GetIssue reads
// the issues table and an absent id stays storage.ErrNotFound, as on the
// embedded stack (issueops.GetIssueInTx).
func TestDoltTransactionGetIssueReadsAMissingWispsTableAsNoWisp(t *testing.T) {
	tx, regularMock, ignoredMock := newGetIssueFixture(t)
	const id = "r-0ar.run"
	ignoredMock.ExpectQuery(wispProbeQuery).WithArgs(id).
		WillReturnError(&mysql.MySQLError{Number: 1146, Message: "table not found: wisps"})
	regularMock.ExpectQuery(`FROM issues`).WithArgs(id).WillReturnRows(sqlmock.NewRows([]string{"id"}))

	if _, err := tx.GetIssue(context.Background(), id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetIssue error = %v, want storage.ErrNotFound", err)
	}
	if err := regularMock.ExpectationsWereMet(); err != nil {
		t.Errorf("regular session: %v", err)
	}
	if err := ignoredMock.ExpectationsWereMet(); err != nil {
		t.Errorf("wisp session: %v", err)
	}
}
