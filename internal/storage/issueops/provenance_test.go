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
