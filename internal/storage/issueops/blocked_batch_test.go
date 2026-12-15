package issueops

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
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

	t.Run("rows across the chunk boundary", func(t *testing.T) {
		t.Parallel()
		ids := blockedBatchIDs(queryBatchSize + 1)
		first, mid, last := ids[0], ids[queryBatchSize-1], ids[queryBatchSize]
		_, mock, tx := beginMockTx(t)
		// dependencies: chunk 1 holds first (two blockers) and mid; chunk 2 holds last.
		mock.ExpectQuery(blockingDepPattern("dependencies", queryBatchSize)).
			WithArgs(idArgs(ids[:queryBatchSize])...).
			WillReturnRows(sqlmock.NewRows(blockingDepCols).
				AddRow(first, "bd-b1", "blocks", nil).
				AddRow(mid, "bd-b3", "conditional-blocks", `{"k":"v"}`).
				AddRow(first, "bd-b2", "waits-for", nil))
		mock.ExpectQuery(blockingDepPattern("dependencies", 1)).
			WithArgs(last).
			WillReturnRows(sqlmock.NewRows(blockingDepCols).
				AddRow(last, "bd-b4", "blocks", nil))
		// wisp_dependencies: a wisp target and the other two types.
		mock.ExpectQuery(blockingDepPattern("wisp_dependencies", queryBatchSize)).
			WithArgs(idArgs(ids[:queryBatchSize])...).
			WillReturnRows(sqlmock.NewRows(blockingDepCols).
				AddRow(mid, "bd-wisp-w2", "waits-for", nil).
				AddRow(first, "bd-wisp-w1", "blocks", nil))
		mock.ExpectQuery(blockingDepPattern("wisp_dependencies", 1)).
			WithArgs(last).
			WillReturnRows(sqlmock.NewRows(blockingDepCols).
				AddRow(last, "bd-wisp-w3", "conditional-blocks", nil))

		deps, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, blockedDepTables, ids)
		if err != nil {
			t.Fatalf("loadBlockingDepsForIssueIDsInTx(%d ids): %v", len(ids), err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}

		// Per issue, in returned order: every row exactly once, durable
		// (dependencies) rows before wisp_dependencies rows.
		got := make(map[string][]string)
		for _, rec := range deps {
			got[rec.issueID] = append(got[rec.issueID], rec.dependsOnID+" "+rec.depType)
		}
		want := map[string][]string{
			first: {"bd-b1 blocks", "bd-b2 waits-for", "bd-wisp-w1 blocks"},
			mid:   {"bd-b3 conditional-blocks", "bd-wisp-w2 waits-for"},
			last:  {"bd-b4 blocks", "bd-wisp-w3 conditional-blocks"},
		}
		if len(deps) != 7 || !reflect.DeepEqual(got, want) {
			t.Fatalf("deps by issue = %v (%d rows), want %v (7 rows)", got, len(deps), want)
		}
		for _, rec := range deps {
			if rec.dependsOnID == "bd-b3" && (!rec.metadata.Valid || rec.metadata.String != `{"k":"v"}`) {
				t.Fatalf("metadata for %s -> bd-b3 = %+v, want {\"k\":\"v\"}", rec.issueID, rec.metadata)
			}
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

func parentDepPattern(table string, n int) string {
	return inListPattern(table, n) + `\s+AND type = 'parent-child'`
}

func TestLoadParentIDsForChildrenInTxBatchesIDs(t *testing.T) {
	t.Parallel()

	t.Run("statements and parents", func(t *testing.T) {
		t.Parallel()
		ids := blockedBatchIDs(queryBatchSize + 1)
		first, mid, last := ids[0], ids[queryBatchSize-1], ids[queryBatchSize]
		_, mock, tx := beginMockTx(t)
		mock.ExpectQuery(parentDepPattern("dependencies", queryBatchSize)).
			WithArgs(idArgs(ids[:queryBatchSize])...).
			WillReturnRows(sqlmock.NewRows(parentDepCols).
				AddRow(first, "bd-p0").
				AddRow(mid, "bd-p1"))
		mock.ExpectQuery(parentDepPattern("dependencies", 1)).
			WithArgs(last).
			WillReturnRows(sqlmock.NewRows(parentDepCols).AddRow(last, "bd-p2"))
		mock.ExpectQuery(parentDepPattern("wisp_dependencies", queryBatchSize)).
			WithArgs(idArgs(ids[:queryBatchSize])...).
			WillReturnRows(sqlmock.NewRows(parentDepCols))
		mock.ExpectQuery(parentDepPattern("wisp_dependencies", 1)).
			WithArgs(last).
			WillReturnRows(sqlmock.NewRows(parentDepCols))

		got, err := loadParentIDsForChildrenInTx(context.Background(), tx, blockedDepTables, ids)
		if err != nil {
			t.Fatalf("loadParentIDsForChildrenInTx(%d ids): %v", len(ids), err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
		want := map[string]string{first: "bd-p0", mid: "bd-p1", last: "bd-p2"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parents = %v, want %v", got, want)
		}
	})

	t.Run("wisp parent wins", func(t *testing.T) {
		t.Parallel()
		ids := blockedBatchIDs(queryBatchSize + 1)
		last := ids[queryBatchSize]
		_, mock, tx := beginMockTx(t)
		mock.ExpectQuery(parentDepPattern("dependencies", queryBatchSize)).
			WillReturnRows(sqlmock.NewRows(parentDepCols))
		mock.ExpectQuery(parentDepPattern("dependencies", 1)).
			WillReturnRows(sqlmock.NewRows(parentDepCols).AddRow(last, "bd-durable-parent"))
		mock.ExpectQuery(parentDepPattern("wisp_dependencies", queryBatchSize)).
			WillReturnRows(sqlmock.NewRows(parentDepCols))
		mock.ExpectQuery(parentDepPattern("wisp_dependencies", 1)).
			WillReturnRows(sqlmock.NewRows(parentDepCols).AddRow(last, "bd-wisp-parent"))

		got, err := loadParentIDsForChildrenInTx(context.Background(), tx, blockedDepTables, ids)
		if err != nil {
			t.Fatalf("loadParentIDsForChildrenInTx(%d ids): %v", len(ids), err)
		}
		if want := map[string]string{last: "bd-wisp-parent"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("parents = %v, want %v", got, want)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}

// TestBlockedDepLoadersTolerateMissingWispTable pins that a missing optional
// wisp_dependencies table (error 1146) on the first chunk ends that table's
// reads with the dependencies results and a nil error, while a missing
// dependencies table is still an error.
func TestBlockedDepLoadersTolerateMissingWispTable(t *testing.T) {
	t.Parallel()

	ids := blockedBatchIDs(queryBatchSize + 1)
	first, last := ids[0], ids[queryBatchSize]

	t.Run("loadBlockingDepsForIssueIDsInTx", func(t *testing.T) {
		t.Parallel()
		_, mock, tx := beginMockTx(t)
		mock.ExpectQuery(blockingDepPattern("dependencies", queryBatchSize)).
			WithArgs(idArgs(ids[:queryBatchSize])...).
			WillReturnRows(sqlmock.NewRows(blockingDepCols).AddRow(first, "bd-b1", "blocks", nil))
		mock.ExpectQuery(blockingDepPattern("dependencies", 1)).
			WithArgs(last).
			WillReturnRows(sqlmock.NewRows(blockingDepCols).AddRow(last, "bd-b2", "waits-for", nil))
		mock.ExpectQuery(blockingDepPattern("wisp_dependencies", queryBatchSize)).
			WithArgs(idArgs(ids[:queryBatchSize])...).
			WillReturnError(tableNotFound("wisp_dependencies"))

		deps, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, blockedDepTables, ids)
		if err != nil {
			t.Fatalf("loadBlockingDepsForIssueIDsInTx without wisp_dependencies: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
		if len(deps) != 2 || deps[0].issueID != first || deps[0].dependsOnID != "bd-b1" ||
			deps[1].issueID != last || deps[1].dependsOnID != "bd-b2" {
			t.Fatalf("deps = %+v, want the two dependencies rows", deps)
		}
	})

	t.Run("loadParentIDsForChildrenInTx", func(t *testing.T) {
		t.Parallel()
		_, mock, tx := beginMockTx(t)
		mock.ExpectQuery(parentDepPattern("dependencies", queryBatchSize)).
			WithArgs(idArgs(ids[:queryBatchSize])...).
			WillReturnRows(sqlmock.NewRows(parentDepCols).AddRow(first, "bd-p0"))
		mock.ExpectQuery(parentDepPattern("dependencies", 1)).
			WithArgs(last).
			WillReturnRows(sqlmock.NewRows(parentDepCols).AddRow(last, "bd-p2"))
		mock.ExpectQuery(parentDepPattern("wisp_dependencies", queryBatchSize)).
			WithArgs(idArgs(ids[:queryBatchSize])...).
			WillReturnError(tableNotFound("wisp_dependencies"))

		got, err := loadParentIDsForChildrenInTx(context.Background(), tx, blockedDepTables, ids)
		if err != nil {
			t.Fatalf("loadParentIDsForChildrenInTx without wisp_dependencies: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
		if want := map[string]string{first: "bd-p0", last: "bd-p2"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("parents = %v, want %v", got, want)
		}
	})

	t.Run("missing dependencies is an error", func(t *testing.T) {
		t.Parallel()
		missing := tableNotFound("dependencies")
		_, mock, tx := beginMockTx(t)
		mock.ExpectQuery(blockingDepPattern("dependencies", queryBatchSize)).WillReturnError(missing)
		if _, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, blockedDepTables, ids); !errors.Is(err, missing) {
			t.Fatalf("loadBlockingDepsForIssueIDsInTx without dependencies: err = %v, want %v", err, missing)
		}
		mock.ExpectQuery(parentDepPattern("dependencies", queryBatchSize)).WillReturnError(missing)
		if _, err := loadParentIDsForChildrenInTx(context.Background(), tx, blockedDepTables, ids); !errors.Is(err, missing) {
			t.Fatalf("loadParentIDsForChildrenInTx without dependencies: err = %v, want %v", err, missing)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}
