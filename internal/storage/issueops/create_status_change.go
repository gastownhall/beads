package issueops

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// upsertPriorStatuses is the status each row an upsert batch names by id held
// before the batch wrote anything, keyed by the table the issue routes to and
// then by id. An id it does not hold had no row yet.
type upsertPriorStatuses map[string]map[string]string

// readUpsertPriorStatusesInTx reads, before an upsert batch writes, the stored
// status of every row an issue of the batch names by id, from the table that
// issue routes to. A create-only or conflict-skip batch never rewrites a
// stored row, so it reads nothing.
func readUpsertPriorStatusesInTx(ctx context.Context, tx DBTX, issues []*types.Issue, opts storage.BatchCreateOptions) (upsertPriorStatuses, error) {
	if opts.CreateOnly || opts.ConflictSkip {
		return nil, nil
	}
	byTable := map[string][]string{}
	seen := map[string]map[string]bool{"issues": {}, "wisps": {}}
	for _, issue := range issues {
		if issue == nil || issue.ID == "" {
			continue
		}
		table, _ := TableRouting(issue)
		if seen[table][issue.ID] {
			continue
		}
		seen[table][issue.ID] = true
		byTable[table] = append(byTable[table], issue.ID)
	}
	prior := upsertPriorStatuses{}
	for _, table := range []string{"issues", "wisps"} {
		if len(byTable[table]) == 0 {
			continue
		}
		statuses, err := statusesByIDInTx(ctx, tx, table, byTable[table])
		if err != nil {
			return nil, err
		}
		prior[table] = statuses
	}
	return prior, nil
}

// statusesByIDInTx returns the stored status of each of ids that table
// (issues or wisps) holds.
//
//nolint:gosec // G201: table is one of two hardcoded constants; only placeholders are formatted in.
func statusesByIDInTx(ctx context.Context, tx DBTX, table string, ids []string) (map[string]string, error) {
	statuses := map[string]string{}
	for start := 0; start < len(ids); start += queryBatchSize {
		end := min(start+queryBatchSize, len(ids))
		placeholders, args := buildSQLInClause(ids[start:end])
		rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT id, status FROM %s WHERE id IN (%s)", table, placeholders), args...)
		if err != nil {
			return nil, fmt.Errorf("read %s statuses before the batch: %w", table, err)
		}
		for rows.Next() {
			var id string
			var status sql.NullString
			if err := rows.Scan(&id, &status); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("read %s statuses before the batch: %w", table, err)
			}
			statuses[id] = status.String
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("read %s statuses before the batch: %w", table, err)
		}
	}
	return statuses, nil
}

// statusChangeAffectedInTx returns the rows whose blocked state an upsert
// batch changed by rewriting a stored row's status. For every row that
// existed before the batch and that the batch moved between active and closed
// or pinned, they are AffectedByStatusChangeInTx's rows: its blocking
// dependers, its waiters and their parent-child descendants, the set a
// bd close, bd reopen or bd update --status recomputes. Without them a
// blocker that bd repo sync or bd import brings in closed left its
// dependents blocked until bd recompute-blocked, and one brought in reopened
// left them ready.
//
// issues are the batch's accepted issues. An id the batch names twice is
// stored as its last occurrence wrote it. A stale-guarded upsert that tied
// the stored timestamp keeps the stored status, so a row named here may not
// have changed after all; recomputing what depends on it is then a no-op.
func (p upsertPriorStatuses) statusChangeAffectedInTx(ctx context.Context, tx DBTX, issues []*types.Issue) (issueIDs, wispIDs []string, err error) {
	if len(p) == 0 {
		return nil, nil, nil
	}
	type storedRow struct{ table, id string }
	final := map[storedRow]types.Status{}
	var rows []storedRow
	for _, issue := range issues {
		if issue == nil {
			continue
		}
		table, _ := TableRouting(issue)
		if _, existed := p[table][issue.ID]; !existed {
			continue
		}
		row := storedRow{table, issue.ID}
		if _, named := final[row]; !named {
			rows = append(rows, row)
		}
		final[row] = issue.Status
	}
	for _, row := range rows {
		if statusIsActive(types.Status(p[row.table][row.id])) == statusIsActive(final[row]) {
			continue
		}
		var affectedIssues, affectedWisps []string
		if row.table == "wisps" {
			affectedIssues, affectedWisps, err = AffectedByStatusChangeForWispInTx(ctx, tx, row.id)
		} else {
			affectedIssues, affectedWisps, err = AffectedByStatusChangeInTx(ctx, tx, row.id)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("affected by the status change of %s: %w", row.id, err)
		}
		issueIDs = append(issueIDs, affectedIssues...)
		wispIDs = append(wispIDs, affectedWisps...)
	}
	return issueIDs, wispIDs, nil
}

// statusIsActive is the line the single-row status update recomputes across
// (updateIssueInTx): a row that is neither closed nor pinned is active, and
// moving a row across that line is what changes its dependents.
func statusIsActive(status types.Status) bool {
	return status != types.StatusClosed && status != types.StatusPinned
}
