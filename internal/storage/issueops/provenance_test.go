package issueops

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// These are sqlmock tests for the RecordProvenanceEventInTx contract: which
// statements it runs before the append, and which refusals reach the caller
// as errors rather than as the silent (id, false, nil) triple that read as
// "already recorded" while nothing was written (GH #8815). sqlmock rejects
// any statement without a registered expectation, so a case that registers
// no INSERT is a case that forbids the write. What a refusal means for real
// rows is checked against real engines by the cmd/bd provenance tests.

const (
	// The existence probes the record path owes its caller before appending.
	provSQLIssuesProbe = `SELECT EXISTS\(SELECT 1 FROM issues WHERE id = \?\)`
	provSQLWispsProbe  = `SELECT EXISTS\(SELECT 1 FROM wisps WHERE id = \?\)`
	// The append itself, anchored without IGNORE: INSERT IGNORE downgraded
	// every refusal (the FK on issue_id for a wisp id, an over-long source)
	// to a warning, which is the bug this contract pins shut.
	provSQLInsert = `INSERT INTO provenance_events\s+\(id, issue_id, kind, actor, ref, ref_kind, payload, source, occurred_at\)\s+VALUES \(\?, \?, \?, \?, \?, \?, \?, \?, \?\)`
)

// provTestEvent returns a structurally-valid event for issueID, with the
// fields the deterministic id is derived from.
func provTestEvent(issueID string) types.ProvenanceEvent {
	sha := "0123456789abcdef0123456789abcdef01234567"
	refKind := "git-sha"
	return types.ProvenanceEvent{
		IssueID: issueID,
		Kind:    types.ProvCommit,
		Source:  "probe",
		Ref:     &sha,
		RefKind: &refKind,
	}
}

// expectProvProbe registers one existence probe answer: exists says whether
// the id was found in table.
func expectProvProbe(mock sqlmock.Sqlmock, table, id string, exists bool) {
	mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM ` + table + ` WHERE id = \?\)`).
		WithArgs(id).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(exists))
}

// TestRecordProvenanceEventInTxRefusesWisp pins the wisp refusal (GH #8815):
// provenance binds to durable issues only — the FK on issue_id already says
// so — and the refusal is a typed error the caller classifies, never the
// silent inserted=false that INSERT IGNORE produced for the FK violation.
// The case registers no INSERT, so the write itself is forbidden too.
func TestRecordProvenanceEventInTxRefusesWisp(t *testing.T) {
	t.Parallel()
	_, mock, tx := beginMockTx(t)
	const id = "test-wisp-a1"
	expectProvProbe(mock, "issues", id, false)
	expectProvProbe(mock, "wisps", id, true)

	gotID, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent(id))
	if err == nil {
		t.Fatal("recording on a wisp must be refused with an error, not (id, false, nil)")
	}
	if !errors.Is(err, ErrProvenanceOnWisp) {
		t.Fatalf("error = %v, want it to match ErrProvenanceOnWisp", err)
	}
	if !errors.Is(err, storage.ErrValidation) {
		t.Fatalf("error = %v, want it to match storage.ErrValidation so every front door classifies it", err)
	}
	if inserted {
		t.Fatal("inserted must be false when the event is refused")
	}
	if gotID != "" {
		t.Fatalf("id = %q, want empty on refusal", gotID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a refused record must not run the INSERT: %v", err)
	}
}

// TestRecordProvenanceEventInTxInsert pins the append contract: a plain
// INSERT (no IGNORE — the anchor regex rejects it), where only a duplicate
// primary key is the idempotent no-op and a one-row insert reports
// inserted=true. INSERT IGNORE used to return the silent (id, false, nil)
// triple for every refusal, which read as "already recorded" (GH #8815).
func TestRecordProvenanceEventInTxInsert(t *testing.T) {
	t.Parallel()
	const id = "test-4kq-a1"

	t.Run("duplicate key is the idempotent no-op", func(t *testing.T) {
		t.Parallel()
		_, mock, tx := beginMockTx(t)
		expectProvProbe(mock, "issues", id, true)
		mock.ExpectExec(provSQLInsert).WithArgs(
			sqlmock.AnyArg(), id, "commit", nil, sqlmock.AnyArg(), sqlmock.AnyArg(), nil, "probe", nil,
		).WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'x' for key 'PRIMARY'"})

		gotID, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent(id))
		if err != nil {
			t.Fatalf("duplicate key must be the idempotent no-op, got error: %v", err)
		}
		if inserted {
			t.Fatal("a duplicate must report inserted=false")
		}
		if gotID == "" {
			t.Fatal("a duplicate still returns the deterministic id")
		}
	})

	t.Run("append reports inserted", func(t *testing.T) {
		t.Parallel()
		_, mock, tx := beginMockTx(t)
		expectProvProbe(mock, "issues", id, true)
		mock.ExpectExec(provSQLInsert).WithArgs(
			sqlmock.AnyArg(), id, "commit", nil, sqlmock.AnyArg(), sqlmock.AnyArg(), nil, "probe", nil,
		).WillReturnResult(sqlmock.NewResult(0, 1))

		gotID, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent(id))
		if err != nil {
			t.Fatalf("append failed: %v", err)
		}
		if !inserted {
			t.Fatal("a one-row insert must report inserted=true")
		}
		if gotID == "" {
			t.Fatal("an append returns the deterministic id")
		}
	})

	t.Run("other insert refusals are errors", func(t *testing.T) {
		t.Parallel()
		_, mock, tx := beginMockTx(t)
		expectProvProbe(mock, "issues", id, true)
		fkErr := &mysql.MySQLError{Number: 1452, Message: "Cannot add or update a child row: a foreign key constraint fails"}
		mock.ExpectExec(provSQLInsert).WithArgs(
			sqlmock.AnyArg(), id, "commit", nil, sqlmock.AnyArg(), sqlmock.AnyArg(), nil, "probe", nil,
		).WillReturnError(fkErr)

		gotID, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent(id))
		if err == nil {
			t.Fatal("an insert refusal other than a duplicate key must be an error, not (id, false, nil)")
		}
		if !errors.Is(err, fkErr) {
			t.Fatalf("error = %v, want it to wrap the engine refusal", err)
		}
		if errors.Is(err, ErrProvenanceOnWisp) {
			t.Fatalf("the FK backstop is a generic refusal (the pre-check classifies wisps), got: %v", err)
		}
		if inserted || gotID != "" {
			t.Fatalf("got (%q, %v), want (\"\", false) on refusal", gotID, inserted)
		}
	})

	t.Run("rows affected zero is an error", func(t *testing.T) {
		t.Parallel()
		_, mock, tx := beginMockTx(t)
		expectProvProbe(mock, "issues", id, true)
		mock.ExpectExec(provSQLInsert).WithArgs(
			sqlmock.AnyArg(), id, "commit", nil, sqlmock.AnyArg(), sqlmock.AnyArg(), nil, "probe", nil,
		).WillReturnResult(sqlmock.NewResult(0, 0))

		_, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent(id))
		if err == nil {
			t.Fatal("a nil-error insert reporting 0 affected rows must be an error, not the silent no-op triple")
		}
		if inserted {
			t.Fatal("inserted must be false when the insert is refused")
		}
	})
}

// TestRecordProvenanceEventInTxNotFound pins the missing-id refusal: an id
// that names neither an issue nor a wisp returns ErrNotFound — the same typed
// form RequireIssueOrWispInTx answers with — instead of appending (or silently
// dropping) an event for a subject the store does not hold. Both subtests
// register no INSERT, so no row can be written.
func TestRecordProvenanceEventInTxNotFound(t *testing.T) {
	t.Parallel()
	const id = "test-missing-a1"

	t.Run("neither issue nor wisp", func(t *testing.T) {
		t.Parallel()
		_, mock, tx := beginMockTx(t)
		expectProvProbe(mock, "issues", id, false)
		expectProvProbe(mock, "wisps", id, false)

		gotID, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent(id))
		if err == nil {
			t.Fatal("recording on a missing id must be refused with an error")
		}
		if !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("error = %v, want it to match storage.ErrNotFound", err)
		}
		if inserted || gotID != "" {
			t.Fatalf("got (%q, %v), want (\"\", false) on refusal", gotID, inserted)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("a refused record must not run the INSERT: %v", err)
		}
	})

	t.Run("wisps table absent", func(t *testing.T) {
		t.Parallel()
		_, mock, tx := beginMockTx(t)
		expectProvProbe(mock, "issues", id, false)
		// A missing wisps table counts as "not a wisp" (the tolerance
		// RequireIssueOrWispInTx applies), so the refusal is still
		// ErrNotFound, not the probe's own error.
		mock.ExpectQuery(provSQLWispsProbe).WithArgs(id).
			WillReturnError(&mysql.MySQLError{Number: 1146, Message: "table 'beads.wisps' doesn't exist"})

		_, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent(id))
		if err == nil {
			t.Fatal("recording on a missing id must be refused with an error")
		}
		if !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("error = %v, want it to match storage.ErrNotFound", err)
		}
		if inserted {
			t.Fatal("inserted must be false when the event is refused")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("a refused record must not run the INSERT: %v", err)
		}
	})
}
