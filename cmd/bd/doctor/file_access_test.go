package doctor

import (
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/steveyegge/beads/internal/doltsecure"
)

// TestFileAccessConfinementCheck: a bd-managed server that reports no
// secure_file_priv (one an older bd started) is a warning whose fix is the
// restart for its mode; a confined one is OK, and a failed read is a warning.
func TestFileAccessConfinementCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		value  any
		err    error
		status string
		fix    string
	}{
		{"unconfined", "", nil, StatusWarning, doltsecure.SharedServerMode.Fix()},
		{"NULL", nil, nil, StatusWarning, doltsecure.SharedServerMode.Fix()},
		{"confined", "/home/u/.beads/secure-file-priv/0123/files", nil, StatusOK, ""},
		{"read fails", nil, errors.New("boom"), StatusWarning, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			q := mock.ExpectQuery(`SELECT @@secure_file_priv`)
			if tc.err != nil {
				q.WillReturnError(tc.err)
			} else {
				q.WillReturnRows(sqlmock.NewRows([]string{"@@secure_file_priv"}).AddRow(tc.value))
			}
			got := fileAccessConfinementCheck(db, doltsecure.SharedServerMode)
			if got.Status != tc.status || got.Fix != tc.fix {
				t.Errorf("check = %+v, want status %s fix %q", got, tc.status, tc.fix)
			}
			if tc.status == StatusOK && !strings.Contains(got.Message, "secure-file-priv") {
				t.Errorf("OK message %q does not name the directory", got.Message)
			}
		})
	}
}

// TestFileAccessConfinementCheckWarnsAboutAWideValue: a server confined to
// the home directory is a warning.
func TestFileAccessConfinementCheckWarnsAboutAWideValue(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`SELECT @@secure_file_priv`).WillReturnRows(sqlmock.NewRows([]string{"@@secure_file_priv"}).AddRow(home))
	if got := fileAccessConfinementCheck(db, doltsecure.ServerMode); got.Status != StatusWarning || !strings.Contains(got.Message, "home directory") {
		t.Errorf("check = %+v, want a warning about the home directory", got)
	}
}
