package schema

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestRefreshStatisticsAfterRekey pins when refreshStatisticsAfterRekey runs
// ANALYZE TABLE and what it makes of the answer. The server lane has the
// fault it cures (internal/storage/dolt,
// TestMigrateRefreshesStatisticsAfterDependenciesRekey).
func TestRefreshStatisticsAfterRekey(t *testing.T) {
	const (
		heldQuery    = `^SELECT COUNT\(\*\) FROM dolt_statistics$`
		analyzeQuery = "^ANALYZE TABLE `dependencies`$"
	)
	analyzeColumns := []string{"Table", "Op", "Msg_type", "Msg_text"}
	errRead := errors.New("table not found: dolt_statistics")
	errAnalyze := errors.New("connection reset")

	for _, tc := range []struct {
		name     string
		held     int   // rows dolt_statistics holds for the database
		readErr  error // the read of dolt_statistics fails
		analyze  bool  // ANALYZE TABLE is expected
		row      []string
		execErr  error
		wantErr  string
		wantLog  string
		wantNone bool // no error and no log
	}{
		{name: "nothing held, as in embedded mode", wantNone: true},
		{name: "statistics held", held: 3, analyze: true,
			row: []string{"dependencies", "analyze", "status", "OK"}, wantNone: true},
		{name: "the collection fails", held: 3, analyze: true,
			row:     []string{"dependencies", "analyze", "Error", "boom"},
			wantErr: `refreshing dependencies statistics after replacing its primary key: ANALYZE TABLE reported "boom"`},
		{name: "the statement fails", held: 1, analyze: true, execErr: errAnalyze,
			wantErr: "refreshing dependencies statistics after replacing its primary key: connection reset"},
		{name: "dolt_statistics cannot be read", readErr: errRead,
			wantLog: "schema: dependencies statistics not refreshed after replacing its primary key: reading dolt_statistics: table not found: dolt_statistics\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()

			held := mock.ExpectQuery(heldQuery)
			if tc.readErr != nil {
				held.WillReturnError(tc.readErr)
			} else {
				held.WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(tc.held))
			}
			if tc.analyze {
				analyze := mock.ExpectQuery(analyzeQuery)
				if tc.execErr != nil {
					analyze.WillReturnError(tc.execErr)
				} else {
					analyze.WillReturnRows(sqlmock.NewRows(analyzeColumns).AddRow(tc.row[0], tc.row[1], tc.row[2], tc.row[3]))
				}
			}

			err = refreshStatisticsAfterRekey(context.Background(), db, "dependencies")
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("refreshStatisticsAfterRekey: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("refreshStatisticsAfterRekey err = %v, want %q", err, tc.wantErr)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
			if got := logged.String(); got != tc.wantLog {
				t.Fatalf("logged %q, want %q", got, tc.wantLog)
			}
		})
	}
}
