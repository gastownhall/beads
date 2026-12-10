package issueops

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// TestResolveProtectedLabelsInTxReadsTheConfigRow pins the shared body's read
// of labels.protected: one config-row read, parsed through workapi's rule, an
// unset key protecting nothing — and a read error returned rather than read as
// "nothing protected", which would let the sweep delete what it should hold
// (PR #8747).
func TestResolveProtectedLabelsInTxReadsTheConfigRow(t *testing.T) {
	const query = "SELECT value FROM config WHERE `key` = ?"
	for _, test := range []struct {
		name    string
		script  func(mock sqlmock.Sqlmock)
		want    []string
		wantErr bool
	}{
		{"set", func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(query).WithArgs(publicops.SettingKeyLabelsProtected).
				WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(`["gt:merge-request"]`))
		}, []string{"gt:merge-request"}, false},
		{"set, comma form", func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(query).WithArgs(publicops.SettingKeyLabelsProtected).
				WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("gt:merge-request, ops"))
		}, []string{"gt:merge-request", "ops"}, false},
		{"unset", func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(query).WithArgs(publicops.SettingKeyLabelsProtected).
				WillReturnRows(sqlmock.NewRows([]string{"value"}))
		}, nil, false},
		{"read error", func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(query).WithArgs(publicops.SettingKeyLabelsProtected).
				WillReturnError(errors.New("connection reset"))
		}, nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()
			test.script(mock)
			got, err := ResolveProtectedLabelsInTx(context.Background(), db)
			if test.wantErr {
				if err == nil {
					t.Fatalf("ResolveProtectedLabelsInTx = %v, nil; want the read error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveProtectedLabelsInTx: %v", err)
			}
			for _, name := range test.want {
				if !got.Holds(issueForProtectedLabelTest(name)) {
					t.Errorf("ResolveProtectedLabelsInTx protects nothing named %q", name)
				}
			}
			if got.Holds(issueForProtectedLabelTest("never-named")) {
				t.Error("ResolveProtectedLabelsInTx holds a row carrying no protected label")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("unmet sqlmock expectations: %v", err)
			}
		})
	}
}

// issueForProtectedLabelTest builds the row a probe label rides on.
func issueForProtectedLabelTest(label string) *types.Issue {
	return &types.Issue{ID: "bd-probe", Labels: []string{label}}
}
