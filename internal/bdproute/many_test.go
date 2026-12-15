package bdproute

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// batching is a store whose standard library has batch and deleteMany.
func batching(t *testing.T) Profile {
	return NewProfile("batching", caps(t, `{"call":{},"get":{},"create":{},"put":{},"patch":{"ifRevision":true,"precondition":true},
		"delete":{"cascade":true,"precondition":true}}`),
		true, []Member{{AuthorityStdlib, "reflect"}, {AuthorityStdlib, "batch"}, {AuthorityStdlib, "deleteMany"}})
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Several ids in one update are one atomic batch where the service
// reflects batch, stdlib/updateResource (an earlier name of stdlib/update)
// where it reflects only that, and refused
// where it reflects neither.
func TestChooseUpdateOfSeveralIDs(t *testing.T) {
	plan, err := BuildPlan("update", []string{"title"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if r := Choose(plan, batching(t)); r.Carrier != "call batch" || len(r.Refused) != 0 {
		t.Errorf("with batch: carrier %q, refused %q; want call batch", r.Carrier, r.Refused)
	}
	if r := Choose(plan, stage2(t)); r.Carrier != "call stdlib/updateResource" {
		t.Errorf("with updateResource and no batch: carrier %q, want call stdlib/updateResource", r.Carrier)
	}
	r := Choose(plan, store(t))
	if len(r.Refused) != 1 || !strings.Contains(r.Refused[0], "batch") || !strings.Contains(r.Refused[0], "stdlib/update") {
		t.Errorf("with neither: %q, want one refusal naming batch and stdlib/update", r.Refused)
	}
	// A label change beside several ids is not one patch each.
	labeled, err := BuildPlan("update", []string{"add-label"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if r := Choose(labeled, batching(t)); r.Carrier == "call batch" {
		t.Errorf("update --add-label of two ids was routed to batch: %+v", r)
	}
	// One id stays one patch.
	one, _ := BuildPlan("update", []string{"title"}, 1)
	if r := Choose(one, batching(t)); r.Carrier != "patch" {
		t.Errorf("one id: carrier %q, want patch", r.Carrier)
	}
}

// Each item names its primitive and gives its inputs under the names
// Core's declaration gives the parameters; the target is `resource`.
func TestBatchItems(t *testing.T) {
	for _, tc := range []struct {
		name string
		item BatchItem
		want string
	}{
		{"patch", PatchItem("1", Request{ID: "a/b", Patch: []PatchOp{{"op": "add", "path": "/body/title", "value": "T"}}, IfRevision: "r1"}),
			`{"id":"1","op":"patch","arguments":[{"name":"resource","value":{"id":"a/b"}},{"name":"patch","value":[{"op":"add","path":"/body/title","value":"T"}]},{"name":"ifRevision","value":"r1"}]}`},
		{"create", CreateItem("7", Request{Type: "issue/task", Body: map[string]any{"title": "T"}}),
			`{"id":"7","op":"create","arguments":[{"name":"type","value":"issue/task"},{"name":"body","value":{"title":"T"}}]}`},
		{"create at an id", CreateItem("7", Request{Type: "issue/task", RequestedID: "bd-9", Body: map[string]any{"title": "T"}}),
			`{"id":"7","op":"create","arguments":[{"name":"requestedId","value":{"kind":"exact","value":"bd-9"}},{"name":"type","value":"issue/task"},{"name":"body","value":{"title":"T"}}]}`},
		{"put", PutItem("2", "labels/a/x", TypeLabel, map[string]any{"name": "x"}),
			`{"id":"2","op":"put","arguments":[{"name":"resource","value":{"id":"labels/a/x"}},{"name":"type","value":"stdlib/Label"},{"name":"body","value":{"name":"x"}}]}`},
		{"delete", DeleteItem("3", "labels/a/x", nil),
			`{"id":"3","op":"delete","arguments":[{"name":"resource","value":{"id":"labels/a/x"}}]}`},
		{"guarded delete", DeleteItem("3", "labels/a/x", []Condition{{"kind": "has", "field": []string{"body", "name"}}}),
			`{"id":"3","op":"delete","arguments":[{"name":"resource","value":{"id":"labels/a/x"}},{"name":"precondition","value":[{"field":["body","name"],"kind":"has"}]}]}`},
	} {
		if got := asJSON(t, tc.item); got != tc.want {
			t.Errorf("%s item:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
}

// An update of several ids lowers to one patch item for each distinct id,
// labeled by place, in one atomic batch. One revision cannot guard several
// resources.
func TestLowerUpdateMany(t *testing.T) {
	in := Input{Command: "update", IDs: []string{"a", "b", "a"}, Flags: map[string][]string{"title": {"T"}}, Now: lowerNow}
	req, err := LowerUpdateMany(in, batching(t))
	if err != nil {
		t.Fatal(err)
	}
	const patch = `{"name":"patch","value":[{"op":"add","path":"/body/title","value":"T"}]}`
	want := `{"primitive":"call","operation":"batch","items":[` +
		`{"id":"1","op":"patch","arguments":[{"name":"resource","value":{"id":"a"}},` + patch + `]},` +
		`{"id":"2","op":"patch","arguments":[{"name":"resource","value":{"id":"b"}},` + patch + `]}],"atomic":true}`
	if got := asJSON(t, req); got != want {
		t.Errorf("update of a, b, a:\n got %s\nwant %s", got, want)
	}

	in.Flags["if-revision"] = []string{"r1"}
	var refused *RefusalError
	if _, err := LowerUpdateMany(in, batching(t)); !errors.As(err, &refused) || !strings.Contains(refused.Reason, "--if-revision") {
		t.Errorf("update of two ids with --if-revision: %v, want a refusal naming the flag", err)
	}
}

// A delete of several ids lowers to one stdlib/delete. Without --force it
// is delete's own dry run, as bd delete previews natively; --force is the
// delete, with cascade where the service's delete takes it.
func TestLowerDeleteMany(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pr    Profile
		flags map[string][]string
		want  string
	}{
		{"a preview", batching(t), nil, `{"primitive":"call","dryRun":true,"operation":"stdlib/delete","refs":["a","b"]}`},
		{"--dry-run", batching(t), map[string][]string{"dry-run": {"true"}}, `{"primitive":"call","dryRun":true,"operation":"stdlib/delete","refs":["a","b"]}`},
		{"--force", batching(t), map[string][]string{"force": {"true"}}, `{"primitive":"call","cascade":true,"operation":"stdlib/delete","refs":["a","b"]}`},
		{"--force without delete.cascade", stage2(t), map[string][]string{"force": {"true"}}, `{"primitive":"call","operation":"stdlib/delete","refs":["a","b"]}`},
	} {
		req, err := LowerDeleteMany(Input{Command: "delete", IDs: []string{"a", "b", "a"}, Flags: tc.flags, Now: lowerNow}, tc.pr)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got := asJSON(t, req); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
	var refused *RefusalError
	if _, err := LowerDeleteMany(Input{Command: "delete", IDs: []string{"a", "b"}, Flags: map[string][]string{"if-revision": {"r1"}}}, batching(t)); !errors.As(err, &refused) {
		t.Errorf("delete of two ids with --if-revision: %v, want a refusal", err)
	}
}
