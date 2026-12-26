// Contributed by gascity from bd-enterprise (internal/httpapi/import_test.go@b5794e35)
// to OSS beads under the MIT license.
package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The pins for POST /v0/beads/issues:import. What is asserted here is the WIRE
// EDGE — that every level of the body reaches issueops.Importer faithfully,
// that every refusal the edge owns happens before the role is called and names
// the row and member it is about, and that the role's typed row refusal comes
// back naming the row. Everything below the wire is the role's, and the
// conformance tier holds the role.

const importPath = "/v0/beads/issues:import"

func newImportServer(t *testing.T, importer *roleImporter) *testServer {
	t.Helper()
	return newTestServer(t, rolesConfig(Config{Importer: importer}))
}

// importBody wraps rows (each a JSON object text) in a minimal valid request.
func importBody(rows ...string) string {
	return `{"actor":"alice","issues":[` + strings.Join(rows, ",") + `]}`
}

// importRowJSON is one valid row for id, with extra issue members spliced in.
func importRowJSON(id, extra string) string {
	issue := `"id":"` + id + `","title":"t ` + id + `"`
	if extra != "" {
		issue += "," + extra
	}
	return `{"issue":{` + issue + `}}`
}

func TestImportPathReachesItsHandler(t *testing.T) {
	importer := &roleImporter{result: issueops.ImportBatchResult{Created: 1}}
	ts := newImportServer(t, importer)

	resp := ts.claim(t, importPath, importBody(importRowJSON("bd-1", "")))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	if len(importer.requests()) != 1 {
		t.Fatalf("the role was called %d times, want 1 — the path reached another handler", len(importer.requests()))
	}
}

// TestImportForwardsEveryLevelOfTheDocumentedBody is the operation's central
// pin: the request members, the row's plane marker in all three states, and an
// interchange record carrying its own provenance — timestamps, created_by,
// comment ids and authors, dependency edges — reach the role unchanged.
func TestImportForwardsEveryLevelOfTheDocumentedBody(t *testing.T) {
	importer := &roleImporter{result: issueops.ImportBatchResult{
		Created:             2,
		StaleRejectedIDs:    []string{"ext-2"},
		SkippedDependencies: []issueops.SkippedDependency{{IssueID: "ext-1", DependsOnID: "ext-9", Reason: "target not found"}},
	}}
	ts := newImportServer(t, importer)

	resp := ts.claim(t, importPath, `{
		"actor": "  alice  ",
		"allow_stale": true,
		"conflict_skip": true,
		"dry_run": true,
		"source": "jira.jsonl",
		"issues": [
			{"wisp_plane": true, "issue": {
				"id":"ext-1","title":"first","description":"body","status":"closed","priority":1,
				"issue_type":"bug","assignee":"bob","owner":"carol","created_by":"jira:dana@acme.com",
				"created_at":"2024-01-02T03:04:05Z","updated_at":"2024-02-02T03:04:05Z",
				"closed_at":"2024-02-02T03:04:05Z","close_reason":"fixed",
				"due_at":"2099-01-01T00:00:00Z","defer_until":"2099-01-01T00:00:00Z",
				"labels":["a","b"],"metadata":{"k":[1,2]},"external_ref":"JIRA-1",
				"comments":[{"id":"c-1","issue_id":"ext-1","author":"jira:erin@acme.com","text":"hi","created_at":"2024-01-03T00:00:00Z"}],
				"dependencies":[{"issue_id":"ext-1","depends_on_id":"ext-9","type":"blocks","created_at":"2024-01-03T00:00:00Z","created_by":"x"}]}},
			{"wisp_plane": false, "issue": {"id":"ext-2","title":"second"}},
			{"issue": {"id":"ext-3","title":"third"}}
		]
	}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	reqs := importer.requests()
	if len(reqs) != 1 {
		t.Fatalf("the role was called %d times, want 1", len(reqs))
	}
	got := reqs[0]
	if got.Actor != "alice" {
		t.Errorf("Actor = %q, want the trimmed actor", got.Actor)
	}
	if !got.AllowStale || !got.ConflictSkip || !got.DryRun {
		t.Errorf("AllowStale/ConflictSkip/DryRun = %v/%v/%v, want all true", got.AllowStale, got.ConflictSkip, got.DryRun)
	}
	if !got.SkipPrefixValidation {
		t.Error("SkipPrefixValidation = false; interchange rows keep their foreign ids, as `bd import` always has")
	}
	if got.Source != "jira.jsonl" {
		t.Errorf("Source = %q, want the body's source", got.Source)
	}
	if len(got.Memories) != 0 || got.SyncIssuePrefix != "" {
		t.Errorf("Memories/SyncIssuePrefix = %v/%q; neither is on the wire", got.Memories, got.SyncIssuePrefix)
	}
	if len(got.Issues) != 3 {
		t.Fatalf("Issues = %d, want the three rows in request order", len(got.Issues))
	}
	for i, want := range []string{"ext-1", "ext-2", "ext-3"} {
		if got.Issues[i].ID != want {
			t.Fatalf("Issues[%d].ID = %q, want %q", i, got.Issues[i].ID, want)
		}
	}
	first := got.Issues[0]
	if first.CreatedBy != "jira:dana@acme.com" {
		t.Errorf("CreatedBy = %q; a row's own provenance passes through unchanged", first.CreatedBy)
	}
	if !first.CreatedAt.Equal(time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)) || first.ClosedAt == nil {
		t.Errorf("CreatedAt/ClosedAt = %v/%v, want the row's own timestamps", first.CreatedAt, first.ClosedAt)
	}
	if len(first.Comments) != 1 || first.Comments[0].ID != "c-1" || first.Comments[0].Author != "jira:erin@acme.com" {
		t.Errorf("Comments = %+v, want the comment with its own id and author", first.Comments)
	}
	if len(first.Dependencies) != 1 || first.Dependencies[0].DependsOnID != "ext-9" {
		t.Errorf("Dependencies = %+v, want the row's edge", first.Dependencies)
	}
	if len(first.Labels) != 2 || string(first.Metadata) != `{"k":[1,2]}` {
		t.Errorf("Labels/Metadata = %v/%s, want them verbatim", first.Labels, first.Metadata)
	}
	for i, want := range []*bool{boolPtr(true), boolPtr(false), nil} {
		gotPlane := got.Issues[i].WispPlaneOverride
		switch {
		case want == nil && gotPlane != nil:
			t.Errorf("Issues[%d].WispPlaneOverride = %v, want nil for an absent marker", i, *gotPlane)
		case want != nil && (gotPlane == nil || *gotPlane != *want):
			t.Errorf("Issues[%d].WispPlaneOverride = %v, want %v", i, gotPlane, *want)
		}
	}

	body := decodeBody(t, resp)
	if body["applied"] != float64(2) || body["dry_run"] != true {
		t.Errorf("applied/dry_run = %v/%v, want 2/true", body["applied"], body["dry_run"])
	}
	if fmt.Sprint(body["ids"]) != "[ext-1 ext-2 ext-3]" {
		t.Errorf("ids = %v, want every row's id in request order", body["ids"])
	}
	if fmt.Sprint(body["stale_rejected_ids"]) != "[ext-2]" {
		t.Errorf("stale_rejected_ids = %v", body["stale_rejected_ids"])
	}
	skipped, _ := body["skipped_dependencies"].([]any)
	if len(skipped) != 1 {
		t.Fatalf("skipped_dependencies = %v, want the one edge", body["skipped_dependencies"])
	}
	edge, _ := skipped[0].(map[string]any)
	if edge["issue_id"] != "ext-1" || edge["depends_on_id"] != "ext-9" || edge["reason"] != "target not found" {
		t.Errorf("skipped edge = %v", edge)
	}
}

// TestImportAnswersEmptyArraysNeverNull: the document promises every array in
// the answer is present and never null, and a defaulted request answers with
// the default source.
func TestImportAnswersEmptyArraysNeverNull(t *testing.T) {
	importer := &roleImporter{result: issueops.ImportBatchResult{Created: 1}}
	ts := newImportServer(t, importer)

	resp := ts.claim(t, importPath, importBody(importRowJSON("bd-1", "")))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	raw := readAll(t, resp)
	for _, member := range []string{`"stale_rejected_ids":[]`, `"skipped_dependencies":[]`, `"ids":["bd-1"]`, `"dry_run":false`} {
		if !strings.Contains(raw, member) {
			t.Errorf("response %s lacks %s", raw, member)
		}
	}
	if got := importer.requests()[0].Source; got != importDefaultSource {
		t.Errorf("Source = %q, want the default %q", got, importDefaultSource)
	}
}

// TestImportIDsAreReadAfterTheRoleLands: a landed batch hands its normalized
// rows back, so `ids` is read off the rows after the call.
func TestImportIDsAreReadAfterTheRoleLands(t *testing.T) {
	importer := &roleImporter{land: func(req *issueops.ImportBatchRequest) {
		req.Issues[0].ID = "bd-normalized"
	}}
	ts := newImportServer(t, importer)

	resp := ts.claim(t, importPath, importBody(importRowJSON("bd-1", "")))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	if body := decodeBody(t, resp); fmt.Sprint(body["ids"]) != "[bd-normalized]" {
		t.Errorf("ids = %v, want the id as the role left the row", body["ids"])
	}
}

// TestImportRefusesAtTheEdgeNamingTheMember is the refusal table: every 400 the
// edge owns, the `param` it names, and the guarantee that the role never saw
// the request. A refusal about one row also names the row in the item members.
func TestImportRefusesAtTheEdgeNamingTheMember(t *testing.T) {
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	long := strings.Repeat("x", 256)
	tooMany := make([]string, maxImportRows+1)
	for i := range tooMany {
		tooMany[i] = importRowJSON(fmt.Sprintf("bd-%d", i), "")
	}

	for _, test := range []struct {
		name      string
		body      string
		wantParam string
		wantRow   int // -1: the refusal names no row
		wantID    string
		reason    Reason
	}{
		// The request level.
		{"unknown request member", `{"actor":"alice","issues":[],"memories":[]}`, "memories", -1, "", ReasonUnknownParameter},
		{"missing actor", `{"issues":[` + importRowJSON("bd-1", "") + `]}`, "actor", -1, "", ""},
		{"blank actor", `{"actor":"  ","issues":[` + importRowJSON("bd-1", "") + `]}`, "actor", -1, "", ""},
		{"missing issues", `{"actor":"alice"}`, "issues", -1, "", ""},
		{"issues not an array", `{"actor":"alice","issues":{}}`, "issues", -1, "", ""},
		{"empty issues", `{"actor":"alice","issues":[]}`, "issues", -1, "", ""},
		{"too many rows", importBody(tooMany...), "issues", -1, "", ""},
		{"allow_stale not a boolean", `{"actor":"alice","allow_stale":"yes","issues":[` + importRowJSON("bd-1", "") + `]}`, "allow_stale", -1, "", ""},
		{"null dry_run", `{"actor":"alice","dry_run":null,"issues":[` + importRowJSON("bd-1", "") + `]}`, "dry_run", -1, "", ""},
		{"source too long", `{"actor":"alice","source":"` + long + `","issues":[` + importRowJSON("bd-1", "") + `]}`, "source", -1, "", ""},

		// The row level.
		{"row not an object", importBody(`"bd-1"`), "issues[0]", 0, "", ""},
		{"unknown row member", importBody(`{"issue":{"id":"bd-1","title":"t"},"plane":true}`), "issues[0].plane", 0, "", ReasonUnknownParameter},
		{"row without issue", importBody(`{"wisp_plane":true}`), "issues[0].issue", 0, "", ""},
		{"issue not an object", importBody(`{"issue":[1]}`), "issues[0].issue", 0, "", ""},
		{"null wisp_plane", importBody(`{"issue":{"id":"bd-1","title":"t"},"wisp_plane":null}`), "issues[0].wisp_plane", 0, "bd-1", ""},

		// The interchange record, and its nested records.
		{"unknown issue member", importBody(importRowJSON("bd-1", `"deleted_at":"2024-01-01T00:00:00Z"`)), "issues[0].issue.deleted_at", 0, "", ReasonUnknownParameter},
		{"unknown dependency member", importBody(importRowJSON("bd-1", `"dependencies":[{"depends_on_id":"bd-2","kind":"x"}]`)), "issues[0].issue.dependencies[0].kind", 0, "", ReasonUnknownParameter},
		{"unknown comment member", importBody(importRowJSON("bd-1", `"comments":[{"text":"x","body":"y"}]`)), "issues[0].issue.comments[0].body", 0, "", ReasonUnknownParameter},
		{"unknown bonded_from member", importBody(importRowJSON("bd-1", `"bonded_from":[{"x":1}]`)), "issues[0].issue.bonded_from[0].x", 0, "", ReasonUnknownParameter},
		{"null dependency entry", importBody(importRowJSON("bd-1", `"dependencies":[null]`)), "issues[0].issue.dependencies[0]", 0, "", ""},
		{"null comment entry", importBody(importRowJSON("bd-1", `"comments":[null]`)), "issues[0].issue.comments[0]", 0, "", ""},
		{"dependencies not an array", importBody(importRowJSON("bd-1", `"dependencies":{}`)), "issues[0].issue.dependencies", 0, "", ""},
		{"priority of the wrong type", importBody(importRowJSON("bd-1", `"priority":"high"`)), "issues[0].issue.priority", 0, "", ""},
		{"unparseable timestamp", importBody(importRowJSON("bd-1", `"created_at":"yesterday"`)), "issues[0].issue", 0, "", ""},
		{"id-less row", importBody(`{"issue":{"title":"no id"}}`), "issues[0].issue.id", 0, "", ""},
		{"comma in id", importBody(importRowJSON("bd-1,bd-2", "")), "issues[0].issue.id", 0, "bd-1,bd-2", ""},
		{"id too long", importBody(importRowJSON(long, "")), "issues[0].issue.id", 0, long, ""},
		{"id with a control character", importBody(importRowJSON(`bd-\u0007`, "")), "issues[0].issue.id", 0, "bd-\a", ""},
		{"id with leading whitespace", importBody(importRowJSON(" bd-1", "")), "issues[0].issue.id", 0, " bd-1", ""},
		{"id with trailing whitespace", importBody(importRowJSON("bd-1 ", "")), "issues[0].issue.id", 0, "bd-1 ", ""},
		{"whitespace-only id", importBody(importRowJSON("   ", "")), "issues[0].issue.id", 0, "   ", ""},
		{"blank title", importBody(`{"issue":{"id":"bd-1","title":"   "}}`), "issues[0].issue.title", 0, "bd-1", ""},
		{"title over 500 bytes", importBody(`{"issue":{"id":"bd-1","title":"` + strings.Repeat("t", 501) + `"}}`), "issues[0].issue.title", 0, "bd-1", ""},
		{"title with a newline", importBody(`{"issue":{"id":"bd-1","title":"a\nb"}}`), "issues[0].issue.title", 0, "bd-1", ""},
		{"tombstone", importBody(importRowJSON("bd-1", `"status":"tombstone"`)), "issues[0].issue.status", 0, "bd-1", ""},
		{"status wider than its column", importBody(importRowJSON("bd-1", `"status":"`+strings.Repeat("s", 33)+`"`)), "issues[0].issue.status", 0, "bd-1", ""},
		{"assignee too long", importBody(importRowJSON("bd-1", `"assignee":"`+long+`"`)), "issues[0].issue.assignee", 0, "bd-1", ""},
		{"owner with a control character", importBody(importRowJSON("bd-1", `"owner":"a\u001bb"`)), "issues[0].issue.owner", 0, "bd-1", ""},
		{"created_by too long", importBody(importRowJSON("bd-1", `"created_by":"`+long+`"`)), "issues[0].issue.created_by", 0, "bd-1", ""},
		{"external_ref too long", importBody(importRowJSON("bd-1", `"external_ref":"`+long+`"`)), "issues[0].issue.external_ref", 0, "bd-1", ""},
		{"label too long", importBody(importRowJSON("bd-1", `"labels":["ok","`+long+`"]`)), "issues[0].issue.labels", 0, "bd-1", ""},
		{"label with a control character", importBody(importRowJSON("bd-1", `"labels":["a\tb"]`)), "issues[0].issue.labels", 0, "bd-1", ""},
		{"estimated_minutes wider than its column", importBody(importRowJSON("bd-1", `"estimated_minutes":3000000000`)), "issues[0].issue.estimated_minutes", 0, "bd-1", ""},
		{"compaction_level wider than its column", importBody(importRowJSON("bd-1", `"compaction_level":-3000000000`)), "issues[0].issue.compaction_level", 0, "bd-1", ""},
		{"original_size wider than its column", importBody(importRowJSON("bd-1", `"original_size":3000000000`)), "issues[0].issue.original_size", 0, "bd-1", ""},
		{"dependency from another row", importBody(importRowJSON("bd-1", `"dependencies":[{"issue_id":"bd-9","depends_on_id":"bd-2","type":"blocks"}]`)), "issues[0].issue.dependencies[0].issue_id", 0, "bd-1", ""},
		{"dependency metadata that is not JSON", importBody(importRowJSON("bd-1", `"dependencies":[{"depends_on_id":"bd-2","type":"blocks","metadata":"not json"}]`)), "issues[0].issue.dependencies[0].metadata", 0, "bd-1", ""},
		{"future created_at", importBody(importRowJSON("bd-1", `"created_at":"`+future+`"`)), "issues[0].issue.created_at", 0, "bd-1", ""},
		{"future updated_at", importBody(importRowJSON("bd-1", `"updated_at":"`+future+`"`)), "issues[0].issue.updated_at", 0, "bd-1", ""},
		{"future started_at", importBody(importRowJSON("bd-1", `"started_at":"`+future+`"`)), "issues[0].issue.started_at", 0, "bd-1", ""},
		{"future closed_at", importBody(importRowJSON("bd-1", `"status":"closed","closed_at":"`+future+`"`)), "issues[0].issue.closed_at", 0, "bd-1", ""},
		{"future comment", importBody(importRowJSON("bd-1", `"comments":[{"author":"a","text":"x","created_at":"`+future+`"}]`)), "issues[0].issue.comments[0].created_at", 0, "bd-1", ""},
		{"comment author too long", importBody(importRowJSON("bd-1", `"comments":[{"author":"`+long+`","text":"x"}]`)), "issues[0].issue.comments[0].author", 0, "bd-1", ""},
		{"future dependency", importBody(importRowJSON("bd-1", `"dependencies":[{"depends_on_id":"bd-2","type":"blocks","created_at":"`+future+`"}]`)), "issues[0].issue.dependencies[0].created_at", 0, "bd-1", ""},
		{"dependency type too long", importBody(importRowJSON("bd-1", `"dependencies":[{"depends_on_id":"bd-2","type":"`+strings.Repeat("y", types.MaxDependencyTypeLen+1)+`"}]`)), "issues[0].issue.dependencies[0].type", 0, "bd-1", ""},
		{"dependency target too long", importBody(importRowJSON("bd-1", `"dependencies":[{"depends_on_id":"`+long+`","type":"blocks"}]`)), "issues[0].issue.dependencies[0].depends_on_id", 0, "bd-1", ""},

		// A refusal in a LATER row names that row, not the first.
		{"the second row", importBody(importRowJSON("bd-1", ""), importRowJSON("bd-2", `"status":"tombstone"`)), "issues[1].issue.status", 1, "bd-2", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			importer := &roleImporter{}
			ts := newImportServer(t, importer)

			resp := ts.claim(t, importPath, test.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", resp.StatusCode, readAll(t, resp))
			}
			body := decodeBody(t, resp)
			if body["code"] != "invalid_argument" {
				t.Errorf("code = %v, want invalid_argument", body["code"])
			}
			if body["param"] != test.wantParam {
				t.Errorf("param = %v, want %q (detail %v)", body["param"], test.wantParam, body["detail"])
			}
			if test.reason != "" && body["reason"] != string(test.reason) {
				t.Errorf("reason = %v, want %q", body["reason"], test.reason)
			}
			if test.wantRow < 0 {
				if _, present := body["item_index"]; present {
					t.Errorf("item_index = %v on a request-level refusal", body["item_index"])
				}
			} else {
				if body["item_index"] != float64(test.wantRow) || body["item_kind"] != importItemKind {
					t.Errorf("item_index/item_kind = %v/%v, want %d/%s", body["item_index"], body["item_kind"], test.wantRow, importItemKind)
				}
				gotID, present := body["item_issue_id"]
				switch {
				case test.wantID == "" && present:
					t.Errorf("item_issue_id = %v, want absent before the row's id was read", gotID)
				case test.wantID != "" && gotID != test.wantID:
					t.Errorf("item_issue_id = %v, want %q", gotID, test.wantID)
				}
			}
			if n := len(importer.requests()); n != 0 {
				t.Errorf("the role was called %d times for a refused request, want 0", n)
			}
		})
	}
}

// TestImportAdmitsTheExemptFutureTimes: due_at, defer_until and the lease
// times are legitimately ahead of now, and a timestamp inside the five-minute
// skew is the exporting host's clock, not a forgery.
func TestImportAdmitsTheExemptFutureTimes(t *testing.T) {
	far := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	near := time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339)
	importer := &roleImporter{}
	ts := newImportServer(t, importer)

	resp := ts.claim(t, importPath, importBody(importRowJSON("bd-1",
		`"due_at":"`+far+`","defer_until":"`+far+`","lease_expires_at":"`+far+`","heartbeat_at":"`+far+`","updated_at":"`+near+`"`)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
}

// TestImportDefaultsWhatBdImportDefaults: this handler is the wire's parse
// step, so a row that omits status and issue_type reaches the role with the
// defaults `bd import`'s own parser gives them (and priority keeps its zero, as
// there), while an explicit value is never overridden. A dependency that names
// its own row, or none, with JSON metadata passes the edge.
func TestImportDefaultsWhatBdImportDefaults(t *testing.T) {
	importer := &roleImporter{}
	ts := newImportServer(t, importer)

	resp := ts.claim(t, importPath, importBody(
		`{"issue":{"id":"bd-1","title":"bare"}}`,
		importRowJSON("bd-2", `"status":"closed","closed_at":"2024-01-02T00:00:00Z","issue_type":"bug","priority":3,`+
			`"dependencies":[{"issue_id":"bd-2","depends_on_id":"bd-1","type":"blocks","metadata":"{\"k\":1}"},{"depends_on_id":"bd-1","type":"related"}]`),
	))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	rows := importer.requests()[0].Issues
	if rows[0].Status != types.StatusOpen || rows[0].IssueType != types.TypeTask || rows[0].Priority != 0 {
		t.Errorf("bare row status/type/priority = %q/%q/%d, want open/task/0 — bd import's defaults", rows[0].Status, rows[0].IssueType, rows[0].Priority)
	}
	if rows[1].Status != types.StatusClosed || rows[1].IssueType != types.TypeBug || rows[1].Priority != 3 {
		t.Errorf("explicit row status/type/priority = %q/%q/%d, want closed/bug/3 unchanged", rows[1].Status, rows[1].IssueType, rows[1].Priority)
	}
	if len(rows[1].Dependencies) != 2 {
		t.Errorf("dependencies = %d, want both edges forwarded", len(rows[1].Dependencies))
	}
}

func TestImportRefusesAQueryAndANonJSONBody(t *testing.T) {
	importer := &roleImporter{}
	ts := newImportServer(t, importer)

	resp := ts.claim(t, importPath+"?dry_run=true", importBody(importRowJSON("bd-1", "")))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("query: status = %d, want 400", resp.StatusCode)
	}
	if body := decodeBody(t, resp); body["param"] != "dry_run" {
		t.Errorf("query: param = %v, want dry_run", body["param"])
	}
	resp = ts.postBody(t, importPath, "text/plain", importBody(importRowJSON("bd-1", "")))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("content type: status = %d, want 400", resp.StatusCode)
	}
	if body := decodeBody(t, resp); body["param"] != "Content-Type" {
		t.Errorf("content type: param = %v, want Content-Type", body["param"])
	}
	if n := len(importer.requests()); n != 0 {
		t.Errorf("the role was called %d times, want 0", n)
	}
}

// TestImportMapsTheRolesRefusals: a row the role refused on its content names
// the row; any other validation refusal names `issues`; busy is a retryable
// 503; and nothing the role said reaches the wire.
func TestImportMapsTheRolesRefusals(t *testing.T) {
	const secret = "role prose naming table issues and column status"
	for _, test := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantParam  any
		wantRow    any
		wantID     any
	}{
		{
			name: "a row refused on its content",
			err: &issueops.ImportRowError{Index: 1, IssueID: "bd-2",
				Err: fmt.Errorf("%w: %s", issueops.ErrValidation, secret)},
			wantStatus: http.StatusBadRequest, wantCode: "invalid_argument",
			wantParam: "issues[1].issue", wantRow: float64(1), wantID: "bd-2",
		},
		{
			name:       "a request-level validation refusal",
			err:        fmt.Errorf("%w: %s", storage.ErrValidation, secret),
			wantStatus: http.StatusBadRequest, wantCode: "invalid_argument",
			wantParam: "issues", wantRow: nil, wantID: nil,
		},
		{
			name:       "busy",
			err:        ErrBusy,
			wantStatus: http.StatusServiceUnavailable, wantCode: "busy",
			wantParam: nil, wantRow: nil, wantID: nil,
		},
		{
			name:       "an engine failure",
			err:        errors.New(secret),
			wantStatus: http.StatusInternalServerError, wantCode: "internal",
			wantParam: nil, wantRow: nil, wantID: nil,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			importer := &roleImporter{err: test.err}
			ts := newImportServer(t, importer)

			resp := ts.claim(t, importPath, importBody(importRowJSON("bd-1", ""), importRowJSON("bd-2", "")))
			if resp.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, test.wantStatus, readAll(t, resp))
			}
			raw := readAll(t, resp)
			if strings.Contains(raw, secret) {
				t.Errorf("the response quotes the role's message: %s", raw)
			}
			body := decodeJSONText(t, raw)
			if body["code"] != test.wantCode {
				t.Errorf("code = %v, want %s", body["code"], test.wantCode)
			}
			if body["param"] != test.wantParam {
				t.Errorf("param = %v, want %v", body["param"], test.wantParam)
			}
			if body["item_index"] != test.wantRow {
				t.Errorf("item_index = %v, want %v", body["item_index"], test.wantRow)
			}
			if body["item_issue_id"] != test.wantID {
				t.Errorf("item_issue_id = %v, want %v", body["item_issue_id"], test.wantID)
			}
			if test.wantRow != nil && body["item_kind"] != importItemKind {
				t.Errorf("item_kind = %v, want %s", body["item_kind"], importItemKind)
			}
		})
	}
}

// TestImportOverTheThresholdTakesTheLargeWriteSlot: a request over 100 rows
// queues for the one-wide slot batchApply takes, so with the slot held and a
// waiter already queued it is refused busy without reaching the role — while a
// request at the threshold never touches the slot at all.
func TestImportOverTheThresholdTakesTheLargeWriteSlot(t *testing.T) {
	importer := &roleImporter{}
	ts := newImportServer(t, importer)

	ts.largeApplySem <- struct{}{}
	ts.largeApplyWaiting.Store(true)
	t.Cleanup(func() {
		ts.largeApplyWaiting.Store(false)
		<-ts.largeApplySem
	})

	rows := make([]string, largeApplyItemThreshold+1)
	for i := range rows {
		rows[i] = importRowJSON(fmt.Sprintf("bd-%d", i), "")
	}
	resp := ts.claim(t, importPath, importBody(rows...))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("over the threshold: status = %d, want 503: %s", resp.StatusCode, readAll(t, resp))
	}
	if body := decodeBody(t, resp); body["code"] != "busy" {
		t.Errorf("code = %v, want busy", body["code"])
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Error("a busy refusal carries Retry-After")
	}
	if n := len(importer.requests()); n != 0 {
		t.Fatalf("the role was called %d times while the slot was held, want 0", n)
	}

	resp = ts.claim(t, importPath, importBody(rows[:largeApplyItemThreshold]...))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("at the threshold: status = %d, want 200 without the slot: %s", resp.StatusCode, readAll(t, resp))
	}
}

// TestImportLogsCountsNeverRowContent: the operator's log line for an import
// carries counts, and nothing a row said.
func TestImportLogsCountsNeverRowContent(t *testing.T) {
	importer := &roleImporter{result: issueops.ImportBatchResult{Created: 1}}
	ts := newImportServer(t, importer)

	resp := ts.claim(t, importPath, importBody(`{"issue":{"id":"bd-1","title":"confidential-title","description":"confidential-body"}}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	logged := ts.stderr.String()
	if !strings.Contains(logged, "import_applied") || !strings.Contains(logged, "rows=1") {
		t.Errorf("log lacks the import's counts: %s", logged)
	}
	if strings.Contains(logged, "confidential") {
		t.Errorf("log carries row content: %s", logged)
	}
}

func boolPtr(v bool) *bool { return &v }

func decodeJSONText(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return m
}

// TestImportIsAdvertisedOnlyWhenTheServerCanImport: issues.import is a
// build-level token, but a serve whose backend has no import role (bd serve
// inside a `bd connect` workspace) says so in its Config, and its handshake
// then leaves the token out, so a capability-checking client refuses the
// import locally instead of dialing an operation that can only fail.
func TestImportIsAdvertisedOnlyWhenTheServerCanImport(t *testing.T) {
	if !slices.Contains(advertisedCapabilities(Config{}), CapIssuesImport) {
		t.Fatalf("a server with an import role does not advertise %s", CapIssuesImport)
	}
	got := advertisedCapabilities(Config{ImportUnavailable: true})
	if slices.Contains(got, CapIssuesImport) {
		t.Fatalf("a server with no import role advertises %s: %v", CapIssuesImport, got)
	}
	if len(got) != len(Capabilities())-1 {
		t.Fatalf("withholding %s changed more than that one token: %v", CapIssuesImport, got)
	}
}

// TestImportCapsAreTheDocumentedOnes pins the two caps the operation
// documents — 1000 rows and a 16 MiB body — at their edges: exactly 1000 rows
// reach the role, 1001 are refused naming `issues`, and a body one byte past
// 16 MiB is refused as oversized. Neither refusal reaches the role.
func TestImportCapsAreTheDocumentedOnes(t *testing.T) {
	if maxImportRows != 1000 {
		t.Fatalf("maxImportRows = %d, the document says 1000", maxImportRows)
	}
	if maxImportBodyBytes != 16<<20 {
		t.Fatalf("maxImportBodyBytes = %d, the document says 16 MiB", maxImportBodyBytes)
	}

	rows := make([]string, maxImportRows+1)
	for i := range rows {
		rows[i] = importRowJSON(fmt.Sprintf("bd-%d", i), "")
	}
	importer := &roleImporter{}
	ts := newImportServer(t, importer)
	resp := ts.claim(t, importPath, importBody(rows[:maxImportRows]...))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d rows: status = %d, want 200: %s", maxImportRows, resp.StatusCode, readAll(t, resp))
	}
	if got := len(importer.requests()[0].Issues); got != maxImportRows {
		t.Fatalf("the role saw %d rows, want %d", got, maxImportRows)
	}

	for _, test := range []struct {
		name, body, param string
	}{
		{"one row over the cap", importBody(rows...), "issues"},
		{"one byte over the body cap", importBody(importRowJSON("bd-1", `"description":"`+strings.Repeat("d", maxImportBodyBytes)+`"`)), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			importer := &roleImporter{}
			ts := newImportServer(t, importer)
			resp := ts.claim(t, importPath, test.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %.300s", resp.StatusCode, readAll(t, resp))
			}
			body := decodeBody(t, resp)
			if test.param == "" {
				if _, present := body["param"]; present {
					t.Errorf("param = %v, want absent for an oversized body", body["param"])
				}
				if detail, _ := body["detail"].(string); !strings.Contains(detail, "larger than") {
					t.Errorf("detail = %q, want the oversized-body refusal", detail)
				}
			} else if body["param"] != test.param {
				t.Errorf("param = %v, want %q", body["param"], test.param)
			}
			if n := len(importer.requests()); n != 0 {
				t.Errorf("the role was called %d times, want 0", n)
			}
		})
	}
}

// TestImportNeverEchoesANULFromARowID: a row whose id carries U+0000 is
// refused naming the row by index, and the id is NOT reflected back in
// `item_issue_id` — the same holds for a refusal the role raises on such a row.
func TestImportNeverEchoesANULFromARowID(t *testing.T) {
	importer := &roleImporter{}
	ts := newImportServer(t, importer)
	resp := ts.claim(t, importPath, importBody(importRowJSON("bd-1", ""), importRowJSON(`bd-\u0000x`, "")))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", resp.StatusCode, readAll(t, resp))
	}
	body := decodeBody(t, resp)
	if body["item_index"] != float64(1) {
		t.Errorf("item_index = %v, want 1", body["item_index"])
	}
	if id, present := body["item_issue_id"]; present {
		t.Errorf("item_issue_id = %q, want absent: the id carries a NUL", id)
	}
	if n := len(importer.requests()); n != 0 {
		t.Errorf("the role was called %d times, want 0", n)
	}

	roleRefused := &roleImporter{err: &issueops.ImportRowError{Index: 0, IssueID: "bd-\x00", Err: issueops.ErrValidation}}
	ts = newImportServer(t, roleRefused)
	resp = ts.claim(t, importPath, importBody(importRowJSON("bd-1", "")))
	body = decodeBody(t, resp)
	if id, present := body["item_issue_id"]; present {
		t.Errorf("role refusal: item_issue_id = %q, want absent", id)
	}
}
