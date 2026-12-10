package issueops

import (
	"context"
	"regexp"
	"slices"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"github.com/steveyegge/beads/internal/types"
)

// TestSearchIssuesWithConfigInTxReadsEveryKeyOnTheSearchTx pins the body of
// storage.IssuesWithConfigSearcher with two keys: the search and a config read
// of each key, in key order, all on the one transaction, the values coming
// back in key order. `bd gc`'s decay reads types.retained and
// labels.protected this way.
func TestSearchIssuesWithConfigInTxReadsEveryKeyOnTheSearchTx(t *testing.T) {
	_, mock, tx := beginMockTx(t)
	mock.ExpectQuery("FROM wisps").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery("FROM issues").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	configQuery := regexp.QuoteMeta("SELECT value FROM config WHERE `key` = ?")
	mock.ExpectQuery(configQuery).WithArgs("types.retained").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("op"))
	mock.ExpectQuery(configQuery).WithArgs("labels.protected").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("gt:merge-request"))

	ephemeral := true
	issues, values, err := SearchIssuesWithConfigInTx(context.Background(), tx, "", types.IssueFilter{Ephemeral: &ephemeral},
		"types.retained", "labels.protected")
	if err != nil {
		t.Fatalf("SearchIssuesWithConfigInTx: %v", err)
	}
	if len(issues) != 0 {
		t.Errorf("issues = %v, want none", issues)
	}
	if want := []string{"op", "gt:merge-request"}; !slices.Equal(values, want) {
		t.Errorf("values = %q, want %q (key order)", values, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("reads on the transaction: %v", err)
	}
}
