package issueops

import (
	"context"
	"database/sql/driver"
	"fmt"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// The bd blocked loaders read dependency edges for every blocked issue. They
// must batch those reads into chunked `WHERE issue_id IN (…)` statements of at
// most queryBatchSize IDs per dependency table, not one statement per issue
// (GH#8783: 722 of 748 statements, ~57 s at 73 ms RTT for 361 blocked issues).

var blockedDepTables = []string{"dependencies", "wisp_dependencies"}

var blockingDepCols = []string{"issue_id", "depends_on_id", "type", "metadata"}

var parentDepCols = []string{"issue_id", "depends_on_id"}

// blockedBatchIDs returns n distinct issue IDs in a fixed order.
func blockedBatchIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("bd-bb-%03d", i)
	}
	return ids
}

// inListPattern matches `FROM <table> WHERE issue_id IN (?,…,?)` with exactly
// n placeholders, so a per-ID `WHERE issue_id = ?` statement never matches.
func inListPattern(table string, n int) string {
	placeholders := `\?`
	if n > 1 {
		placeholders = fmt.Sprintf(`\?(,\?){%d}`, n-1)
	}
	return `FROM ` + table + `\s+WHERE issue_id IN \(` + placeholders + `\)`
}

func blockingDepPattern(table string, n int) string {
	return inListPattern(table, n) +
		`\s+AND \(type = 'blocks' OR type = 'waits-for' OR type = 'conditional-blocks'\)`
}

func idArgs(ids []string) []driver.Value {
	args := make([]driver.Value, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

func TestLoadBlockingDepsForIssueIDsInTxBatchesIDs(t *testing.T) {
	t.Parallel()

	t.Run("statements", func(t *testing.T) {
		t.Parallel()
		ids := blockedBatchIDs(queryBatchSize + 1)
		_, mock, tx := beginMockTx(t)
		for _, table := range blockedDepTables {
			mock.ExpectQuery(blockingDepPattern(table, queryBatchSize)).
				WithArgs(idArgs(ids[:queryBatchSize])...).
				WillReturnRows(sqlmock.NewRows(blockingDepCols))
			mock.ExpectQuery(blockingDepPattern(table, 1)).
				WithArgs(idArgs(ids[queryBatchSize:])...).
				WillReturnRows(sqlmock.NewRows(blockingDepCols))
		}

		deps, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, blockedDepTables, ids)
		if err != nil {
			t.Fatalf("loadBlockingDepsForIssueIDsInTx(%d ids): %v", len(ids), err)
		}
		if len(deps) != 0 {
			t.Fatalf("got %d deps, want 0: %+v", len(deps), deps)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("exactly one chunk", func(t *testing.T) {
		t.Parallel()
		ids := blockedBatchIDs(queryBatchSize)
		_, mock, tx := beginMockTx(t)
		for _, table := range blockedDepTables {
			mock.ExpectQuery(blockingDepPattern(table, queryBatchSize)).
				WithArgs(idArgs(ids)...).
				WillReturnRows(sqlmock.NewRows(blockingDepCols))
		}
		if _, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, blockedDepTables, ids); err != nil {
			t.Fatalf("loadBlockingDepsForIssueIDsInTx(%d ids): %v", len(ids), err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("no ids", func(t *testing.T) {
		t.Parallel()
		_, mock, tx := beginMockTx(t)
		deps, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, blockedDepTables, nil)
		if err != nil || len(deps) != 0 {
			t.Fatalf("loadBlockingDepsForIssueIDsInTx(nil) = %+v, %v; want no deps, nil", deps, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}
