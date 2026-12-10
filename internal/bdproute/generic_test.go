package bdproute

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestKVID(t *testing.T) {
	id, err := KVID("mail.dog.flag")
	if err != nil || id != "kv/mail.dog.flag" {
		t.Errorf("KVID = %q, %v; want kv/mail.dog.flag", id, err)
	}
	if key, ok := KVKey(id); !ok || key != "mail.dog.flag" {
		t.Errorf("KVKey(%q) = %q, %v", id, key, ok)
	}
	for _, id := range []string{"kv/", "issue-1", "kvx/a"} {
		if _, ok := KVKey(id); ok {
			t.Errorf("KVKey(%q) says it is a key-value entry", id)
		}
	}
	for _, bad := range []string{"", "a//b", "/a", "a/", "a/-/b", "a?b", "a#b", "..", "a/./b"} {
		if _, err := KVID(bad); err == nil {
			t.Errorf("KVID(%q) was accepted", bad)
		}
	}
}

func TestLabelID(t *testing.T) {
	for _, tc := range []struct{ target, name, want string }{
		{"bd-1", "bug", "labels/bd-1/bug"},
		{"notes/hi", "needs review", "labels/notes%2Fhi/needs review"},
		{"a%2Fb", "c", "labels/a%252Fb/c"},
		{"bd-1", "pool:refused:x", "labels/bd-1/pool:refused:x"},
		{"bd-1", "a/b", "labels/bd-1/a%2Fb"},
		{"bd-1", "50%", "labels/bd-1/50%25"},
		{"bd-1", "-", "labels/bd-1/%2D"},
		{"bd-1", "..", "labels/bd-1/%2E%2E"},
		{"bd-1", "what?", "labels/bd-1/what%3F"},
		{"bd-1", "a-b", "labels/bd-1/a-b"},
	} {
		got, err := LabelID(tc.target, tc.name)
		if err != nil || got != tc.want {
			t.Errorf("LabelID(%q, %q) = %q, %v; want %q", tc.target, tc.name, got, err, tc.want)
		}
		if err := checkPathID("the id", got); err != nil {
			t.Errorf("LabelID(%q, %q) = %q is not a path id: %v", tc.target, tc.name, got, err)
		}
		if n := strings.Count(got, "/"); n != 2 {
			t.Errorf("LabelID(%q, %q) = %q has %d segments, want 3", tc.target, tc.name, got, n+1)
		}
	}
	// A target id may hold "/": the target a/b with the name c, and the
	// target a with the name b/c, are two labels and two ids.
	x, _ := LabelID("a/b", "c")
	y, _ := LabelID("a", "b/c")
	if x == y || x != "labels/a%2Fb/c" || y != "labels/a/b%2Fc" {
		t.Errorf("the labels (a/b, c) and (a, b/c) have the ids %q and %q", x, y)
	}
	// Two names that differ give two ids, also when one holds what the
	// other is encoded as.
	a, _ := LabelID("bd-1", "a/b")
	b, _ := LabelID("bd-1", "a%2Fb")
	if a == b {
		t.Errorf("the labels a/b and a%%2Fb share the id %q", a)
	}
	for _, tc := range []struct{ target, name string }{{"", "bug"}, {"bd-1", ""}, {"a/-/b", "bug"}} {
		if _, err := LabelID(tc.target, tc.name); err == nil {
			t.Errorf("LabelID(%q, %q) was accepted", tc.target, tc.name)
		}
	}
}

func TestAnnotationFilter(t *testing.T) {
	core := NewProfile("core", caps(t, `{"list":{"conditions":["compare","is-type"]}}`), false, nil)
	bare := NewProfile("bare", caps(t, `{"list":{"conditions":["compare","isType"]}}`), false, nil)
	for _, tc := range []struct {
		name   string
		pr     Profile
		typ    string
		target string
		want   string
	}{
		{"comments of one target", core, TypeComment, "bd-1",
			`[{"kind":"is-type","match":"is-a","type":{"type":"stdlib/Comment"}},{"field":["body","target","id"],"kind":"compare","op":"eq","value":"bd-1"}]`},
		{"every label", core, TypeLabel, "",
			`[{"kind":"is-type","match":"is-a","type":{"type":"stdlib/Label"}}]`},
		{"the bare-type spelling", bare, TypeLabel, "bd-1",
			`[{"exact":false,"kind":"isType","type":"stdlib/Label"},{"field":["body","target","id"],"kind":"compare","op":"eq","value":"bd-1"}]`},
	} {
		where, err := AnnotationFilter(tc.pr, tc.typ, tc.target)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		raw, _ := json.Marshal(where)
		if string(raw) != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, raw, tc.want)
		}
	}

	var needs *NeedsError
	noType := NewProfile("no type test", caps(t, `{"list":{"conditions":["compare"]}}`), false, nil)
	if _, err := AnnotationFilter(noType, TypeLabel, ""); !errors.As(err, &needs) {
		t.Errorf("a service with no type test: got %v, want a NeedsError", err)
	}
	noCompare := NewProfile("no compare", caps(t, `{"list":{"conditions":["is-type"]}}`), false, nil)
	if _, err := AnnotationFilter(noCompare, TypeLabel, "bd-1"); !errors.As(err, &needs) {
		t.Errorf("a service with no compare: got %v, want a NeedsError", err)
	}
}

func TestPickCarrier(t *testing.T) {
	memory := "https://github.com/gastownhall/bdp/blob/main/specs/src/packages/memory/memory.lumen.md"
	plain := NewProfile("plain", caps(t, `{"get":{},"put":{},"list":{},"delete":{}}`), false, nil)
	path := NewProfile("path", caps(t, `{"get":{},"call":{}}`), true,
		[]Member{{AuthorityStdlib, "kv/get"}, {memory, "remember"}})
	name := NewProfile("name", caps(t, `{"get":{},"call":{}}`), true, []Member{{AuthorityStdlib, "kvGet"}})
	nocall := NewProfile("no call", caps(t, `{"get":{}}`), true, []Member{{AuthorityStdlib, "kvGet"}})
	for _, tc := range []struct {
		what      string
		pr        Profile
		pkg, op   string
		primitive string
		want      Carrier
		refusal   string
	}{
		{"no family: the primitive", plain, "stdlib", "kv/get", "get", Carrier{Primitive: "get"}, ""},
		{"both offered: the primitive first", path, "stdlib", "kv/get", "get", Carrier{Primitive: "get"}, ""},
		{"the family, by path, where the primitive does not fit", path, "stdlib", "kv/get", "", Carrier{Operation: "stdlib/kv/get"}, ""},
		{"the family, by name, where the primitive does not fit", name, "stdlib", "kv/get", "", Carrier{Operation: "stdlib/kvGet"}, ""},
		{"the family, where the primitive is not offered", path, "stdlib", "kv/get", "put", Carrier{Operation: "stdlib/kv/get"}, ""},
		{"the family reflected with no call: the primitive", nocall, "stdlib", "kv/get", "get", Carrier{Primitive: "get"}, ""},
		{"a memory operation", path, "memory", "remember", "put", Carrier{Operation: "memory/remember"}, ""},
		{"a memory operation is not a stdlib one", path, "stdlib", "remember", "", Carrier{}, "stdlib/remember"},
		{"neither", path, "stdlib", "kv/set", "put", Carrier{}, "stdlib/kv/set or the primitive put"},
		{"an operation with no primitive under it", plain, "stdlib", "count", "", Carrier{}, "stdlib/count"},
	} {
		got, refusal := PickCarrier(tc.pr, tc.pkg, tc.op, tc.primitive)
		if got != tc.want || (tc.refusal == "") != (refusal == "") || !strings.Contains(refusal, tc.refusal) {
			t.Errorf("%s: got %+v, %q; want %+v, a refusal holding %q", tc.what, got, refusal, tc.want, tc.refusal)
		}
	}
}
