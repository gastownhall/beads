package issueops

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// provTestEvent is a structurally valid event bound to issueID.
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

var (
	provIssuesProbe = regexp.QuoteMeta(`SELECT EXISTS(SELECT 1 FROM issues WHERE id = ?)`)
	provWispsProbe  = regexp.QuoteMeta(`SELECT EXISTS(SELECT 1 FROM wisps WHERE id = ?)`)
)

// TestRecordProvenanceEventInTxRefusesWisp pins bd-4kuqnx (GH #8815): an id
// that lives in wisps, not issues, is refused with a typed validation error
// before any INSERT. Under INSERT IGNORE the FK violation read as a duplicate.
func TestRecordProvenanceEventInTxRefusesWisp(t *testing.T) {
	_, mock, tx := beginMockTx(t)
	mock.ExpectQuery(provIssuesProbe).WithArgs("bd-wisp-1").
		WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
	mock.ExpectQuery(provWispsProbe).WithArgs("bd-wisp-1").
		WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))

	_, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent("bd-wisp-1"))
	if !errors.Is(err, ErrProvenanceOnWisp) {
		t.Fatalf("err = %v, want ErrProvenanceOnWisp", err)
	}
	if !errors.Is(err, storage.ErrValidation) {
		t.Fatalf("err = %v, want it to also be storage.ErrValidation", err)
	}
	if inserted {
		t.Fatal("inserted = true on a refused wisp")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations (an INSERT must not run): %v", err)
	}
}

// TestRecordProvenanceEventInTxRefusesMissingIssue: an id that names neither an
// issue nor a wisp is ErrNotFound before any INSERT, including when the wisps
// table does not exist. It used to read as "already recorded".
func TestRecordProvenanceEventInTxRefusesMissingIssue(t *testing.T) {
	for _, tt := range []struct {
		name  string
		wisps func(*sqlmock.ExpectedQuery)
	}{
		{"no issue and no wisp", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
		}},
		{"no issue and no wisps table", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnError(errors.New("Error 1146 (42S02): table not found: wisps"))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, mock, tx := beginMockTx(t)
			mock.ExpectQuery(provIssuesProbe).WithArgs("bd-gone").
				WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(false))
			tt.wisps(mock.ExpectQuery(provWispsProbe).WithArgs("bd-gone"))

			_, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent("bd-gone"))
			if !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("err = %v, want storage.ErrNotFound", err)
			}
			if errors.Is(err, ErrProvenanceOnWisp) {
				t.Fatalf("err = %v: a missing id is not a wisp", err)
			}
			if inserted {
				t.Fatal("inserted = true for a missing issue")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations (an INSERT must not run): %v", err)
			}
		})
	}
}

// provInsert matches the provenance write: a plain INSERT, never INSERT IGNORE,
// which downgraded every refusal (FK, NOT NULL, truncation) to a warning.
var provInsert = regexp.QuoteMeta(`INSERT INTO provenance_events`)

// expectProvIssue answers the existence probe for a durable issue.
func expectProvIssue(mock sqlmock.Sqlmock, id string) {
	mock.ExpectQuery(provIssuesProbe).WithArgs(id).
		WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow(true))
}

// TestRecordProvenanceEventInTxDuplicateIsIdempotent: a duplicate primary key
// is the only no-op. The first write reports inserted=true; a duplicate-key
// refusal reports the same id with inserted=false and a nil error.
func TestRecordProvenanceEventInTxDuplicateIsIdempotent(t *testing.T) {
	ev := provTestEvent("bd-1")
	wantID := ProvenanceEventID(ev)
	for _, tt := range []struct {
		name         string
		exec         func(*sqlmock.ExpectedExec)
		wantInserted bool
	}{
		{"first write", func(e *sqlmock.ExpectedExec) { e.WillReturnResult(sqlmock.NewResult(0, 1)) }, true},
		{"server duplicate", func(e *sqlmock.ExpectedExec) {
			e.WillReturnError(errors.New("Error 1062 (23000): Duplicate entry '" + wantID + "' for key 'provenance_events.PRIMARY'"))
		}, false},
		{"embedded duplicate", func(e *sqlmock.ExpectedExec) {
			e.WillReturnError(errors.New("duplicate primary key given: [" + wantID + "]"))
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, mock, tx := beginMockTx(t)
			expectProvIssue(mock, "bd-1")
			tt.exec(mock.ExpectExec(provInsert))

			id, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, ev)
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if id != wantID || inserted != tt.wantInserted {
				t.Fatalf("got (%s, %v), want (%s, %v)", id, inserted, wantID, tt.wantInserted)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

// TestRecordProvenanceEventInTxSurfacesOtherRefusals: a refusal that is not a
// duplicate primary key is an error, never the inserted=false no-op, and a
// write that reports success but touched no row is an error too, so the old
// silent (id, false, nil) cannot come back through RowsAffected.
func TestRecordProvenanceEventInTxSurfacesOtherRefusals(t *testing.T) {
	for _, tt := range []struct {
		name string
		exec func(*sqlmock.ExpectedExec)
	}{
		{"server FK violation", func(e *sqlmock.ExpectedExec) {
			e.WillReturnError(errors.New("Error 1452 (23000): Cannot add or update a child row: a foreign key constraint fails"))
		}},
		{"embedded FK violation", func(e *sqlmock.ExpectedExec) {
			e.WillReturnError(errors.New("cannot add or update a child row - Foreign key violation on fk: `fk_provenance_events_issue`"))
		}},
		{"value too long", func(e *sqlmock.ExpectedExec) {
			e.WillReturnError(errors.New("string 'xxx' is too large for column 'source'"))
		}},
		{"no row affected without an error", func(e *sqlmock.ExpectedExec) {
			e.WillReturnResult(sqlmock.NewResult(0, 0))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, mock, tx := beginMockTx(t)
			expectProvIssue(mock, "bd-1")
			tt.exec(mock.ExpectExec(provInsert))

			_, inserted, err := RecordProvenanceEventInTx(context.Background(), tx, provTestEvent("bd-1"))
			if err == nil {
				t.Fatalf("err = nil (inserted=%v), want the refusal surfaced", inserted)
			}
			if inserted {
				t.Fatal("inserted = true on a refused write")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}
