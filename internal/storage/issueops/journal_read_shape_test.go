package issueops

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const journalShapeProbeSQL = `SELECT COLUMN_NAME FROM INFORMATION_SCHEMA\.COLUMNS`

// TestJournalReadAsksATableNoStoreScoped pins the read a store makes with its
// journal disabled, which scopes no shape: the reader asks the table which
// columns it has and names only those. The table here is the one a clone
// holds between a pull that brought the main cursor to latest and the first
// write-intent open, which runs the ignored series: it has actor and neither
// model_id nor session_id. Naming them would fail the read with an
// unknown-column error.
func TestJournalReadAsksATableNoStoreScoped(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	probe := sqlmock.NewRows([]string{"COLUMN_NAME"})
	for _, column := range []string{"seq", "ts", "op", "issue_id", "actor", "issue_json", "dep_json", "comment_json"} {
		probe.AddRow(column)
	}
	mock.ExpectQuery(journalShapeProbeSQL).WithArgs(journalTableName).WillReturnRows(probe)
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT seq, CAST(ts AS CHAR), op, issue_id, actor, issue_json, dep_json, comment_json FROM bd_events_journal WHERE seq > ? ORDER BY seq ASC")).
		WithArgs(int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"seq", "ts", "op", "issue_id", "actor", "issue_json", "dep_json", "comment_json"}).
			AddRow(int64(1), "2026-01-02 03:04:05", "create", "bd-1", "alice", `{"id":"bd-1"}`, nil, nil))

	rows, err := readEventsRowsInTx(context.Background(), db, 0, 0)
	if err != nil {
		t.Fatalf("read of a table without model_id and session_id: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("read %d rows, want 1", len(rows))
	}
	if got := rows[0]; got.Actor != "alice" || got.ModelID != "" || got.SessionID != "" {
		t.Errorf("row = actor %q, model %q, session %q; want alice and neither of the others", got.Actor, got.ModelID, got.SessionID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// TestJournalReadKeepsTheCanonicalListWhenTheProbeFails pins the fallback: a
// probe that cannot answer says nothing about the table, so the read names
// every column, as it did before it asked.
func TestJournalReadKeepsTheCanonicalListWhenTheProbeFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(journalShapeProbeSQL).WithArgs(journalTableName).WillReturnError(errors.New("connection reset"))
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT seq, CAST(ts AS CHAR), op, issue_id, actor, model_id, session_id, issue_json, dep_json, comment_json FROM bd_events_journal WHERE seq > ? ORDER BY seq ASC")).
		WithArgs(int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"seq", "ts", "op", "issue_id", "actor", "model_id", "session_id", "issue_json", "dep_json", "comment_json"}).
			AddRow(int64(1), "2026-01-02 03:04:05", "create", "bd-1", "alice", "claude-x", "s-1", `{"id":"bd-1"}`, nil, nil))

	rows, err := readEventsRowsInTx(context.Background(), db, 0, 0)
	if err != nil {
		t.Fatalf("read after a failed probe: %v", err)
	}
	if len(rows) != 1 || rows[0].ModelID != "claude-x" || rows[0].SessionID != "s-1" {
		t.Errorf("rows = %+v, want one row carrying the model and the session", rows)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// TestJournalReadUsesTheScopedShapeWithoutAsking pins that a store's own
// probe result is not asked for again: a read of a transaction the store
// scoped a shape to sends the SELECT and nothing else.
func TestJournalReadUsesTheScopedShapeWithoutAsking(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	defer ScopeEventsJournalShape(db, &JournalShape{HasActor: true})()
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT seq, CAST(ts AS CHAR), op, issue_id, actor FROM bd_events_journal WHERE seq > ? ORDER BY seq ASC")).
		WithArgs(int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"seq", "ts", "op", "issue_id", "actor"}))

	if _, err := readEventsRowsInTx(context.Background(), db, 0, 0); err != nil {
		t.Fatalf("scoped read: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}
