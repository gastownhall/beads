// Contributed by gascity from bd-enterprise (issueops/import_row_refusal_test.go@b5794e35)
// to OSS beads under the MIT license.
package issueops

import (
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// ImportRowRefusal is the one row check both the issues:import handler and the
// `bd import` front door over HTTPS (cmd/bd/import_http.go, bts-xpw.3.9.8) run:
// under the prefix the handler names a row by, it names the param the handler
// would, and passes a row the handler would pass.
func TestImportRowRefusalIsTheEdgeCheck(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ok := &types.Issue{ID: "bd-1", Title: "fine", Status: types.StatusOpen, IssueType: types.TypeTask}
	if param, detail := ImportRowRefusal("issues[3].issue", ok, now); param != "" || detail != "" {
		t.Fatalf("a valid row was refused: %s: %s", param, detail)
	}
	future := now.Add(time.Hour)
	for _, tc := range []struct {
		name  string
		issue types.Issue
		param string
	}{
		{"no id", types.Issue{Title: "x"}, "issues[3].issue.id"},
		{"comma id", types.Issue{ID: "bd-1,bd-2", Title: "x"}, "issues[3].issue.id"},
		{"blank title", types.Issue{ID: "bd-1", Title: "  "}, "issues[3].issue.title"},
		{"future updated_at", types.Issue{ID: "bd-1", Title: "x", UpdatedAt: future}, "issues[3].issue.updated_at"},
		{"foreign dependency", types.Issue{ID: "bd-1", Title: "x", Dependencies: []*types.Dependency{{IssueID: "bd-9", DependsOnID: "bd-2", Type: types.DepBlocks}}}, "issues[3].issue.dependencies[0].issue_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue := tc.issue
			param, detail := ImportRowRefusal("issues[3].issue", &issue, now)
			if param != tc.param || detail == "" {
				t.Fatalf("ImportRowRefusal = (%q, %q), want param %q with a detail", param, detail, tc.param)
			}
		})
	}
}
