package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// send posts body to path with headers and returns the status and the raw
// response body.
func (ts *testServer) send(t *testing.T, method, path, body string, headers map[string]string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.base+path, rd)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := ts.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, raw
}

// bdpCallBody is a call body with args, a JSON object of argument name to
// value, in the order given.
func bdpCallBody(t *testing.T, args [][2]string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"idempotencyKey":"test-key","arguments":[`)
	for i, a := range args {
		if i > 0 {
			b.WriteByte(',')
		}
		name, _ := json.Marshal(a[0])
		fmt.Fprintf(&b, `{"name":%s,"value":%s}`, name, a[1])
	}
	b.WriteString(`]}`)
	return b.String()
}

func bdpCallPath(op string) string { return BDPMountPath + "/" + bdpCallPrefix + op + "/-/call" }

// withoutRequestID decodes raw and drops its top-level request_id, which
// differs between any two requests.
func withoutRequestID(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, raw)
	}
	if m, ok := v.(map[string]any); ok {
		delete(m, "request_id")
	}
	return v
}

// TestBDPCallTableCarriesEveryOperation: every v0 route row is callable, with
// the row's method and the document's path, except a streaming row, which
// `call` cannot answer.
func TestBDPCallTableCarriesEveryOperation(t *testing.T) {
	table, err := bdpCallTable()
	if err != nil {
		t.Fatalf("bdpCallTable: %v", err)
	}
	callable := 0
	for _, rt := range routeTable {
		op, ok := table[rt.op]
		if rt.streaming {
			if ok {
				t.Errorf("%s streams, but the call table carries it", rt.op)
			}
			continue
		}
		if !ok {
			t.Errorf("%s has a route row but no call", rt.op)
			continue
		}
		callable++
		specPath := rt.specPath
		if specPath == "" {
			specPath = rt.pattern
		}
		if op.method != rt.method || op.template != specPath {
			t.Errorf("%s: call table says %s %s, route row says %s %s", rt.op, op.method, op.template, rt.method, specPath)
		}
		if rt.customMethod != "" && len(op.pathParams) != 1 {
			t.Errorf("%s: a custom-method row takes exactly one path argument, the document's template has %v", rt.op, op.pathParams)
		}
	}
	if callable != len(table) {
		t.Errorf("the call table has %d operations, the route table %d callable rows", len(table), callable)
	}
	if _, ok := table[OpWatchEvents]; ok {
		t.Error("watchEvents is callable")
	}
	if !table[OpClaimIssue].failureCodes[string(CodeAlreadyClaimed)] {
		t.Errorf("claimIssue's declared 409 codes %v do not include %s", table[OpClaimIssue].failureCodes, CodeAlreadyClaimed)
	}
	t.Logf("%d callable v0 operations", callable)
}

// TestBDPCallAnswersAsV0Does sends each request twice on one server, once on
// /v0 and once as a call, and holds the call's Reply to the v0 answer: a 2xx
// is `success` with the v0 body as its value, and anything else is a `fault`
// at the closest Core code with the v0 problem verbatim in `v0`.
func TestBDPCallAnswersAsV0Does(t *testing.T) {
	plain := func() Config { return Config{Protocol: ServeProtocolBoth} }
	reader := func() Config { return rolesConfig(Config{Reader: &includeAwareReader{}, Protocol: ServeProtocolBoth}) }
	creator := func() Config {
		lifecycle := &roleLifecycle{createResult: issueops.CreateResult{Issue: createdIssue("bd-1")}}
		return rolesConfig(Config{Lifecycle: lifecycle, Protocol: ServeProtocolBoth})
	}
	labels := func() Config {
		editor := &roleLabelEditor{renameResult: issueops.RenameLabelResult{Renamed: 2, Merged: 1, IDs: []string{"bd-1", "bd-2"}}}
		return rolesConfig(Config{LabelEditor: editor, Protocol: ServeProtocolBoth})
	}
	for _, tc := range []struct {
		cfg          func() Config
		name         string
		method, path string
		body         string
		headers      map[string]string
		op           string
		args         [][2]string
	}{
		{cfg: plain, name: "getContext", method: "GET", path: "/v0/beads/context", op: OpGetContext},
		{cfg: reader, name: "getIssue", method: "GET", path: "/v0/beads/issues/bd-1", op: OpGetIssue, args: [][2]string{{"id", `"bd-1"`}}},
		{
			cfg: reader, name: "getIssue with a query flag", method: "GET", path: "/v0/beads/issues/bd-1?include_comments=true",
			op: OpGetIssue, args: [][2]string{{"id", `"bd-1"`}, {"include_comments", `true`}},
		},
		{
			cfg: creator, name: "createIssue", method: "POST", path: "/v0/beads/issues", body: `{"actor":"alice","title":"one"}`,
			op: OpCreateIssue, args: [][2]string{{"actor", `"alice"`}, {"title", `"one"`}},
		},
		{
			cfg: creator, name: "createIssue with an unknown member", method: "POST", path: "/v0/beads/issues", body: `{"actor":"alice","bogus":1}`,
			op: OpCreateIssue, args: [][2]string{{"actor", `"alice"`}, {"bogus", `1`}},
		},
		{
			cfg: reader, name: "a project stamp for another workspace", method: "GET", path: "/v0/beads/issues/bd-1",
			headers: map[string]string{ProjectIDHeader: "not-this-project"},
			op:      OpGetIssue, args: [][2]string{{"id", `"bd-1"`}},
		},
		{
			cfg: labels, name: "renameLabel", method: "POST", path: "/v0/beads/labels:rename",
			body: `{"actor":"alice","new_label":"b","old_label":"a"}`,
			op:   OpRenameLabel, args: [][2]string{{"actor", `"alice"`}, {"new_label", `"b"`}, {"old_label", `"a"`}},
		},
		{
			cfg: labels, name: "renameLabel of a reserved label", method: "POST", path: "/v0/beads/labels:rename",
			body: `{"actor":"alice","new_label":"provides:x","old_label":"a"}`,
			op:   OpRenameLabel, args: [][2]string{{"actor", `"alice"`}, {"new_label", `"provides:x"`}, {"old_label", `"a"`}},
		},
		{
			cfg: plain, name: "a v0 500", method: "GET", path: "/v0/beads/issues/bd-1",
			op: OpGetIssue, args: [][2]string{{"id", `"bd-1"`}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestServer(t, tc.cfg())
			v0Status, v0Raw := ts.send(t, tc.method, tc.path, tc.body, tc.headers)
			callStatus, callRaw := ts.send(t, "POST", bdpCallPath(tc.op), bdpCallBody(t, tc.args), tc.headers)
			var reply struct {
				Outcome struct {
					Kind    string          `json:"kind"`
					Value   json.RawMessage `json:"value"`
					Error   json.RawMessage `json:"error"`
					Problem struct {
						Status int             `json:"status"`
						Code   string          `json:"code"`
						Type   string          `json:"type"`
						V0     json.RawMessage `json:"v0"`
					} `json:"problem"`
				} `json:"outcome"`
				Cause  string `json:"cause"`
				CallID string `json:"callId"`
			}
			if err := json.Unmarshal(callRaw, &reply); err != nil {
				t.Fatalf("the call's answer is not a Reply: %v\n%s", err, callRaw)
			}
			if reply.CallID == "" || reply.Cause != reply.CallID {
				t.Errorf("callId = %q, cause = %q: a call with no causedBy is its own cause", reply.CallID, reply.Cause)
			}
			o := reply.Outcome
			switch {
			case v0Status >= 200 && v0Status < 300:
				if o.Kind != "success" || callStatus != http.StatusOK {
					t.Fatalf("v0 answered %d; the call answered %d %s\n%s", v0Status, callStatus, o.Kind, callRaw)
				}
				if got, want := withoutRequestID(t, o.Value), withoutRequestID(t, v0Raw); !reflect.DeepEqual(got, want) {
					t.Errorf("success value differs from the v0 body\n call: %s\n   v0: %s", o.Value, v0Raw)
				}
			default:
				wantStatus, wantCode := bdpFaultCode(v0Status)
				if o.Kind != "fault" || callStatus != wantStatus || o.Problem.Status != wantStatus || o.Problem.Code != wantCode ||
					o.Problem.Type != bdpProblemTypePrefix+wantCode {
					t.Fatalf("v0 answered %d; the call answered %d %s %d %s, want fault %d %s\n%s",
						v0Status, callStatus, o.Kind, o.Problem.Status, o.Problem.Code, wantStatus, wantCode, callRaw)
				}
				if got, want := withoutRequestID(t, o.Problem.V0), withoutRequestID(t, v0Raw); !reflect.DeepEqual(got, want) {
					t.Errorf("fault's v0 member differs from the v0 problem\n call: %s\n   v0: %s", o.Problem.V0, v0Raw)
				}
			}
			t.Logf("v0 %d → call %d %s", v0Status, callStatus, o.Kind)
		})
	}
}

// TestBDPCallFailureIsTheOperationsOwnNo: a 409 whose code the operation
// declares is the call's `failure`, at 409, carrying the v0 problem verbatim;
// and a path argument that is a dot segment reaches the handler as itself.
func TestBDPCallFailureIsTheOperationsOwnNo(t *testing.T) {
	var claimedID string
	issues := &fakeIssues{
		claim: func(id, _ string) (domain.ClaimResult, error) {
			claimedID = id
			return domain.ClaimResult{}, fmt.Errorf("claim %s: %w", id, storage.ErrAlreadyClaimed)
		},
		get: func(id string) (*types.Issue, error) { return seededIssue(id, "bob", types.StatusInProgress), nil },
	}
	ts := newTestServer(t, Config{Provider: &fakeProvider{issues: issues}, Protocol: ServeProtocolBoth})
	for _, id := range []string{"bd-1", "..", "a:b"} {
		status, raw := ts.send(t, "POST", bdpCallPath(OpClaimIssue), bdpCallBody(t, [][2]string{{"id", fmt.Sprintf("%q", id)}, {"actor", `"alice"`}}), nil)
		var reply struct {
			Outcome struct {
				Kind  string         `json:"kind"`
				Error map[string]any `json:"error"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(raw, &reply)
		if status != http.StatusConflict || reply.Outcome.Kind != "failure" || reply.Outcome.Error["code"] != string(CodeAlreadyClaimed) {
			t.Errorf("claim %q: %d %s, want 409 failure %s\n%s", id, status, reply.Outcome.Kind, CodeAlreadyClaimed, raw)
		}
		if claimedID != id {
			t.Errorf("claim %q reached the role as %q", id, claimedID)
		}
	}
}

// TestBDPCallRefusesWhatCannotRun: a call that cannot become a v0 request is
// a bare Core Problem, with no Reply: the operation never ran.
func TestBDPCallRefusesWhatCannotRun(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBDP})
	for _, tc := range []struct {
		name, path, body string
		status           int
		code             string
	}{
		{"an unknown operation", bdpCallPath("noSuchOp"), `{"arguments":[],"idempotencyKey":"k"}`, 404, "resource-not-found"},
		{"the streaming operation", bdpCallPath(OpWatchEvents), `{"arguments":[],"idempotencyKey":"k"}`, 404, "resource-not-found"},
		{"an operation outside v0/", BDPMountPath + "/bdp/getIssue/-/call", `{"arguments":[],"idempotencyKey":"k"}`, 404, "resource-not-found"},
		{"a body that is not JSON", bdpCallPath(OpGetContext), `{`, 400, "malformed-request"},
		{"a body with no arguments", bdpCallPath(OpGetContext), `{"idempotencyKey":"k"}`, 400, "malformed-request"},
		{"async", bdpCallPath(OpGetContext), `{"arguments":[],"async":true,"idempotencyKey":"k"}`, 400, "invalid-parameter"},
		{"mode=async", bdpCallPath(OpGetContext) + "?mode=async", `{"arguments":[],"idempotencyKey":"k"}`, 400, "invalid-parameter"},
		{"an undeclared argument", bdpCallPath(OpGetContext), bdpCallBody(t, [][2]string{{"bogus", `1`}}), 400, "invalid-parameter"},
		{"a missing path argument", bdpCallPath(OpGetIssue), bdpCallBody(t, nil), 400, "invalid-parameter"},
		{"a repeated argument", bdpCallPath(OpGetIssue), bdpCallBody(t, [][2]string{{"id", `"a"`}, {"id", `"b"`}}), 400, "invalid-parameter"},
		{"an object path argument", bdpCallPath(OpGetIssue), bdpCallBody(t, [][2]string{{"id", `{}`}}), 400, "invalid-parameter"},
		{"a null query argument", bdpCallPath(OpGetIssue), bdpCallBody(t, [][2]string{{"id", `"a"`}, {"include_comments", `null`}}), 400, "invalid-parameter"},
	} {
		status, raw := ts.send(t, "POST", tc.path, tc.body, nil)
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		if status != tc.status || p["code"] != tc.code || p["type"] != bdpProblemTypePrefix+tc.code {
			t.Errorf("%s: %d %v, want %d %s\n%s", tc.name, status, p["code"], tc.status, tc.code, raw)
		}
		if _, ok := p["outcome"]; ok {
			t.Errorf("%s: a call that never ran answered with an outcome", tc.name)
		}
	}
}

// TestBDPCallRunsUnderTheRowsPosture: with auth configured a call without the
// credential is Core's unauthenticated, and with it the v0 row runs, on a
// server that mounts no /v0 at all.
func TestBDPCallRunsUnderTheRowsPosture(t *testing.T) {
	auth, _, _ := newAuthForTest(t, "good-token\n")
	ts := newTestServer(t, Config{Protocol: ServeProtocolBDP, Auth: auth})
	body := bdpCallBody(t, nil)
	status, raw := ts.send(t, "POST", bdpCallPath(OpGetContext), body, nil)
	if p := withoutRequestID(t, raw).(map[string]any); status != http.StatusUnauthorized || p["code"] != "unauthenticated" {
		t.Errorf("a call without the credential = %d %v, want 401 unauthenticated", status, p["code"])
	}
	status, raw = ts.send(t, "POST", bdpCallPath(OpGetContext), body, map[string]string{"Authorization": "Bearer good-token"})
	if status != http.StatusOK || !bytes.Contains(raw, []byte(`"kind":"success"`)) {
		t.Errorf("a call with the credential = %d\n%s", status, raw)
	}
	if status, _ := ts.send(t, "GET", "/v0/beads/context", "", map[string]string{"Authorization": "Bearer good-token"}); status != http.StatusNotFound {
		t.Errorf("GET /v0/beads/context on a bdp-only server = %d, want 404", status)
	}
}

// TestBDPFaultCodeIsACoreCode: every v0 status a fault can carry maps to a
// Core code at that code's own status.
func TestBDPFaultCodeIsACoreCode(t *testing.T) {
	core := map[string]int{
		"malformed-request": 400, "invalid-parameter": 400, "unauthenticated": 401, "forbidden": 403,
		"resource-not-found": 404, "capability-not-supported": 405, "identity-taken": 409,
		"cursor-expired": 410, "precondition-failed": 412, "request-too-large": 413, "rate-limited": 429,
		// Off-surface (Appendix D.8): the 5xx band's convention shape.
		"temporarily-unavailable": 503,
	}
	for v0 := 100; v0 <= 599; v0++ {
		status, code := bdpFaultCode(v0)
		if want, ok := core[code]; !ok || want != status {
			t.Errorf("v0 %d → %d %s, which is not a Core code at its status", v0, status, code)
		}
	}
}

// TestBDPCallTargetIsTheV0RequestBDSends: the exported rebuild gives the
// method, escaped target and body bd's client would have sent over v0.
func TestBDPCallTargetIsTheV0RequestBDSends(t *testing.T) {
	for _, tc := range []struct {
		op     string
		args   [][2]string
		method string
		target string
		body   string
	}{
		{OpGetContext, nil, "GET", "/v0/beads/context", ""},
		{OpGetIssue, [][2]string{{"id", `"bd-1"`}, {"include_comments", `true`}}, "GET", "/v0/beads/issues/bd-1?include_comments=true", ""},
		{OpClaimIssue, [][2]string{{"id", `".."`}, {"actor", `"alice"`}}, "POST", "/v0/beads/issues/%2E%2E:claim", `{"actor":"alice"}`},
		{OpClaimIssue, [][2]string{{"id", `"a:b/c"`}}, "POST", "/v0/beads/issues/a%3Ab%2Fc:claim", `{}`},
		{OpCreateIssue, [][2]string{{"actor", `"alice"`}, {"title", `"one"`}}, "POST", "/v0/beads/issues", `{"actor":"alice","title":"one"}`},
		{OpRenameLabel, [][2]string{{"actor", `"alice"`}, {"old_label", `"a"`}, {"new_label", `"b"`}}, "POST", "/v0/beads/labels:rename", `{"actor":"alice","old_label":"a","new_label":"b"}`},
		{OpPropagateLabel, [][2]string{{"actor", `"alice"`}, {"parent_id", `"bd-1"`}, {"label", `"x"`}}, "POST", "/v0/beads/labels:propagate", `{"actor":"alice","parent_id":"bd-1","label":"x"}`},
	} {
		method, target, body, err := BDPCallTarget(tc.op, []byte(bdpCallBody(t, tc.args)))
		if err != nil || method != tc.method || target != tc.target || string(body) != tc.body {
			t.Errorf("%s %v = %s %s %s, %v; want %s %s %s", tc.op, tc.args, method, target, body, err, tc.method, tc.target, tc.body)
		}
	}
	if _, _, _, err := BDPCallTarget(OpWatchEvents, []byte(`{"arguments":[]}`)); err == nil {
		t.Error("watchEvents rebuilt a v0 request; it is not callable")
	}
	if _, _, _, err := BDPCallTarget(OpGetIssue, []byte(`{"arguments":[]}`)); err == nil {
		t.Error("a call missing its path argument rebuilt a v0 request")
	}
}
