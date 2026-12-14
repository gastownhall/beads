package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// bdpMemStore is an in-memory issue store behind the roles Core's
// primitives call: Reader, BatchGetter, Lifecycle, Deleter and Importer. It
// keeps bd's keyset order (created_at DESC, id ASC), mints a RowVersion on
// every write and honors ExpectedVersion, and records each request.
type bdpMemStore struct {
	mu      sync.Mutex
	issues  map[string]*types.Issue
	version int64
	next    int

	lists   []issueops.ListRequest
	creates []issueops.CreateRequest
	updates []issueops.UpdateRequest
	deletes []issueops.DeleteRequest
	imports []issueops.ImportBatchRequest

	// updateErr and deleteErr, when set, answer the next write.
	updateErr error
	deleteErr error
	// stale lists the ids an import reports stale-rejected.
	stale []string
}

func newBDPMemStore(issues ...*types.Issue) *bdpMemStore {
	m := &bdpMemStore{issues: map[string]*types.Issue{}}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, is := range issues {
		c := *is
		if c.CreatedAt.IsZero() {
			c.CreatedAt = base.Add(time.Duration(i) * time.Hour)
		}
		if c.Status == "" {
			c.Status = types.StatusOpen
		}
		m.version++
		c.RowVersion = m.version
		m.issues[c.ID] = &c
	}
	return m
}

func (m *bdpMemStore) get(id string) *types.Issue {
	m.mu.Lock()
	defer m.mu.Unlock()
	if is := m.issues[id]; is != nil {
		c := *is
		return &c
	}
	return nil
}

func (m *bdpMemStore) Ready(context.Context, issueops.ReadyRequest) (issueops.IssuePage, error) {
	return issueops.IssuePage{Items: []*types.IssueWithCounts{}}, nil
}

func (m *bdpMemStore) Get(_ context.Context, req issueops.GetRequest) (*issueops.IssueDetails, error) {
	is := m.get(req.ID)
	if is == nil {
		return nil, issueops.ErrNotFound
	}
	details := &issueops.IssueDetails{Issue: *is, Labels: is.Labels}
	if req.IncludeComments {
		details.Comments = is.Comments
	}
	return details, nil
}

func (m *bdpMemStore) List(_ context.Context, req issueops.ListRequest) (issueops.IssuePage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lists = append(m.lists, req)
	var all []*types.Issue
	for _, is := range m.issues {
		all = append(all, is)
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].CreatedAt.After(all[j].CreatedAt)
		}
		return all[i].ID < all[j].ID
	})
	var out []*types.IssueWithCounts
	for _, is := range all {
		if req.AfterCreatedAt != nil {
			after := is.CreatedAt.Before(*req.AfterCreatedAt) || (is.CreatedAt.Equal(*req.AfterCreatedAt) && is.ID > req.AfterID)
			if !after {
				continue
			}
		}
		if req.Assignee != "" && is.Assignee != req.Assignee {
			continue
		}
		if req.IssueType != "" && string(is.IssueType) != req.IssueType {
			continue
		}
		if req.Priority != nil && is.Priority != *req.Priority {
			continue
		}
		if req.IDFilter != "" && is.ID != req.IDFilter {
			continue
		}
		c := *is
		out = append(out, &types.IssueWithCounts{Issue: &c})
	}
	page := issueops.IssuePage{Items: out}
	if req.Limit != nil && *req.Limit > 0 && len(out) > *req.Limit {
		page.Items, page.HasMore = out[:*req.Limit], true
	}
	if page.Items == nil {
		page.Items = []*types.IssueWithCounts{}
	}
	return page, nil
}

func (m *bdpMemStore) GetMany(_ context.Context, req issueops.GetManyRequest) (issueops.GetManyResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var res issueops.GetManyResult
	for _, id := range req.IDs {
		if is := m.issues[id]; is != nil {
			c := *is
			res.Issues = append(res.Issues, &c)
		}
	}
	return res, nil
}

func (m *bdpMemStore) Create(_ context.Context, req issueops.CreateRequest) (issueops.CreateResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.creates = append(m.creates, req)
	c := *req.Issue
	if c.ID == "" {
		m.next++
		c.ID = fmt.Sprintf("bd-new%d", m.next)
	}
	if m.issues[c.ID] != nil {
		return issueops.CreateResult{}, fmt.Errorf("create %s: %w", c.ID, issueops.ErrAlreadyExists)
	}
	c.CreatedAt = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	c.CreatedBy = req.Actor
	m.version++
	c.RowVersion = m.version
	m.issues[c.ID] = &c
	out := c
	return issueops.CreateResult{Issue: &out}, nil
}

func (m *bdpMemStore) Update(_ context.Context, req issueops.UpdateRequest) (issueops.UpdateResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updates = append(m.updates, req)
	if err := m.updateErr; err != nil {
		m.updateErr = nil
		return issueops.UpdateResult{}, err
	}
	is := m.issues[req.IssueID]
	if is == nil {
		return issueops.UpdateResult{}, issueops.ErrNotFound
	}
	if req.ExpectedVersion != nil && *req.ExpectedVersion != is.RowVersion {
		return issueops.UpdateResult{}, issueops.ErrVersionMismatch
	}
	p := req.Patch
	set := func(f issueops.Field[string], dst *string) {
		if f.Set {
			*dst = f.Value
		}
	}
	set(p.Title, &is.Title)
	set(p.Description, &is.Description)
	set(p.Notes, &is.Notes)
	set(p.Assignee, &is.Assignee)
	set(p.Design, &is.Design)
	if p.Status.Set {
		is.Status = p.Status.Value
	}
	if p.Priority.Set {
		is.Priority = p.Priority.Value
	}
	if p.IssueType.Set {
		is.IssueType = p.IssueType.Value
	}
	if p.Metadata.Replace.Set {
		is.Metadata = p.Metadata.Replace.Value
	}
	m.version++
	is.RowVersion = m.version
	out := *is
	return issueops.UpdateResult{Issue: &out, Changed: true}, nil
}

func (m *bdpMemStore) Close(context.Context, issueops.CloseRequest) (issueops.CloseResult, error) {
	return issueops.CloseResult{}, fmt.Errorf("close: not served by Core's primitives")
}

func (m *bdpMemStore) Reopen(context.Context, issueops.ReopenRequest) (issueops.ReopenResult, error) {
	return issueops.ReopenResult{}, fmt.Errorf("reopen: not served by Core's primitives")
}

func (m *bdpMemStore) Delete(_ context.Context, req issueops.DeleteRequest) (issueops.DeleteResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletes = append(m.deletes, req)
	if err := m.deleteErr; err != nil {
		m.deleteErr = nil
		return issueops.DeleteResult{}, err
	}
	for _, id := range req.IDs {
		is := m.issues[id]
		if is == nil {
			return issueops.DeleteResult{}, fmt.Errorf("delete %s: %w", id, issueops.ErrNotFound)
		}
		if req.ExpectedVersion != nil && *req.ExpectedVersion != is.RowVersion {
			return issueops.DeleteResult{}, issueops.ErrVersionMismatch
		}
	}
	if !req.DryRun {
		for _, id := range req.IDs {
			delete(m.issues, id)
		}
	}
	return issueops.DeleteResult{DryRun: req.DryRun, Deleted: len(req.IDs)}, nil
}

func (m *bdpMemStore) ImportBatch(_ context.Context, req issueops.ImportBatchRequest) (issueops.ImportBatchResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.imports = append(m.imports, req)
	var res issueops.ImportBatchResult
	for _, is := range req.Issues {
		if contains(m.stale, is.ID) {
			res.StaleRejectedIDs = append(res.StaleRejectedIDs, is.ID)
			continue
		}
		c := *is
		m.version++
		c.RowVersion = m.version
		m.issues[c.ID] = &c
		res.Created++
	}
	return res, nil
}

// bdpCoreServer serves the BDP scope over a memory store.
func bdpCoreServer(t *testing.T, m *bdpMemStore) *testServer {
	t.Helper()
	return newTestServer(t, rolesConfig(Config{
		Protocol:    ServeProtocolBDP,
		Reader:      m,
		BatchGetter: m,
		Lifecycle:   m,
		Deleter:     m,
		Importer:    m,
	}))
}

// bdpSend sends one request with a body and headers, and returns the
// status, headers and raw body.
func (ts *testServer) bdpSend(t *testing.T, method, path, body string, header map[string]string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, ts.base+BDPMountPath+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, raw
}

func bdpJSON(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("not a JSON object: %s", raw)
	}
	return out
}

// bdpExpect checks a Problem's status and code.
func bdpExpect(t *testing.T, what string, status int, raw []byte, wantStatus int, wantCode string) {
	t.Helper()
	body := map[string]any{}
	_ = json.Unmarshal(raw, &body)
	if status != wantStatus || body["code"] != wantCode {
		t.Errorf("%s = %d %s, want %d %s", what, status, raw, wantStatus, wantCode)
	}
}

func bdpSampleIssues() []*types.Issue {
	closed := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	return []*types.Issue{
		{ID: "bd-1", Title: "one", IssueType: types.TypeTask, Priority: 1, Assignee: "ann"},
		{ID: "bd-2", Title: "two", IssueType: types.TypeBug, Priority: 2},
		{ID: "bd-3", Title: "three", IssueType: types.TypeTask, Priority: 1, Status: types.StatusClosed, ClosedAt: &closed},
		{ID: "bd-4", Title: "four", IssueType: types.TypeGate, Priority: 3, AwaitID: "gh:1", Ephemeral: true},
		{ID: "bd-5", Title: "five", IssueType: types.TypeTask, Priority: 0, Pinned: true},
	}
}

// TestBDPShowReadsAnIssue: show answers an issue's representation: its bd id,
// its kebab type path, its body in issue.lumen's members (a subtype's own
// among them), its plane as storageClass; an absent id is 404.
func TestBDPShowReadsAnIssue(t *testing.T) {
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	status, _, raw := ts.bdpSend(t, http.MethodGet, "/bd-4", "", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /bd-4 = %d %s", status, raw)
	}
	rep := bdpJSON(t, raw)
	body, _ := rep["body"].(map[string]any)
	if id, _ := rep["id"].(map[string]any); id["id"] != "bd-4" || rep["type"] != "issue/gate" || rep["storageClass"] != "ephemeral" {
		t.Errorf("envelope = %s", raw)
	}
	if body["title"] != "four" || body["status"] != "open" || body["priority"] != float64(3) || body["awaitId"] != "gh:1" {
		t.Errorf("body = %v", body)
	}
	if rep["createdAt"] != "2026-01-01T03:00:00Z" {
		t.Errorf("createdAt = %v", rep["createdAt"])
	}
	// A task does not carry a gate's members.
	_, _, raw = ts.bdpSend(t, http.MethodGet, "/bd-1", "", nil)
	if b, _ := bdpJSON(t, raw)["body"].(map[string]any); b["awaitId"] != nil || b["assignee"] != "ann" {
		t.Errorf("bd-1 body = %v", b)
	}
	status, _, raw = ts.bdpSend(t, http.MethodGet, "/bd-9", "", nil)
	bdpExpect(t, "GET /bd-9", status, raw, http.StatusNotFound, "resource-not-found")
	status, _, raw = ts.bdpSend(t, http.MethodGet, "/bd-1?select=%5B%5D", "", nil)
	bdpExpect(t, "GET /bd-1?select", status, raw, http.StatusBadRequest, "invalid-parameter")
}

func bdpPageIDs(t *testing.T, raw []byte) (ids []string, cursor, channel string) {
	t.Helper()
	page := bdpJSON(t, raw)
	items, _ := page["items"].([]any)
	for _, it := range items {
		rep, _ := it.(map[string]any)
		id, _ := rep["id"].(map[string]any)
		ids = append(ids, id["id"].(string))
	}
	cursor, _ = page["cursor"].(string)
	if ch, ok := page["channel"].(map[string]any); ok {
		channel, _ = ch["id"].(string)
	}
	return ids, cursor, channel
}

// TestBDPEnumeratePagesThroughItsChannel: enumerate answers the first page,
// newest first, and when more remain a channel and a cursor; the channel's
// pulls continue from each cursor and the last carries none. Every issue is
// a resource, whatever its status, type or plane.
func TestBDPEnumeratePagesThroughItsChannel(t *testing.T) {
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	status, hdr, raw := ts.bdpSend(t, http.MethodGet, "/-/enumerate?limit=2", "", nil)
	if status != http.StatusOK || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("enumerate = %d %v %s", status, hdr.Get("Cache-Control"), raw)
	}
	ids, cursor, channel := bdpPageIDs(t, raw)
	if strings.Join(ids, ",") != "bd-5,bd-4" || cursor == "" || !strings.HasPrefix(channel, "sys/enumerations/") {
		t.Fatalf("first page = %v %q %q", ids, cursor, channel)
	}
	var all []string
	all = append(all, ids...)
	for cursor != "" {
		status, _, raw = ts.bdpSend(t, http.MethodGet, "/"+channel+"/-/pull?limit=2&after="+url.QueryEscape(cursor), "", nil)
		if status != http.StatusOK {
			t.Fatalf("pull = %d %s", status, raw)
		}
		var ch string
		ids, cursor, ch = bdpPageIDs(t, raw)
		if ch != "" {
			t.Errorf("a pull names a channel: %s", raw)
		}
		all = append(all, ids...)
	}
	if strings.Join(all, ",") != "bd-5,bd-4,bd-3,bd-2,bd-1" {
		t.Errorf("walked %v", all)
	}
	// A pull with no after starts at the channel's first member.
	_, _, raw = ts.bdpSend(t, http.MethodGet, "/"+channel+"/-/pull?limit=1", "", nil)
	if ids, _, _ := bdpPageIDs(t, raw); strings.Join(ids, ",") != "bd-5" {
		t.Errorf("pull from the start = %v", ids)
	}
	// Everything fits: no channel, no cursor.
	_, _, raw = ts.bdpSend(t, http.MethodGet, "/-/enumerate", "", nil)
	if ids, cursor, channel := bdpPageIDs(t, raw); len(ids) != 5 || cursor != "" || channel != "" {
		t.Errorf("whole enumerate = %v %q %q", ids, cursor, channel)
	}
	// limit 0: no items, a channel, no cursor.
	_, _, raw = ts.bdpSend(t, http.MethodGet, "/-/enumerate?limit=0", "", nil)
	if ids, cursor, channel := bdpPageIDs(t, raw); len(ids) != 0 || cursor != "" || channel == "" {
		t.Errorf("limit 0 = %v %q %q", ids, cursor, channel)
	}
	for _, q := range []string{"limit=-1", "select=%5B%5D", "sort=%5B%5D", "where=nope", "where=%5B%7B%22kind%22%3A%22has%22%2C%22field%22%3A%5B%22title%22%5D%7D%5D", "frob=1"} {
		status, _, raw = ts.bdpSend(t, http.MethodGet, "/-/enumerate?"+q, "", nil)
		bdpExpect(t, "enumerate?"+q, status, raw, http.StatusBadRequest, "invalid-parameter")
	}
	status, _, raw = ts.bdpSend(t, http.MethodGet, "/"+channel+"/-/pull?after=garbage", "", nil)
	bdpExpect(t, "pull after garbage", status, raw, http.StatusBadRequest, "invalid-parameter")
	status, _, raw = ts.bdpSend(t, http.MethodGet, "/sys/enumerations/%25%25/-/pull", "", nil)
	bdpExpect(t, "pull of no channel", status, raw, http.StatusNotFound, "resource-not-found")
}

// TestBDPEnumerateFilters: where is evaluated over the representation, and
// the conditions the query layer can take are pushed down to it; a
// filtered enumerate's channel keeps the selection.
func TestBDPEnumerateFilters(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	enumerate := func(where string, limit int) ([]string, string, string) {
		t.Helper()
		status, _, raw := ts.bdpSend(t, http.MethodGet, fmt.Sprintf("/-/enumerate?limit=%d&where=%s", limit, url.QueryEscape(where)), "", nil)
		if status != http.StatusOK {
			t.Fatalf("where %s = %d %s", where, status, raw)
		}
		return bdpPageIDs(t, raw)
	}
	for where, want := range map[string]string{
		`[{"kind":"compare","field":["body","priority"],"op":"eq","value":1}]`:                                                       "bd-3,bd-1",
		`[{"kind":"compare","field":["body","status"],"op":"ne","value":"closed"}]`:                                                  "bd-5,bd-4,bd-2,bd-1",
		`[{"kind":"is-type","type":{"type":"issue/issue"},"match":"is-a"}]`:                                                          "bd-5,bd-4,bd-3,bd-2,bd-1",
		`[{"kind":"is-type","type":{"type":"issue/issue"},"match":"exact"}]`:                                                         "",
		`[{"kind":"is-type","type":{"type":"issue/task"},"match":"exact"}]`:                                                          "bd-5,bd-3,bd-1",
		`[{"kind":"has","field":["body","assignee"]}]`:                                                                               "bd-1",
		`[{"kind":"missing","field":["body","assignee"]},{"kind":"compare","field":["storageClass"],"op":"eq","value":"ephemeral"}]`: "bd-4",
		`[{"kind":"matches","field":["body","title"],"pattern":"t*","using":"glob"}]`:                                                "bd-3,bd-2",
		`[{"kind":"not","condition":{"kind":"compare","field":["body","pinned"],"op":"eq","value":true}}]`:                           "bd-4,bd-3,bd-2,bd-1",
	} {
		ids, _, _ := enumerate(where, 100)
		if strings.Join(ids, ",") != want {
			t.Errorf("where %s = %v, want %s", where, ids, want)
		}
	}
	// Pushed down where the query layer takes it; never the status.
	m.mu.Lock()
	m.lists = nil
	m.mu.Unlock()
	enumerate(`[{"kind":"compare","field":["body","assignee"],"op":"eq","value":"ann"},{"kind":"compare","field":["body","status"],"op":"eq","value":"open"}]`, 10)
	m.mu.Lock()
	req := m.lists[0]
	m.mu.Unlock()
	if req.Assignee != "ann" || req.Status != "" || !req.AllFlag || !req.IncludeAllTypes || req.Limit == nil || *req.Limit != 0 {
		t.Errorf("pushdown = assignee %q status %q all %v types %v limit %v", req.Assignee, req.Status, req.AllFlag, req.IncludeAllTypes, req.Limit)
	}
	// A fully pushed-down filter reads one row past the page, no more.
	m.mu.Lock()
	m.lists = nil
	m.mu.Unlock()
	enumerate(`[{"kind":"compare","field":["body","priority"],"op":"eq","value":1}]`, 1)
	m.mu.Lock()
	req = m.lists[0]
	m.mu.Unlock()
	if req.Priority == nil || *req.Priority != 1 || req.Limit == nil || *req.Limit != 2 {
		t.Errorf("full pushdown = priority %v limit %v", req.Priority, req.Limit)
	}
	// The channel keeps its selection.
	ids, cursor, channel := enumerate(`[{"kind":"compare","field":["body","priority"],"op":"eq","value":1}]`, 1)
	if strings.Join(ids, ",") != "bd-3" || cursor == "" {
		t.Fatalf("filtered first page = %v %q", ids, cursor)
	}
	_, _, raw := ts.bdpSend(t, http.MethodGet, "/"+channel+"/-/pull?after="+url.QueryEscape(cursor), "", nil)
	if ids, cursor, _ := bdpPageIDs(t, raw); strings.Join(ids, ",") != "bd-1" || cursor != "" {
		t.Errorf("filtered pull = %v %q", ids, cursor)
	}
}

// TestBDPCreate: create writes a new issue through the lifecycle and answers
// 201 with its ref and Location; its input is closed.
func TestBDPCreate(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	prov := map[string]string{"BDP-Provenance": `{"principals":[{"id":"mailto:ann@example.com","displayName":"ann"}]}`}
	status, hdr, raw := ts.bdpSend(t, http.MethodPost, "/-/create",
		`{"type":"issue/bug","body":{"title":"new","status":"open","priority":1,"description":"d"},"metadata":{"k":"v"}}`, prov)
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, raw)
	}
	id := bdpJSON(t, raw)["id"].(string)
	if !strings.HasSuffix(hdr.Get("Location"), BDPMountPath+"/"+id) {
		t.Errorf("Location = %q", hdr.Get("Location"))
	}
	is := m.get(id)
	if is == nil || is.Title != "new" || is.IssueType != types.TypeBug || is.Priority != 1 || is.Description != "d" || string(is.Metadata) != `{"k":"v"}` {
		t.Fatalf("created %+v", is)
	}
	if m.creates[0].Actor != "ann" {
		t.Errorf("actor = %q, want the attested principal", m.creates[0].Actor)
	}
	// A proposed exact id is the id; a taken one is identity-taken.
	status, _, raw = ts.bdpSend(t, http.MethodPost, "/-/create", `{"type":"issue/task","requestedId":{"kind":"exact","value":"bd-77"},"body":{"title":"x","status":"open","priority":2}}`, nil)
	if status != http.StatusCreated || bdpJSON(t, raw)["id"] != "bd-77" || m.get("bd-77") == nil {
		t.Errorf("exact id = %d %s", status, raw)
	}
	if m.creates[1].Actor != bdpDefaultActor {
		t.Errorf("actor without provenance = %q", m.creates[1].Actor)
	}
	status, _, raw = ts.bdpSend(t, http.MethodPost, "/-/create", `{"type":"issue/task","requestedId":{"kind":"exact","value":"bd-1"},"body":{"title":"x","status":"open","priority":2}}`, nil)
	bdpExpect(t, "create at a taken id", status, raw, http.StatusConflict, "identity-taken")

	for name, body := range map[string]string{
		"undeclared member":     `{"type":"issue/task","body":{"title":"x","status":"open","priority":2,"color":"red"}}`,
		"another type's member": `{"type":"issue/task","body":{"title":"x","status":"open","priority":2,"awaitId":"a"}}`,
		"computed member":       `{"type":"issue/task","body":{"title":"x","status":"open","priority":2,"isBlocked":false}}`,
		"read-only member":      `{"type":"issue/task","body":{"title":"x","status":"open","priority":2,"updatedAt":"2026-01-01T00:00:00Z"}}`,
		"service-set member":    `{"type":"issue/task","id":{"id":"bd-8"},"body":{"title":"x","status":"open","priority":2}}`,
		"undeclared envelope":   `{"type":"issue/task","frob":1,"body":{"title":"x","status":"open","priority":2}}`,
		"a dependency":          `{"type":"issue/parent-child","body":{"title":"x","status":"open","priority":2}}`,
		"another package":       `{"type":"memo/note","body":{"title":"x","status":"open","priority":2}}`,
		"not kebab":             `{"type":"issue/Task","body":{"title":"x","status":"open","priority":2}}`,
		"prefix id":             `{"type":"issue/task","requestedId":{"kind":"prefix","value":"bd-"},"body":{"title":"x","status":"open","priority":2}}`,
		"authority":             `{"type":"issue/task","authority":"https://example.com/a","body":{"title":"x","status":"open","priority":2}}`,
	} {
		status, _, raw := ts.bdpSend(t, http.MethodPost, "/-/create", body, nil)
		bdpExpect(t, "create with "+name, status, raw, http.StatusBadRequest, "invalid-parameter")
	}
	status, _, raw = ts.bdpSend(t, http.MethodPost, "/-/create", `{"type":"issue/task","body":{"title":"x","status":"open","priority":"high"}}`, nil)
	bdpExpect(t, "create with a mistyped member", status, raw, http.StatusBadRequest, "validation-failed")
	status, _, raw = ts.bdpSend(t, http.MethodPost, "/-/create", `{"type":"issue/task","body":{"title":"x"}}`, map[string]string{"BDP-Provenance": `{"inception":"create"}`})
	bdpExpect(t, "create with a service-only provenance member", status, raw, http.StatusBadRequest, "invalid-parameter")
}

func TestBDPClosedRequiresClosedAt(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	const body = `{"type":"issue/task","body":{"title":"x","status":"closed","priority":1}}`
	status, _, raw := ts.bdpSend(t, http.MethodPost, "/-/create", body, nil)
	bdpExpect(t, "create closed", status, raw, http.StatusBadRequest, "validation-failed")
	for _, path := range []string{"/bd-1", "/bd-3", "/bd-99"} {
		status, _, raw = ts.bdpSend(t, http.MethodPut, path, body, nil)
		bdpExpect(t, "put closed "+path, status, raw, http.StatusBadRequest, "validation-failed")
	}
	jp := map[string]string{"Content-Type": "application/json-patch+json"}
	status, _, raw = ts.bdpSend(t, http.MethodPatch, "/bd-3", `[{"op":"remove","path":"/body/closedAt"}]`, jp)
	bdpExpect(t, "remove closedAt", status, raw, http.StatusBadRequest, "validation-failed")
	if len(m.creates)+len(m.updates) != 0 {
		t.Fatal("invalid writes reached the store")
	}
}

// TestBDPPut: put replaces an issue's settable state through one guarded
// update, ignores the read-only members a show round-trip carries, writes
// nothing when nothing changes, creates at an absent id, and honors
// If-None-Match: * and ?precondition=.
func TestBDPPut(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	_, _, raw := ts.bdpSend(t, http.MethodGet, "/bd-1", "", nil)
	rep := bdpJSON(t, raw)
	rep["body"].(map[string]any)["title"] = "renamed"
	rep["body"].(map[string]any)["updatedAt"] = "2030-01-01T00:00:00Z" // read-only: ignored
	put, _ := json.Marshal(rep)
	version := m.get("bd-1").RowVersion
	status, _, raw := ts.bdpSend(t, http.MethodPut, "/bd-1", string(put), nil)
	if status != http.StatusOK || bdpJSON(t, raw)["id"] != "bd-1" || m.get("bd-1").Title != "renamed" {
		t.Fatalf("put = %d %s", status, raw)
	}
	u := m.updates[0]
	if u.ExpectedVersion == nil || *u.ExpectedVersion != version || !u.Patch.Title.Set || u.Patch.Status.Set || u.Patch.Priority.Set {
		t.Errorf("update = %+v", u)
	}
	// The same state again changes nothing, and writes nothing.
	status, _, _ = ts.bdpSend(t, http.MethodPut, "/bd-1", string(put), nil)
	if status != http.StatusOK || len(m.updates) != 1 {
		t.Errorf("no-op put = %d, %d updates", status, len(m.updates))
	}
	// An absent member is cleared; a changed type is retyped.
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-1", `{"type":"issue/bug","body":{"title":"renamed","status":"open","priority":1}}`, nil)
	if is := m.get("bd-1"); status != http.StatusOK || is.Assignee != "" || is.IssueType != types.TypeBug {
		t.Errorf("put clearing assignee = %d %s, %+v", status, raw, is)
	}
	// An absent id is created.
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-50", `{"type":"issue/task","body":{"title":"fresh","status":"open","priority":2}}`, map[string]string{"If-None-Match": "*"})
	if status != http.StatusOK || m.get("bd-50") == nil {
		t.Errorf("put at an absent id = %d %s", status, raw)
	}
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-50", `{"type":"issue/task","body":{"title":"fresh","status":"open","priority":2}}`, map[string]string{"If-None-Match": "*"})
	bdpExpect(t, "put If-None-Match on a taken id", status, raw, http.StatusConflict, "identity-taken")
	// The state guard.
	guard := url.QueryEscape(`[{"kind":"compare","field":["body","status"],"op":"eq","value":"closed"}]`)
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-2?precondition="+guard, `{"type":"issue/bug","body":{"title":"x","status":"open","priority":2}}`, nil)
	bdpExpect(t, "put under a failing precondition", status, raw, http.StatusPreconditionFailed, "precondition-failed")
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-3?precondition="+guard, `{"type":"issue/task","body":{"title":"x","status":"closed","closedAt":"2026-02-01T00:00:00Z","priority":1}}`, nil)
	if status != http.StatusOK || m.get("bd-3").Title != "x" {
		t.Errorf("put under a holding precondition = %d %s", status, raw)
	}
	// Declined guards and members bd's update cannot change.
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-2", `{"type":"issue/bug","body":{"title":"two","status":"open","priority":2}}`, map[string]string{"If-Match": `"r1"`})
	bdpExpect(t, "put If-Match", status, raw, http.StatusBadRequest, "invalid-parameter")
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-2?revive=true", `{"type":"issue/bug","body":{"title":"two","status":"open","priority":2}}`, nil)
	bdpExpect(t, "put revive", status, raw, http.StatusBadRequest, "invalid-parameter")
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-2", `{"type":"issue/bug","body":{"title":"two","status":"open","priority":2,"pinned":true}}`, nil)
	bdpExpect(t, "put changing pinned", status, raw, http.StatusBadRequest, "invalid-parameter")
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-2", `{"type":"issue/bug","requestedId":{"kind":"exact","value":"bd-2"},"body":{"title":"two","status":"open","priority":2}}`, nil)
	bdpExpect(t, "put with requestedId", status, raw, http.StatusBadRequest, "invalid-parameter")
	// A state refusal is the write's own 409, at its failure code.
	m.mu.Lock()
	m.updateErr = issueops.ErrCloseOpenChildren
	m.mu.Unlock()
	status, _, raw = ts.bdpSend(t, http.MethodPut, "/bd-2", `{"type":"issue/bug","body":{"title":"two","status":"closed","closedAt":"2026-02-01T00:00:00Z","priority":2}}`, nil)
	bdpExpect(t, "put refused for the issue's state", status, raw, http.StatusConflict, "not-closable")
	if v0, _ := bdpJSON(t, raw)["v0"].(map[string]any); v0["code"] != "not_closable" {
		t.Errorf("state refusal carries v0 %v", v0)
	}
}

// TestBDPPutRetriesALostRace: when another writer changes the issue between
// the read and the guarded write, put evaluates again against the new state.
func TestBDPPutRetriesALostRace(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	m.mu.Lock()
	m.updateErr = issueops.ErrVersionMismatch
	m.mu.Unlock()
	status, _, raw := ts.bdpSend(t, http.MethodPut, "/bd-2", `{"type":"issue/bug","body":{"title":"won","status":"open","priority":2}}`, nil)
	if status != http.StatusOK || m.get("bd-2").Title != "won" || len(m.updates) != 2 {
		t.Errorf("put after a lost race = %d %s, %d updates", status, raw, len(m.updates))
	}
}

// TestBDPPatch: patch applies a JSON Patch to the representation and writes
// the result; a failed test is precondition-failed, and a change to a member
// that is not settable is refused.
func TestBDPPatch(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	jp := map[string]string{"Content-Type": "application/json-patch+json"}
	status, _, raw := ts.bdpSend(t, http.MethodPatch, "/bd-1",
		`[{"op":"test","path":"/body/title","value":"one"},{"op":"replace","path":"/body/title","value":"patched"},{"op":"remove","path":"/body/assignee"},{"op":"add","path":"/metadata","value":{"a":1}}]`, jp)
	is := m.get("bd-1")
	if status != http.StatusOK || is.Title != "patched" || is.Assignee != "" || string(is.Metadata) != `{"a":1}` {
		t.Fatalf("patch = %d %s, %+v", status, raw, is)
	}
	status, _, raw = ts.bdpSend(t, http.MethodPatch, "/bd-1", `[{"op":"test","path":"/body/title","value":"one"}]`, jp)
	bdpExpect(t, "patch with a failing test", status, raw, http.StatusPreconditionFailed, "precondition-failed")
	status, _, raw = ts.bdpSend(t, http.MethodPatch, "/bd-1", `[{"op":"replace","path":"/body/title","value":"x"}]`, nil)
	bdpExpect(t, "patch without its media type", status, raw, http.StatusUnsupportedMediaType, "unsupported-media-type")
	status, _, raw = ts.bdpSend(t, http.MethodPatch, "/bd-9", `[{"op":"replace","path":"/body/title","value":"x"}]`, jp)
	bdpExpect(t, "patch of an absent id", status, raw, http.StatusNotFound, "resource-not-found")
	status, _, raw = ts.bdpSend(t, http.MethodPatch, "/bd-1", `{"op":"replace"}`, jp)
	bdpExpect(t, "patch that is not a JSON Patch", status, raw, http.StatusBadRequest, "malformed-request")
	for name, patch := range map[string]string{
		"the id":               `[{"op":"replace","path":"/id","value":{"id":"bd-9"}}]`,
		"createdAt":            `[{"op":"remove","path":"/createdAt"}]`,
		"the plane":            `[{"op":"replace","path":"/storageClass","value":"ephemeral"}]`,
		"a read-only member":   `[{"op":"add","path":"/body/createdBy","value":"mallory"}]`,
		"a computed member":    `[{"op":"add","path":"/body/isBlocked","value":true}]`,
		"an undeclared member": `[{"op":"add","path":"/body/color","value":"red"}]`,
		"a missing target":     `[{"op":"remove","path":"/body/nope"}]`,
		"an envelope member":   `[{"op":"add","path":"/frob","value":1}]`,
		"the whole body":       `[{"op":"replace","path":"/body","value":{"title":"x","status":"open","priority":1,"isBlocked":true}}]`,
	} {
		status, _, raw := ts.bdpSend(t, http.MethodPatch, "/bd-1", patch, jp)
		bdpExpect(t, "patch of "+name, status, raw, http.StatusBadRequest, "invalid-parameter")
	}
	// Retyping by /type is a patch like any other.
	status, _, raw = ts.bdpSend(t, http.MethodPatch, "/bd-1", `[{"op":"replace","path":"/type","value":"issue/feature"}]`, jp)
	if status != http.StatusOK || m.get("bd-1").IssueType != types.TypeFeature {
		t.Errorf("patch /type = %d %s", status, raw)
	}
}

// TestBDPDelete: delete erases an issue through the deleter; an absent id is
// the idempotent success (the scope is reusable); the state guard is read
// against the issue and the delete lands only on the row it was read from.
func TestBDPDelete(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	status, _, raw := ts.bdpSend(t, http.MethodDelete, "/bd-2", "", nil)
	if status != http.StatusOK || string(bytes.TrimSpace(raw)) != `{"cascaded":[],"dryRun":false}` || m.get("bd-2") != nil {
		t.Fatalf("delete = %d %s", status, raw)
	}
	if d := m.deletes[0]; len(d.IDs) != 1 || d.IDs[0] != "bd-2" || d.ExpectedVersion != nil || d.Force || d.Cascade {
		t.Errorf("delete request = %+v", d)
	}
	status, _, raw = ts.bdpSend(t, http.MethodDelete, "/bd-2", "", nil)
	if status != http.StatusOK {
		t.Errorf("delete of an absent id = %d %s, want the idempotent success", status, raw)
	}
	status, _, raw = ts.bdpSend(t, http.MethodDelete, "/bd-1?dryRun=true", "", nil)
	if status != http.StatusOK || !strings.Contains(string(raw), `"dryRun":true`) || m.get("bd-1") == nil {
		t.Errorf("dry run = %d %s", status, raw)
	}
	guard := url.QueryEscape(`[{"kind":"compare","field":["body","status"],"op":"eq","value":"closed"}]`)
	status, _, raw = ts.bdpSend(t, http.MethodDelete, "/bd-1?precondition="+guard, "", nil)
	bdpExpect(t, "delete under a failing precondition", status, raw, http.StatusPreconditionFailed, "precondition-failed")
	version := m.get("bd-3").RowVersion
	status, _, raw = ts.bdpSend(t, http.MethodDelete, "/bd-3?precondition="+guard, "", nil)
	if status != http.StatusOK || m.get("bd-3") != nil {
		t.Errorf("delete under a holding precondition = %d %s", status, raw)
	}
	if d := m.deletes[len(m.deletes)-1]; d.ExpectedVersion == nil || *d.ExpectedVersion != version {
		t.Errorf("a guarded delete lands on the row it read: %+v", d)
	}
	// An absent id under a guard sees every member absent.
	status, _, raw = ts.bdpSend(t, http.MethodDelete, "/bd-3?precondition="+guard, "", nil)
	bdpExpect(t, "guarded delete of an absent id", status, raw, http.StatusPreconditionFailed, "precondition-failed")
	missing := url.QueryEscape(`[{"kind":"missing","field":["body"]}]`)
	if status, _, raw = ts.bdpSend(t, http.MethodDelete, "/bd-3?precondition="+missing, "", nil); status != http.StatusOK {
		t.Errorf("delete of an absent id guarded on its absence = %d %s", status, raw)
	}
	status, _, raw = ts.bdpSend(t, http.MethodDelete, "/bd-1?cascade=true", "", nil)
	bdpExpect(t, "delete cascade", status, raw, http.StatusBadRequest, "invalid-parameter")
	status, _, raw = ts.bdpSend(t, http.MethodDelete, "/bd-1", "", map[string]string{"If-Match": `"r"`})
	bdpExpect(t, "delete If-Match", status, raw, http.StatusBadRequest, "invalid-parameter")
	m.mu.Lock()
	m.deleteErr = issueops.ErrDependentsOutsideRequest
	m.mu.Unlock()
	status, _, raw = ts.bdpSend(t, http.MethodDelete, "/bd-1", "", nil)
	bdpExpect(t, "delete with dependents", status, raw, http.StatusConflict, "referential-integrity")
}

func bdpLines(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		out = append(out, bdpJSON(t, sc.Bytes()))
	}
	return out
}

// TestBDPExport: export streams every issue as jsonl framed by ExportBegin
// and ExportEnd; where narrows it and marks it filtered.
func TestBDPExport(t *testing.T) {
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	status, hdr, raw := ts.bdpSend(t, http.MethodGet, "/-/export", "", nil)
	if status != http.StatusOK || hdr.Get("Content-Type") != "application/jsonl" {
		t.Fatalf("export = %d %s", status, hdr.Get("Content-Type"))
	}
	lines := bdpLines(t, raw)
	if len(lines) != 7 || lines[0]["kind"] != "export-begin" || lines[0]["cursor"] != "0" || lines[0]["filtered"] != nil {
		t.Fatalf("export lines = %s", raw)
	}
	if end := lines[6]; end["kind"] != "export-end" || end["count"] != float64(5) {
		t.Errorf("end = %v", end)
	}
	where := url.QueryEscape(`[{"kind":"is-type","type":{"type":"issue/task"},"match":"exact"}]`)
	_, _, raw = ts.bdpSend(t, http.MethodGet, "/-/export?where="+where, "", nil)
	lines = bdpLines(t, raw)
	if len(lines) != 5 || lines[0]["filtered"] != true || lines[4]["count"] != float64(3) {
		t.Errorf("filtered export = %s", raw)
	}
	for _, q := range []string{"revisions=true", "select=%5B%5D", "after=x", "limit=1"} {
		status, _, raw := ts.bdpSend(t, http.MethodGet, "/-/export?"+q, "", nil)
		bdpExpect(t, "export?"+q, status, raw, http.StatusBadRequest, "invalid-parameter")
	}
}

// TestBDPImportRestoresAnExport: an export imported into another scope lands
// through one ImportBatch, record by record in its ack.
func TestBDPImportRestoresAnExport(t *testing.T) {
	src := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	_, _, export := src.bdpSend(t, http.MethodGet, "/-/export", "", nil)

	dst := newBDPMemStore()
	ts := bdpCoreServer(t, dst)
	jsonl := map[string]string{"Content-Type": "application/jsonl"}
	status, _, raw := ts.bdpSend(t, http.MethodPost, "/-/import", string(export), jsonl)
	if status != http.StatusOK {
		t.Fatalf("import = %d %s", status, raw)
	}
	ack := bdpJSON(t, raw)
	tallies, _ := ack["tallies"].(map[string]any)
	if ack["acceptedThrough"] != float64(7) || ack["complete"] != true || tallies["imported"] != float64(5) {
		t.Errorf("ack = %s", raw)
	}
	if len(dst.imports) != 1 || len(dst.imports[0].Issues) != 5 {
		t.Fatalf("ImportBatch calls = %+v", dst.imports)
	}
	if is := dst.get("bd-4"); is == nil || !is.Ephemeral || is.AwaitID != "gh:1" || is.IssueType != types.TypeGate || is.CreatedAt.IsZero() {
		t.Errorf("restored bd-4 = %+v", is)
	}
	if is := dst.get("bd-5"); is == nil || !is.Pinned {
		t.Errorf("restored bd-5 = %+v", is)
	}

	// A record that cannot be read is Conflicted; the rest still load.
	dst.stale = []string{"bd-2"}
	stream := strings.Join([]string{
		`{"kind":"export-begin","scope":"http://x/v-bdp","cursor":"0"}`,
		`{"id":{"id":"bd-2"},"type":"issue/bug","body":{"title":"two","status":"open","priority":2}}`,
		`{"id":{"id":"bd-6"},"type":"issue/task","body":{"title":"six","status":"open","priority":2,"color":"red"}}`,
		`{"id":{"id":"bd-7"},"type":"issue/task","retired":true,"body":null}`,
		`{"id":{"id":"bd-8"},"type":"issue/task","body":{"title":"eight","status":"open","priority":2}}`,
		`{"id":{"id":"bd-9"},"type":"issue/task","body":{"title":"nine","status":"closed","priority":2}}`,
		`{"kind":"export-end","count":5}`,
	}, "\n")
	status, _, raw = ts.bdpSend(t, http.MethodPost, "/-/import", stream, jsonl)
	if status != http.StatusOK {
		t.Fatalf("import = %d %s", status, raw)
	}
	ack = bdpJSON(t, raw)
	var kinds []string
	for _, r := range ack["results"].([]any) {
		kinds = append(kinds, r.(map[string]any)["kind"].(string))
	}
	if strings.Join(kinds, ",") != "accepted,conflicted,conflicted,conflicted,accepted,conflicted,accepted" {
		t.Errorf("results = %v (%s)", kinds, raw)
	}
	if tallies := ack["tallies"].(map[string]any); tallies["imported"] != float64(1) || len(tallies["conflicts"].([]any)) != 4 {
		t.Errorf("tallies = %v", tallies)
	}

	// dedup skips what is already present.
	status, _, raw = ts.bdpSend(t, http.MethodPost, "/-/import?dedup=true", string(export), jsonl)
	if tallies := bdpJSON(t, raw)["tallies"].(map[string]any); status != http.StatusOK || tallies["skipped"] != float64(5) || tallies["imported"] != float64(0) {
		t.Errorf("dedup import = %d %s", status, raw)
	}
	// dryRun writes nothing.
	before := len(dst.imports)
	status, _, raw = ts.bdpSend(t, http.MethodPost, "/-/import?dryRun=true", string(export), jsonl)
	if status != http.StatusOK || len(dst.imports) != before {
		t.Errorf("dry-run import = %d %s, %d batches", status, raw, len(dst.imports)-before)
	}
}

// TestBDPImportRefusesABrokenStream: the stream's frame is checked before
// any record is applied.
func TestBDPImportRefusesABrokenStream(t *testing.T) {
	m := newBDPMemStore()
	ts := bdpCoreServer(t, m)
	jsonl := map[string]string{"Content-Type": "application/jsonl"}
	begin := `{"kind":"export-begin","scope":"http://x/v-bdp","cursor":"0"}`
	rec := `{"id":{"id":"bd-1"},"type":"issue/task","body":{"title":"one","status":"open","priority":2}}`
	for name, stream := range map[string]string{
		"no begin":     rec + "\n" + `{"kind":"export-end","count":1}`,
		"no end":       begin + "\n" + rec,
		"a bad count":  begin + "\n" + rec + "\n" + `{"kind":"export-end","count":2}`,
		"projected":    `{"kind":"export-begin","scope":"http://x/v-bdp","cursor":"0","projected":true}` + "\n" + rec + "\n" + `{"kind":"export-end","count":1}`,
		"a second end": begin + "\n" + `{"kind":"export-end","count":0}` + "\n" + `{"kind":"export-end","count":1}`,
	} {
		status, _, raw := ts.bdpSend(t, http.MethodPost, "/-/import", stream, jsonl)
		bdpExpect(t, "import with "+name, status, raw, http.StatusBadRequest, "invalid-parameter")
	}
	status, _, raw := ts.bdpSend(t, http.MethodPost, "/-/import", begin+"\nnot json\n", jsonl)
	bdpExpect(t, "import of a line that is not JSON", status, raw, http.StatusBadRequest, "malformed-request")
	status, _, raw = ts.bdpSend(t, http.MethodPost, "/-/import", begin, map[string]string{"Content-Type": "application/json"})
	bdpExpect(t, "import as JSON", status, raw, http.StatusUnsupportedMediaType, "unsupported-media-type")
	for _, q := range []string{"fromOrdinal=2", "idRoot=x", "frob=1"} {
		status, _, raw := ts.bdpSend(t, http.MethodPost, "/-/import?"+q, begin, jsonl)
		bdpExpect(t, "import?"+q, status, raw, http.StatusBadRequest, "invalid-parameter")
	}
	if len(m.imports) != 0 {
		t.Errorf("a refused import wrote %d batches", len(m.imports))
	}
}

func TestBDPLabelListAll(t *testing.T) {
	issues := make([]*types.Issue, bdpMaxLimit+1)
	for i := range issues {
		issues[i] = &types.Issue{ID: fmt.Sprintf("bd-%d", i), Labels: []string{"urgent"}}
	}
	issues[0].Labels = append(issues[0].Labels, "first")
	m := newBDPMemStore(issues...)
	ts := bdpCoreServer(t, m)
	status, body := ts.bdpPkgCall(t, "stdlib/label/listAll")
	result, err := json.Marshal(bdpSuccessValue(t, status, body))
	want := fmt.Sprintf(`[{"count":1,"label":"first"},{"count":%d,"label":"urgent"}]`, len(issues))
	if err != nil || string(result) != want || len(m.lists) != 2 {
		t.Fatalf("counts = %s, pages = %d, err = %v", result, len(m.lists), err)
	}
}

func TestBDPComments(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	at := time.Date(2026, 1, 2, 3, 4, 5, 123000000, time.UTC)
	m.issues["bd-1"].Comments = []*types.Comment{
		{ID: "c2", IssueID: "bd-1", Author: "alice", Text: "first", CreatedAt: at},
		{ID: "c1", IssueID: "bd-1", Author: "bob", Text: "second", CreatedAt: at.Add(time.Hour)},
	}
	ts := bdpCoreServer(t, m)
	status, body := ts.bdpPkgCall(t, "stdlib/comments", "ref", `{"id":"bd-1"}`)
	got := bdpSuccessValue(t, status, body)
	var want []any
	if err := json.Unmarshal([]byte(`[
		{"id":{"id":"c2"},"type":"stdlib/comment","createdAt":"2026-01-02T03:04:05.123Z","body":{"target":{"id":"bd-1"},"author":"alice","body":"first"}},
		{"id":{"id":"c1"},"type":"stdlib/comment","createdAt":"2026-01-02T04:04:05.123Z","body":{"target":{"id":"bd-1"},"author":"bob","body":"second"}}
	]`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("comments = %v, want %v", got, want)
	}
	status, body = ts.bdpPkgCall(t, "stdlib/comments", "ref", `{"id":"bd-2"}`)
	if rows, ok := bdpSuccessValue(t, status, body).([]any); !ok || len(rows) != 0 {
		t.Fatalf("expected an empty comments array: %v", body)
	}
	status, body = ts.bdpPkgCall(t, "stdlib/comments", "ref", `{"id":"bd-99"}`)
	if status != http.StatusNotFound || bdpFaultProblem(t, body)["code"] != "resource-not-found" {
		t.Errorf("absent issue: %d %v", status, body)
	}
	for _, args := range [][]string{nil, {"ref", `{"id":"bd-1","rev":"v1"}`}, {"ref", `{"id":"bd-1","scope":"https://example.org"}`}} {
		status, body = ts.bdpPkgCall(t, "stdlib/comments", args...)
		if status != http.StatusBadRequest || bdpFaultProblem(t, body)["code"] != "invalid-parameter" {
			t.Errorf("args %v: %d %v", args, status, body)
		}
	}
}

func TestBDPStatus(t *testing.T) {
	ready, blocked := 2, 1
	reporter := &roleStats{summary: types.Statistics{
		TotalIssues: 6, OpenIssues: 3, ClosedIssues: 1, DeferredIssues: 1, InProgressIssues: 1,
		ReadyIssues: &ready, BlockedIssues: &blocked, PinnedIssues: 2, GateIssues: 1, TemplateIssues: 1, EpicsEligibleForClosure: 2, AverageLeadTime: 3.5,
	}}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Stats: reporter}))
	send := func(body string) (int, []byte) {
		status, _, raw := ts.bdpSend(t, http.MethodPost, "/"+bdpPackagePrefix+"issue/status/-/call", body, nil)
		return status, raw
	}
	if status, _ := send(`{"arguments":[{"name":"assigned","value":true}]}`); status < 400 || len(reporter.statsRequests()) != 0 {
		t.Fatalf("assigned filter ignored: %d", status)
	}
	const body = `{"arguments":[]}`
	status, raw := send(body)
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	got := bdpSuccessValue(t, status, reply)
	var want map[string]any
	if err := json.Unmarshal([]byte(`{"total":6,"byStatus":{"open":3,"in_progress":1,"deferred":1,"closed":1},"ready":2,"blocked":1,"pinned":2,"gates":1,"templates":1,"epicsCloseable":2,"averageLeadTimeHours":3.5}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("status: %s", raw)
	}
	reporter.summary.TotalIssues++
	if status, raw := send(body); status < 400 || !strings.Contains(string(raw), "capability-not-supported") {
		t.Fatalf("unaccounted status: %d %s", status, raw)
	}
}

func TestBDPDepAdd(t *testing.T) {
	for _, path := range []string{"issue/dep/add", "stdlib/link"} {
		t.Run(path, func(t *testing.T) {
			editor := &roleDependencyEditor{}
			ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, DependencyEditor: editor}))
			const body = `{"arguments":[{"name":"source","value":{"id":"bd-1"}},{"name":"target","value":{"id":"bd-2"}}]}`
			prov := map[string]string{"BDP-Provenance": `{"principals":[{"id":"ann"}]}`}
			send := func(request string, headers map[string]string) (int, []byte) {
				status, _, raw := ts.bdpSend(t, http.MethodPost, "/"+bdpPackagePrefix+path+"/-/call", request, headers)
				return status, raw
			}
			if status, _ := send(body, nil); status != http.StatusBadRequest {
				t.Fatalf("missing principal: %d", status)
			}
			for _, bad := range []string{
				strings.Replace(body, "bd-2", "external:a:b", 1),
				strings.Replace(body, `"id":"bd-1"`, `"id":"bd-1","rev":"old"`, 1),
				strings.Replace(body, `]}`, `,{"name":"type","value":"related"}]}`, 1),
				strings.Replace(body, `]}`, `,{"name":"noCycleCheck","value":true}]}`, 1),
				strings.Replace(body, `]}`, `,{"name":"file","value":"-"}]}`, 1),
			} {
				if status, raw := send(bad, prov); status < 400 || status >= 500 {
					t.Fatalf("invalid request %s: %d %s", bad, status, raw)
				}
			}
			if got := editor.addRequests(); len(got) != 0 {
				t.Fatalf("invalid request reached editor: %+v", got)
			}
			status, raw := send(body, prov)
			var reply map[string]any
			if err := json.Unmarshal(raw, &reply); err != nil {
				t.Fatal(err)
			}
			result := bdpSuccessValue(t, status, reply).(map[string]any)
			reqs := editor.addRequests()
			want := []issueops.DependencyEdge{{IssueID: "bd-1", DependsOnID: "bd-2", Type: issueops.DepBlocks}}
			if len(reqs) != 1 || reqs[0].Actor != "ann" || reqs[0].SkipPerEdgeCycleCheck || !reflect.DeepEqual(reqs[0].Edges, want) || result["type"] != "issue/Blocks" {
				t.Fatalf("add: %+v %s", reqs, raw)
			}
			id, ends := result["edge"], result
			if path == "issue/dep/add" {
				id, ends = result["id"], result["body"].(map[string]any)
			}
			if id.(map[string]any)["id"] == "" || ends["source"].(map[string]any)["id"] != "bd-1" || ends["target"].(map[string]any)["id"] != "bd-2" {
				t.Fatalf("wrong edge: %s", raw)
			}
		})
	}
}

func TestBDPDepRemove(t *testing.T) {
	editor := &roleDependencyEditor{removed: true}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, DependencyEditor: editor}))
	const path = "issue/dep/remove"
	const body = `{"arguments":[{"name":"source","value":{"id":"bd-1"}},{"name":"target","value":{"id":"bd-2"}}]}`
	prov := map[string]string{"BDP-Provenance": `{"principals":[{"id":"ann"}]}`}
	send := func(request string, headers map[string]string) (int, []byte) {
		status, _, raw := ts.bdpSend(t, http.MethodPost, "/"+bdpPackagePrefix+path+"/-/call", request, headers)
		return status, raw
	}
	if status, _ := send(body, nil); status != http.StatusBadRequest {
		t.Fatalf("missing principal: %d", status)
	}
	if status, _ := send(strings.Replace(body, "bd-2", "external:a:b", 1), prov); status != http.StatusBadRequest {
		t.Fatalf("external dependency: %d", status)
	}
	status, raw := send(body, prov)
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	result := bdpSuccessValue(t, status, reply).(map[string]any)
	reqs := editor.removeRequests()
	if len(reqs) != 1 || reqs[0].IssueID != "bd-1" || reqs[0].DependsOnID != "bd-2" || reqs[0].Actor != "ann" ||
		result["dryRun"] != false || len(result["cascaded"].([]any)) != 0 {
		t.Fatalf("remove: %+v %s", reqs, raw)
	}
	editor.removed = false
	if status, raw := send(body, prov); status != http.StatusNotFound || !strings.Contains(string(raw), `"code":"resource-not-found"`) {
		t.Fatalf("missing dependency: %d %s", status, raw)
	}
}

func TestBDPHeartbeat(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	now := time.Date(2026, 5, 1, 4, 0, 0, 0, time.UTC)
	expiry := now.Add(time.Hour)
	is := m.issues["bd-1"]
	is.Status, is.Assignee = types.StatusInProgress, "ann"
	is.HeartbeatAt, is.LeaseExpiresAt = &now, &expiry
	h := &roleHeartbeater{result: issueops.HeartbeatResult{IssueID: is.ID, Holder: "ann", HeartbeatAt: now, LeaseExpiresAt: expiry}}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, Heartbeater: h}))
	const path = "issue/heartbeat"
	if status, _ := ts.bdpPkgCall(t, path, "ref", `{"id":"bd-1"}`); status != http.StatusBadRequest || len(h.heartbeatRequests()) != 0 {
		t.Fatalf("missing actor: status %d", status)
	}
	prov := map[string]string{"BDP-Provenance": `{"principals":[{"id":"mailto:ann@example.com","displayName":"ann"}]}`}
	send := func(extra string) (int, []byte) {
		status, _, raw := ts.bdpSend(t, http.MethodPost, "/"+bdpPackagePrefix+path+"/-/call",
			`{"arguments":[{"name":"ref","value":{"id":"bd-1"}}`+extra+`]}`, prov)
		return status, raw
	}
	if status, raw := send(`,{"name":"ttl","value":"2h"}`); status == http.StatusOK || len(h.heartbeatRequests()) != 0 {
		t.Fatalf("unsupported lease length: %d %s", status, raw)
	}
	status, raw := send("")
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	result := bdpSuccessValue(t, status, reply).(map[string]any)
	body := result["body"].(map[string]any)
	reqs := h.heartbeatRequests()
	if len(reqs) != 1 || reqs[0].Actor != "ann" || reqs[0].IssueID != is.ID ||
		body["heartbeatAt"] != now.Format(time.RFC3339) || body["leaseExpiresAt"] != expiry.Format(time.RFC3339) {
		t.Fatalf("heartbeat: %+v %s", reqs, raw)
	}
	is.LeaseExpiresAt = nil
	if status, raw := send(""); status == http.StatusOK {
		t.Fatalf("accepted inconsistent lease: %s", raw)
	}
}

func TestBDPSetState(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	m.issues["bd-1"].Labels = []string{"mode:fast", "mode:slow", "urgent"}
	m.issues["bd-1"].Ephemeral = true
	ts := bdpCoreServer(t, m)
	call := func(assignment string) (int, map[string]any) {
		return ts.bdpPkgCall(t, "issue/setState", "ref", `{"id":"bd-1"}`, "assignment", assignment, "reason", `"ready"`)
	}
	for _, invalid := range []string{`"mode"`, `"=fast"`, `"mode="`} {
		if status, body := call(invalid); status == http.StatusOK || len(m.creates)+len(m.updates) != 0 {
			t.Fatalf("invalid assignment %s: %d %v", invalid, status, body)
		}
	}
	status, body := call(`"mode=fast"`)
	result := bdpSuccessValue(t, status, body).(map[string]any)
	if len(m.creates) != 1 || len(m.updates) != 1 || result["before"] != "slow" || result["after"] != "fast" || result["event"].(map[string]any)["id"] == "" {
		t.Fatalf("expected event and repair: %v", result)
	}
	create, update := m.creates[0], m.updates[0]
	if create.ParentID != "bd-1" || create.Actor != bdpDefaultActor || !create.Issue.Ephemeral || create.Issue.IssueType != types.TypeEvent || create.Issue.Description != "Changed mode from slow to fast"+types.ReasonMarker+"ready" {
		t.Fatalf("event: %+v", create)
	}
	want := issueops.LabelPatch{RemovePrefixes: []string{"mode:"}, Add: []string{"mode:fast"}}
	if update.IssueID != "bd-1" || update.Actor != create.Actor || !update.AllowTemplate || !reflect.DeepEqual(update.Patch.Labels, want) {
		t.Fatalf("repair: %+v", update)
	}
	m.issues["bd-1"].Labels = []string{"mode:fast", "urgent"}
	status, body = call(`"mode=fast"`)
	result = bdpSuccessValue(t, status, body).(map[string]any)
	if len(m.creates) != 1 || len(m.updates) != 1 || result["event"] != nil || result["before"] != "fast" || result["after"] != "fast" {
		t.Fatalf("expected no change: %v", result)
	}
}

func TestBDPLabelReads(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	m.issues["bd-1"].Labels = []string{"mode-extra:no", "mode:one:two", "urgent"}
	m.issues["bd-2"].Labels = nil
	ts := bdpCoreServer(t, m)
	status, body := ts.bdpPkgCall(t, "stdlib/label/list", "ref", `{"id":"bd-2"}`)
	if labels, ok := bdpSuccessValue(t, status, body).([]any); !ok || len(labels) != 0 {
		t.Fatalf("expected an empty label array: %v", body)
	}
	status, body = ts.bdpPkgCall(t, "stdlib/label/list", "ref", `{"id":"bd-1"}`)
	if got, err := json.Marshal(bdpSuccessValue(t, status, body)); err != nil || string(got) != `["mode-extra:no","mode:one:two","urgent"]` {
		t.Fatalf("labels = %s, err = %v", got, err)
	}
	for dimension, want := range map[string]string{`"mode"`: "one:two", `"missing"`: ""} {
		status, body = ts.bdpPkgCall(t, "issue/state", "ref", `{"id":"bd-1"}`, "dimension", dimension)
		if got := bdpSuccessValue(t, status, body); got != want {
			t.Errorf("state %s = %v, want %q", dimension, got, want)
		}
	}
	for _, ref := range []string{`{"id":"bd-1","scope":"https://example.org"}`, `{"id":"bd-1","rev":"v1"}`} {
		status, body = ts.bdpPkgCall(t, "stdlib/label/list", "ref", ref)
		if status != http.StatusBadRequest || bdpFaultProblem(t, body)["code"] != "invalid-parameter" {
			t.Errorf("ref %s: %d %v", ref, status, body)
		}
	}
	status, body = ts.bdpPkgCall(t, "stdlib/label/list", "ref", `{"id":"bd-99"}`)
	if status != http.StatusNotFound || bdpFaultProblem(t, body)["code"] != "resource-not-found" {
		t.Errorf("absent ref: %d %v", status, body)
	}
}

func TestBDPShowMany(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	status, body := ts.bdpPkgCall(t, "stdlib/show", "refs", `[{"id":"bd-2"},{"id":"bd-99"},{"id":"bd-1"},{"id":"bd-2"}]`)
	result := bdpSuccessValue(t, status, body).(map[string]any)
	found := result["found"].([]any)
	missing := result["missing"].([]any)
	if len(found) != 3 || len(missing) != 1 || missing[0].(map[string]any)["ref"].(map[string]any)["id"] != "bd-99" {
		t.Fatalf("show result = %v", result)
	}
	for i, id := range []string{"bd-2", "bd-1", "bd-2"} {
		hit := found[i].(map[string]any)
		resource := hit["resource"].(map[string]any)
		if hit["ref"].(map[string]any)["id"] != id || resource["id"].(map[string]any)["id"] != id || resource["body"].(map[string]any)["title"] != m.get(id).Title {
			t.Errorf("hit %d: %v", i, hit)
		}
	}
	for _, args := range [][]string{
		{"refs", `[{"id":"bd-1","scope":"https://example.org"}]`},
		{"refs", `[{"id":"bd-1","rev":"v1"}]`},
		{"refs", `[{"id":"bd-1"}]`, "current", "true"},
		{"refs", `[{"id":"bd-1"}]`, "asOf", `"rev"`},
	} {
		status, body = ts.bdpPkgCall(t, "stdlib/show", args...)
		if status != http.StatusBadRequest || bdpFaultProblem(t, body)["code"] != "invalid-parameter" {
			t.Errorf("show %v: %d %v", args, status, body)
		}
	}
}

func TestBDPShowCurrent(t *testing.T) {
	m := newBDPMemStore(bdpSampleIssues()...)
	q := &roleQuerier{page: issueops.IssuePage{Items: []*issueops.IssueWithCounts{{Issue: m.get("bd-1")}}}}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, BatchGetter: m, Querier: q}))
	status, body := ts.bdpPkgCall(t, "stdlib/show", "current", "true")
	result := bdpSuccessValue(t, status, body).(map[string]any)
	if len(result["found"].([]any)) != 1 || len(result["missing"].([]any)) != 0 || len(q.queryRequests()) != 1 {
		t.Fatalf("show current = %v, queries %v", result, q.queryRequests())
	}
}
