package doltsecure

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func mockServer(t *testing.T, value any, err error) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, mockErr := sqlmock.New()
	if mockErr != nil {
		t.Fatal(mockErr)
	}
	t.Cleanup(func() { _ = db.Close() })
	q := mock.ExpectQuery(`SELECT @@secure_file_priv`)
	if err != nil {
		q.WillReturnError(err)
	} else {
		q.WillReturnRows(sqlmock.NewRows([]string{"@@secure_file_priv"}).AddRow(value))
	}
	return db, mock
}

func TestServerConfined(t *testing.T) {
	for _, tc := range []struct {
		name     string
		value    any
		err      error
		confined bool
		wantErr  bool
	}{
		{name: "a directory", value: "/home/u/.beads/secure-file-priv/0123/files", confined: true},
		{name: "empty", value: "", confined: false},
		{name: "NULL, which Dolt treats as no restriction", value: nil, confined: false},
		{name: "query error", err: errors.New("boom"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := mockServer(t, tc.value, tc.err)
			confined, value, err := ServerConfined(context.Background(), db)
			if (err != nil) != tc.wantErr || confined != tc.confined {
				t.Errorf("ServerConfined = %v, %q, %v; want confined %v, error %v", confined, value, err, tc.confined, tc.wantErr)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestWarnIfUnconfined(t *testing.T) {
	t.Run("an unconfined server warns once per key", func(t *testing.T) {
		key := t.TempDir()
		db, mock := mockServer(t, "", nil)
		var w bytes.Buffer
		WarnIfUnconfined(context.Background(), db, &w, ServerMode, key)
		if got := w.String(); got != UnconfinedWarning(ServerMode) {
			t.Errorf("warning = %q, want %q", got, UnconfinedWarning(ServerMode))
		}
		// Same process, same server: no second query, no second warning.
		w.Reset()
		WarnIfUnconfined(context.Background(), db, &w, ServerMode, key)
		if w.Len() != 0 {
			t.Errorf("second WarnIfUnconfined wrote %q", w.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct {
		name  string
		value any
		err   error
	}{
		{"a confined server", "/home/u/.beads/secure-file-priv/0123/files", nil},
		{"a query that fails", nil, errors.New("boom")},
	} {
		t.Run(tc.name+" is quiet", func(t *testing.T) {
			db, _ := mockServer(t, tc.value, tc.err)
			var w bytes.Buffer
			WarnIfUnconfined(context.Background(), db, &w, SharedServerMode, t.TempDir())
			if w.Len() != 0 {
				t.Errorf("WarnIfUnconfined wrote %q", w.String())
			}
		})
	}
}

// TestUnconfinedWarningNamesTheRemedy: each mode's warning names the
// command that restarts its server.
func TestUnconfinedWarningNamesTheRemedy(t *testing.T) {
	for _, m := range []Mode{ServerMode, SharedServerMode, ProxiedServerMode} {
		w := UnconfinedWarning(m)
		if !strings.Contains(w, m.Remedy()) || !strings.Contains(w, "secure_file_priv") || !strings.HasSuffix(w, "\n") {
			t.Errorf("UnconfinedWarning(%d) = %q", m, w)
		}
		if !strings.Contains(m.Fix(), m.Remedy()) {
			t.Errorf("Fix(%d) = %q lacks %q", m, m.Fix(), m.Remedy())
		}
	}
}
