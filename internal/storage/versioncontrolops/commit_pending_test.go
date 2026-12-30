package versioncontrolops

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func expectPendingCount(mock sqlmock.Sqlmock, n int) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM dolt_status s")).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(n))
}

func TestCommitPendingOnConn(t *testing.T) {
	ctx := context.Background()
	const msg = "bd: commit pending before push"

	t.Run("nothing pending issues no commit", func(t *testing.T) {
		db, mock := newPullMock(t)
		expectPendingCount(mock, 0)
		committed, err := CommitPendingOnConn(ctx, db, msg, testAuthor)
		if committed || err != nil {
			t.Fatalf("CommitPendingOnConn = (%v, %v), want (false, nil)", committed, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("pending commits everything with the author", func(t *testing.T) {
		db, mock := newPullMock(t)
		expectPendingCount(mock, 2)
		expectDrainedCall(mock, "CALL DOLT_COMMIT('-Am', ?, '--author', ?)", msg, testAuthor)
		committed, err := CommitPendingOnConn(ctx, db, msg, testAuthor)
		if !committed || err != nil {
			t.Fatalf("CommitPendingOnConn = (%v, %v), want (true, nil)", committed, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("empty author omits --author", func(t *testing.T) {
		db, mock := newPullMock(t)
		expectPendingCount(mock, 1)
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_COMMIT('-Am', ?)") + "$").WithArgs(msg).
			WillReturnRows(sqlmock.NewRows([]string{"hash"}).AddRow("h"))
		committed, err := CommitPendingOnConn(ctx, db, msg, "")
		if !committed || err != nil {
			t.Fatalf("CommitPendingOnConn = (%v, %v), want (true, nil)", committed, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("nothing to commit is tolerated", func(t *testing.T) {
		db, mock := newPullMock(t)
		expectPendingCount(mock, 1)
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_COMMIT(")).
			WillReturnError(errors.New("Error 1105 (HY000): nothing to commit"))
		committed, err := CommitPendingOnConn(ctx, db, msg, testAuthor)
		if committed || err != nil {
			t.Fatalf("CommitPendingOnConn = (%v, %v), want (false, nil)", committed, err)
		}
	})

	t.Run("commit error is returned", func(t *testing.T) {
		db, mock := newPullMock(t)
		expectPendingCount(mock, 1)
		boom := errors.New("Error 1105 (HY000): cannot commit with conflicts")
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_COMMIT(")).WillReturnError(boom)
		committed, err := CommitPendingOnConn(ctx, db, msg, testAuthor)
		if committed || !errors.Is(err, boom) {
			t.Fatalf("CommitPendingOnConn = (%v, %v), want (false, the commit error)", committed, err)
		}
	})

	t.Run("status read error is returned", func(t *testing.T) {
		db, mock := newPullMock(t)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM dolt_status s")).WillReturnError(sql.ErrConnDone)
		committed, err := CommitPendingOnConn(ctx, db, msg, testAuthor)
		if committed || !errors.Is(err, sql.ErrConnDone) {
			t.Fatalf("CommitPendingOnConn = (%v, %v), want (false, the status error)", committed, err)
		}
	})
}

const (
	recomputeMarkerRead = "SELECT value FROM metadata WHERE `key` = ?"
	recomputeHead       = "0123456789abcdefghijklmnopqrstuv"
)

func TestRecomputeBlockedAfterPullOnConn(t *testing.T) {
	ctx := context.Background()

	// A recompute that fails leaves the bd-578h9.11 marker in a transaction
	// of its own and returns the recompute's error. An invalid from-commit is
	// the cheapest real failure of issueops.RecomputeIsBlockedAfterMergeInTx;
	// the marker records "full" for it.
	t.Run("failure records the pending marker", func(t *testing.T) {
		db, mock := newPullMock(t)
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta(recomputeMarkerRead)).WillReturnRows(sqlmock.NewRows([]string{"value"}))
		mock.ExpectRollback()
		mock.ExpectBegin()
		mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO metadata (`key`, value) VALUES (?, ?)")).
			WithArgs("is_blocked_recompute_pending", "full").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		err := RecomputeBlockedAfterPullOnConn(ctx, db, "not-a-hash", testAuthor)
		if err == nil || !strings.Contains(err.Error(), "invalid from-commit") {
			t.Fatalf("RecomputeBlockedAfterPullOnConn = %v, want the recompute's own error", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	// A marker that cannot be written does not replace the recompute error.
	t.Run("marker failure keeps the recompute error", func(t *testing.T) {
		db, mock := newPullMock(t)
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta(recomputeMarkerRead)).WillReturnRows(sqlmock.NewRows([]string{"value"}))
		mock.ExpectRollback()
		mock.ExpectBegin().WillReturnError(sql.ErrConnDone)

		err := RecomputeBlockedAfterPullOnConn(ctx, db, "not-a-hash", testAuthor)
		if err == nil || !strings.Contains(err.Error(), "invalid from-commit") {
			t.Fatalf("RecomputeBlockedAfterPullOnConn = %v, want the recompute's own error", err)
		}
	})

	// Nothing merged: the recompute is a no-op, and so is the commit.
	t.Run("nothing merged commits nothing", func(t *testing.T) {
		db, mock := newPullMock(t)
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta(recomputeMarkerRead)).WillReturnRows(sqlmock.NewRows([]string{"value"}))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT DOLT_HASHOF('HEAD')")).
			WillReturnRows(sqlmock.NewRows([]string{"h"}).AddRow(recomputeHead))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM dolt_status WHERE table_name IN ('issues', 'dependencies')")).
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
		mock.ExpectCommit()
		expectPendingCount(mock, 0)

		if err := RecomputeBlockedAfterPullOnConn(ctx, db, recomputeHead, testAuthor); err != nil {
			t.Fatalf("RecomputeBlockedAfterPullOnConn = %v, want nil", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	// The commit stages issues alone, under the pull-recompute message and
	// the caller's author.
	t.Run("commit stages issues alone", func(t *testing.T) {
		db, mock := newPullMock(t)
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta(recomputeMarkerRead)).WillReturnRows(sqlmock.NewRows([]string{"value"}))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT DOLT_HASHOF('HEAD')")).
			WillReturnRows(sqlmock.NewRows([]string{"h"}).AddRow(recomputeHead))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM dolt_status WHERE table_name IN ('issues', 'dependencies')")).
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
		mock.ExpectCommit()
		expectPendingCount(mock, 3)
		expectDrainedCall(mock, "CALL DOLT_ADD(?)", "issues")
		expectStagedChanges(mock)
		expectDrainedCall(mock, "CALL DOLT_COMMIT('-m', ?, '--author', ?)", PullRecomputeCommitMsg, testAuthor)

		if err := RecomputeBlockedAfterPullOnConn(ctx, db, recomputeHead, testAuthor); err != nil {
			t.Fatalf("RecomputeBlockedAfterPullOnConn = %v, want nil", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}
