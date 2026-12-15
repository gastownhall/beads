//go:build cgo

package httpclient

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/types"
)

// TestServedBDPCorePrimitivesOverAStore drives Core's primitives on bd
// serve's BDP scope against a real store: an issue created with `create` is
// the store's issue, `show` and `enumerate` read what the store holds, `put`
// and `patch` change it, `export` streams it, and `delete` erases it, each
// checked on the store itself rather than through the surface that wrote it.
func TestServedBDPCorePrimitivesOverAStore(t *testing.T) {
	env := newServedEnv(t, "bdc", func(cfg *httpapi.Config) { cfg.Protocol = httpapi.ServeProtocolBoth })
	ctx := t.Context()
	for _, is := range []*types.Issue{
		{ID: "bdc-a1", Title: "seed task", Status: types.StatusOpen, Priority: 1, IssueType: types.TypeTask, Assignee: "ann"},
		{ID: "bdc-a2", Title: "seed bug", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeBug},
		{ID: "bdc-a3", Title: "seed done", Status: types.StatusClosed, Priority: 3, IssueType: types.TypeTask},
	} {
		if err := env.createIssue(ctx, is, "seeder"); err != nil {
			t.Fatalf("seed %s: %v", is.ID, err)
		}
	}
	scope := env.base.String() + httpapi.BDPMountPath
	send := func(method, path, body, contentType string) (int, http.Header, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, scope+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("BDP-Provenance", `{"principals":[{"id":"mailto:core@example.com","displayName":"core-writer"}]}`)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header, raw
	}
	decode := func(raw []byte) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("not JSON: %s", raw)
		}
		return out
	}

	// create
	status, hdr, raw := send(http.MethodPost, "/-/create",
		`{"type":"issue/feature","requestedId":{"kind":"exact","value":"bdc-n1"},"body":{"title":"made over Core","status":"open","priority":1,"description":"d"},"metadata":{"origin":"core"}}`,
		"application/json")
	if status != http.StatusCreated || decode(raw)["id"] != "bdc-n1" || !strings.HasSuffix(hdr.Get("Location"), "/bdc-n1") {
		t.Fatalf("create = %d %s", status, raw)
	}
	got, err := env.getIssue(ctx, "bdc-n1")
	if err != nil || got.Title != "made over Core" || got.IssueType != types.TypeFeature || got.Description != "d" || got.CreatedBy != "core-writer" {
		t.Fatalf("the store holds %+v (%v)", got, err)
	}
	if !bytes.Contains(got.Metadata, []byte(`"origin"`)) {
		t.Errorf("metadata = %s", got.Metadata)
	}

	// show
	status, _, raw = send(http.MethodGet, "/bdc-a1", "", "")
	rep := decode(raw)
	body, _ := rep["body"].(map[string]any)
	if status != http.StatusOK || rep["type"] != "issue/task" || body["title"] != "seed task" || body["assignee"] != "ann" || rep["storageClass"] != "durable" {
		t.Fatalf("show = %d %s", status, raw)
	}

	// The catalog operation returns the same resource as Core and reports
	// an absent ref separately in the same round trip.
	status, _, raw = send(http.MethodPost, "/sys/packages/stdlib/show/-/call",
		`{"arguments":[{"name":"refs","value":[{"id":"bdc-a1"},{"id":"bdc-absent"}]}]}`, "application/json")
	var reply struct {
		Outcome struct {
			Kind  string
			Value struct {
				Found   []struct{ Resource json.RawMessage }
				Missing []struct{ Ref struct{ ID string } }
			}
		}
	}
	if err := json.Unmarshal(raw, &reply); err != nil || status != http.StatusOK || reply.Outcome.Kind != "success" {
		t.Fatalf("stdlib/show = %d %s", status, raw)
	}
	value := reply.Outcome.Value
	if len(value.Found) != 1 || len(value.Missing) != 1 || value.Missing[0].Ref.ID != "bdc-absent" || !reflect.DeepEqual(decode(value.Found[0].Resource), rep) {
		t.Fatalf("stdlib/show differs from Core: %s", raw)
	}

	// enumerate, filtered, paged through its channel
	where := url.QueryEscape(`[{"kind":"is-type","type":{"type":"issue/task"},"match":"exact"}]`)
	status, _, raw = send(http.MethodGet, "/-/enumerate?limit=1&where="+where, "", "")
	page := decode(raw)
	items, _ := page["items"].([]any)
	cursor, _ := page["cursor"].(string)
	channel, _ := page["channel"].(map[string]any)
	if status != http.StatusOK || len(items) != 1 || cursor == "" || channel == nil {
		t.Fatalf("enumerate = %d %s", status, raw)
	}
	seen := 1
	for cursor != "" {
		status, _, raw = send(http.MethodGet, "/"+channel["id"].(string)+"/-/pull?limit=1&after="+url.QueryEscape(cursor), "", "")
		if status != http.StatusOK {
			t.Fatalf("pull = %d %s", status, raw)
		}
		page = decode(raw)
		items, _ = page["items"].([]any)
		seen += len(items)
		cursor, _ = page["cursor"].(string)
	}
	if seen != 2 {
		t.Errorf("the task enumeration delivered %d issues, want 2", seen)
	}

	// put: the show round-trip, renamed
	body["title"] = "renamed by put"
	put, _ := json.Marshal(rep)
	if status, _, raw = send(http.MethodPut, "/bdc-a1", string(put), "application/json"); status != http.StatusOK {
		t.Fatalf("put = %d %s", status, raw)
	}
	if got, _ := env.getIssue(ctx, "bdc-a1"); got.Title != "renamed by put" || got.Assignee != "ann" {
		t.Errorf("after put the store holds %+v", got)
	}

	// A raw status change must not trigger the store's automatic close.
	status, _, raw = send(http.MethodPatch, "/bdc-a2", `[{"op":"replace","path":"/body/status","value":"closed"}]`, "application/json-patch+json")
	if status != http.StatusBadRequest || !strings.Contains(string(raw), "validation-failed") || !strings.Contains(string(raw), "closeIssue") {
		t.Fatalf("patch closed without closedAt = %d %s", status, raw)
	}
	if got, err := env.getIssue(ctx, "bdc-a2"); err != nil || got.Status != types.StatusOpen || got.ClosedAt != nil {
		t.Fatalf("after refused patch: %+v, %v", got, err)
	}

	// patch, under a guard that holds and then one that does not
	guard := url.QueryEscape(`[{"kind":"compare","field":["body","priority"],"op":"eq","value":2}]`)
	status, _, raw = send(http.MethodPatch, "/bdc-a2?precondition="+guard,
		`[{"op":"replace","path":"/body/priority","value":0},{"op":"add","path":"/body/notes","value":"patched"}]`, "application/json-patch+json")
	if status != http.StatusOK {
		t.Fatalf("patch = %d %s", status, raw)
	}
	if got, _ := env.getIssue(ctx, "bdc-a2"); got.Priority != 0 || got.Notes != "patched" {
		t.Errorf("after patch the store holds %+v", got)
	}
	status, _, raw = send(http.MethodPatch, "/bdc-a2?precondition="+guard, `[{"op":"replace","path":"/body/priority","value":4}]`, "application/json-patch+json")
	if status != http.StatusPreconditionFailed {
		t.Errorf("patch under a failed guard = %d %s", status, raw)
	}

	// export
	status, _, raw = send(http.MethodGet, "/-/export", "", "")
	var kinds []string
	count := 0
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := decode(sc.Bytes())
		if k, ok := line["kind"].(string); ok {
			kinds = append(kinds, k)
		} else {
			count++
		}
	}
	if status != http.StatusOK || strings.Join(kinds, ",") != "export-begin,export-end" || count != 4 {
		t.Errorf("export = %d, frame %v, %d issues: %s", status, kinds, count, raw)
	}

	// delete, and again: the scope is reusable, so the second is a success
	for i := 0; i < 2; i++ {
		if status, _, raw = send(http.MethodDelete, "/bdc-a3", "", ""); status != http.StatusOK {
			t.Fatalf("delete %d = %d %s", i, status, raw)
		}
	}
	if got, err := env.getIssue(ctx, "bdc-a3"); err == nil && got != nil {
		t.Errorf("after delete the store still holds %+v", got)
	}
	if status, _, _ = send(http.MethodGet, "/bdc-a3", "", ""); status != http.StatusNotFound {
		t.Errorf("show after delete = %d", status)
	}
}
