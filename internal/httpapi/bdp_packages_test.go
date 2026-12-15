package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// bdpPkgCallRaw POSTs a Request to a package operation and returns the
// status and the decoded body.
func (ts *testServer) bdpPkgCallRaw(t *testing.T, path, body string) (int, map[string]any) {
	t.Helper()
	resp, err := ts.client.Post(ts.base+BDPMountPath+"/"+bdpPackagePrefix+path+"/-/call", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("call %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("call %s: body is not JSON: %v\n%s", path, err, raw)
	}
	return resp.StatusCode, out
}

// bdpPkgCall calls path with the arguments given as name/JSON pairs.
func (ts *testServer) bdpPkgCall(t *testing.T, path string, args ...string) (int, map[string]any) {
	t.Helper()
	if len(args)%2 != 0 {
		t.Fatal("args are name/value pairs")
	}
	var parts []string
	for i := 0; i < len(args); i += 2 {
		parts = append(parts, fmt.Sprintf(`{"name":%q,"value":%s}`, args[i], args[i+1]))
	}
	return ts.bdpPkgCallRaw(t, path, `{"arguments":[`+strings.Join(parts, ",")+`]}`)
}

// bdpSuccessValue is a Reply's success value; it fails the test otherwise.
func bdpSuccessValue(t *testing.T, status int, body map[string]any) any {
	t.Helper()
	outcome, _ := body["outcome"].(map[string]any)
	if status != http.StatusOK || outcome["kind"] != "success" {
		t.Fatalf("want a 200 success Reply, got %d %v", status, body)
	}
	return outcome["value"]
}

// bdpFaultProblem is a Reply's fault Problem; it fails the test otherwise.
func bdpFaultProblem(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	outcome, _ := body["outcome"].(map[string]any)
	if outcome["kind"] != "fault" {
		t.Fatalf("want a fault Reply, got %v", body)
	}
	p, _ := outcome["problem"].(map[string]any)
	return p
}

// echoOp answers with the arguments it was bound, by name.
func echoOp(_ *Server, _ *http.Request, c *bdpPkgCall) (any, error) {
	out := map[string]json.RawMessage{}
	for k, v := range c.args {
		out[k] = v
	}
	return out, nil
}

// TestBDPPackageOpsAreRoutedFromTheCatalog: a served catalog operation answers
// at its member address with the Reply its implementation gives; a catalog
// operation this build does not serve, and a path the catalog does not
// declare, are Core's unrouted resource-not-found.
func TestBDPPackageOpsAreRoutedFromTheCatalog(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, bdpOps: map[string]bdpPackageOp{
		"stdlib/show":    echoOp,
		"issue/dep/list": echoOp,
	}})

	status, body := ts.bdpPkgCall(t, "stdlib/show", "refs", `[{"id":"bd-1"}]`)
	got, _ := bdpSuccessValue(t, status, body).(map[string]any)
	if refs, _ := got["refs"].([]any); len(refs) != 1 {
		t.Errorf("stdlib/show got %v, want its refs bound", got)
	}
	if body["callId"] == "" || body["cause"] != body["callId"] {
		t.Errorf("a call naming no cause is its own cause: %v", body)
	}

	// A nested member path is one mount too.
	status, body = ts.bdpPkgCall(t, "issue/dep/list", "direction", `"down"`)
	bdpSuccessValue(t, status, body)

	for _, path := range []string{"issue/ready", "stdlib/nosuch", "nosuch/show"} {
		status, body := ts.bdpPkgCall(t, path)
		if status != http.StatusNotFound || body["code"] != "resource-not-found" {
			t.Errorf("%s: %d %v, want 404 resource-not-found", path, status, body)
		}
	}
}

// TestBDPPackageMountsPanicOnAnUndeclaredOperation: an implementation the
// catalog does not declare is a build defect, not a silent extra route.
func TestBDPPackageMountsPanicOnAnUndeclaredOperation(t *testing.T) {
	s := &Server{cfg: Config{Protocol: ServeProtocolBDP, bdpOps: map[string]bdpPackageOp{"stdlib/nosuch": echoOp}}}
	defer func() {
		if recover() == nil {
			t.Error("mounting an operation the catalog does not declare did not panic")
		}
	}()
	s.bdpPackageMounts()
}

// TestBDPPackageArgumentsAreBoundToTheCatalog: each argument is checked
// against the operation's declared parameters and their types, and a call
// that cannot be bound is a bare invalid-parameter Problem: the operation
// never runs.
func TestBDPPackageArgumentsAreBoundToTheCatalog(t *testing.T) {
	var mu sync.Mutex
	ran := 0
	counting := func(s *Server, r *http.Request, c *bdpPkgCall) (any, error) {
		mu.Lock()
		ran++
		mu.Unlock()
		return []any{}, nil
	}
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, bdpOps: map[string]bdpPackageOp{
		"stdlib/label/add": counting,
		"stdlib/count":     counting,
	}})
	base := ts.base + BDPMountPath
	for _, tc := range []struct {
		name, path string
		args       []string
		want       string
	}{
		{"undeclared argument", "stdlib/label/add", []string{"refs", `[{"id":"a"}]`, "labels", `["x"]`, "colour", `"red"`}, `declares no parameter "colour"`},
		{"missing required", "stdlib/label/add", []string{"refs", `[{"id":"a"}]`}, `requires argument "labels"`},
		{"wrong type", "stdlib/label/add", []string{"refs", `"a"`, "labels", `["x"]`}, `argument "refs" is not a [ ref<any> ]`},
		{"wrong item type", "stdlib/label/add", []string{"refs", `[{"id":"a"}]`, "labels", `[1]`}, `/0`},
		{"repeat", "stdlib/label/add", []string{"refs", `[{"id":"a"}]`, "labels", `["x"]`, "labels", `["y"]`}, `given more than once`},
		{"another scope", "stdlib/count", []string{"scope", `"http://elsewhere.example/v-bdp"`}, `answers only for itself`},
	} {
		status, body := ts.bdpPkgCall(t, tc.path, tc.args...)
		if status != http.StatusBadRequest || body["code"] != "invalid-parameter" {
			t.Errorf("%s: %d %v, want 400 invalid-parameter", tc.name, status, body)
			continue
		}
		if detail, _ := body["detail"].(string); !strings.Contains(detail, tc.want) {
			t.Errorf("%s: detail %q, want it to say %q", tc.name, detail, tc.want)
		}
	}
	mu.Lock()
	if ran != 0 {
		t.Errorf("an unbindable call ran its operation %d times", ran)
	}
	mu.Unlock()

	// A required Scope may be omitted (this scope), given null, or given as
	// this scope's own base URL.
	for _, args := range [][]string{nil, {"scope", `null`}, {"scope", `"` + base + `"`}} {
		status, body := ts.bdpPkgCall(t, "stdlib/count", args...)
		bdpSuccessValue(t, status, body)
	}

	// The envelope's own refusals are the asbuilt call's.
	status, body := ts.bdpPkgCallRaw(t, "stdlib/count", `{"arguments":[],"async":true}`)
	if status != http.StatusBadRequest || body["code"] != "invalid-parameter" {
		t.Errorf("async: %d %v", status, body)
	}
	status, body = ts.bdpPkgCallRaw(t, "stdlib/count", `{}`)
	if status != http.StatusBadRequest || body["code"] != "malformed-request" {
		t.Errorf("no arguments: %d %v", status, body)
	}
}

// TestBDPPackageErrorsFaultAtCoreCodes: an implementation's error is the
// Reply's fault, at the Core code its meaning maps to.
func TestBDPPackageErrorsFaultAtCoreCodes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
		v0     string
	}{
		{"miss", storage.ErrNotFound, 404, "resource-not-found", "not_found"},
		{"occupied id", issueops.ErrAlreadyExists, 409, "identity-taken", ""},
		{"stale revision", issueops.ErrVersionMismatch, 412, "revision-mismatch", ""},
		{"cycle", issueops.ErrDependencyCycle, 400, "validation-failed", ""},
		{"invalid", fmt.Errorf("%w: title is blank", issueops.ErrValidation), 400, "invalid-parameter", ""},
		{"dependents", issueops.ErrDependentsOutsideRequest, 409, "referential-integrity", ""},
		{"own code", bdpFail("referential-integrity", "a dependent remains"), 409, "referential-integrity", ""},
		{"internal", fmt.Errorf("disk on fire"), 503, "temporarily-unavailable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestServer(t, Config{Protocol: ServeProtocolBDP, bdpOps: map[string]bdpPackageOp{
				"stdlib/count": func(*Server, *http.Request, *bdpPkgCall) (any, error) { return nil, tc.err },
			}})
			status, body := ts.bdpPkgCall(t, "stdlib/count")
			p := bdpFaultProblem(t, body)
			if status != tc.status || p["code"] != tc.code || p["status"] != float64(tc.status) {
				t.Fatalf("%d %v, want %d %s", status, p, tc.status, tc.code)
			}
			if p["type"] != bdpProblemTypePrefix+tc.code {
				t.Errorf("type = %v", p["type"])
			}
			v0, _ := p["v0"].(map[string]any)
			if tc.v0 == "" && v0 != nil {
				t.Errorf("v0 = %v, want none", v0)
			}
			if tc.v0 != "" && v0["code"] != tc.v0 {
				t.Errorf("v0 = %v, want code %s", v0, tc.v0)
			}
		})
	}
}

// TestBDPStateRefusalIsTheCallsFailure: a refusal because of the issue's
// state is not a failed guard (412) but the operation's own failure: a
// single-target call answers 409 with a failure Reply carrying the failure
// code, and bd's own problem beside it (asdesired, "A refusal because of the
// issue's state is the operation's own failure, not 412").
func TestBDPStateRefusalIsTheCallsFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
		v0   string
	}{
		{"open children", issueops.ErrCloseOpenChildren, "not-closable", "not_closable"},
		{"claimed", issueops.ErrAlreadyClaimed, "already-claimed", "already_claimed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestServer(t, Config{Protocol: ServeProtocolBDP, bdpOps: map[string]bdpPackageOp{
				"stdlib/count": func(*Server, *http.Request, *bdpPkgCall) (any, error) { return nil, tc.err },
			}})
			status, body := ts.bdpPkgCall(t, "stdlib/count")
			outcome, _ := body["outcome"].(map[string]any)
			failure, _ := outcome["error"].(map[string]any)
			if status != http.StatusConflict || outcome["kind"] != "failure" || failure["code"] != tc.code {
				t.Fatalf("%d %v, want 409 failure %s", status, body, tc.code)
			}
			if v0, _ := failure["v0"].(map[string]any); v0["code"] != tc.v0 {
				t.Errorf("v0 = %v, want code %s", failure["v0"], tc.v0)
			}
		})
	}
}

// TestBDPStateRefusalIsTheRefsOutcome: in an operation that answers one
// outcome per ref, a state refusal is that ref's `blocked` outcome, its
// reason the failure code; any other error stays `failed` with its Problem.
func TestBDPStateRefusalIsTheRefsOutcome(t *testing.T) {
	ref := json.RawMessage(`{"id":"bd-1"}`)
	blocked, _ := json.Marshal(bdpFailedOutcome(ref, issueops.ErrCloseOpenChildren))
	var got map[string]any
	_ = json.Unmarshal(blocked, &got)
	if got["status"] != "blocked" || got["reason"] != "not-closable" || got["problem"] != nil {
		t.Errorf("state refusal outcome = %s, want blocked with reason not-closable", blocked)
	}
	failed, _ := json.Marshal(bdpFailedOutcome(ref, storage.ErrNotFound))
	got = nil
	_ = json.Unmarshal(failed, &got)
	if p, _ := got["problem"].(map[string]any); got["status"] != "failed" || p["code"] != "resource-not-found" {
		t.Errorf("miss outcome = %s, want failed resource-not-found", failed)
	}
}

func TestBDPAsdesiredPing(t *testing.T) {
	store := newBDPMemStore()
	ts := bdpCoreServer(t, store)
	status, body := ts.bdpPkgCall(t, "ops/ping")
	report, _ := bdpSuccessValue(t, status, body).(map[string]any)
	if report["status"] != "ok" || len(store.lists) != 1 || store.lists[0].Limit == nil || *store.lists[0].Limit != 1 {
		t.Fatalf("expected a bounded health probe, got %v with %v", report, store.lists)
	}
}

func TestBDPAsdesiredLabelEdit(t *testing.T) {
	for _, tc := range []struct {
		verb, change string
		changed      bool
	}{
		{"add", "added", true}, {"remove", "removed", true}, {"add", "unchanged", false}, {"remove", "unchanged", false},
	} {
		t.Run(tc.verb+"/"+tc.change, func(t *testing.T) {
			lc := &roleLifecycle{updateResult: issueops.UpdateResult{Issue: &issueops.Issue{ID: "bd-a"}, Changed: tc.changed}}
			ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Lifecycle: lc}))
			status, body := ts.bdpPkgCall(t, "stdlib/label/"+tc.verb, "refs", `[{"id":"bd-a"}]`, "labels", `["blue"]`)
			values := bdpSuccessValue(t, status, body).([]any)
			reqs := lc.updateRequests()
			if len(reqs) != 1 || reqs[0].IssueID != "bd-a" || reqs[0].Actor != bdpDefaultActor || len(values) != 1 {
				t.Fatalf("requests %v, values %v", reqs, values)
			}
			patch := reqs[0].Patch.Labels
			add, remove := patch.Add, patch.Remove
			if tc.verb == "remove" {
				add, remove = remove, add
			}
			row := values[0].(map[string]any)
			if len(add) != 1 || add[0] != "blue" || len(remove) != 0 || row["change"] != tc.change || row["label"] != "blue" || row["target"].(map[string]any)["id"] != "bd-a" {
				t.Fatalf("patch %v, result %v", patch, row)
			}
		})
	}
}

func TestBDPAsdesiredWriteRefusals(t *testing.T) {
	lc, comments := &roleLifecycle{}, &roleCommenter{}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Lifecycle: lc, Commenter: comments}))
	for _, tc := range []struct{ refs, labels string }{
		{`[{"id":"bd-a"},{"id":"bd-b"}]`, `["blue"]`},
		{`[{"id":"bd-a","rev":"old"}]`, `["blue"]`},
		{`[{"id":"bd-a"}]`, `["blue","green"]`},
		{`[{"id":"bd-a"}]`, `["provides:service"]`},
		{`[{"id":"bd-a"}]`, `[""]`},
	} {
		_, body := ts.bdpPkgCall(t, "stdlib/label/add", "refs", tc.refs, "labels", tc.labels)
		code := bdpFaultProblem(t, body)["code"]
		if code != "capability-not-supported" && code != "invalid-parameter" {
			t.Errorf("unexpected refusal %v", body)
		}
	}
	_, body := ts.bdpPkgCall(t, "stdlib/comment", "target", `{"id":"bd-a"}`, "body", `"hello"`)
	if bdpFaultProblem(t, body)["code"] != "invalid-parameter" {
		t.Errorf("accepted unsigned comment: %v", body)
	}
	if len(lc.updateRequests()) != 0 || len(comments.commentRequests()) != 0 {
		t.Fatal("refused operation reached storage")
	}
}

type countedSettings struct {
	*roleSettings
	removed bool
}

func (*countedSettings) ReportsSettingRemoval() bool { return true }

func (s *countedSettings) UnsetSetting(ctx context.Context, req issueops.UnsetSettingRequest) (issueops.UnsetSettingResult, error) {
	result, err := s.roleSettings.UnsetSetting(ctx, req)
	result.Removed = &s.removed
	return result, err
}

func TestBDPAsdesiredConfigUnset(t *testing.T) {
	base := &roleSettings{}
	legacy := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Settings: base}))
	_, body := legacy.bdpPkgCall(t, "ops/config/unset", "key", "\"custom.a\"")
	if bdpFaultProblem(t, body)["code"] != "capability-not-supported" || len(base.unsetRequests()) != 0 {
		t.Fatalf("uncounted removal must refuse before writing: %v", body)
	}
	for _, removed := range []bool{true, false} {
		settings := &countedSettings{roleSettings: &roleSettings{}, removed: removed}
		ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Settings: settings}))
		for _, key := range []string{"", "issue_prefix", "beads.role", "versioned-history.enabled", "github.token", "kv.memory.example", "dolt.debug", "a\nb", " Mixed "} {
			_, body := ts.bdpPkgCall(t, "ops/config/unset", "key", fmt.Sprintf("%q", key))
			if bdpFaultProblem(t, body)["code"] != "capability-not-supported" {
				t.Fatalf("accepted %q: %v", key, body)
			}
		}
		status, body := ts.bdpPkgCall(t, "ops/config/unset", "key", "\"custom.a\"")
		v := bdpSuccessValue(t, status, body).(map[string]any)
		reqs := settings.unsetRequests()
		if len(reqs) != 1 || reqs[0].Key != "custom.a" || v["key"] != "custom.a" || v["removed"] != removed {
			t.Fatalf("removed=%t: requests=%v result=%v", removed, reqs, v)
		}
	}
}

func TestBDPAsdesiredConfigSet(t *testing.T) {
	settings := &roleSettings{stored: "stored"}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBoth, Settings: settings}))
	for _, key := range []string{"", "beads.role", "kv.private", "kv.memory.example", "issue_prefix", "issue-prefix", "no-db", "versioned-history.enabled", "storage-class.test", "github.token", "custom.secret", "mail.delegate", "git.author", "dolt.debug"} {
		_, body := ts.bdpPkgCall(t, "ops/config/set", "key", fmt.Sprintf("%q", key), "value", `"x"`)
		if bdpFaultProblem(t, body)["code"] != "capability-not-supported" {
			t.Errorf("accepted %q: %v", key, body)
		}
	}
	for _, args := range [][]string{{"value", `""`}, {"value", `"x"`, "forceGitTracked", "true"}} {
		_, body := ts.bdpPkgCall(t, "ops/config/set", append([]string{"key", `"custom.a"`}, args...)...)
		if bdpFaultProblem(t, body)["code"] != "capability-not-supported" {
			t.Errorf("accepted %v", args)
		}
	}
	if n := len(settings.setRequests()); n != 0 {
		t.Fatalf("%d writes for unsupported settings", n)
	}
	status, body := ts.bdpPkgCall(t, "ops/config/set", "key", `"custom.a"`, "value", `"requested"`)
	v := bdpSuccessValue(t, status, body).(map[string]any)
	reqs := settings.setRequests()
	if len(reqs) != 1 || reqs[0].Key != "custom.a" || reqs[0].Value != "requested" || v["key"] != "custom.a" || v["value"] != "stored" {
		t.Fatalf("writes %v, result %v", reqs, v)
	}
}

func TestBDPAsdesiredConfigDisclosure(t *testing.T) {
	settings := &roleSettings{value: "do-not-disclose", settings: map[string]string{"issue_prefix": "bd", "github.token": "do-not-disclose"}}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBoth, Settings: settings}))
	for _, path := range []string{"ops/config/get", "ops/config/list"} {
		var args []string
		if path == "ops/config/get" {
			args = []string{"key", `"github.token"`}
		}
		_, body := ts.bdpPkgCall(t, path, args...)
		if strings.Contains(fmt.Sprint(body), "do-not-disclose") || bdpFaultProblem(t, body)["code"] != "capability-not-supported" {
			t.Fatalf("%s must withhold the whole result", path)
		}
	}
}

func TestBDPTypes(t *testing.T) {
	ts := newTestServer(t, rolesConfig(Config{
		Protocol: ServeProtocolBoth,
		CustomTypes: func(context.Context) ([]string, error) {
			return []string{"review-note", "alert"}, nil
		},
	}))
	status, body := ts.bdpPkgCall(t, "stdlib/types")
	value := bdpSuccessValue(t, status, body)
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	catalog := bdpCatalog()
	if err := catalog.ValidateType(catalog.Op("stdlib/types").Returns, raw); err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Type       string
		Supertypes []string
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	n := len(rows)
	if n != len(bdpIssueSubtypes)+3 || rows[0].Type != "issue/issue" ||
		rows[n-2].Type != "issue/review-note" || rows[n-1].Type != "issue/alert" {
		t.Fatalf("expected issue root, built-ins and ordered custom types: %s", raw)
	}
	for _, row := range rows[1:] {
		if len(row.Supertypes) != 1 || row.Supertypes[0] != "issue/issue" {
			t.Errorf("wrong issue refinement: %v", row)
		}
	}
}

func TestBDPTypesProviderAndSections(t *testing.T) {
	p := &fakeProvider{readConfig: emptyConfig{}}
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Provider: p})
	_, body := ts.bdpPkgCall(t, "stdlib/types", "sections", "true")
	if bdpFaultProblem(t, body)["code"] != "invalid-parameter" || len(p.openedUOWs()) != 0 {
		t.Fatalf("expected sections refusal before reading config: %v", body)
	}
	status, body := ts.bdpPkgCall(t, "stdlib/types")
	bdpSuccessValue(t, status, body)
	if len(p.openedUOWs()) != 1 {
		t.Fatal("expected a single configuration read")
	}
}

func TestBDPTypesRefusesLossyName(t *testing.T) {
	ts := newTestServer(t, rolesConfig(Config{
		Protocol: ServeProtocolBoth,
		CustomTypes: func(context.Context) ([]string, error) {
			return []string{"Review_Note"}, nil
		},
	}))
	_, body := ts.bdpPkgCall(t, "stdlib/types")
	if bdpFaultProblem(t, body)["code"] != "capability-not-supported" {
		t.Fatalf("expected refusal, not a renamed type: %v", body)
	}
}
