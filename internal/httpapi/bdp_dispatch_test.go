package httpapi

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
)

// dispatchRecorder records which operation was handed which refs, and answers
// one outcome per ref naming the operation that wrote it.
type dispatchRecorder struct {
	mu    sync.Mutex
	calls map[string][][]string
	args  map[string][]map[string]json.RawMessage
	fail  map[string]error
}

func newDispatchRecorder() *dispatchRecorder {
	return &dispatchRecorder{calls: map[string][][]string{}, args: map[string][]map[string]json.RawMessage{}, fail: map[string]error{}}
}

func (d *dispatchRecorder) op(name string) bdpPackageOp {
	return func(_ *Server, _ *http.Request, c *bdpPkgCall) (any, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.args[name] = append(d.args[name], c.args)
		if err := d.fail[name]; err != nil {
			return nil, err
		}
		if !c.has("refs") {
			return map[string]string{"by": name}, nil
		}
		var refs []bdpRef
		_ = json.Unmarshal(c.raw("refs"), &refs)
		var ids []string
		var out []any
		for _, r := range refs {
			ids = append(ids, r.ID)
			out = append(out, map[string]any{"ref": r, "status": "deleted", "reason": name})
		}
		d.calls[name] = append(d.calls[name], ids)
		return out, nil
	}
}

func (d *dispatchRecorder) argsOf(name string) []map[string]json.RawMessage {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.args[name]
}

func (d *dispatchRecorder) got(name string) [][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[name]
}

// dispatchServer serves the generic writes and three registered operations
// over a test registry: issue/issue registers issue/close for delete (as if
// it were Issue's delete), issue/bug replaces it with issue/undefer, and
// issue/issue registers issue/create and issue/update. The hierarchy is the
// scope's own (bdpSupertypes): issue/task and issue/bug refine issue/issue.
// The refs' types come from types.
func dispatchServer(t *testing.T, d *dispatchRecorder, types map[string]string) *testServer {
	t.Helper()
	reg := &bdpRegistry{
		generic: bdpGenericWrites,
		types: map[string]map[string]string{
			"issue/issue": {"create": "issue/create", "update": "issue/update", "delete": "issue/close"},
			"issue/bug":   {"delete": "issue/undefer"},
		},
		properties: map[string]map[string]string{
			"issue/create": {"title": "title", "acceptance": "acceptanceCriteria"},
			"issue/update": {"priority": "priority"},
		},
	}
	ops := map[string]bdpPackageOp{}
	for _, name := range []string{"stdlib/create", "stdlib/update", "stdlib/delete", "issue/create", "issue/update", "issue/close", "issue/undefer"} {
		ops[name] = d.op(name)
	}
	return newTestServer(t, Config{
		Protocol:    ServeProtocolBDP,
		bdpOps:      ops,
		bdpRegistry: reg,
		bdpTyper: func(_ *http.Request, refs []bdpRef) ([]string, error) {
			out := make([]string, len(refs))
			for i, r := range refs {
				out[i] = types[r.ID]
			}
			return out, nil
		},
	})
}

// dispatchTypes are the refs' types. t2's path is not kebab-case, so it is
// no type this scope hosts: paths compare exactly (core.lumen#§2.1).
var dispatchTypes = map[string]string{
	"t1": "issue/task", "t2": "issue/Task", "b1": "issue/bug", "d1": "dependency/related", "m1": "memo",
}

// outcomeBy reads one outcome's ref id, status and writer.
func outcomeBy(t *testing.T, o any) (id, status, by, code string) {
	t.Helper()
	m, _ := o.(map[string]any)
	ref, _ := m["ref"].(map[string]any)
	id, _ = ref["id"].(string)
	status, _ = m["status"].(string)
	by, _ = m["reason"].(string)
	if p, ok := m["problem"].(map[string]any); ok {
		code, _ = p["code"].(string)
	}
	return
}

// TestBDPGenericDeleteDispatchesByEffectiveRegistration: stdlib/delete groups
// its refs by each ref's effective registration, calls each registered
// operation once with refs cut to its group in order, gives the rest to the
// generic write, and answers one outcome per ref in the request's order.
func TestBDPGenericDeleteDispatchesByEffectiveRegistration(t *testing.T) {
	d := newDispatchRecorder()
	ts := dispatchServer(t, d, dispatchTypes)
	status, body := ts.bdpPkgCall(t, "stdlib/delete", "refs",
		`[{"id":"t1"},{"id":"b1"},{"id":"d1"},{"id":"x","scope":"http://elsewhere.example/v-bdp"},{"id":"t2"},{"id":"nope"}]`)
	outcomes, _ := bdpSuccessValue(t, status, body).([]any)
	if len(outcomes) != 6 {
		t.Fatalf("%d outcomes, want one per ref: %v", len(outcomes), outcomes)
	}
	want := []struct{ id, status, by, code string }{
		{"t1", "deleted", "issue/close", ""},
		{"b1", "deleted", "issue/undefer", ""},
		{"d1", "deleted", "stdlib/delete", ""},
		{"x", "failed", "", "invalid-parameter"},
		{"t2", "deleted", "stdlib/delete", ""},
		{"nope", "deleted", "stdlib/delete", ""},
	}
	for i, w := range want {
		id, st, by, code := outcomeBy(t, outcomes[i])
		if id != w.id || st != w.status || by != w.by || code != w.code {
			t.Errorf("outcome %d = %s %s by %s %s, want %+v", i, id, st, by, code, w)
		}
	}
	if got := d.got("issue/close"); !slices.EqualFunc(got, [][]string{{"t1"}}, slices.Equal) {
		t.Errorf("issue/close was handed %v, want one call with [t1]", got)
	}
	if got := d.got("issue/undefer"); !slices.EqualFunc(got, [][]string{{"b1"}}, slices.Equal) {
		t.Errorf("issue/undefer was handed %v, want one call with [b1]", got)
	}
	if got := d.got("stdlib/delete"); !slices.EqualFunc(got, [][]string{{"d1", "t2", "nope"}}, slices.Equal) {
		t.Errorf("the generic delete was handed %v, want [d1 t2 nope]", got)
	}
}

// TestBDPRegisteredDeleteHandsOnAndRefuses: a registered operation called
// directly handles its own refs and the ones that name nothing, hands a
// replacing subtype's ref on, and answers `failed` invalid-parameter for a ref
// of a type it does not write.
func TestBDPRegisteredDeleteHandsOnAndRefuses(t *testing.T) {
	d := newDispatchRecorder()
	ts := dispatchServer(t, d, dispatchTypes)
	status, body := ts.bdpPkgCall(t, "issue/close", "refs", `[{"id":"b1"},{"id":"m1"},{"id":"t1"},{"id":"nope"}]`)
	outcomes, _ := bdpSuccessValue(t, status, body).([]any)
	want := []struct{ id, status, by, code string }{
		{"b1", "deleted", "issue/undefer", ""},
		{"m1", "failed", "", "invalid-parameter"},
		{"t1", "deleted", "issue/close", ""},
		{"nope", "deleted", "issue/close", ""},
	}
	if len(outcomes) != len(want) {
		t.Fatalf("outcomes %v", outcomes)
	}
	for i, w := range want {
		id, st, by, code := outcomeBy(t, outcomes[i])
		if id != w.id || st != w.status || by != w.by || code != w.code {
			t.Errorf("outcome %d = %s %s by %s %s, want %+v", i, id, st, by, code, w)
		}
	}
	if got := d.got("issue/close"); !slices.EqualFunc(got, [][]string{{"t1", "nope"}}, slices.Equal) {
		t.Errorf("issue/close was handed %v", got)
	}
}

// TestBDPDispatchGroupFaultSettlesOnlyItsRefs: nothing is atomic across refs,
// so a registered operation that faults settles its own refs `failed` with
// the Problem and leaves the other groups' outcomes standing.
func TestBDPDispatchGroupFaultSettlesOnlyItsRefs(t *testing.T) {
	d := newDispatchRecorder()
	d.fail["issue/close"] = storage.ErrNotFound
	ts := dispatchServer(t, d, dispatchTypes)
	status, body := ts.bdpPkgCall(t, "stdlib/delete", "refs", `[{"id":"t1"},{"id":"d1"}]`)
	outcomes, _ := bdpSuccessValue(t, status, body).([]any)
	if id, st, _, code := outcomeBy(t, outcomes[0]); id != "t1" || st != "failed" || code != "resource-not-found" {
		t.Errorf("t1 = %s %s %s, want failed resource-not-found", id, st, code)
	}
	if id, st, by, _ := outcomeBy(t, outcomes[1]); id != "d1" || st != "deleted" || by != "stdlib/delete" {
		t.Errorf("d1 = %s %s by %s", id, st, by)
	}
}

// TestBDPGenericUpdatePassesEveryOtherArgumentUnchanged: the registered
// update is called with every argument but refs as the caller gave it.
func TestBDPGenericUpdatePassesEveryOtherArgumentUnchanged(t *testing.T) {
	d := newDispatchRecorder()
	ts := dispatchServer(t, d, dispatchTypes)
	status, body := ts.bdpPkgCall(t, "stdlib/update",
		"refs", `[{"id":"t1"},{"id":"d1"}]`, "set", `{"title":"x"}`, "ifRevision", `"r7"`)
	bdpSuccessValue(t, status, body)
	for _, op := range []string{"issue/update", "stdlib/update"} {
		calls := d.argsOf(op)
		if len(calls) != 1 {
			t.Fatalf("%s called %d times", op, len(calls))
		}
		if string(calls[0]["set"]) != `{"title":"x"}` || string(calls[0]["ifRevision"]) != `"r7"` {
			t.Errorf("%s got %v", op, calls[0])
		}
	}
}

// TestBDPGenericCreateRunsTheTypesCreate: stdlib/create runs the registered
// create of its type (or a supertype's), with the arguments unchanged, and
// the generic create for a type with none, a path that is not the exact
// kebab-case one included.
func TestBDPGenericCreateRunsTheTypesCreate(t *testing.T) {
	d := newDispatchRecorder()
	ts := dispatchServer(t, d, dispatchTypes)
	for typ, want := range map[string]string{"issue/task": "issue/create", "issue/issue": "issue/create", "ISSUE/Bug": "stdlib/create", "issue/Task": "stdlib/create", "issue": "stdlib/create", "memo": "stdlib/create"} {
		status, body := ts.bdpPkgCall(t, "stdlib/create", "type", `"`+typ+`"`, "body", `{"title":"a"}`)
		got, _ := bdpSuccessValue(t, status, body).(map[string]any)
		if got["by"] != want {
			t.Errorf("create of %s ran %v, want %s", typ, got["by"], want)
		}
	}
	unchanged := false
	for _, args := range d.argsOf("issue/create") {
		if string(args["body"]) == `{"title":"a"}` && string(args["type"]) == `"issue/task"` {
			unchanged = true
		}
	}
	if !unchanged {
		t.Errorf("issue/create got %v, want the arguments unchanged", d.argsOf("issue/create"))
	}
}

// TestBDPTypedParameterAndMemberCollide: giving a typed parameter and the
// generic record's member for the same property is invalid-parameter, on a
// direct call and through dispatch, and on a create as on an update.
func TestBDPTypedParameterAndMemberCollide(t *testing.T) {
	d := newDispatchRecorder()
	ts := dispatchServer(t, d, dispatchTypes)

	status, body := ts.bdpPkgCall(t, "issue/create", "title", `"a"`, "body", `{"title":"b"}`)
	p := bdpFaultProblem(t, body)
	if status != http.StatusBadRequest || p["code"] != "invalid-parameter" || !strings.Contains(p["detail"].(string), "body.title") {
		t.Errorf("issue/create title + body.title: %d %v", status, p)
	}
	// The parameter's property, not its name, is what collides.
	status, body = ts.bdpPkgCall(t, "issue/create", "acceptance", `"a"`, "body", `{"acceptanceCriteria":"b"}`)
	if p := bdpFaultProblem(t, body); status != http.StatusBadRequest || p["code"] != "invalid-parameter" {
		t.Errorf("acceptance + body.acceptanceCriteria: %d %v", status, p)
	}
	// One or the other is fine.
	status, body = ts.bdpPkgCall(t, "issue/create", "title", `"a"`, "body", `{"description":"b"}`)
	bdpSuccessValue(t, status, body)

	status, body = ts.bdpPkgCall(t, "issue/update", "refs", `[{"id":"t1"}]`, "priority", `1`, "set", `{"priority":2}`)
	if p := bdpFaultProblem(t, body); status != http.StatusBadRequest || p["code"] != "invalid-parameter" {
		t.Errorf("issue/update priority + set.priority: %d %v", status, p)
	}
}

// TestBDPRegisteredCreateRefusesAnotherType: a registered create called
// directly with a `type` it does not handle is invalid-parameter.
func TestBDPRegisteredCreateRefusesAnotherType(t *testing.T) {
	d := newDispatchRecorder()
	ts := dispatchServer(t, d, dispatchTypes)
	status, body := ts.bdpPkgCall(t, "issue/create", "type", `"memo"`, "title", `"a"`)
	if p := bdpFaultProblem(t, body); status != http.StatusBadRequest || p["code"] != "invalid-parameter" {
		t.Errorf("issue/create of a memo: %d %v", status, p)
	}
	status, body = ts.bdpPkgCall(t, "issue/create", "type", `"issue/task"`, "title", `"a"`)
	if got, _ := bdpSuccessValue(t, status, body).(map[string]any); got["by"] != "issue/create" {
		t.Errorf("issue/create of a task ran %v", got)
	}
}

// TestBDPEffectiveRegistration pins the lookup: the type's own
// registration, else its nearest supertype's along its refines chain, with
// paths compared exactly. A path prefix is not a supertype.
func TestBDPEffectiveRegistration(t *testing.T) {
	refines := map[string][]string{
		"issue/task":       {"issue/issue"},
		"issue/bug":        {"issue/issue"},
		"issue/critical":   {"issue/bug", "issue/issue"},
		"issue/bug/nested": nil,
	}
	g := bdpRegistry{
		types: map[string]map[string]string{
			"issue/issue": {"update": "issue/update"},
			"issue/bug":   {"update": "bug/update"},
		},
		supertypes: func(typ string) []string { return refines[typ] },
	}
	for typ, want := range map[string]string{
		"issue/issue": "issue/update", "issue/task": "issue/update", "issue/bug": "bug/update",
		"issue/critical": "bug/update", "issue/bug/nested": "", "Issue/Bug": "", "issue/Task": "",
		"issue": "", "": "", "memo/issue": "",
	} {
		if got := g.effective(typ, "update"); got != want {
			t.Errorf("effective(%q) = %q, want %q", typ, got, want)
		}
	}
	if got := g.effective("issue/task", "delete"); got != "" {
		t.Errorf("no type registers delete, got %q", got)
	}
	if !g.isSubtypeOf("issue/critical", "issue/issue") || g.isSubtypeOf("issue/bug/nested", "issue/bug") {
		t.Error("isSubtypeOf follows the refines chain, never the path")
	}
}

// TestBDPSupertypesAreTheScopes: every issue type this scope hosts refines
// issue/issue, and nothing else does; the root refines nothing.
func TestBDPSupertypesAreTheScopes(t *testing.T) {
	for typ, want := range map[string][]string{
		"issue/task": {"issue/issue"}, "issue/my-type": {"issue/issue"}, "issue/issue": nil,
		"issue/Task": nil, "issue/a/b": nil, "issue/": nil, "issue": nil, "memo/x": nil,
	} {
		if got := bdpSupertypes(typ); !slices.Equal(got, want) {
			t.Errorf("bdpSupertypes(%q) = %v, want %v", typ, got, want)
		}
	}
	if got := bdpIssueTypePath("task"); got != "issue/task" {
		t.Errorf("bdpIssueTypePath(task) = %q", got)
	}
	if got := bdpIssueTypePath(""); got != "issue/issue" {
		t.Errorf("bdpIssueTypePath(\"\") = %q", got)
	}
}
