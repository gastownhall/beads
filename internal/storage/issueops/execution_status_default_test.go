package issueops

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// TestExecuteCreateFailsWhenTheStatusDefaultReadFails pins that a failed read
// of status.default fails the create. A missing key is "" with a nil error, so
// any error here is a real read failure. If the create swallowed it, the
// issue would be stored as `open` while the workspace default says otherwise,
// and the caller would see a success.
//
// The mock answers every config read the create makes before the status.default
// read, then fails that one. The create must return the read error, and the
// mock must see no write: a swallowed error runs on into more queries, which
// the mock refuses with an error that does not wrap the sentinel.
func TestExecuteCreateFailsWhenTheStatusDefaultReadFails(t *testing.T) {
	db, mock, tx := beginMockTx(t)
	defer db.Close()

	readFailure := errors.New("status.default read failed")
	configQuery := regexp.QuoteMeta("SELECT value FROM config WHERE `key` = ?")
	// NewBatchContext reads, in order: custom statuses, custom types, the
	// issue prefix and the allowed prefixes.
	mock.ExpectQuery(regexp.QuoteMeta("SELECT name, category FROM custom_statuses ORDER BY name")).
		WillReturnRows(sqlmock.NewRows([]string{"name", "category"}))
	mock.ExpectQuery(configQuery).WithArgs("status.custom").
		WillReturnRows(sqlmock.NewRows([]string{"value"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT name FROM custom_types ORDER BY name")).
		WillReturnRows(sqlmock.NewRows([]string{"name"}))
	mock.ExpectQuery(configQuery).WithArgs("types.custom").
		WillReturnRows(sqlmock.NewRows([]string{"value"}))
	mock.ExpectQuery(configQuery).WithArgs("issue_prefix").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("tst"))
	mock.ExpectQuery(configQuery).WithArgs("allowed_prefixes").
		WillReturnRows(sqlmock.NewRows([]string{"value"}))
	mock.ExpectQuery(configQuery).WithArgs("status.default").
		WillReturnError(readFailure)

	_, _, err := ExecuteCreate(context.Background(), tx, publicops.CreateRequest{
		Actor:           "writer",
		DefaultPriority: true,
		Issue:           &types.Issue{ID: "tst-1", Title: "no status", IssueType: types.TypeTask},
	})
	if !errors.Is(err, readFailure) {
		t.Fatalf("ExecuteCreate with a failing status.default read: err = %v, want it to wrap the read failure", err)
	}
	if !strings.Contains(err.Error(), "status.default") {
		t.Errorf("err = %v, want it to name status.default", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("the create did not stop at the failed read: %v", err)
	}
}
