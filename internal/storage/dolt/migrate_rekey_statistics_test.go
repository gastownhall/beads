package dolt

import (
	"fmt"
	"testing"

	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestMigrateRefreshesStatisticsAfterDependenciesRekey is the server-lane
// regression for the pre-0053 repair's primary-key swap on a server that has
// collected statistics for the key it replaces (dolthub/dolt#13098, reported
// on #8937).
//
// The fixture is #8931's drifted shape at main v52: dependencies has no id
// column and is keyed on (type, created_by, issue_id). ANALYZE TABLE makes the
// server collect statistics for that key, which a server that has been up for
// some seconds has done on its own. The repair then swaps the key to id,
// and until the server's next collection it plans a filter on type against
// the new key. Migration 0059 has such a filter and stopped the migrate with
//
//	Error 1105 (HY000): the expression `dependencies.type` could not be found
//	from the index `PRIMARY`
//
// after clearing every is_blocked flag, so nothing read as blocked until the
// working set was committed and the migrate run again.
//
// The table with no edges is the case its own dolt_statistics rows cannot
// show: it has none, and the server still plans against the old key.
func TestMigrateRefreshesStatisticsAfterDependenciesRekey(t *testing.T) {
	skipIfNoDolt(t)
	for _, edges := range []int{20, 0} {
		t.Run(fmt.Sprintf("%d edges", edges), func(t *testing.T) {
			ctx := t.Context()
			d := newPlanTestDB(t, ctx)

			if _, err := schema.MigrateUpTo(ctx, d.conn, 52); err != nil {
				t.Fatalf("migrate main to 52: %v", err)
			}
			d.commit("test: main schema at 52")

			d.exec("ALTER TABLE dependencies DROP FOREIGN KEY fk_dep_issue")
			d.exec("ALTER TABLE dependencies DROP FOREIGN KEY fk_dep_issue_target")
			d.exec("ALTER TABLE dependencies DROP PRIMARY KEY")
			d.exec("ALTER TABLE dependencies DROP COLUMN id")
			d.exec("ALTER TABLE dependencies ADD PRIMARY KEY (type, created_by, issue_id)")
			d.exec("SET FOREIGN_KEY_CHECKS = 0")
			d.exec("ALTER TABLE dependencies ADD CONSTRAINT fk_dep_issue FOREIGN KEY (issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE")
			d.exec("ALTER TABLE dependencies ADD CONSTRAINT fk_dep_issue_target FOREIGN KEY (depends_on_issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE")
			d.exec("SET FOREIGN_KEY_CHECKS = 1")

			// A chain: stats-0 waits on stats-1, and so on to the last, and
			// every issue is open, so all but the last are blocked.
			for i := 0; i <= edges; i++ {
				d.exec("INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type) "+
					"VALUES (?, 'a', '', '', '', '', 'open', 2, 'task')", fmt.Sprintf("stats-%d", i))
			}
			for i := 0; i < edges; i++ {
				d.exec("INSERT INTO dependencies (issue_id, depends_on_issue_id, type, created_at, created_by, metadata) "+
					"VALUES (?, ?, 'blocks', NOW(), 'fixture', JSON_OBJECT())", fmt.Sprintf("stats-%d", i), fmt.Sprintf("stats-%d", i+1))
			}
			d.commit("test: dependencies in the drifted shape")

			d.exec("ANALYZE TABLE dependencies, issues")
			var held int
			if err := d.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM dolt_statistics").Scan(&held); err != nil {
				t.Fatalf("read dolt_statistics: %v", err)
			}
			if held == 0 {
				t.Skip("the server keeps no statistics after ANALYZE TABLE, so the swap leaves none stale")
			}
			if edges > 0 {
				var statsKey string
				if err := d.conn.QueryRowContext(ctx,
					"SELECT COALESCE(MAX(`columns`), '') FROM dolt_statistics WHERE table_name = 'dependencies' AND index_name = 'primary'").Scan(&statsKey); err != nil {
					t.Fatalf("read dolt_statistics: %v", err)
				}
				if statsKey != "type,created_by,issue_id" {
					t.Fatalf("statistics before the migrate are for key (%s), want the fixture's (type,created_by,issue_id)", statsKey)
				}
			}

			if _, err := schema.MigrateUp(ctx, d.conn); err != nil {
				t.Fatalf("MigrateUp: %v", err)
			}

			if got := schemaVersion(t, d); got < 59 {
				t.Fatalf("main schema version = %d, want 0059 applied", got)
			}
			var blocked int
			if err := d.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM issues WHERE is_blocked = 1").Scan(&blocked); err != nil {
				t.Fatalf("count blocked issues: %v", err)
			}
			if blocked != edges {
				t.Fatalf("blocked issues = %d, want %d", blocked, edges)
			}
			var byType int
			if err := d.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM dependencies WHERE type IN ('blocks', 'conditional-blocks')").Scan(&byType); err != nil {
				t.Fatalf("count dependencies by type: %v", err)
			}
			if byType != edges {
				t.Fatalf("dependencies read by type = %d, want %d", byType, edges)
			}
		})
	}
}
