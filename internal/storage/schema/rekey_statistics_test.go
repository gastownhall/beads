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
//
// The first case is the one a read of dolt_statistics cannot show (#9007): a
// server that has published nothing yet and may be collecting. Its
// dolt_stats_info reports a running collector, so ANALYZE TABLE runs and
// dolt_statistics is not read. The embedded engine answers the same call with
// a collector that is not running.
func TestRefreshStatisticsAfterRekey(t *testing.T) {
	const (
		infoQuery    = `^CALL dolt_stats_info\('--short'\)$`
		heldQuery    = `^SELECT COUNT\(\*\) FROM dolt_statistics$`
		analyzeQuery = "^ANALYZE TABLE `dependencies`$"
	)
	analyzeColumns := []string{"Table", "Op", "Msg_type", "Msg_text"}
	errNoCollector := errors.New("provider does not implement ExtendedStatsProvider")
	errRead := errors.New("table not found: dolt_statistics")
	errAnalyze := errors.New("connection reset")
	ok := []string{"dependencies", "analyze", "status", "OK"}

	for _, tc := range []struct {
		name      string
		collector bool   // the engine answers dolt_stats_info
		info      string // what it answers; empty is a running collector
		held      int    // rows dolt_statistics holds for the database
		readErr   error  // the read of dolt_statistics fails
		analyze   bool   // ANALYZE TABLE is expected
		row       []string
		execErr   error
		wantErr   string
		wantLog   string
	}{
		{name: "a collector that has published nothing", collector: true, analyze: true, row: ok},
		{name: "a collector whose collection fails", collector: true, analyze: true,
			row:     []string{"dependencies", "analyze", "Error", "boom"},
			wantErr: `refreshing dependencies statistics after replacing its primary key: ANALYZE TABLE reported "boom"`},
		{name: "a collector and a failed statement", collector: true, analyze: true, execErr: errAnalyze,
			wantErr: "refreshing dependencies statistics after replacing its primary key: connection reset"},
		{name: "no collector and nothing held, as with statistics off"},
		{name: "no collector and statistics held", held: 3, analyze: true, row: ok},
		{name: "a collector that was never started, as in embedded mode", collector: true,
			info: `{"dbCnt":0,"active":false,"statCnt":0,"backing":"memory"}`},
		{name: "a stopped collector and statistics held", collector: true,
			info: `{"dbCnt":1,"active":false,"statCnt":3}`, held: 3, analyze: true, row: ok},
		{name: "an answer that is not JSON and nothing held", collector: true, info: "OK"},
		{name: "no collector and dolt_statistics cannot be read", readErr: errRead,
			wantLog: "schema: dependencies statistics not refreshed after replacing its primary key: reading dolt_statistics: table not found: dolt_statistics\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()

			info := mock.ExpectQuery(infoQuery)
			switch {
			case !tc.collector:
				info.WillReturnError(errNoCollector)
			case tc.info != "":
				info.WillReturnRows(sqlmock.NewRows([]string{"message"}).AddRow(tc.info))
			default:
				info.WillReturnRows(sqlmock.NewRows([]string{"message"}).AddRow(`{"dbCnt":1,"active":true,"statCnt":0}`))
			}
			if !tc.collector || tc.info != "" {
				held := mock.ExpectQuery(heldQuery)
				if tc.readErr != nil {
					held.WillReturnError(tc.readErr)
				} else {
					held.WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(tc.held))
				}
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
