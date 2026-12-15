package wire

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/issueops"
)

// --- C1: the spec index ---------------------------------------------------

func TestBDPSpecIndexCoversEveryWireOp(t *testing.T) {
	ops, err := specOps()
	if err != nil {
		t.Fatal(err)
	}
	consts := wireOpConstants(t)
	if len(consts) != 46 {
		t.Fatalf("read %d Op constants from paths.go, want 46", len(consts))
	}
	for _, op := range consts {
		if ops[op] == nil {
			t.Errorf("wire.Op %q is not an operationId of the embedded spec", op)
		}
	}
	if len(ops) != len(consts) {
		t.Errorf("the spec has %d operations, paths.go %d Op constants", len(ops), len(consts))
	}
}

// wireOpConstants reads the Op* string constants out of paths.go.
func wireOpConstants(t *testing.T) []string {
	t.Helper()
	src, err := readPathsGo()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range regexp.MustCompile(`(?m)^\s+Op[A-Za-z]+\s+= "([A-Za-z]+)"`).FindAllStringSubmatch(src, -1) {
		out = append(out, m[1])
	}
	return out
}

func TestBDPSpecIndexEntries(t *testing.T) {
	for _, tc := range []struct {
		op, method, template string
		path                 []string
		query                map[string]bool
		body                 bool
	}{
		{op: OpHealth, method: "GET", template: "/healthz", query: map[string]bool{}},
		{op: OpGetIssue, method: "GET", template: "/v0/beads/issues/{id}", path: []string{"id"}},
		{op: OpClaimIssue, method: "POST", template: "/v0/beads/issues/{id}:claim", path: []string{"id"}, body: true},
		{op: OpGetSetting, method: "GET", template: "/v0/beads/config/{key}", path: []string{"key"}},
		{op: OpCreateIssue, method: "POST", template: "/v0/beads/issues", body: true},
	} {
		so, err := lookupSpecOp(tc.op)
		if err != nil {
			t.Fatal(err)
		}
		if so.Method != tc.method || so.Template != tc.template || so.HasBody != tc.body || !reflect.DeepEqual(so.PathParams, tc.path) {
			t.Errorf("%s: got %s %s path=%v body=%v, want %s %s path=%v body=%v",
				tc.op, so.Method, so.Template, so.PathParams, so.HasBody, tc.method, tc.template, tc.path, tc.body)
		}
		if tc.query != nil && !reflect.DeepEqual(so.Query, tc.query) {
			t.Errorf("%s: query %v, want %v", tc.op, so.Query, tc.query)
		}
	}
	li, err := lookupSpecOp(OpListIssues)
	if err != nil {
		t.Fatal(err)
	}
	for name, array := range map[string]bool{"label": true, "label_any": true, "limit": false, "assignee": false} {
		if got, ok := li.Query[name]; !ok || got != array {
			t.Errorf("listIssues query %q: array=%v known=%v, want array=%v", name, got, ok, array)
		}
	}
}

// --- C2: the request encoder ----------------------------------------------

func TestBDPEncodeCall(t *testing.T) {
	var r Request
	r.Op, r.Method = OpClaimIssue, http.MethodPost
	r.Path = "/v0/beads/issues/%2E%2E%3Ax:claim"
	r.Body = apigen.ClaimRequest{Actor: "alice"}
	call, err := EncodeCall(r, "k1")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(call)
	want := `{"arguments":[{"name":"id","value":"..:x"},{"name":"actor","value":"alice"}],"idempotencyKey":"k1"}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}

	r = Request{}
	r.Op, r.Method, r.Path = OpListIssues, http.MethodGet, PathIssues
	r.Query = url.Values{"label": {"a", "b"}, "limit": {"10"}, "label_any": {"c"}}
	call, err = EncodeCall(r, "k2")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = json.Marshal(call)
	want = `{"arguments":[{"name":"label","value":["a","b"]},{"name":"label_any","value":["c"]},{"name":"limit","value":"10"}],"idempotencyKey":"k2"}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestBDPEncodeCallRefusals(t *testing.T) {
	for name, mk := range map[string]func(*Request){
		"unknown op":         func(r *Request) { r.Op = "nope" },
		"wrong method":       func(r *Request) { r.Method = http.MethodPost },
		"path off template":  func(r *Request) { r.Path = "/v0/beads/elsewhere" },
		"unknown query":      func(r *Request) { r.Query = url.Values{"nope": {"1"}} },
		"scalar given twice": func(r *Request) { r.Query = url.Values{"limit": {"1", "2"}} },
		"undeclared body":    func(r *Request) { r.Body = map[string]any{"x": 1} },
	} {
		t.Run(name, func(t *testing.T) {
			var r Request
			r.Op, r.Method, r.Path = OpListIssues, http.MethodGet, PathIssues
			mk(&r)
			if _, err := EncodeCall(r, "k"); err == nil {
				t.Fatal("encoded; want a refusal")
			}
		})
	}
	var r Request
	r.Op, r.Method, r.Path = OpCreateIssue, http.MethodPost, PathIssues
	r.Body = []int{1}
	if _, err := EncodeCall(r, "k"); err == nil {
		t.Fatal("a non-object body encoded; want a refusal")
	}
}

func TestBDPIdempotencyKeyShape(t *testing.T) {
	re := regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)
	a, b := NewIdempotencyKey(), NewIdempotencyKey()
	if !re.MatchString(a) || a == b {
		t.Fatalf("keys %q %q", a, b)
	}
}

// --- C3: the reply decoder ------------------------------------------------

func TestBDPReplyDecoding(t *testing.T) {
	const notFound = `{"type":"about:blank","title":"Not Found","status":404,"code":"not_found","detail":"no issue bd-9"}`
	const claimed = `{"type":"about:blank","title":"Conflict","status":409,"code":"already_claimed","detail":"held","assignee":"bob"}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error  // errors.Is target; nil means success
		value  string // the decoded issue's id on success
		check  func(*testing.T, error)
	}{
		{name: "success", status: 200, body: `{"outcome":{"kind":"success","value":{"id":"bd-1","title":"t"}},"cause":"c","callId":"i"}`, value: "bd-1"},
		{name: "success 201", status: 201, body: `{"outcome":{"kind":"success","value":{"id":"bd-2"}},"cause":"c","callId":"i"}`, value: "bd-2"},
		{name: "failure is the v0 problem", status: 409, body: `{"outcome":{"kind":"failure","error":` + claimed + `},"cause":"c","callId":"i"}`, want: issueops.ErrAlreadyClaimed},
		{name: "fault with v0 member", status: 404, body: `{"outcome":{"kind":"fault","problem":{"type":"tag:bdp.dev,2026:problem/resource-not-found","title":"nf","status":404,"code":"resource-not-found","retry":"never","v0":` + notFound + `}},"cause":"c","callId":"i"}`, want: issueops.ErrNotFound},
		{name: "fault without v0 member", status: 503, body: `{"outcome":{"kind":"fault","problem":{"type":"tag:bdp.dev,2026:problem/rate-limited","title":"busy","status":503,"code":"rate-limited","retry":"after-delay"}},"cause":"c","callId":"i"}`,
			check: func(t *testing.T, err error) {
				var pe *ProblemError
				if !errors.As(err, &pe) || pe.Status != 503 {
					t.Fatalf("got %v, want a 503 ProblemError", err)
				}
			}},
		{name: "bare problem with v0 member", status: 404, body: `{"type":"x","title":"nf","status":404,"code":"resource-not-found","v0":` + notFound + `}`, want: issueops.ErrNotFound},
		{name: "bare v0 problem", status: 404, body: notFound, want: issueops.ErrNotFound},
		{name: "bare 401", status: 401, body: `{"type":"x","title":"u","status":401,"code":"unauthenticated"}`, want: ErrUnauthenticated},
		{name: "not JSON", status: 502, body: `<html>bad gateway</html>`, check: func(t *testing.T, err error) {
			var pe *ProblemError
			if !errors.As(err, &pe) || pe.Status != 502 {
				t.Fatalf("got %v, want a 502 ProblemError", err)
			}
		}},
		{name: "canceled", status: 200, body: `{"outcome":{"kind":"canceled","reason":"timed_out"},"cause":"c","callId":"i"}`, check: func(t *testing.T, err error) {
			var ue *UnsupportedOutcomeError
			if !errors.As(err, &ue) || ue.Kind != "canceled" {
				t.Fatalf("got %v, want UnsupportedOutcomeError{canceled}", err)
			}
		}},
		{name: "unknown arm", status: 200, body: `{"outcome":{"kind":"deferred"},"cause":"c","callId":"i"}`, check: func(t *testing.T, err error) {
			var ue *UnsupportedOutcomeError
			if !errors.As(err, &ue) {
				t.Fatalf("got %v, want UnsupportedOutcomeError", err)
			}
		}},
		{name: "2xx with no outcome", status: 200, body: `{"id":"bd-1"}`, check: func(t *testing.T, err error) {
			if err == nil || !strings.Contains(err.Error(), "no outcome") {
				t.Fatalf("got %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			var r Request
			r.Op, r.Method, r.Path, r.IssueID = OpGetIssue, http.MethodGet, "/v0/beads/issues/bd-1", "bd-1"
			var out apigen.Issue
			err := c.Do(context.Background(), r, &out)
			switch {
			case tc.check != nil:
				tc.check(t, err)
			case tc.want == nil:
				if err != nil || out.ID != tc.value {
					t.Fatalf("got %v, id %q; want id %q", err, out.ID, tc.value)
				}
			default:
				if !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want errors.Is %v", err, tc.want)
				}
			}
		})
	}
}

// --- C4: the dispatcher against a fake BDP service ------------------------

// fakeBDP is a BDP service answering `call v0/<op>` from per-op handlers that
// see the decoded call body.
type fakeBDP struct {
	mu    sync.Mutex
	calls []CallRequest
	ops   []string
	// pin is the client's ExpectProjectID. Every call carries it as
	// Bd-Project-Id (none when it is ""), and bd's wire revision as
	// Bd-Wire-Revision, as the v0 request the call stands for does.
	pin string
}

func (f *fakeBDP) handler(t *testing.T, answer func(op string, call CallRequest) (int, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		op, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/"+AsbuiltCallPrefix), "/-/call")
		if r.Method != http.MethodPost || !ok {
			t.Errorf("not a call: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		// A call of a v0 operation is stamped as its v0 request is, so the
		// v0 row it runs refuses a drifted project or a wire floor this
		// build is below on every call, not only at the handshake.
		if got, want := r.Header.Get(WireRevisionHeader), strconv.Itoa(ClientWireRevision); got != want {
			t.Errorf("%s: %s = %q, want %q", op, WireRevisionHeader, got, want)
		}
		if got := r.Header.Get(ProjectIDHeader); got != f.pin {
			t.Errorf("%s: %s = %q, want %q", op, ProjectIDHeader, got, f.pin)
		}
		var call CallRequest
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil || call.IdempotencyKey == "" {
			t.Errorf("%s: bad call body (%v), key %q", op, err, call.IdempotencyKey)
		}
		f.mu.Lock()
		f.calls = append(f.calls, call)
		f.ops = append(f.ops, op)
		f.mu.Unlock()
		status, body := answer(op, call)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func success(value string) string {
	return `{"outcome":{"kind":"success","value":` + value + `},"cause":"c","callId":"i"}`
}

func argValue(call CallRequest, name string) any {
	for _, a := range call.Arguments {
		if a.Name == name {
			return a.Value
		}
	}
	return nil
}

func TestBDPAsdesiredRefusesBridgeFallback(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_ASDESIRED", "1")
	ctx := context.Background()
	f := &fakeBDP{pin: "proj-1"}
	ctxBody := contextBodyWithWireRevision("v0", "proj-1", ClientWireRevision, 0, "issues.get", "issues.create")
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP, ExpectProjectID: "proj-1"}, nil, f.handler(t, func(op string, _ CallRequest) (int, string) {
		if op == OpGetContext {
			return 200, success(ctxBody)
		}
		return 200, success(`{"id":"bd-1"}`)
	}))
	if _, err := c.Handshake(ctx); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	var r Request
	r.Op, r.Method, r.Path, r.IssueID = OpGetIssue, http.MethodGet, "/v0/beads/issues/bd-1", "bd-1"
	if err := c.Do(ctx, r, &apigen.Issue{}); !errors.Is(err, ErrUnsupportedOverBDP) {
		t.Fatalf("asbuilt get: %v", err)
	}
	if _, err := c.CreateIssue(ctx, apigen.CreateIssueRequest{Title: "test"}); !errors.Is(err, ErrUnsupportedOverBDP) {
		t.Fatalf("asbuilt create: %v", err)
	}
	if rec.count() != 1 {
		t.Fatalf("expected only the handshake, got %d requests", rec.count())
	}

	v0, _ := newTestClient(t, Options{}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"bd-1"}`)
	})
	var issue apigen.Issue
	if err := v0.Do(ctx, r, &issue); err != nil || issue.ID != "bd-1" {
		t.Fatalf("v0 get: %v %+v", err, issue)
	}
	t.Setenv("BD_EXPERIMENTAL_ASDESIRED", "0")
	issue = apigen.Issue{}
	if err := c.Do(ctx, r, &issue); err != nil || issue.ID != "bd-1" {
		t.Fatalf("ordinary BDP get: %v %+v", err, issue)
	}
}

func TestBDPDispatcherHelloWorld(t *testing.T) {
	f := &fakeBDP{pin: "proj-1"}
	ctxBody := contextBodyWithWireRevision("v0", "proj-1", ClientWireRevision, 0, "issues.create", "issues.read")
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP, ExpectProjectID: "proj-1"}, nil, f.handler(t, func(op string, call CallRequest) (int, string) {
		switch op {
		case OpGetContext:
			return 200, success(ctxBody)
		case OpGetIssue:
			if argValue(call, "id") == "bd-404" {
				return 404, `{"outcome":{"kind":"fault","problem":{"type":"x","title":"nf","status":404,"code":"resource-not-found","retry":"never","v0":{"type":"about:blank","title":"Not Found","status":404,"code":"not_found"}}},"cause":"c","callId":"i"}`
			}
			return 200, success(`{"id":"` + argValue(call, "id").(string) + `","title":"hi"}`)
		case OpCreateIssue:
			return 201, success(`{"id":"bd-new","title":"` + argValue(call, "title").(string) + `"}`)
		}
		return 404, `{"type":"x","title":"no such operation","status":404,"code":"resource-not-found","retry":"never"}`
	}))
	if c.Protocol() != ProtocolBDP {
		t.Fatalf("Protocol() = %q", c.Protocol())
	}
	ctx := context.Background()

	snap, err := c.Handshake(ctx)
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if snap.Context.ProjectId != "proj-1" {
		t.Fatalf("project %q", snap.Context.ProjectId)
	}

	var r Request
	r.Op, r.Method, r.Path, r.IssueID = OpGetIssue, http.MethodGet, "/v0/beads/issues/bd-1", "bd-1"
	var issue apigen.Issue
	if err := c.Do(ctx, r, &issue); err != nil || issue.ID != "bd-1" {
		t.Fatalf("getIssue: %v %+v", err, issue)
	}
	r.Path, r.IssueID = "/v0/beads/issues/bd-404", "bd-404"
	if err := c.Do(ctx, r, &issue); !errors.Is(err, issueops.ErrNotFound) {
		t.Fatalf("missing issue: got %v, want ErrNotFound", err)
	}

	created, err := c.CreateIssue(ctx, apigen.CreateIssueRequest{Title: "Hello, world"})
	if err != nil || created.ID != "bd-new" || created.Title != "Hello, world" {
		t.Fatalf("createIssue: %v %+v", err, created)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if want := []string{OpGetContext, OpGetIssue, OpGetIssue, OpCreateIssue}; !reflect.DeepEqual(f.ops, want) {
		t.Errorf("calls %v, want %v", f.ops, want)
	}
	seen := map[string]bool{}
	for _, call := range f.calls {
		if seen[call.IdempotencyKey] {
			t.Errorf("idempotency key %q reused across calls", call.IdempotencyKey)
		}
		seen[call.IdempotencyKey] = true
	}
}

func TestBDPDispatcherChecksTheProjectPin(t *testing.T) {
	f := &fakeBDP{pin: "proj-1"}
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP, ExpectProjectID: "proj-1"}, nil, f.handler(t, func(string, CallRequest) (int, string) {
		return 200, success(contextBodyWithWireRevision("v0", "proj-2", ClientWireRevision, 0))
	}))
	var pm *ProjectMismatchError
	if _, err := c.Handshake(context.Background()); !errors.As(err, &pm) {
		t.Fatalf("got %v, want ProjectMismatchError", err)
	}
}

func TestBDPDispatcherReusesTheKeyOnReplay(t *testing.T) {
	f := &fakeBDP{}
	n := 0
	creds := &staticToken{tokens: []string{"old", "new"}, retry: true}
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, creds, f.handler(t, func(string, CallRequest) (int, string) {
		n++
		if n == 1 {
			return 401, `{"type":"x","title":"u","status":401,"code":"unauthenticated","retry":"never"}`
		}
		return 200, success(`{"id":"bd-1"}`)
	}))
	var r Request
	r.Op, r.Method, r.Path = OpCreateIssue, http.MethodPost, PathIssues
	r.Body = apigen.CreateIssueRequest{Title: "t"}
	if err := c.Do(context.Background(), r, &apigen.Issue{}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 2 || f.calls[0].IdempotencyKey != f.calls[1].IdempotencyKey {
		t.Fatalf("calls %+v: want two carrying one key", f.calls)
	}
}

// TestBDPCallsThatMayHaveRunAreNeverResent: bd serve's call does not yet
// collapse a repeated idempotencyKey onto the first effect
// (engdocs/design/bdp.md, "Known gaps"), so the client never resends a call
// that may have run. A reset connection, the transport's own retry trigger,
// resends a bridged read once with the SAME key, and sends a bridged write
// and a generic call exactly once.
func TestBDPCallsThatMayHaveRunAreNeverResent(t *testing.T) {
	do := func(op, method, path string, body any) func(*Client) error {
		return func(c *Client) error {
			var r Request
			r.Op, r.Method, r.Path, r.Body = op, method, path, body
			return c.Do(context.Background(), r, nil)
		}
	}
	for _, tc := range []struct {
		name  string
		send  func(*Client) error
		sends int
	}{
		{"bridged read", do(OpGetIssue, http.MethodGet, "/v0/beads/issues/bd-1", nil), 2},
		{"bridged write", do(OpCreateIssue, http.MethodPost, PathIssues, apigen.CreateIssueRequest{Title: "t"}), 1},
		{"generic call", func(c *Client) error {
			_, err := c.Call(context.Background(), AsbuiltCallPrefix+OpCreateIssue, []CallArgument{{Name: "title", Value: "t"}})
			return err
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var keys []string
			key := func(r *http.Request) {
				var call CallRequest
				_ = json.NewDecoder(r.Body).Decode(&call)
				mu.Lock()
				keys = append(keys, call.IdempotencyKey)
				mu.Unlock()
			}
			s := newStallServer(t, func(w http.ResponseWriter, r *http.Request) {
				key(r)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, success(`{"id":"bd-1"}`))
			})
			s.hang = func(w http.ResponseWriter, r *http.Request) {
				key(r)
				resetConnection(w, r)
			}
			c := s.client(t, Options{Protocol: ProtocolBDP, ResponseHeaderTimeout: testHeaderTimeout})
			err := tc.send(c)
			if n := len(s.seen()); n != tc.sends {
				t.Fatalf("the service got %d calls, want %d (err %v)", n, tc.sends, err)
			}
			if tc.sends == 1 {
				if err == nil {
					t.Fatal("a call whose connection reset before any answer reported success")
				}
				return
			}
			if err != nil {
				t.Fatalf("the replayed read failed: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
				t.Errorf("keys %q: want the replay to resend the first call's key", keys)
			}
		})
	}
}

func TestBDPDispatcherReadMemo(t *testing.T) {
	f := &fakeBDP{}
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, f.handler(t, func(op string, call CallRequest) (int, string) {
		if op == OpGetContext {
			// The revision-tolerance check on a decoded issue handshakes.
			return 200, success(contextBodyWithWireRevision("v0", "p", ClientWireRevision, 0))
		}
		return 200, success(`{"id":"` + argValue(call, "id").(string) + `"}`)
	}))
	c.EnableReadMemo()
	get := func(id string) string {
		var r Request
		r.Op, r.Method, r.Path = OpGetIssue, http.MethodGet, "/v0/beads/issues/"+id
		var out apigen.Issue
		if err := c.Do(context.Background(), r, &out); err != nil {
			t.Fatal(err)
		}
		return out.ID
	}
	if get("bd-1") != "bd-1" || get("bd-1") != "bd-1" || get("bd-2") != "bd-2" {
		t.Fatal("wrong answers")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if want := []string{OpGetIssue, OpGetIssue}; !reflect.DeepEqual(f.ops, want) {
		t.Fatalf("calls %v, want %v: the repeated getIssue should be a memo hit", f.ops, want)
	}
}

// TestBDPWatchEventsPullsTheChangefeed: over BDP, WatchEvents is `pull` on
// {base}/sys/changes/-/pull with the sse transport, resuming after the seq, and
// each event's data is the v0 record its ChangeEvent carries.
func TestBDPWatchEventsPullsTheChangefeed(t *testing.T) {
	record := `{"seq":8,"ts":"2026-01-02T03:04:05Z","op":"create","issue_id":"bd-1","issue":{"id":"bd-1"}}`
	var got *http.Request
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP, ExpectProjectID: "proj-1"}, nil, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, "retry: 3000\n\n: heartbeat\n\nid: 8\ndata: {\"kind\":\"created\",\"ordinal\":8,\"v0\":"+record+"}\n\n")
	})
	stream, err := c.WatchEvents(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	ev, err := stream.Next()
	if err != nil {
		t.Fatal(err)
	}
	if got.URL.Path != "/"+BDPChangesPullPath || got.URL.RawQuery != "after=7" || got.Header.Get("transport") != "sse" || got.Header.Get("format") != "sse" || got.Header.Get("Accept") != "text/event-stream" {
		t.Errorf("request = %s %s?%s transport=%q format=%q accept=%q", got.Method, got.URL.Path, got.URL.RawQuery, got.Header.Get("transport"), got.Header.Get("format"), got.Header.Get("Accept"))
	}
	if ev.Seq != 8 || ev.Name != "" || string(ev.Data) != record {
		t.Errorf("event = %d %q %s, want 8 and the v0 record", ev.Seq, ev.Name, ev.Data)
	}
	// The pull carries the v0 journal, so it is stamped as the v0 watch is.
	if got.Header.Get(ProjectIDHeader) != "proj-1" || got.Header.Get(WireRevisionHeader) != strconv.Itoa(ClientWireRevision) {
		t.Errorf("pull stamps: %s=%q %s=%q, want the pin and this build's wire revision",
			ProjectIDHeader, got.Header.Get(ProjectIDHeader), WireRevisionHeader, got.Header.Get(WireRevisionHeader))
	}
}

// TestBDPWatchEventsRefusesWithoutPullSSE: the watch reads the changefeed
// with pull's sse transport, so before it pulls it reads the scope's
// capabilities, and a scope whose pull does not offer sse is refused here,
// naming what it does offer, rather than sent a request it answers 400
// (gastownhall/bdp#854).
func TestBDPWatchEventsRefusesWithoutPullSSE(t *testing.T) {
	for _, tc := range []struct {
		name string
		core string
		says string
	}{
		{"pull with page only", `{"call":{"async":false},"pull":{"sse":false,"jsonl":false,"filter":false,"selector":false}}`, "its pull offers page only"},
		{"pull with page and jsonl", `{"call":{"async":false},"pull":{"sse":false,"jsonl":true,"filter":false,"selector":false}}`, "its pull offers page and jsonl"},
		{"no pull", `{"call":{"async":false}}`, "it does not offer pull"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/sys/capabilities" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":`+tc.core+`,"scope":{}}}`)
					return
				}
				problemJSON(w, http.StatusBadRequest, `{"type":"about:blank","title":"unsupported transport","status":400}`)
			})
			stream, err := c.WatchEvents(context.Background(), 0)
			if stream != nil {
				stream.Close()
			}
			var refused *ChangefeedNotStreamedError
			if !errors.Is(err, ErrChangefeedNotStreamed) || !errors.As(err, &refused) || refused.ServerURL == "" {
				t.Fatalf("got %v, want ChangefeedNotStreamedError", err)
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Errorf("error %q does not say %q", err, tc.says)
			}
			for i := 0; i < rec.count(); i++ {
				if p := rec.at(t, i).path; p != "/sys/capabilities" {
					t.Errorf("request %d went to %s: a scope without pull.sse must not be pulled", i+1, p)
				}
			}
		})
	}
}

// TestBDPWatchEventsReadsPullSSEOnce: a scope that offers pull.sse is pulled,
// and a reconnect on the same client does not read the capabilities again.
func TestBDPWatchEventsReadsPullSSEOnce(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sys/capabilities" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":{"pull":{"sse":true,"jsonl":false,"filter":false,"selector":false}},"scope":{}}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
	})
	for i := 0; i < 2; i++ {
		stream, err := c.WatchEvents(context.Background(), 0)
		if err != nil {
			t.Fatalf("connect %d: %v", i+1, err)
		}
		stream.Close()
	}
	var paths []string
	for i := 0; i < rec.count(); i++ {
		paths = append(paths, rec.at(t, i).path)
	}
	if want := []string{"/sys/capabilities", "/" + BDPChangesPullPath, "/" + BDPChangesPullPath}; !reflect.DeepEqual(paths, want) {
		t.Errorf("requests %v, want %v", paths, want)
	}
}

// TestBDPPrimitivesCarryNoBdHeaders: only what carries bd's own wire (a call
// of a v0 operation, the changefeed pull) is stamped with the bd headers. A
// BDP primitive of the service's own names no bd wire shape, so even on a
// pinned client it sends neither.
func TestBDPPrimitivesCarryNoBdHeaders(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP, ExpectProjectID: "proj-1"}, nil, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/-/pull") {
			w.Header().Set("Content-Type", "text/event-stream")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":"0.2.3","id":{"id":"a/b"},"outcome":{"kind":"success","value":1},"items":[],"body":{"core":{}}}`)
	})
	ctx := context.Background()
	_, _ = c.Discover(ctx)
	_, _ = c.CoreCapabilities(ctx)
	_, _ = c.Get(ctx, "a/b")
	_, _ = c.List(ctx, ListParams{})
	_, _ = c.Revisions(ctx, "a/b", RevisionsParams{})
	_, _ = c.Create(ctx, []byte(`{"type":"note"}`), "")
	_, _ = c.Put(ctx, "a/b", []byte(`{"type":"note"}`), WriteGuards{})
	_, _ = c.Call(ctx, "sys/packages/stdlib/reflect", nil)
	if s, err := c.Pull(ctx, "sys/changes", ""); err == nil {
		s.Close()
	}
	if n := rec.count(); n != 9 {
		t.Fatalf("sent %d requests, want 9", n)
	}
	for i := 0; i < rec.count(); i++ {
		got := rec.at(t, i)
		for _, h := range []string{WireRevisionHeader, ProjectIDHeader} {
			if v := got.header.Get(h); v != "" {
				t.Errorf("%s %s: sent bd header %s: %s", got.method, got.path, h, v)
			}
		}
	}
}

// TestBDPCoreCapabilitiesReadsShowAsGet: Core renamed get to show
// (gastownhall/bdp#806). A service that advertises only core.show offers
// get, with show's members; when it advertises both, show's members win.
func TestBDPCoreCapabilitiesReadsShowAsGet(t *testing.T) {
	for _, tc := range []struct {
		name, core, wantGet string
	}{
		{"show only", `{"show":{"selector":true},"list":{}}`, `{"selector":true}`},
		{"get only", `{"get":{"selector":false}}`, `{"selector":false}`},
		{"both", `{"get":{"selector":false},"show":{"selector":true}}`, `{"selector":true}`},
		{"neither", `{"list":{}}`, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"body":{"core":`+tc.core+`}}`)
			})
			core, err := c.CoreCapabilities(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := string(core["get"]); got != tc.wantGet {
				t.Errorf("core[get] = %q, want %q", got, tc.wantGet)
			}
		})
	}
}

// TestBDPCoreCapabilitiesReadsEnumerateAsList: Core replaced list with
// enumerate (gastownhall/bdp#819). bd asks for list either way, so a
// service that advertises core.enumerate offers list, with enumerate's
// members, and keeps core.enumerate, which is how bd knows which to send.
func TestBDPCoreCapabilitiesReadsEnumerateAsList(t *testing.T) {
	for _, tc := range []struct {
		name, core, wantList, wantEnumerate string
	}{
		{"enumerate only", `{"enumerate":{"sort":true,"maxLimit":200}}`, `{"sort":true,"maxLimit":200}`, `{"sort":true,"maxLimit":200}`},
		{"list only", `{"list":{"sort":false}}`, `{"sort":false}`, ``},
		{"both", `{"list":{"sort":false},"enumerate":{"sort":true}}`, `{"sort":true}`, `{"sort":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"body":{"core":`+tc.core+`}}`)
			})
			core, err := c.CoreCapabilities(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := string(core["list"]); got != tc.wantList {
				t.Errorf("core[list] = %q, want %q", got, tc.wantList)
			}
			if got := string(core["enumerate"]); got != tc.wantEnumerate {
				t.Errorf("core[enumerate] = %q, want %q", got, tc.wantEnumerate)
			}
		})
	}
}

func TestBDPProtocolOption(t *testing.T) {
	base, _ := url.Parse("http://127.0.0.1:1")
	if _, err := New(base, nil, Options{Protocol: "grpc"}); err == nil {
		t.Fatal("an unknown protocol was accepted")
	}
	c, err := New(base, nil, Options{})
	if err != nil || c.Protocol() != ProtocolV0 {
		t.Fatalf("default protocol: %v %q", err, c.Protocol())
	}
}

func readPathsGo() (string, error) {
	b, err := os.ReadFile("paths.go")
	return string(b), err
}

func TestBDPDiscover(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":"0.2.3","base":"http://x","links":{"serviceDesc":"/bdp/openapi"}}`)
	})
	sd, err := c.Discover(context.Background())
	if err != nil || sd.Version != "0.2.3" {
		t.Fatalf("Discover: %v %+v", err, sd)
	}
	if got := rec.at(t, 0); got.method != http.MethodGet || got.path != "/" {
		t.Fatalf("sent %s %s, want GET /", got.method, got.path)
	}

	noVersion, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"links":{}}`)
	})
	if _, err := noVersion.Discover(context.Background()); err == nil {
		t.Fatal("a discovery document with no version was accepted")
	}
	v0, _ := newTestClient(t, Options{}, nil, func(http.ResponseWriter, *http.Request) {})
	if _, err := v0.Discover(context.Background()); err == nil {
		t.Fatal("a v0 client discovered")
	}
}

// TestBDPDiscoverFollowsSameOriginRedirects: a canonical discovery url may
// answer 307 to the current version's pinned url (gastownhall/bdp#721).
// Discovery follows that within the same scheme and host, and refuses a
// redirect anywhere else, one that never ends, or any code but 307.
func TestBDPDiscoverFollowsSameOriginRedirects(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Location", "/v0.2.3/")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.WriteString(w, `{"version":"0.2.3-rc5+build.7","revision":"8bbd46c8","supportedVersions":[{"version":"0.2.3","uri":"/v0.2.3/"}]}`)
	})
	sd, err := c.Discover(context.Background())
	if err != nil || sd.Version != "0.2.3-rc5+build.7" || sd.Revision != "8bbd46c8" {
		t.Fatalf("Discover: %v %+v", err, sd)
	}
	if got := rec.at(t, 1).path; got != "/v0.2.3/" {
		t.Fatalf("followed to %s, want /v0.2.3/", got)
	}

	for name, location := range map[string]string{
		"another host": "http://elsewhere.example/v0.2.3/",
		"a loop":       "/",
	} {
		away, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
		})
		if _, err := away.Discover(context.Background()); !errors.Is(err, ErrRedirected) {
			t.Errorf("%s: Discover = %v, want a refused redirect", name, err)
		}
	}

	// Only 307: a 308 (permanent) would pin a moving pointer, and a 302
	// need not keep the method.
	for _, code := range []int{http.StatusPermanentRedirect, http.StatusFound} {
		other, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/v0.2.3/")
			w.WriteHeader(code)
		})
		if _, err := other.Discover(context.Background()); !errors.Is(err, ErrRedirected) {
			t.Errorf("%d: Discover = %v, want a refused redirect (discovery follows only 307)", code, err)
		}
	}
}

func TestBDPMinor(t *testing.T) {
	for version, want := range map[string]string{
		"0.2.3": "0.2", "0.2.3-rc5": "0.2", "0.2.3+sha.8bbd46c8": "0.2", "1.10.0": "1.10",
	} {
		if got, err := BDPMinor(version); err != nil || got != want {
			t.Errorf("BDPMinor(%q) = %q, %v; want %q", version, got, err, want)
		}
	}
	for _, bad := range []string{"", "0.2", "0.2.x", "v0.2.3", "0.2.3.4"} {
		if _, err := BDPMinor(bad); err == nil {
			t.Errorf("BDPMinor(%q) accepted", bad)
		}
	}
}

func TestBDPNativeServerOffersNoV0(t *testing.T) {
	// chris-bot's answer to `call sys/packages/asbuilt/getContext`: a bare BDP Problem.
	const unknownRoute = `{"type":"tag:bdp.dev,2026:problem/resource-not-found","title":"resource-not-found","status":404,"code":"resource-not-found","retry":"never","detail":"Unknown action-fence route"}`
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		problemJSON(w, 404, unknownRoute)
	})
	_, err := c.GetContext(context.Background())
	var no *V0NotOfferedError
	if !errors.Is(err, ErrV0NotOffered) || !errors.As(err, &no) || no.Op != OpGetContext || no.ServerURL == "" {
		t.Fatalf("got %v, want V0NotOfferedError for getContext", err)
	}
	if strings.Contains(err.Error(), "bd serve") {
		t.Errorf("the bdp error names bd serve: %v", err)
	}

	recorded, rec := newTestClient(t, Options{Protocol: ProtocolBDP, V0NotOffered: true}, nil, func(http.ResponseWriter, *http.Request) {})
	var r Request
	r.Op, r.Method, r.Path = OpGetIssue, http.MethodGet, "/v0/beads/issues/bd-1"
	if err := recorded.Do(context.Background(), r, &apigen.Issue{}); !errors.Is(err, ErrV0NotOffered) {
		t.Fatalf("got %v, want ErrV0NotOffered", err)
	}
	if rec.count() != 0 {
		t.Fatal("a recorded not-offered service was dialed")
	}
}

func TestBDPCallAdvertised(t *testing.T) {
	for body, want := range map[string]bool{
		`{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":{"call":{"async":false}},"scope":{}}}`:  true,
		`{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":{"get":{"selector":true}},"scope":{}}}`: false,
	} {
		c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		})
		got, err := c.CallAdvertised(context.Background())
		if err != nil || got != want {
			t.Errorf("CallAdvertised = %v, %v; want %v", got, err, want)
		}
		if p := rec.at(t, 0).path; p != "/sys/capabilities" {
			t.Errorf("read %s, want /sys/capabilities", p)
		}
	}
}

func TestBDPErrorsNeverSayBdServe(t *testing.T) {
	base, _ := url.Parse("http://127.0.0.1:1")
	bdp, err := New(base, nil, Options{Protocol: ProtocolBDP})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bdp.Discover(context.Background()); err == nil || strings.Contains(err.Error(), "bd serve") || !strings.Contains(err.Error(), "BDP service") {
		t.Errorf("bdp dial error: %v", err)
	}
	var r Request
	r.Op, r.Method, r.Path = OpGetIssue, http.MethodGet, "/v0/beads/issues/bd-1"
	if err := bdp.Do(context.Background(), r, &apigen.Issue{}); err == nil || strings.Contains(err.Error(), "bd serve") {
		t.Errorf("bdp call error: %v", err)
	}
	v0, _ := New(base, nil, Options{})
	if err := v0.Do(context.Background(), r, &apigen.Issue{}); err == nil || !strings.Contains(err.Error(), "cannot reach bd serve at") {
		t.Errorf("the v0 error text changed: %v", err)
	}
}
