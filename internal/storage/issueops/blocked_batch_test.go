package issueops

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// GH#8783: bd blocked loaded the blocking edges of every blocked issue one
// issue at a time, so in server mode the command cost two statements per
// blocked issue per dependency table and its run time grew with
// blocked-issue count x network round trip. These tests pin the batched
// shape the fix gave the loaders under GetBlockedIssuesInTx:
// ceil(N/queryBatchSize) WHERE issue_id IN (...) statements per table, ids
// bound in input order, with the same rows, the same per-issue table
// ordering and the same missing-wisp-table tolerance as the per-issue reads
// they replaced.

// blockedBatchIDs returns n distinct issue IDs.
func blockedBatchIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("bd-blkb-%04d", i)
	}
	return ids
}

// inPlaceholders renders the regex for an n-element IN list.
func inPlaceholders(n int) string {
	return strings.Repeat(`\?,`, n-1) + `\?`
}

// blockingDepsChunkRegex matches the chunked blocking-edge read for one
// dependency table with n IDs in the IN list.
func blockingDepsChunkRegex(depTable string, n int) string {
	return `FROM ` + depTable + `\s+WHERE issue_id IN \(` + inPlaceholders(n) + `\)\s+AND \(type = 'blocks'`
}

// parentChunkRegex matches the chunked parent-child read for one dependency
// table with n IDs in the IN list.
func parentChunkRegex(depTable string, n int) string {
	return `FROM ` + depTable + `\s+WHERE issue_id IN \(` + inPlaceholders(n) + `\)\s+AND type = 'parent-child'`
}

// driverVals converts ids to sqlmock argument order pins.
func driverVals(ids []string) []driver.Value {
	out := make([]driver.Value, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

var blockingDepCols = []string{"issue_id", "depends_on_id", "type", "metadata"}

// blockingDepRows renders blockingDepRecords the way the database returns
// them: metadata as a string or NULL.
func blockingDepRows(recs ...blockingDepRecord) *sqlmock.Rows {
	rows := sqlmock.NewRows(blockingDepCols)
	for _, rec := range recs {
		var meta any
		if rec.metadata.Valid {
			meta = rec.metadata.String
		}
		rows = rows.AddRow(rec.issueID, rec.dependsOnID, rec.depType, meta)
	}
	return rows
}

var parentDepCols = []string{"issue_id", "depends_on_id"}

func parentRows(pairs ...[2]string) *sqlmock.Rows {
	rows := sqlmock.NewRows(parentDepCols)
	for _, pair := range pairs {
		rows = rows.AddRow(pair[0], pair[1])
	}
	return rows
}

// TestLoadBlockingDepsForIssueIDsInTxBatchesIDs pins the statement shape of
// the batched blocking-edge read (AC-1 of the GH#8783 fix): exactly one
// WHERE issue_id IN (...) statement per queryBatchSize chunk per table,
// ids bound in input order, and never a WHERE issue_id = ? statement.
func TestLoadBlockingDepsForIssueIDsInTxBatchesIDs(t *testing.T) {
	t.Parallel()

	t.Run("TwoChunksPerTableInInputOrder", func(t *testing.T) {
		t.Parallel()

		ids := blockedBatchIDs(queryBatchSize + 1)
		_, mock, tx := beginMockTx(t)

		for _, depTable := range []string{"dependencies", "wisp_dependencies"} {
			mock.ExpectQuery(blockingDepsChunkRegex(depTable, queryBatchSize)).
				WithArgs(driverVals(ids[:queryBatchSize])...).
				WillReturnRows(blockingDepRows(blockingDepRecord{
					issueID: ids[0], dependsOnID: "bd-blkb-blk", depType: "blocks",
				}))
			mock.ExpectQuery(blockingDepsChunkRegex(depTable, 1)).
				WithArgs(driverVals(ids[queryBatchSize:])...).
				WillReturnRows(blockingDepRows(blockingDepRecord{
					issueID: ids[queryBatchSize], dependsOnID: "bd-blkb-wf", depType: "waits-for",
				}))
		}

		deps, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, []string{"dependencies", "wisp_dependencies"}, ids)
		if err != nil {
			t.Fatalf("loadBlockingDepsForIssueIDsInTx: %v", err)
		}
		if len(deps) != 4 {
			t.Fatalf("got %d dep records, want 4 (one per chunk per table): %+v", len(deps), deps)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations (exactly two IN-list statements per table, no per-issue statement): %v", err)
		}
	})

	t.Run("ExactlyOneBatchIsOneStatementPerTable", func(t *testing.T) {
		t.Parallel()

		ids := blockedBatchIDs(queryBatchSize)
		_, mock, tx := beginMockTx(t)

		for _, depTable := range []string{"dependencies", "wisp_dependencies"} {
			mock.ExpectQuery(blockingDepsChunkRegex(depTable, queryBatchSize)).
				WithArgs(driverVals(ids)...).
				WillReturnRows(blockingDepRows())
		}

		deps, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, []string{"dependencies", "wisp_dependencies"}, ids)
		if err != nil {
			t.Fatalf("loadBlockingDepsForIssueIDsInTx: %v", err)
		}
		if len(deps) != 0 {
			t.Fatalf("got %d dep records, want 0: %+v", len(deps), deps)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations (one statement per table for exactly one batch): %v", err)
		}
	})

	t.Run("NoIDsSendsNoStatement", func(t *testing.T) {
		t.Parallel()

		_, mock, tx := beginMockTx(t)

		deps, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, []string{"dependencies", "wisp_dependencies"}, nil)
		if err != nil {
			t.Fatalf("loadBlockingDepsForIssueIDsInTx: %v", err)
		}
		if len(deps) != 0 {
			t.Fatalf("got %d dep records, want 0: %+v", len(deps), deps)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("no statement may be sent for an empty ID list: %v", err)
		}
	})
}

// TestLoadBlockingDepsForIssueIDsInTxRowsAcrossChunkBoundary pins the row
// contract of the batched read (AC-2 of the GH#8783 fix): rows on both sides
// of the queryBatchSize boundary come back exactly once with their issue and
// target, and an issue's dependencies rows still precede its
// wisp_dependencies rows.
func TestLoadBlockingDepsForIssueIDsInTxRowsAcrossChunkBoundary(t *testing.T) {
	t.Parallel()

	ids := blockedBatchIDs(queryBatchSize + 1)
	_, mock, tx := beginMockTx(t)

	meta := sql.NullString{String: `{"condition":"after 2026-12-01"}`, Valid: true}
	want := []blockingDepRecord{
		{issueID: ids[0], dependsOnID: "bd-blkb-b1", depType: "blocks"},
		{issueID: ids[0], dependsOnID: "bd-blkb-b2", depType: "waits-for"},
		{issueID: ids[queryBatchSize-1], dependsOnID: "bd-blkb-b3", depType: "blocks"},
		{issueID: ids[queryBatchSize], dependsOnID: "bd-blkb-b4", depType: "blocks"},
		{issueID: ids[0], dependsOnID: "w-blkb-1", depType: "conditional-blocks", metadata: meta},
		{issueID: ids[queryBatchSize], dependsOnID: "w-blkb-2", depType: "blocks"},
	}

	mock.ExpectQuery(blockingDepsChunkRegex("dependencies", queryBatchSize)).
		WithArgs(driverVals(ids[:queryBatchSize])...).
		WillReturnRows(blockingDepRows(want[0], want[1], want[2]))
	mock.ExpectQuery(blockingDepsChunkRegex("dependencies", 1)).
		WithArgs(driverVals(ids[queryBatchSize:])...).
		WillReturnRows(blockingDepRows(want[3]))
	mock.ExpectQuery(blockingDepsChunkRegex("wisp_dependencies", queryBatchSize)).
		WithArgs(driverVals(ids[:queryBatchSize])...).
		WillReturnRows(blockingDepRows(want[4]))
	mock.ExpectQuery(blockingDepsChunkRegex("wisp_dependencies", 1)).
		WithArgs(driverVals(ids[queryBatchSize:])...).
		WillReturnRows(blockingDepRows(want[5]))

	got, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, []string{"dependencies", "wisp_dependencies"}, ids)
	if err != nil {
		t.Fatalf("loadBlockingDepsForIssueIDsInTx: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows across the %d-ID chunk boundary:\n got %+v\nwant %+v", queryBatchSize, got, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestLoadParentIDsForChildrenInTxBatchesIDs pins the batched parent-child
// read (AC-3 of the GH#8783 fix): the same two-chunk IN-list shape as the
// blocking-edge read, mapping each child to its parent across the boundary.
func TestLoadParentIDsForChildrenInTxBatchesIDs(t *testing.T) {
	t.Parallel()

	ids := blockedBatchIDs(queryBatchSize + 1)
	_, mock, tx := beginMockTx(t)

	p0, p1, p2 := "bd-blkb-p0", "bd-blkb-p1", "bd-blkb-p2"
	mock.ExpectQuery(parentChunkRegex("dependencies", queryBatchSize)).
		WithArgs(driverVals(ids[:queryBatchSize])...).
		WillReturnRows(parentRows([2]string{ids[0], p0}, [2]string{ids[queryBatchSize-1], p1}))
	mock.ExpectQuery(parentChunkRegex("dependencies", 1)).
		WithArgs(driverVals(ids[queryBatchSize:])...).
		WillReturnRows(parentRows([2]string{ids[queryBatchSize], p2}))
	mock.ExpectQuery(parentChunkRegex("wisp_dependencies", queryBatchSize)).
		WithArgs(driverVals(ids[:queryBatchSize])...).
		WillReturnRows(parentRows())
	mock.ExpectQuery(parentChunkRegex("wisp_dependencies", 1)).
		WithArgs(driverVals(ids[queryBatchSize:])...).
		WillReturnRows(parentRows())

	got, err := loadParentIDsForChildrenInTx(context.Background(), tx, []string{"dependencies", "wisp_dependencies"}, ids)
	if err != nil {
		t.Fatalf("loadParentIDsForChildrenInTx: %v", err)
	}
	want := map[string]string{ids[0]: p0, ids[queryBatchSize-1]: p1, ids[queryBatchSize]: p2}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parent map across the chunk boundary: got %v want %v", got, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations (exactly two IN-list statements per table, no per-child statement): %v", err)
	}

	t.Run("WispParentWinsOverDurableParent", func(t *testing.T) {
		t.Parallel()

		children := []string{"bd-blkb-cwp"}
		_, mock, tx := beginMockTx(t)
		mock.ExpectQuery(parentChunkRegex("dependencies", 1)).
			WithArgs(children[0]).
			WillReturnRows(parentRows([2]string{children[0], "bd-blkb-pd"}))
		mock.ExpectQuery(parentChunkRegex("wisp_dependencies", 1)).
			WithArgs(children[0]).
			WillReturnRows(parentRows([2]string{children[0], "w-blkb-pw"}))

		got, err := loadParentIDsForChildrenInTx(context.Background(), tx, []string{"dependencies", "wisp_dependencies"}, children)
		if err != nil {
			t.Fatalf("loadParentIDsForChildrenInTx: %v", err)
		}
		if got[children[0]] != "w-blkb-pw" {
			t.Fatalf("a child parented in both tables must keep its wisp_dependencies parent: got %q", got[children[0]])
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("NoIDsSendsNoStatement", func(t *testing.T) {
		t.Parallel()

		_, mock, tx := beginMockTx(t)

		got, err := loadParentIDsForChildrenInTx(context.Background(), tx, []string{"dependencies", "wisp_dependencies"}, nil)
		if err != nil {
			t.Fatalf("loadParentIDsForChildrenInTx: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("got %d parents, want 0: %v", len(got), got)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("no statement may be sent for an empty child list: %v", err)
		}
	})
}

// TestBlockedDepLoadersTolerateMissingWispTable pins AC-4 of the GH#8783
// fix: a database without wisp_dependencies still answers from dependencies
// alone, and the loaders do not send the table's second chunk after the
// first one reports MySQL 1146.
func TestBlockedDepLoadersTolerateMissingWispTable(t *testing.T) {
	t.Parallel()

	ids := blockedBatchIDs(queryBatchSize + 1)

	t.Run("BlockingDepsLoader", func(t *testing.T) {
		t.Parallel()

		_, mock, tx := beginMockTx(t)
		want := []blockingDepRecord{
			{issueID: ids[0], dependsOnID: "bd-blkb-b1", depType: "blocks"},
			{issueID: ids[queryBatchSize], dependsOnID: "bd-blkb-b4", depType: "waits-for"},
		}
		mock.ExpectQuery(blockingDepsChunkRegex("dependencies", queryBatchSize)).
			WithArgs(driverVals(ids[:queryBatchSize])...).
			WillReturnRows(blockingDepRows(want[0]))
		mock.ExpectQuery(blockingDepsChunkRegex("dependencies", 1)).
			WithArgs(driverVals(ids[queryBatchSize:])...).
			WillReturnRows(blockingDepRows(want[1]))
		mock.ExpectQuery(blockingDepsChunkRegex("wisp_dependencies", queryBatchSize)).
			WithArgs(driverVals(ids[:queryBatchSize])...).
			WillReturnError(tableNotFound("wisp_dependencies"))

		got, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, []string{"dependencies", "wisp_dependencies"}, ids)
		if err != nil {
			t.Fatalf("a missing wisp_dependencies table must be tolerated: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("durable rows only: got %+v want %+v", got, want)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("no further wisp_dependencies statement may be sent: %v", err)
		}
	})

	t.Run("ParentLoader", func(t *testing.T) {
		t.Parallel()

		_, mock, tx := beginMockTx(t)
		mock.ExpectQuery(parentChunkRegex("dependencies", queryBatchSize)).
			WithArgs(driverVals(ids[:queryBatchSize])...).
			WillReturnRows(parentRows([2]string{ids[0], "bd-blkb-p0"}))
		mock.ExpectQuery(parentChunkRegex("dependencies", 1)).
			WithArgs(driverVals(ids[queryBatchSize:])...).
			WillReturnRows(parentRows([2]string{ids[queryBatchSize], "bd-blkb-p2"}))
		mock.ExpectQuery(parentChunkRegex("wisp_dependencies", queryBatchSize)).
			WithArgs(driverVals(ids[:queryBatchSize])...).
			WillReturnError(tableNotFound("wisp_dependencies"))

		got, err := loadParentIDsForChildrenInTx(context.Background(), tx, []string{"dependencies", "wisp_dependencies"}, ids)
		if err != nil {
			t.Fatalf("a missing wisp_dependencies table must be tolerated: %v", err)
		}
		want := map[string]string{ids[0]: "bd-blkb-p0", ids[queryBatchSize]: "bd-blkb-p2"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("durable parents only: got %v want %v", got, want)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("no further wisp_dependencies statement may be sent: %v", err)
		}
	})
}

// TestBlockedDepLoadersErrorWhenDependenciesTableMissing pins the error
// contract the batched loaders keep: dependencies itself is not optional,
// so its absence surfaces as the wrapped MySQL 1146 error.
func TestBlockedDepLoadersErrorWhenDependenciesTableMissing(t *testing.T) {
	t.Parallel()

	ids := []string{"bd-blkb-x1"}
	depTables := []string{"dependencies", "wisp_dependencies"}

	t.Run("BlockingDepsLoader", func(t *testing.T) {
		t.Parallel()

		_, mock, tx := beginMockTx(t)
		wantErr := tableNotFound("dependencies")
		mock.ExpectQuery(blockingDepsChunkRegex("dependencies", 1)).
			WithArgs(ids[0]).
			WillReturnError(wantErr)

		_, err := loadBlockingDepsForIssueIDsInTx(context.Background(), tx, depTables, ids)
		if !errors.Is(err, wantErr) {
			t.Fatalf("error must wrap the 1146 failure: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("ParentLoader", func(t *testing.T) {
		t.Parallel()

		_, mock, tx := beginMockTx(t)
		wantErr := tableNotFound("dependencies")
		mock.ExpectQuery(parentChunkRegex("dependencies", 1)).
			WithArgs(ids[0]).
			WillReturnError(wantErr)

		_, err := loadParentIDsForChildrenInTx(context.Background(), tx, depTables, ids)
		if !errors.Is(err, wantErr) {
			t.Fatalf("error must wrap the 1146 failure: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}
