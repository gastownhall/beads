//go:build cgo

package embeddeddolt_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/domain/db"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
)

// searchPlanRecorder records every query a search sends, so the test can
// EXPLAIN exactly the production statements rather than a copy of them.
type searchPlanRecorder struct {
	issueops.DBTX
	queries []string
	args    [][]any
}

func (r *searchPlanRecorder) QueryContext(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
	r.queries = append(r.queries, q)
	r.args = append(r.args, a)
	return r.DBTX.QueryContext(ctx, q, a...)
}

const (
	searchPlanIssues      = 2000
	searchPlanLabelsEach  = 4
	searchPlanCommonEvery = 4
)

// searchPlanLeased holds more than one lease on purpose: with an empty or a
// one-row leases table the planner picks a plain nested loop for the overlay
// and never reaches the merge join.
var searchPlanLeased = []string{"sp-00000", "sp-00200", "sp-00400", "sp-00600", "sp-00800"}

// seedSearchPlanCorpus writes the shape that sends the statistics-less planner
// down the wrong path: several labels per issue, almost everything closed, and
// a lease table with a handful of rows.
func seedSearchPlanCorpus(t *testing.T, conn *sql.DB) {
	t.Helper()
	ctx := t.Context()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	const batch = 500
	for start := 0; start < searchPlanIssues; start += batch {
		var issues, labels []string
		for i := start; i < start+batch; i++ {
			status, assignee := "closed", fmt.Sprintf("agent-%d", i%50)
			if i%200 == 0 {
				status, assignee = "in_progress", "worker"
			}
			issues = append(issues, fmt.Sprintf("('sp-%05d','t','','','','','%s',%d,'task','%s')", i, status, i%5, assignee))
			for k := 0; k < searchPlanLabelsEach; k++ {
				labels = append(labels, fmt.Sprintf("('sp-%05d','filler-%d')", i, k))
			}
			if i%searchPlanCommonEvery == 0 {
				labels = append(labels, fmt.Sprintf("('sp-%05d','common')", i))
			}
			if i%1000 == 0 {
				labels = append(labels, fmt.Sprintf("('sp-%05d','rare')", i))
			}
		}
		for _, stmt := range []string{
			"INSERT INTO issues (id,title,description,design,acceptance_criteria,notes,status,priority,issue_type,assignee) VALUES " + strings.Join(issues, ","),
			"INSERT INTO labels (issue_id,label) VALUES " + strings.Join(labels, ","),
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, id := range searchPlanLeased {
		if _, err := tx.ExecContext(ctx, `INSERT INTO leases (issue_id,holder,granted_at,lease_expires_at,heartbeat_at)
			VALUES (?,'worker',NOW(),NOW(),NOW())`, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// issuesSearchPlan returns the plan of the one recorded statement that filters
// the issues table (hydration reads and the wisps leg are not it).
func issuesSearchPlan(t *testing.T, tx *sql.Tx, rec *searchPlanRecorder) string {
	t.Helper()
	var found []int
	for i, q := range rec.queries {
		if strings.Contains(q, "FROM issues ") && !strings.Contains(q, "WHERE id IN (") {
			found = append(found, i)
		}
	}
	if len(found) != 1 {
		t.Fatalf("recorded %d issues searches, want 1:\n%s", len(found), strings.Join(rec.queries, "\n---\n"))
	}
	rows, err := tx.QueryContext(t.Context(), "EXPLAIN PLAN "+rec.queries[found[0]], rec.args[found[0]]...)
	if err != nil {
		t.Fatalf("EXPLAIN PLAN: %v\n%s", err, rec.queries[found[0]])
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line sql.NullString
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line.String)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

// TestSearchPlansDoNotScanIssues pins the plan of the filtered issue search on
// a database without table statistics, for both storage stacks. Two shapes used
// to read the whole issues table whatever the filter was: the lease overlay
// planned as a merge join over the primary key, which discards the status and
// assignee indexes, and a label search driven from issues instead of from the
// label's own index.
func TestSearchPlansDoNotScanIssues(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	fixture := newPristineEmbeddedDoltFixture(t, "searchplan")
	t.Cleanup(func() { closeEmbeddedDoltStore(t, fixture.store) })
	conn, cleanup, err := embeddeddolt.OpenSQL(t.Context(), fixture.dataDir, fixture.database, "main")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cleanup() })
	seedSearchPlanCorpus(t, conn)
	tx, err := conn.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })

	inProgress, worker := types.StatusInProgress, "worker"
	tests := []struct {
		name   string
		filter types.IssueFilter
		want   int
		// access is the index the search has to enter the issues table by.
		access string
	}{
		{"status and assignee", types.IssueFilter{Status: &inProgress, Assignee: &worker}, 10, "index: [issues."},
		{"exclude closed", types.IssueFilter{ExcludeStatus: []types.Status{types.StatusClosed}}, 10, "index: [issues."},
		{"label nobody carries", types.IssueFilter{Labels: []string{"absent"}}, 0, "keys: label_filter_0.issue_id"},
		{"rare label", types.IssueFilter{Labels: []string{"rare"}}, 2, "keys: label_filter_0.issue_id"},
		{"any of two labels", types.IssueFilter{LabelsAny: []string{"absent", "rare"}}, 2, "keys: label_filter_any.issue_id"},
		{"two labels", types.IssueFilter{Labels: []string{"rare", "common"}}, 2, "keys: label_filter_0.issue_id"},
		{"label and any label", types.IssueFilter{Labels: []string{"rare"}, LabelsAny: []string{"common", "absent"}}, 2, "keys: label_filter_0.issue_id"},
		{"limited label search", types.IssueFilter{Labels: []string{"rare"}, Limit: 5}, 2, "keys: label_filter_0.issue_id"},
		// An indexed issue predicate is usually far narrower than a common
		// label, so these keep entering by it and must not be turned around.
		{"common label and status", types.IssueFilter{Labels: []string{"common"}, Status: &inProgress}, 10, "index: [issues.status"},
		{"common label and assignee", types.IssueFilter{Labels: []string{"common"}, Assignee: &worker}, 10, "index: [issues.assignee"},
	}
	stacks := []struct {
		name   string
		search func(issueops.DBTX, types.IssueFilter) ([]*types.Issue, error)
	}{
		{"issueops", func(q issueops.DBTX, f types.IssueFilter) ([]*types.Issue, error) {
			return issueops.SearchIssuesInTx(t.Context(), q, "", f)
		}},
		{"domain", func(q issueops.DBTX, f types.IssueFilter) ([]*types.Issue, error) {
			page, err := db.NewIssueSQLRepository(q).SearchAcrossIssuesAndWisps(t.Context(), "", f)
			return page.Items, err
		}},
	}
	t.Run("domain counts/limited label search", func(t *testing.T) {
		rec := &searchPlanRecorder{DBTX: tx}
		page, err := db.NewIssueSQLRepository(rec).SearchAcrossIssuesAndWispsWithCounts(t.Context(), "",
			types.IssueFilter{Labels: []string{"rare"}, Limit: 5, SkipWisps: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 2 {
			t.Errorf("got %d issues, want 2", len(page.Items))
		}
		// The id scan comes first; the rest hydrates the ids it returned.
		rec.queries, rec.args = rec.queries[:1], rec.args[:1]
		plan := issuesSearchPlan(t, tx, rec)
		if strings.Contains(plan, "name: issues") || !strings.Contains(plan, "keys: label_filter_0.issue_id") {
			t.Errorf("the id scan does not enter issues by the label:\n%s", plan)
		}
	})
	for _, stack := range stacks {
		for _, tt := range tests {
			t.Run(stack.name+"/"+tt.name, func(t *testing.T) {
				rec := &searchPlanRecorder{DBTX: tx}
				got, err := stack.search(rec, tt.filter)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != tt.want {
					t.Errorf("got %d issues, want %d", len(got), tt.want)
				}
				for _, issue := range got {
					if len(tt.filter.Labels) > 0 && !slices.Contains(issue.Labels, tt.filter.Labels[0]) {
						t.Errorf("%s does not carry %q: %v", issue.ID, tt.filter.Labels[0], issue.Labels)
					}
					if leased := issue.LeaseExpiresAt != nil; leased != slices.Contains(searchPlanLeased, issue.ID) {
						t.Errorf("%s: lease overlay present = %v", issue.ID, leased)
					}
				}
				plan := issuesSearchPlan(t, tx, rec)
				if strings.Contains(plan, "name: issues") || strings.Contains(plan, "MergeJoin") {
					t.Errorf("the search reads the whole issues table:\n%s", plan)
				}
				if !strings.Contains(plan, tt.access) {
					t.Errorf("the search does not enter issues by %q:\n%s", tt.access, plan)
				}
			})
		}
	}

	// With a wisp in the database the domain stack reads both planes in one
	// UNION, built by a different function.
	t.Run("domain/limited label search over the union", func(t *testing.T) {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO wisps (id,title,description,design,acceptance_criteria,notes,status,priority,issue_type)
			VALUES ('sp-wisp','t','','','','','open',1,'task')`); err != nil {
			t.Fatal(err)
		}
		rec := &searchPlanRecorder{DBTX: tx}
		page, err := db.NewIssueSQLRepository(rec).SearchAcrossIssuesAndWisps(t.Context(), "", types.IssueFilter{Labels: []string{"rare"}, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 2 {
			t.Errorf("got %d issues, want 2", len(page.Items))
		}
		plan := issuesSearchPlan(t, tx, rec)
		if !strings.Contains(plan, "Union") {
			t.Fatalf("the search did not take the union path:\n%s", plan)
		}
		if strings.Contains(plan, "name: issues") {
			t.Errorf("the issues leg reads the whole issues table:\n%s", plan)
		}
	})
}
