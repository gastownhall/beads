package bdpcatalog

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"sort"
	"strings"
	"testing"
)

// TestExperimentalCatalogMatchesPin: every vendored file is byte-identical to
// what scripts/bdp-asdesired-vendor.sh recorded in PIN, and nothing else is
// in the directory. A failure means the copy was edited by hand: rerun the
// script at the PIN's commit (or a later one) instead.
func TestExperimentalCatalogMatchesPin(t *testing.T) {
	sub, err := fs.Sub(experimentalFiles, experimentalDir)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := fs.ReadFile(sub, "PIN")
	if err != nil {
		t.Fatalf("PIN: %v", err)
	}
	want := map[string]string{}
	commit := ""
	sc := bufio.NewScanner(strings.NewReader(string(pin)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		switch {
		case len(f) == 0 || strings.HasPrefix(f[0], "#"):
		case f[0] == "commit" && len(f) == 2:
			commit = f[1]
		case f[0] == "file" && len(f) == 4:
			want[f[2]] = f[1]
		}
	}
	if len(commit) != 40 {
		t.Fatalf("PIN records no 40-hex commit (got %q)", commit)
	}
	entries, err := fs.ReadDir(sub, ".")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if e.Name() == "PIN" {
			continue
		}
		got = append(got, e.Name())
		b, err := fs.ReadFile(sub, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		if w, ok := want[e.Name()]; !ok {
			t.Errorf("%s is not in PIN; rerun scripts/bdp-asdesired-vendor.sh", e.Name())
		} else if hex.EncodeToString(sum[:]) != w {
			t.Errorf("%s does not match PIN's sha256; rerun scripts/bdp-asdesired-vendor.sh, never edit by hand", e.Name())
		}
	}
	if len(got) != len(want) {
		sort.Strings(got)
		t.Errorf("directory holds %v, PIN lists %d files", got, len(want))
	}
}

// TestAsdesiredCatalogLoads: the vendored catalog loads, every parameter and
// return type resolves to a schema, and the operations the call layer serves
// by name are there.
func TestAsdesiredCatalogLoads(t *testing.T) {
	c, err := Asdesired()
	if err != nil {
		t.Fatalf("Asdesired: %v", err)
	}
	if c.Pack != "asdesired" {
		t.Errorf("pack = %q", c.Pack)
	}
	if len(c.Commit) != 40 {
		t.Errorf("commit = %q", c.Commit)
	}
	for _, p := range []string{"stdlib/create", "stdlib/update", "stdlib/delete", "stdlib/show", "issue/create", "issue/update", "issue/dep/add"} {
		if c.Op(p) == nil {
			t.Errorf("catalog lacks %s", p)
		}
	}
	if len(c.Ops()) < 80 {
		t.Errorf("catalog has %d operations; the design declares about 90", len(c.Ops()))
	}
}

func mustOp(t *testing.T, path string) *Operation {
	t.Helper()
	c, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	op := c.Op(path)
	if op == nil {
		t.Fatalf("no %s", path)
	}
	return op
}

// TestValidateArguments: each argument is checked against its parameter's
// lowered type, Core's and the packages' types included.
func TestValidateArguments(t *testing.T) {
	cases := []struct {
		op, param, value string
		ok               bool
	}{
		{"stdlib/update", "refs", `[{"id":"bd-1"}]`, true},
		{"stdlib/update", "refs", `[{"id":"bd-1","rev":"7"}]`, true},
		{"stdlib/update", "refs", `["bd-1"]`, false},
		{"stdlib/update", "refs", `[{"rev":"7"}]`, false},
		{"stdlib/update", "refs", `{"id":"bd-1"}`, false},
		{"stdlib/update", "unset", `[["body","assignee"]]`, true},
		{"stdlib/update", "unset", `[[1]]`, false},
		{"stdlib/create", "type", `"issue/task"`, true},
		{"stdlib/create", "type", `7`, false},
		{"stdlib/create", "scope", `null`, true},
		{"stdlib/create", "scope", `"uri"`, true},
		{"stdlib/create", "requestedId", `{"kind":"exact","value":"bd-9"}`, true},
		{"stdlib/create", "requestedId", `{"kind":"guess","value":"bd-9"}`, false},
		{"stdlib/create", "body", `{"anything":[1,2]}`, true},
		{"stdlib/delete", "dryRun", `true`, true},
		{"stdlib/delete", "dryRun", `"yes"`, false},
		{"issue/update", "priority", `0`, true},
		{"issue/update", "priority", `4`, true},
		{"issue/update", "priority", `5`, false},
		{"issue/update", "priority", `1.5`, false},
		{"issue/update", "status", `""`, false},
		{"issue/update", "addLabel", `["a","b"]`, true},
		{"issue/update", "addLabel", `"a"`, false},
		{"issue/create", "storageClass", `"ephemeral"`, true},
		{"issue/create", "storageClass", `"durable"`, false},
		{"issue/create", "waitsForGate", `"any-children"`, true},
		{"issue/create", "parent", `{"id":"bd-1"}`, true},
		{"stdlib/update", "precondition", `[]`, true},
	}
	for _, tc := range cases {
		op := mustOp(t, tc.op)
		p := op.Param(tc.param)
		if p == nil {
			t.Fatalf("%s has no parameter %s", tc.op, tc.param)
		}
		err := op.Validate(p, json.RawMessage(tc.value))
		if (err == nil) != tc.ok {
			t.Errorf("%s %s = %s: err %v, want ok=%v", tc.op, tc.param, tc.value, err, tc.ok)
		}
	}
}

// TestValidationErrorPointsAtTheOffender: the error names where in the value
// it broke, as a JSON Pointer.
func TestValidationErrorPointsAtTheOffender(t *testing.T) {
	op := mustOp(t, "stdlib/update")
	err := op.Validate(op.Param("refs"), json.RawMessage(`[{"id":"a"},{"id":5}]`))
	ve, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("err = %v (%T), want a *ValidationError", err, err)
	}
	if ve.Pointer != "/1/id" {
		t.Errorf("pointer = %q, want /1/id (%v)", ve.Pointer, ve)
	}
}

// TestTypeExpressions: the type lowering, on expressions the catalog uses.
func TestTypeExpressions(t *testing.T) {
	c, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		expr, value string
		ok          bool
	}{
		{`"a" | "b"`, `"a"`, true},
		{`"a" | "b"`, `"c"`, false},
		{`[ string ]`, `["x"]`, true},
		{`[ string ]`, `[1]`, false},
		{`ref<Issue>`, `{"id":"x"}`, true},
		{`rep<any>`, `{"id":{"id":"x"},"type":"issue/task","body":{}}`, true},
		{`rep<any>`, `{"id":{"id":"x"},"body":{}}`, false},
		{`integer`, `3`, true},
		{`integer`, `3.5`, false},
		{`any`, `null`, true},
		{`Rev | null`, `null`, true},
	} {
		err := c.ValidateType(tc.expr, json.RawMessage(tc.value))
		if (err == nil) != tc.ok {
			t.Errorf("%s ∋ %s: err %v, want ok=%v", tc.expr, tc.value, err, tc.ok)
		}
	}
	if err := c.ValidateType("NoSuchType", json.RawMessage(`1`)); err == nil {
		t.Error("an undeclared type name validated")
	}
}

// Check the original pinned read/write classifications after folding the
// additional command declarations into the same editable source.
func TestAsdesiredMemberSafety(t *testing.T) {
	demo, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range demo.Ops() {
		var member struct {
			Body struct {
				MemberName string
				Safe       bool
			}
		}
		if err := json.Unmarshal(op.Member, &member); err != nil || member.Body.MemberName != op.Name || op.Safe != member.Body.Safe {
			t.Fatalf("%s: inconsistent member: %v", op.Path, err)
		}
	}
	if len(demo.Ops()) != 126 || demo.Op("memory/store") == nil || demo.Op("memory/store").Safe {
		t.Fatal("incomplete package or unsafe memory classification")
	}
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"key":"a","value":"b","replaced":false}`, true},
		{`{"key":"a","value":"b"}`, false},
		{`{"key":"a","value":"b","replaced":"false"}`, false},
	} {
		if err := demo.ValidateType(demo.Op("memory/store").Returns, []byte(tc.body)); (err == nil) != tc.valid {
			t.Errorf("%s: %v", tc.body, err)
		}
	}
}

func TestAsdesiredReflectedPack(t *testing.T) {
	base, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	view, err := Reflected()
	if err != nil {
		t.Fatal(err)
	}
	if view.Pack != "reflected" || base.Pack != "asdesired" || view.Commit != base.Commit || len(view.Ops()) != len(base.Ops()) {
		t.Fatal("unexpected pack identity or size")
	}
	for _, op := range base.Ops() {
		if view.Op(op.Path) != op {
			t.Errorf("changed callable %s", op.Path)
		}
	}
}

func TestAsdesiredSourceRevision(t *testing.T) {
	source, err := experimentalFiles.ReadFile(experimentalDir + "/asdesired.lumen.md")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(source)
	revision := hex.EncodeToString(digest[:])
	c, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range c.Ops() {
		if op.Revision != revision || op.Authority != AuthorityPrefix+op.Package {
			t.Errorf("%s: member authority does not match the editable source", op.Path)
		}
	}
}

func TestAsdesiredLiteralMarkers(t *testing.T) {
	c, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		typ, field string
		want       bool
	}{
		{"DemoSweepPreview", "DryRun", true},
		{"DemoSweepApplied", "DryRun", false},
		{"DesiredTemplate", "is_template", true},
	} {
		def, ok := c.schemas.bundles["asdesired.schema.json"][tc.typ].(map[string]any)
		if !ok {
			t.Fatalf("missing %s", tc.typ)
		}
		props, _ := def["properties"].(map[string]any)
		marker, _ := props[tc.field].(map[string]any)
		if marker["const"] != tc.want {
			t.Errorf("%s.%s: want literal %v, got %v", tc.typ, tc.field, tc.want, marker)
		}
	}
}
