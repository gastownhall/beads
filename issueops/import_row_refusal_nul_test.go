// Contributed by gascity from bd-enterprise (issueops/import_row_refusal_nul_test.go@b5794e35)
// to OSS beads under the MIT license.
package issueops_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// A U+0000 anywhere in a row is refused by ImportRowRefusal, by the member's
// path below the row's prefix (bts-xpw.3.9.24). This is the check `bd import`
// over HTTPS runs over the whole file before chunk 1, so the NUL the edge
// would refuse in chunk N is found before chunks 1..N-1 land.
func TestImportRowRefusalRefusesNULByPath(t *testing.T) {
	now := time.Now()
	row := func(mutate func(*types.Issue)) *types.Issue {
		issue := &types.Issue{ID: "bd-1", Title: "t"}
		issue.SetDefaults()
		mutate(issue)
		return issue
	}
	for _, test := range []struct {
		name      string
		issue     *types.Issue
		wantParam string
	}{
		{"description", row(func(i *types.Issue) { i.Description = "a\x00b" }), "issues[4].issue.description"},
		{"design", row(func(i *types.Issue) { i.Design = "\x00" }), "issues[4].issue.design"},
		{"acceptance_criteria", row(func(i *types.Issue) { i.AcceptanceCriteria = "\x00" }), "issues[4].issue.acceptance_criteria"},
		{"notes", row(func(i *types.Issue) { i.Notes = "x\x00" }), "issues[4].issue.notes"},
		{"close_reason", row(func(i *types.Issue) { i.CloseReason = "\x00" }), "issues[4].issue.close_reason"},
		{"title", row(func(i *types.Issue) { i.Title = "t\x00" }), "issues[4].issue.title"},
		{"metadata value", row(func(i *types.Issue) { i.Metadata = json.RawMessage(`{"k":{"j":["a\u0000"]}}`) }), "issues[4].issue.metadata.k.j[0]"},
		{"metadata key", row(func(i *types.Issue) { i.Metadata = json.RawMessage(`{"k\u0000":1}`) }), "issues[4].issue.metadata"},
		{"comment text", row(func(i *types.Issue) {
			i.Comments = []*types.Comment{{Author: "a", Text: "ok"}, {Author: "a", Text: "x\x00y"}}
		}), "issues[4].issue.comments[1].text"},
		{"dependency metadata document", row(func(i *types.Issue) {
			i.Dependencies = []*types.Dependency{{DependsOnID: "bd-2", Type: "blocks"}, {DependsOnID: "bd-3", Type: "blocks", Metadata: `{"k":"\u0000"}`}}
		}), "issues[4].issue.dependencies[1].metadata"},
		{"description, with metadata that is not a document", row(func(i *types.Issue) {
			i.Metadata = json.RawMessage(`{not json`)
			i.Description = "\x00"
		}), "issues[4].issue.description"},
	} {
		t.Run(test.name, func(t *testing.T) {
			param, detail := issueops.ImportRowRefusal("issues[4].issue", test.issue, now)
			if param != test.wantParam {
				t.Fatalf("param = %q (%s), want %q", param, detail, test.wantParam)
			}
			if detail == "" {
				t.Error("a refusal with no detail")
			}
		})
	}
}

// The rule is one character wide: text that SPELLS the escape, a metadata
// value holding JSON text, and a dependency document whose string spells it
// all pass.
func TestImportRowRefusalAdmitsNULLookalikes(t *testing.T) {
	issue := &types.Issue{
		ID:    "bd-1",
		Title: "t",
		Description: `the escape is spelled \u0000 in JSON; tab	and newline
are content`,
		Metadata: json.RawMessage(`{"k":"\\u0000","doc":"{\"k\":\"\\u0000\"}"}`),
		Comments: []*types.Comment{{Author: "a", Text: `\u0000`}},
		Dependencies: []*types.Dependency{{
			DependsOnID: "bd-2", Type: "blocks", Metadata: `{"k":"\\u0000"}`,
		}},
	}
	issue.SetDefaults()
	if param, detail := issueops.ImportRowRefusal("issues[0].issue", issue, time.Now()); param != "" {
		t.Fatalf("ImportRowRefusal = (%q, %q), want no refusal", param, detail)
	}
}
