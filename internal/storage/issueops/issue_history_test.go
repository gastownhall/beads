package issueops

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

func TestIssueEventsPageOfTruncatesAndReportsMore(t *testing.T) {
	rows := []*types.Event{{ID: "c"}, {ID: "b"}, {ID: "a"}}
	page := IssueEventsPageOf(rows, 2)
	if len(page.Events) != 2 || !page.More || page.Events[1].ID != "b" {
		t.Fatalf("page = %+v, want [c b] and More", page)
	}
	page = IssueEventsPageOf(rows, 3)
	if len(page.Events) != 3 || page.More {
		t.Fatalf("exact page = %+v, want 3 rows and no More", page)
	}
	page = IssueEventsPageOf(rows, 0)
	if len(page.Events) != 3 || page.More {
		t.Fatalf("unlimited page = %+v, want every row and no More", page)
	}
	if page := IssueEventsPageOf(nil, 5); page.Events == nil || page.More {
		t.Fatalf("empty page = %+v, want a non-nil empty slice", page)
	}
}

func TestIssueSnapshotsOfKeepsTheNewest(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	entries := []*storage.HistoryEntry{
		{CommitHash: "c3", Committer: "a", CommitDate: at, Issue: &types.Issue{ID: "x"}},
		nil,
		{CommitHash: "c2", CommitDate: at.Add(-time.Hour), Issue: &types.Issue{ID: "x"}},
		{CommitHash: "c1", CommitDate: at.Add(-2 * time.Hour), Issue: &types.Issue{ID: "x"}},
	}
	got := IssueSnapshotsOf(entries, 0)
	if len(got) != 3 || got[0].CommitHash != "c3" || got[0].Committer != "a" || !got[0].CommitDate.Equal(at) {
		t.Fatalf("snapshots = %+v", got)
	}
	if got := IssueSnapshotsOf(entries, 1); len(got) != 1 || got[0].CommitHash != "c3" {
		t.Fatalf("limit 1 = %+v, want the newest", got)
	}
	if got := IssueSnapshotsOf(nil, 0); got == nil || len(got) != 0 {
		t.Fatalf("empty = %#v, want a non-nil empty slice", got)
	}
}

func TestValidateIssueHistoryRequests(t *testing.T) {
	for _, req := range []publicops.IssueEventsRequest{
		{}, {IssueID: "x", Limit: -1}, {IssueID: "x", Limit: publicops.MaxIssueEventsPage + 1},
	} {
		if err := ValidateIssueEventsRequest(req); !errors.Is(err, publicops.ErrValidation) {
			t.Errorf("ValidateIssueEventsRequest(%+v) = %v, want ErrValidation", req, err)
		}
	}
	if err := ValidateIssueEventsRequest(publicops.IssueEventsRequest{IssueID: "x", Limit: publicops.MaxIssueEventsPage}); err != nil {
		t.Errorf("max limit refused: %v", err)
	}
	for _, req := range []publicops.IssueHistoryRequest{{}, {IssueID: "x", Limit: -1}} {
		if err := ValidateIssueHistoryRequest(req); !errors.Is(err, publicops.ErrValidation) {
			t.Errorf("ValidateIssueHistoryRequest(%+v) = %v, want ErrValidation", req, err)
		}
	}
}

// TestIssueEventsPageInTxQueryShape pins the SQL the shared body sends: the
// keyset predicate, the (created_at DESC, id DESC) order and the one-row
// look-ahead, against the durable table for a non-wisp id.
func TestIssueEventsPageInTxQueryShape(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// IsActiveWispInTx probes the wisps table first; answer "no row".
	mock.ExpectQuery(regexp.QuoteMeta("wisps")).WillReturnRows(sqlmock.NewRows([]string{"x"}))
	mock.ExpectQuery(regexp.QuoteMeta("FROM events")+`\s+WHERE issue_id = \? AND \(created_at < \? OR \(created_at = \? AND id < \?\)\) ORDER BY created_at DESC, id DESC LIMIT 3`).
		WithArgs("bd-1", at, at, "e-9").
		WillReturnRows(sqlmock.NewRows([]string{"id", "issue_id", "event_type", "actor", "old_value", "new_value", "comment", "created_at"}).
			AddRow("e-8", "bd-1", "updated", "a", nil, nil, nil, at).
			AddRow("e-7", "bd-1", "updated", "a", nil, nil, nil, at).
			AddRow("e-6", "bd-1", "updated", "a", nil, nil, nil, at))

	page, err := IssueEventsPageInTx(context.Background(), db, publicops.IssueEventsRequest{
		IssueID: "bd-1", Limit: 2, After: &publicops.IssueEventPosition{CreatedAt: at, ID: "e-9"},
	})
	if err != nil {
		t.Fatalf("IssueEventsPageInTx: %v", err)
	}
	if len(page.Events) != 2 || !page.More || page.Events[0].ID != "e-8" {
		t.Fatalf("page = %+v", page)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestGetEventsInTxBreaksTiesByIDDescending pins the local audit read's order
// (owner Q8): created_at DESC, then id DESC, the order the served trail pages
// in, so a local `bd history --events` and a served one list one sequence.
func TestGetEventsInTxBreaksTiesByIDDescending(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("wisps")).WillReturnRows(sqlmock.NewRows([]string{"x"}))
	mock.ExpectQuery(regexp.QuoteMeta("FROM events") + `\s+WHERE issue_id = \?\s+ORDER BY created_at DESC, id DESC\s*$`).
		WithArgs("bd-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "issue_id", "event_type", "actor", "old_value", "new_value", "comment", "created_at"}))
	if _, err := GetEventsInTx(context.Background(), db, "bd-1", 0); err != nil {
		t.Fatalf("GetEventsInTx: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
