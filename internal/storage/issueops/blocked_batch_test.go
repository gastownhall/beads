package issueops

import (
	"context"
	"database/sql/driver"
	"fmt"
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
