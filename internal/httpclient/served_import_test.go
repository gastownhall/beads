//go:build cgo

// Contributed by gascity from bd-enterprise (internal/httpclient/served_import_test.go@b5794e35)
// to OSS beads under the MIT license.
package httpclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// POST /v0/beads/issues:import served from a real reference store (embedded
// Dolt on Tier 3, PostgreSQL on Tier 3P), dialed RAW: this pins the SERVER
// half — that the store arm reaches issueops.Importer through the
// uow.ImporterSource assertion and the wire carries a dry run, a landed
// upsert, a stale rejection and a row refusal exactly as the document says.
// The client's Importer role over the same operation runs the role contract in
// ent_served_importer_contract_test.go.

// postImport dials the operation and decodes the answer.
func (e *servedEnv) postImport(t *testing.T, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.base.String()+"/v0/beads/issues:import", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST import: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return resp.StatusCode, out
}

func TestServedImportIssuesDryRunsLandsAndConverges(t *testing.T) {
	e := newServedEnv(t, "imp")
	ctx := t.Context()

	created := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	updated := created.Add(time.Hour)
	parent := e.prefix + "-parent"
	child := e.prefix + "-child"
	rows := func(updatedAt time.Time) []map[string]any {
		return []map[string]any{
			{"issue": map[string]any{
				"id": parent, "title": "imported parent", "status": "open", "priority": 1,
				"issue_type": "task", "created_by": "jira:dana@acme.com",
				"created_at": created, "updated_at": updatedAt,
				"labels": []string{"imported"},
				"comments": []map[string]any{{
					"author": "jira:erin@acme.com", "text": "from jira", "created_at": created.Add(time.Minute),
				}},
			}},
			{"issue": map[string]any{
				"id": child, "title": "imported child", "status": "open", "priority": 2,
				"issue_type": "task", "created_at": created, "updated_at": updatedAt,
				"dependencies": []map[string]any{{
					"issue_id": child, "depends_on_id": parent, "type": "blocks", "created_at": created,
				}},
			}},
		}
	}

	// A dry run answers what would land and writes nothing.
	status, body := e.postImport(t, map[string]any{"actor": "importer", "dry_run": true, "issues": rows(updated)})
	if status != http.StatusOK {
		t.Fatalf("dry run: status = %d, want 200: %v", status, body)
	}
	if body["dry_run"] != true || body["applied"] != float64(2) {
		t.Errorf("dry run: dry_run/applied = %v/%v, want true/2", body["dry_run"], body["applied"])
	}
	if _, err := e.reference.GetIssue(ctx, parent); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("dry run: GetIssue(%s) err = %v, want not found — a dry run writes nothing", parent, err)
	}

	// The real run lands both rows with their own provenance.
	status, body = e.postImport(t, map[string]any{"actor": "importer", "source": "jira.jsonl", "issues": rows(updated)})
	if status != http.StatusOK {
		t.Fatalf("import: status = %d, want 200: %v", status, body)
	}
	if body["dry_run"] != false || body["applied"] != float64(2) {
		t.Errorf("import: dry_run/applied = %v/%v, want false/2", body["dry_run"], body["applied"])
	}
	ids, _ := body["ids"].([]any)
	if len(ids) != 2 || ids[0] != parent || ids[1] != child {
		t.Errorf("import: ids = %v, want [%s %s]", body["ids"], parent, child)
	}
	got, err := e.reference.GetIssue(ctx, parent)
	if err != nil {
		t.Fatalf("GetIssue(%s): %v", parent, err)
	}
	if got.CreatedBy != "jira:dana@acme.com" || !got.CreatedAt.Equal(created) {
		t.Errorf("parent created_by/created_at = %q/%v, want the row's own provenance %q/%v", got.CreatedBy, got.CreatedAt, "jira:dana@acme.com", created)
	}
	labels, err := e.reference.GetLabels(ctx, parent)
	if err != nil || !slices.Contains(labels, "imported") {
		t.Errorf("parent labels = %v (%v), want the imported label", labels, err)
	}
	comments, err := e.reference.GetIssueComments(ctx, parent)
	if err != nil || len(comments) != 1 || comments[0].Author != "jira:erin@acme.com" {
		t.Errorf("parent comments = %+v (%v), want the one comment under its own author", comments, err)
	}
	deps, err := e.reference.GetDependencies(ctx, child)
	if err != nil || len(deps) != 1 || deps[0].ID != parent {
		t.Errorf("child dependencies = %v (%v), want the edge to %s", deps, err, parent)
	}

	// Re-sending converges: the aux rows merge rather than duplicate.
	status, body = e.postImport(t, map[string]any{"actor": "importer", "allow_stale": true, "issues": rows(updated)})
	if status != http.StatusOK {
		t.Fatalf("re-send: status = %d, want 200: %v", status, body)
	}
	comments, err = e.reference.GetIssueComments(ctx, parent)
	if err != nil || len(comments) != 1 {
		t.Errorf("after a re-send, parent comments = %d (%v), want still 1", len(comments), err)
	}

	// An OLDER row is reported stale, not refused.
	status, body = e.postImport(t, map[string]any{"actor": "importer", "issues": rows(created)})
	if status != http.StatusOK {
		t.Fatalf("stale: status = %d, want 200: %v", status, body)
	}
	stale, _ := body["stale_rejected_ids"].([]any)
	if len(stale) != 2 {
		t.Errorf("stale_rejected_ids = %v, want both rows", body["stale_rejected_ids"])
	}
}

// TestServedImportIssuesNamesTheRowTheEngineRefused: a row the role refuses on
// its content (a status this workspace does not know) comes back as a 400
// naming that row, from a real engine, and nothing in the request lands.
func TestServedImportIssuesNamesTheRowTheEngineRefused(t *testing.T) {
	e := newServedEnv(t, "imr")
	ctx := t.Context()
	good := e.prefix + "-good"

	status, body := e.postImport(t, map[string]any{"actor": "importer", "issues": []map[string]any{
		{"issue": map[string]any{"id": good, "title": "fine", "status": "open", "priority": 2, "issue_type": "task"}},
		{"issue": map[string]any{"id": e.prefix + "-bad", "title": "bad", "status": "not-a-status", "priority": 2, "issue_type": "task"}},
	}})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %v", status, body)
	}
	if body["param"] != "issues[1].issue" || body["item_index"] != float64(1) || body["item_kind"] != "import" || body["item_issue_id"] != e.prefix+"-bad" {
		t.Errorf("problem = %v, want it to name issues[1] and its id", body)
	}
	if _, err := e.reference.GetIssue(ctx, good); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("GetIssue(%s) err = %v, want not found — a refused row refuses the whole request", good, err)
	}
}

// TestServedImportIssuesLandsABareRowWithBdImportsDefaults: a row carrying only
// its id and title — the document's minimum — lands on a real engine with the
// defaults `bd import` gives the same line (status open, type task), where
// without them the role would refuse the empty status.
func TestServedImportIssuesLandsABareRowWithBdImportsDefaults(t *testing.T) {
	e := newServedEnv(t, "imd")
	ctx := t.Context()
	bare := e.prefix + "-bare"

	status, body := e.postImport(t, map[string]any{"actor": "importer", "issues": []map[string]any{
		{"issue": map[string]any{"id": bare, "title": "only an id and a title"}},
	}})
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200: %v", status, body)
	}
	got, err := e.reference.GetIssue(ctx, bare)
	if err != nil {
		t.Fatalf("GetIssue(%s): %v", bare, err)
	}
	if got.Status != "open" || got.IssueType != "task" {
		t.Errorf("status/type = %q/%q, want open/task — the defaults bd import applies", got.Status, got.IssueType)
	}
}

// TestServedImportIssuesNamesTheRowAnEngineTimeRefusalHits (bts-xpw.3.9.16):
// every refusal the shared engine used to raise only mid-transaction — and the
// wire therefore answered with a 500 — now comes back as a 400 naming
// issues[i] (param, item_index, item_kind, item_issue_id), from a real engine,
// with nothing in the request written. The refused row is THIRD behind two
// valid ones each time.
//
// The cross-plane id clash is portable: issues and wisps share one id space on
// every backend. So is a comment id a different comment already holds — stored
// on another issue, written by an earlier row of the request, or named twice in
// one row: the comment tables key on id alone on every backend. The
// column-width refusals are the Dolt schema's (a comment id in CHAR(36),
// payload and waiters in TEXT); the PostgreSQL arm stores the same rows, so on
// Tier 3P the row lands instead.
func TestServedImportIssuesNamesTheRowAnEngineTimeRefusalHits(t *testing.T) {
	e := newServedEnv(t, "ime")
	ctx := t.Context()
	wispHeld := e.prefix + "-wisp"
	durableHeld := e.prefix + "-durable"
	heldComment := e.prefix + "-held-comment"
	comment := func(id, text string) map[string]any {
		return map[string]any{"id": id, "author": "a", "text": text, "created_at": "2021-03-04T05:06:07Z"}
	}
	status, body := e.postImport(t, map[string]any{"actor": "importer", "issues": []map[string]any{
		{"issue": map[string]any{"id": wispHeld, "title": "held by the wisp plane", "ephemeral": true}},
		{"issue": map[string]any{"id": durableHeld, "title": "held by the durable plane",
			"comments": []map[string]any{comment(heldComment, "the stored comment")}}},
	}})
	if status != http.StatusOK {
		t.Fatalf("seed: status = %d, want 200: %v", status, body)
	}

	wide := strings.Repeat("v", types.MaxTextBytes+1)
	front := func() []map[string]any {
		return []map[string]any{
			{"issue": map[string]any{"id": e.prefix + "-ok1", "title": "valid"}},
			{"issue": map[string]any{"id": e.prefix + "-ok2", "title": "valid"}},
		}
	}
	for _, test := range []struct {
		name string
		rows []map[string]any
		id   string
		// held: an id the row carries is already held, which the 400's
		// detail says rather than pointing the caller at validation.
		held bool
	}{
		{name: "a durable row on an id the wisp plane holds", id: wispHeld, held: true,
			rows: append(front(), map[string]any{"issue": map[string]any{"id": wispHeld, "title": "durable"}})},
		{name: "a wisp row on an id the durable plane holds", id: durableHeld, held: true,
			rows: append(front(), map[string]any{"issue": map[string]any{"id": durableHeld, "title": "wisp", "ephemeral": true}})},
		{name: "one id routed to both planes in one request", id: e.prefix + "-split", held: true,
			rows: []map[string]any{
				{"issue": map[string]any{"id": e.prefix + "-ok1", "title": "valid"}},
				{"issue": map[string]any{"id": e.prefix + "-split", "title": "durable first"}},
				{"issue": map[string]any{"id": e.prefix + "-split", "title": "then a wisp", "ephemeral": true}},
			}},
		{name: "a comment id a stored comment on another issue holds", id: e.prefix + "-cclash", held: true,
			rows: append(front(), map[string]any{"issue": map[string]any{"id": e.prefix + "-cclash", "title": "c",
				"comments": []map[string]any{comment(heldComment, "a different comment")}}})},
		{name: "one comment id on two rows of the request", id: e.prefix + "-cdup2", held: true,
			rows: []map[string]any{
				{"issue": map[string]any{"id": e.prefix + "-ok1", "title": "valid"}},
				{"issue": map[string]any{"id": e.prefix + "-cdup1", "title": "writes the id first",
					"comments": []map[string]any{comment(e.prefix+"-dup-comment", "the first comment")}}},
				{"issue": map[string]any{"id": e.prefix + "-cdup2", "title": "carries another comment under it",
					"comments": []map[string]any{comment(e.prefix+"-dup-comment", "the second comment")}}},
			}},
		{name: "one comment id twice in one row", id: e.prefix + "-ctwice", held: true,
			rows: append(front(), map[string]any{"issue": map[string]any{"id": e.prefix + "-ctwice", "title": "c",
				"comments": []map[string]any{comment(e.prefix+"-twice-comment", "one"), comment(e.prefix+"-twice-comment", "two")}}})},
		{name: "a comment id wider than the Dolt column", id: e.prefix + "-cid",
			rows: append(front(), map[string]any{"issue": map[string]any{"id": e.prefix + "-cid", "title": "c",
				"comments": []map[string]any{{"id": strings.Repeat("c", 37), "author": "a", "text": "t"}}}})},
		{name: "a payload wider than the Dolt column", id: e.prefix + "-pay",
			rows: append(front(), map[string]any{"issue": map[string]any{"id": e.prefix + "-pay", "title": "p", "payload": wide}})},
		{name: "waiters wider than the Dolt column", id: e.prefix + "-wai",
			rows: append(front(), map[string]any{"issue": map[string]any{"id": e.prefix + "-wai", "title": "w", "waiters": []string{wide}}})},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, dryRun := range []bool{false, true} {
				status, body := e.postImport(t, map[string]any{"actor": "importer", "dry_run": dryRun, "issues": test.rows})
				if status != http.StatusBadRequest {
					t.Fatalf("dry_run=%v: status = %d, want 400: %v", dryRun, status, body)
				}
				if body["param"] != "issues[2].issue" || body["item_index"] != float64(2) || body["item_kind"] != "import" || body["item_issue_id"] != test.id {
					t.Errorf("dry_run=%v: problem = %v, want it to name issues[2] and %s", dryRun, body, test.id)
				}
				detail, _ := body["detail"].(string)
				if strings.Contains(detail, "vvvvvvvv") {
					t.Errorf("the problem quotes the row's value")
				}
				if got := strings.Contains(detail, "already held"); got != test.held {
					t.Errorf("dry_run=%v: detail %q: names an id already held = %v, want %v", dryRun, detail, got, test.held)
				}
				for _, id := range []string{e.prefix + "-ok1", e.prefix + "-ok2", e.prefix + "-split", e.prefix + "-cdup1"} {
					if _, err := e.reference.GetIssue(ctx, id); !errors.Is(err, storage.ErrNotFound) {
						t.Errorf("GetIssue(%s) err = %v, want not found — a refused row refuses the whole request", id, err)
					}
				}
			}
		})
	}
}
