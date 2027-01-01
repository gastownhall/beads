package dolt

import (
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/types"
)

// IterIssues writes its own lease overlay instead of going through the shared
// search, so it has to ask for the lookup join itself. The plan the hint buys
// is pinned by embeddeddolt's TestSearchPlansDoNotScanIssues.
func TestIterIssuesAsksForLeaseLookupJoin(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectBegin()
	mock.ExpectQuery("^" + regexp.QuoteMeta("SELECT /*+ LOOKUP_JOIN(issues, leases) */ ") + "(?s).* FROM issues LEFT JOIN leases ").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	status := types.StatusOpen
	it, err := (&DoltStore{db: db}).IterIssues(t.Context(), "", types.IssueFilter{Status: &status})
	if err != nil {
		t.Fatal(err)
	}
	_ = it.Close()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
