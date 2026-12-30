package versioncontrolops

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"github.com/steveyegge/beads/internal/storage"
)

// These sqlmock tests pin PullInTx's control flow statement by statement, in
// sqlmock's default ordered mode: a statement the code sends that a test does
// not expect fails the call, so "no DOLT_MERGE was issued" and "the
// transaction rolled back" are asserted by the expectations themselves. The
// real-Dolt behavior (that a rollback really leaves the shared working set as
// it was) is pull_in_tx_dolt_test.go's job.

const (
	pullRemote    = "origin"
	pullBranch    = "main"
	pullTracking  = "remotes/origin/main"
	pullMergeRef  = "origin/main"
	credentialURL = "https://alice:s3cr3t-token@dolthub.example.com/org/db"
)

func newPullMock(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}

// expectPullStart expects the transaction, its two session flags and the
// fetch, answered with fetchErr.
func expectPullStart(mock sqlmock.Sqlmock, fetchErr error) {
	mock.ExpectBegin()
	expectConflictFlags(mock)
	q := mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_FETCH(?, ?)")).WithArgs(pullRemote, pullBranch)
	if fetchErr != nil {
		q.WillReturnError(fetchErr)
		return
	}
	q.WillReturnRows(sqlmock.NewRows([]string{"success"}).AddRow(1))
}

// expectFlagReset expects the post-transaction reset of both session flags.
func expectFlagReset(mock sqlmock.Sqlmock) {
	mock.ExpectExec(regexp.QuoteMeta("SET @@dolt_allow_commit_conflicts = 0")).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("SET @@dolt_force_transaction_commit = 0")).WillReturnResult(sqlmock.NewResult(0, 0))
}

func mergeRow(fastForward, conflicts int, message string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"hash", "fast_forward", "conflicts", "message"}).
		AddRow("abc", fastForward, conflicts, message)
}

func TestPullInTxFetchFailureIsARedactedTransferError(t *testing.T) {
	db, mock := newPullMock(t)
	fetchErr := errors.New("failed to get remote db: " + credentialURL + ": permission denied")
	expectPullStart(mock, fetchErr)
	mock.ExpectRollback()
	expectFlagReset(mock)

	beforeMergeRan := false
	_, err := PullInTx(context.Background(), db, PullParams{
		Remote: pullRemote, Branch: pullBranch,
		BeforeMerge: func(context.Context, *sql.Tx, string) error { beforeMergeRan = true; return nil },
	})
	var transfer *RemoteTransferError
	if !errors.As(err, &transfer) {
		t.Fatalf("PullInTx error = %v (%T), want a *RemoteTransferError", err, err)
	}
	if transfer.Procedure != "DOLT_FETCH" || transfer.Remote != pullRemote {
		t.Errorf("RemoteTransferError = {%q, %q}, want {DOLT_FETCH, origin}", transfer.Procedure, transfer.Remote)
	}
	if !errors.Is(err, fetchErr) {
		t.Errorf("PullInTx error does not unwrap to the fetch error")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "fetch from origin/main: ") {
		t.Errorf("error = %q, want the fetch-from prefix", msg)
	}
	if strings.Contains(msg, "s3cr3t-token") || strings.Contains(msg, "alice") {
		t.Errorf("error leaks the stored URL's credentials: %q", msg)
	}
	if !strings.Contains(msg, "permission denied") {
		t.Errorf("error lost Dolt's own reason: %q", msg)
	}
	if beforeMergeRan {
		t.Error("BeforeMerge ran after a failed fetch")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPullInTxSendsUser(t *testing.T) {
	db, mock := newPullMock(t)
	mock.ExpectBegin()
	expectConflictFlags(mock)
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_FETCH('--user', ?, ?, ?)")).WithArgs("alice", pullRemote, pullBranch).
		WillReturnError(errors.New("unauthenticated"))
	mock.ExpectRollback()
	expectFlagReset(mock)

	if _, err := PullInTx(context.Background(), db, PullParams{Remote: pullRemote, Branch: pullBranch, User: "alice"}); err == nil {
		t.Fatal("PullInTx succeeded over a failed fetch")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPullInTxBeforeMergeRefusalRollsBackWithoutMerging(t *testing.T) {
	db, mock := newPullMock(t)
	expectPullStart(mock, nil)
	mock.ExpectRollback()
	expectFlagReset(mock)

	refusal := errors.New("remote schema is newer")
	var gotRef string
	_, err := PullInTx(context.Background(), db, PullParams{
		Remote: pullRemote, Branch: pullBranch,
		BeforeMerge: func(_ context.Context, tx *sql.Tx, ref string) error {
			if tx == nil {
				t.Error("BeforeMerge got a nil tx")
			}
			gotRef = ref
			return refusal
		},
	})
	if err != refusal { // the refusal must come back unwrapped
		t.Fatalf("PullInTx error = %v, want BeforeMerge's error unwrapped", err)
	}
	if gotRef != pullTracking {
		t.Errorf("BeforeMerge tracking ref = %q, want %q", gotRef, pullTracking)
	}
	// Ordered expectations: a DOLT_MERGE would have been unexpected and failed
	// the call differently; the rollback is expected above.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPullInTxUpToDateMergeCommits(t *testing.T) {
	db, mock := newPullMock(t)
	expectPullStart(mock, nil)
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_MERGE(?)")).WithArgs(pullMergeRef).
		WillReturnError(errors.New("Already up to date."))
	expectConflicts(mock) // resolver: nothing to resolve
	expectConflicts(mock) // GetConflicts: nothing declined
	expectNoViolations(mock)
	mock.ExpectCommit()
	expectFlagReset(mock)

	report, err := PullInTx(context.Background(), db, PullParams{Remote: pullRemote, Branch: pullBranch})
	if err != nil {
		t.Fatalf("PullInTx: %v", err)
	}
	if report.Reported || report.Merged {
		t.Errorf("report = %+v, want nothing reported for an erroring no-op", report)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPullInTxReportsTheMergeRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows *sqlmock.Rows
		want MergeReport
	}{
		{"fast-forward", mergeRow(1, 0, "merge successful"),
			MergeReport{Reported: true, Merged: true, FastForward: true, Message: "merge successful"}},
		{"three-way", mergeRow(0, 0, "merge successful"),
			MergeReport{Reported: true, Merged: true, Message: "merge successful"}},
		{"no-op", mergeRow(0, 0, "Everything up-to-date"),
			MergeReport{Reported: true, Message: "Everything up-to-date"}},
		{"no fast_forward column", sqlmock.NewRows([]string{"hash", "conflicts", "message"}).AddRow("abc", 0, "merge successful"),
			MergeReport{Reported: true, Merged: true, Message: "merge successful"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newPullMock(t)
			expectPullStart(mock, nil)
			mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_MERGE(?)")).WithArgs(pullMergeRef).WillReturnRows(tc.rows)
			expectConflicts(mock)
			expectConflicts(mock)
			expectNoViolations(mock)
			mock.ExpectCommit()
			expectFlagReset(mock)

			report, err := PullInTx(context.Background(), db, PullParams{Remote: pullRemote, Branch: pullBranch})
			if err != nil {
				t.Fatalf("PullInTx: %v", err)
			}
			if report != tc.want {
				t.Errorf("report = %+v, want %+v", report, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPullInTxDeclinedConflictRollsBackWithTheConflicts(t *testing.T) {
	db, mock := newPullMock(t)
	expectPullStart(mock, nil)
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_MERGE(?)")).WithArgs(pullMergeRef).
		WillReturnRows(mergeRow(0, 1, "conflicts found"))
	// The resolver reads the conflict set and declines a non-memory config
	// key; GetConflicts then reads the same set, BEFORE the rollback.
	expectConflicts(mock, "config")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT our_key, their_key FROM dolt_conflicts_config")).
		WillReturnRows(sqlmock.NewRows([]string{"our_key", "their_key"}).AddRow("issue_prefix", "issue_prefix"))
	expectConflicts(mock, "config")
	mock.ExpectRollback()
	expectFlagReset(mock)

	_, err := PullInTx(context.Background(), db, PullParams{Remote: pullRemote, Branch: pullBranch})
	var mce *MergeConflictsError
	if !errors.As(err, &mce) {
		t.Fatalf("PullInTx error = %v, want *MergeConflictsError", err)
	}
	want := []storage.Conflict{{Field: "config", Count: 1}}
	if len(mce.Conflicts) != 1 || mce.Conflicts[0] != want[0] {
		t.Errorf("conflicts = %+v, want %+v", mce.Conflicts, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPullInTxUnrepairableViolationsRollBack(t *testing.T) {
	db, mock := newPullMock(t)
	expectPullStart(mock, nil)
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_MERGE(?)")).WithArgs(pullMergeRef).
		WillReturnRows(mergeRow(0, 1, "merge successful"))
	expectConflicts(mock)
	expectConflicts(mock)
	// A violation on a table the cascade repair does not know.
	expectViolations(mock, "custom_table")
	mock.ExpectRollback()
	expectFlagReset(mock)

	_, err := PullInTx(context.Background(), db, PullParams{Remote: pullRemote, Branch: pullBranch})
	if err == nil || !strings.Contains(err.Error(), "pull merge left constraint violations bd cannot auto-repair") {
		t.Fatalf("PullInTx error = %v, want the unrepairable-violation refusal", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPullInTxNonConflictMergeErrorRollsBack(t *testing.T) {
	db, mock := newPullMock(t)
	expectPullStart(mock, nil)
	mergeErr := errors.New("branch not found: origin/main")
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_MERGE(?)")).WithArgs(pullMergeRef).WillReturnError(mergeErr)
	expectConflicts(mock)
	expectConflicts(mock)
	expectNoViolations(mock)
	mock.ExpectRollback()
	expectFlagReset(mock)

	if _, err := PullInTx(context.Background(), db, PullParams{Remote: pullRemote, Branch: pullBranch}); !errors.Is(err, mergeErr) {
		t.Fatalf("PullInTx error = %v, want the merge statement's error", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A session whose flags cannot be reset must not go back to the pool with
// dolt_force_transaction_commit=1 on it: it is discarded.
func TestPullInTxDiscardsASessionItCannotReset(t *testing.T) {
	db, mock := newPullMock(t)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	expectPullStart(mock, errors.New("unreachable"))
	mock.ExpectRollback()
	mock.ExpectExec(regexp.QuoteMeta("SET @@dolt_allow_commit_conflicts = 0")).WillReturnError(errors.New("connection reset"))
	mock.ExpectExec(regexp.QuoteMeta("SET @@dolt_force_transaction_commit = 0")).WillReturnError(errors.New("connection reset"))
	mock.ExpectClose()

	if _, err := PullInTx(context.Background(), conn, PullParams{Remote: pullRemote, Branch: pullBranch}); err == nil {
		t.Fatal("PullInTx succeeded over a failed fetch")
	}
	_ = conn.Close()
	if open := db.Stats().OpenConnections; open != 0 {
		t.Fatalf("open connections after a failed reset = %d, want 0 (the session must be discarded)", open)
	}
}

func TestBranchHash(t *testing.T) {
	db, mock := newPullMock(t)
	q := regexp.QuoteMeta("SELECT hash FROM dolt_branches WHERE name = ?")
	mock.ExpectQuery(q).WithArgs("main").WillReturnRows(sqlmock.NewRows([]string{"hash"}).AddRow("h1"))
	mock.ExpectQuery(q).WithArgs("gone").WillReturnRows(sqlmock.NewRows([]string{"hash"}))
	mock.ExpectQuery(q).WithArgs("err").WillReturnError(sql.ErrConnDone)

	if h, err := BranchHash(context.Background(), db, "main"); h != "h1" || err != nil {
		t.Errorf("BranchHash(main) = (%q, %v), want (h1, nil)", h, err)
	}
	if h, err := BranchHash(context.Background(), db, "gone"); h != "" || err != nil {
		t.Errorf("BranchHash(gone) = (%q, %v), want (\"\", nil)", h, err)
	}
	if _, err := BranchHash(context.Background(), db, "err"); !errors.Is(err, sql.ErrConnDone) {
		t.Errorf("BranchHash(err) error = %v, want the query error", err)
	}
}

// verifyMock expects VerifyPullLanded's reads after the fast path: the
// refresh fetch (answered with refreshErr), the tracking ref's hash and the
// merge base. An empty remoteHash answers no row; an empty base answers NULL.
func verifyMock(mock sqlmock.Sqlmock, localHash string, refreshErr error, remoteHash, base string) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT hash FROM dolt_branches WHERE name = ?")).WithArgs(pullBranch).
		WillReturnRows(sqlmock.NewRows([]string{"hash"}).AddRow(localHash))
	fetch := mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_FETCH(?, ?)")).WithArgs(pullRemote, pullBranch)
	if refreshErr != nil {
		fetch.WillReturnError(refreshErr)
	} else {
		fetch.WillReturnRows(sqlmock.NewRows([]string{"success"}).AddRow(1))
	}
	remote := sqlmock.NewRows([]string{"hash"})
	if remoteHash != "" {
		remote.AddRow(remoteHash)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT hash FROM dolt_remote_branches WHERE name = ?")).WithArgs(pullTracking).
		WillReturnRows(remote)
	if remoteHash == "" {
		return
	}
	var b any
	if base != "" {
		b = base
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DOLT_MERGE_BASE(?, ?)")).WithArgs(pullBranch, pullTracking).
		WillReturnRows(sqlmock.NewRows([]string{"base"}).AddRow(b))
}

func TestVerifyPullLanded(t *testing.T) {
	ctx := context.Background()

	t.Run("head moved: no refresh", func(t *testing.T) {
		db, mock := newPullMock(t)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT hash FROM dolt_branches WHERE name = ?")).
			WillReturnRows(sqlmock.NewRows([]string{"hash"}).AddRow("new"))
		if err := VerifyPullLanded(ctx, db, pullRemote, pullBranch, "", "old"); err != nil {
			t.Fatalf("VerifyPullLanded = %v, want nil", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("nothing to merge", func(t *testing.T) {
		db, mock := newPullMock(t)
		verifyMock(mock, "L", nil, "L", "L")
		if err := VerifyPullLanded(ctx, db, pullRemote, pullBranch, "", "L"); err != nil {
			t.Fatalf("VerifyPullLanded = %v, want nil", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("empty preHead verifies", func(t *testing.T) {
		db, mock := newPullMock(t)
		verifyMock(mock, "M", nil, "R", "R")
		if err := VerifyPullLanded(ctx, db, pullRemote, pullBranch, "", ""); err != nil {
			t.Fatalf("VerifyPullLanded = %v, want nil (local contains the tracking ref)", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("behind a fast-forwardable tip", func(t *testing.T) {
		db, mock := newPullMock(t)
		verifyMock(mock, "L", nil, "R", "L")
		err := VerifyPullLanded(ctx, db, pullRemote, pullBranch, "", "L")
		if !errors.Is(err, ErrPullBehindFastForwardable) {
			t.Fatalf("VerifyPullLanded = %v, want ErrPullBehindFastForwardable", err)
		}
		for _, want := range []string{"merged nothing into main", "main is at L", "remotes/origin/main is at R"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
	})

	t.Run("diverged is a hard error", func(t *testing.T) {
		db, mock := newPullMock(t)
		verifyMock(mock, "L", nil, "R", "B")
		err := VerifyPullLanded(ctx, db, pullRemote, pullBranch, "", "L")
		if err == nil || errors.Is(err, ErrPullBehindFastForwardable) {
			t.Fatalf("VerifyPullLanded = %v, want a hard (non-retryable) error", err)
		}
		if !strings.Contains(err.Error(), "their common ancestor is B") {
			t.Errorf("error %q does not name the merge base", err)
		}
	})

	t.Run("fails open on no tracking row", func(t *testing.T) {
		db, mock := newPullMock(t)
		verifyMock(mock, "L", nil, "", "")
		if err := VerifyPullLanded(ctx, db, pullRemote, pullBranch, "", "L"); err != nil {
			t.Fatalf("VerifyPullLanded = %v, want nil", err)
		}
	})

	t.Run("fails open on a NULL merge base", func(t *testing.T) {
		db, mock := newPullMock(t)
		verifyMock(mock, "L", nil, "R", "")
		if err := VerifyPullLanded(ctx, db, pullRemote, pullBranch, "", "L"); err != nil {
			t.Fatalf("VerifyPullLanded = %v, want nil", err)
		}
	})

	t.Run("refresh failure is logged redacted and the check still runs", func(t *testing.T) {
		var buf bytes.Buffer
		prev := log.Writer()
		log.SetOutput(&buf)
		t.Cleanup(func() { log.SetOutput(prev) })

		db, mock := newPullMock(t)
		verifyMock(mock, "L", errors.New("cannot reach "+credentialURL), "R", "L")
		if err := VerifyPullLanded(ctx, db, pullRemote, pullBranch, "", "L"); !errors.Is(err, ErrPullBehindFastForwardable) {
			t.Fatalf("VerifyPullLanded = %v, want the stale-ref comparison to still run", err)
		}
		logged := buf.String()
		if !strings.Contains(logged, "could not refresh remotes/origin/main to verify the pull landed") {
			t.Errorf("log = %q, want the refresh warning", logged)
		}
		if strings.Contains(logged, "s3cr3t-token") {
			t.Errorf("log leaks credentials: %q", logged)
		}
	})

	t.Run("refresh authenticates with user", func(t *testing.T) {
		db, mock := newPullMock(t)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT hash FROM dolt_branches WHERE name = ?")).
			WillReturnRows(sqlmock.NewRows([]string{"hash"}).AddRow("L"))
		mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_FETCH('--user', ?, ?, ?)")).WithArgs("alice", pullRemote, pullBranch).
			WillReturnRows(sqlmock.NewRows([]string{"success"}).AddRow(1))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT hash FROM dolt_remote_branches WHERE name = ?")).
			WillReturnRows(sqlmock.NewRows([]string{"hash"}))
		if err := VerifyPullLanded(ctx, db, pullRemote, pullBranch, "alice", "L"); err != nil {
			t.Fatalf("VerifyPullLanded = %v, want nil", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}
