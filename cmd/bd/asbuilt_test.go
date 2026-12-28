package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// asbuiltFixture is a recorded sys/packages/stdlib/reflect answer (memberType
// operation, no authority) from a bdp serve fronting a bd serve (rust:v0):
// stdlib's reflect itself plus bd's 45 v0 operations, as bare PackageMember
// bodies.
func asbuiltFixture(t *testing.T) []reflectedMember {
	t.Helper()
	raw, err := os.ReadFile("testdata/asbuilt/reflect_rust_v0.json")
	if err != nil {
		t.Fatal(err)
	}
	var o struct {
		Kind  string            `json:"kind"`
		Value []reflectedMember `json:"value"`
	}
	if err := json.Unmarshal(raw, &o); err != nil || o.Kind != "success" {
		t.Fatalf("fixture: kind %q, %v", o.Kind, err)
	}
	return o.Value
}

type asbuiltCall struct {
	op   string
	args []wire.CallArgument
}

func asbuiltTree(t *testing.T) (*cobra.Command, *[]asbuiltCall) {
	t.Helper()
	return bindingTree(t, "asbuilt")
}

func bindingTree(t *testing.T, name string) (*cobra.Command, *[]asbuiltCall) {
	t.Helper()
	b, ok := bindingNamed(name)
	if !ok {
		t.Fatalf("no binding %q", name)
	}
	var calls []asbuiltCall
	root := buildBindingTree(b, asbuiltFixture(t), func(op string, args []wire.CallArgument) error {
		calls = append(calls, asbuiltCall{op, args})
		return nil
	})
	return root, &calls
}

func runAsbuilt(t *testing.T, root *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	err := executeAsbuiltTree(root, args)
	return out.String(), err
}

func childNames(c *cobra.Command) []string {
	var names []string
	for _, k := range c.Commands() {
		names = append(names, k.Name())
	}
	return names
}

func TestAsbuiltTreeShape(t *testing.T) {
	ops := asbuiltFixture(t)
	if len(ops) != 46 {
		t.Fatalf("fixture has %d operations, want 46", len(ops))
	}
	root, _ := asbuiltTree(t)
	asbuilt, _, err := root.Find([]string{"asbuilt"})
	if err != nil {
		t.Fatal(err)
	}
	// The 45 members of the v0 authority, by memberName; reflect belongs to
	// stdlib's authority and is not here.
	names := " " + strings.Join(childNames(asbuilt), " ") + " "
	if n := len(asbuilt.Commands()); n != 45 || !strings.Contains(names, " getIssue ") || strings.Contains(names, " reflect ") || strings.Contains(names, " v0 ") {
		t.Errorf("asbuilt has %d children %q, want the 45 v0 members and no reflect", n, names)
	}
	stdlib, _ := bindingTree(t, "stdlib")
	reflect, _, _ := stdlib.Find([]string{"stdlib", "reflect"})
	if n := len(reflect.Parent().Commands()); reflect.Name() != "reflect" || !reflect.Runnable() || n != 1 {
		t.Errorf("stdlib reflect = %q runnable=%v, %d stdlib members", reflect.Name(), reflect.Runnable(), n)
	}
	// Every operation is a leaf at its path, and every leaf is an operation.
	leaves := 0
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		for _, k := range c.Commands() {
			if len(k.Commands()) == 0 {
				leaves++
				shown := wire.AsbuiltCallPrefix + strings.TrimPrefix(strings.ReplaceAll(k.CommandPath(), " ", "/"), "bd/asbuilt/")
				if k.Short != shown {
					t.Errorf("leaf %q says it calls %q", k.CommandPath(), k.Short)
				}
			}
			walk(k)
		}
	}
	walk(asbuilt)
	if leaves != 45 {
		t.Errorf("%d leaves, want 45", leaves)
	}
}

func TestAsbuiltLeafMapping(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		op   string
		want string
	}{
		{"positional", []string{"getIssue", "xx-foo"}, "sys/packages/asbuilt/getIssue", `[{"name":"id","value":"xx-foo"}]`},
		{"required as a flag", []string{"getIssue", "--id", "xx-foo", "--brief_deps", "true"}, "sys/packages/asbuilt/getIssue",
			`[{"name":"id","value":"xx-foo"},{"name":"brief_deps","value":"true"}]`},
		{"array param repeats", []string{"listIssues", "--status", "open", "--status", "closed", "--limit", "5"}, "sys/packages/asbuilt/listIssues",
			`[{"name":"status","value":["open","closed"]},{"name":"limit","value":"5"}]`},
		{"no params", []string{"health"}, "sys/packages/asbuilt/health", `null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, calls := asbuiltTree(t)
			if out, err := runAsbuilt(t, root, tc.argv...); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if len(*calls) != 1 {
				t.Fatalf("%d calls", len(*calls))
			}
			got := (*calls)[0]
			b, _ := json.Marshal(got.args)
			if got.op != tc.op || string(b) != tc.want {
				t.Errorf("called %s %s; want %s %s", got.op, b, tc.op, tc.want)
			}
		})
	}
}

func TestAsbuiltLeafRefusals(t *testing.T) {
	for _, argv := range [][]string{
		{"getIssue"},                        // required param missing
		{"getIssue", "a", "--id", "b"},      // given twice
		{"getIssue", "a", "b"},              // too many positionals
		{"getIssue", "a", "--no-such", "x"}, // unknown flag
		{"noSuchOp"},                        // unknown command
		{"nope"},                            // unknown top segment
	} {
		root, calls := asbuiltTree(t)
		if _, err := runAsbuilt(t, root, argv...); err == nil || len(*calls) != 0 {
			t.Errorf("%q: err=%v calls=%d; want a refusal and no call", argv, err, len(*calls))
		}
	}
}

func TestAsbuiltHelp(t *testing.T) {
	root, calls := asbuiltTree(t)
	out, err := runAsbuilt(t, root, "--help")
	if err != nil || strings.Contains(out, "  reflect ") || !strings.Contains(out, "  getIssue ") || strings.Contains(out, "  v0 ") {
		t.Errorf("asbuilt --help (%v):\n%s", err, out)
	}

	root, _ = asbuiltTree(t)
	out, _ = runAsbuilt(t, root, "--help")
	for _, op := range []string{"getIssue", "createIssue", "listIssues", "health"} {
		if !strings.Contains(out, "  "+op+" ") {
			t.Errorf("asbuilt --help lacks %s:\n%s", op, out)
		}
	}
	root, _ = asbuiltTree(t)
	if _, err := runAsbuilt(t, root, "v0", "getIssue", "xx-foo"); err == nil {
		t.Error("bd asbuilt v0 … should be an unknown command: v0 operations mount directly")
	}

	root, _ = asbuiltTree(t)
	out, _ = runAsbuilt(t, root, "getIssue", "--help")
	for _, want := range []string{
		"bd asbuilt getIssue <id>",
		"Calls sys/packages/asbuilt/getIssue",
		"Effects: safe",
		"id  json-type {}, required",
		"include_comments  json-type {}",
		"--brief_deps string",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("getIssue --help lacks %q:\n%s", want, out)
		}
	}

	stdlib, stdlibCalls := bindingTree(t, "stdlib")
	out, _ = runAsbuilt(t, stdlib, "reflect", "--help")
	if !strings.Contains(out, `memberType  one of literal "type" | literal "operation" | literal "channel"`) || !strings.Contains(out, "Effects: pure, safe") || !strings.Contains(out, "Calls sys/packages/stdlib/reflect") {
		t.Errorf("stdlib reflect --help:\n%s", out)
	}
	// A fresh tree, as each bd invocation builds: cobra keeps --help set on
	// a tree that has already run.
	stdlib, stdlibCalls = bindingTree(t, "stdlib")
	if _, err := runAsbuilt(t, stdlib, "reflect", "--memberType", "operation"); err != nil || len(*stdlibCalls) != 1 || (*stdlibCalls)[0].op != "sys/packages/stdlib/reflect" {
		t.Errorf("stdlib reflect ran %v, calls %+v", err, *stdlibCalls)
	}

	root, _ = asbuiltTree(t)
	out, _ = runAsbuilt(t, root, "listIssues", "--help")
	if !strings.Contains(out, "--status stringArray") {
		t.Errorf("listIssues --help has no repeatable --status:\n%s", out)
	}
	if len(*calls) != 0 {
		t.Errorf("help made %d calls", len(*calls))
	}
}

func TestAsbuiltTreeEdgeCases(t *testing.T) {
	b := binding{Name: "pkg", Authority: "https://example.test/pkg", CallPrefix: "p/"}
	var members []reflectedMember
	add := func(authority, body string) {
		var m reflectedMember
		if err := json.Unmarshal([]byte(`{"packageAuthority":{"scope":"uri","id":"`+authority+`","rev":"r1"},`+body+`}`), &m); err != nil {
			t.Fatal(err)
		}
		members = append(members, m)
	}
	add(b.Authority, `"memberName":"a/b","signature":{"parameters":[{"name":"help","type":{"kind":"json-type","jsonSchema":{"kind":"inline","text":"{}"}}}]}`)
	add(b.Authority, `"memberName":"a/b/c"`)
	add("https://example.test/other", `"memberName":"x"`)
	add(b.Authority, `"memberName":""`)
	var calls []asbuiltCall
	root := buildBindingTree(b, members, func(op string, args []wire.CallArgument) error {
		calls = append(calls, asbuiltCall{op, args})
		return nil
	})
	top, _, _ := root.Find([]string{"pkg"})
	if got := strings.Join(childNames(top), " "); got != "a" {
		t.Errorf("children %q, want only a (other authorities and empty names skipped)", got)
	}
	if err := executeAsbuiltTree(root, []string{"a", "b", "--arg-help", "x"}); err != nil {
		t.Fatal(err)
	}
	if err := executeAsbuiltTree(root, []string{"a", "b", "c"}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatalf("calls %+v", calls)
	}
	j, _ := json.Marshal(calls[0].args)
	if calls[0].op != "p/a/b" || calls[1].op != "p/a/b/c" || string(j) != `[{"name":"help","value":"x"}]` {
		t.Errorf("calls %+v", calls)
	}
}

// TestAsbuiltTreeSurvivesCollidingNames: the tree is built from the
// service's reflection, so names that collide once renamed must not crash bd
// (pflag panics on a flag defined twice): parameters help and arg-help, one
// parameter name three times, and one member reflected three times (#8731
// review).
func TestAsbuiltTreeSurvivesCollidingNames(t *testing.T) {
	b := binding{Name: "pkg", Authority: "https://example.test/pkg", CallPrefix: "p/"}
	var members []reflectedMember
	add := func(body string) {
		var m reflectedMember
		if err := json.Unmarshal([]byte(`{"packageAuthority":{"scope":"uri","id":"`+b.Authority+`"},`+body+`}`), &m); err != nil {
			t.Fatal(err)
		}
		members = append(members, m)
	}
	param := func(name string) string {
		return `{"name":"` + name + `","type":{"kind":"json-type","jsonSchema":{"kind":"inline","text":"{}"}}}`
	}
	add(`"memberName":"a","signature":{"parameters":[` + param("arg-help") + `,` + param("help") + `]}`)
	add(`"memberName":"b","signature":{"parameters":[` + param("x") + `,` + param("x") + `,` + param("x") + `]}`)
	for i := 0; i < 3; i++ {
		add(`"memberName":"c","signature":{"parameters":[` + param("y") + `]}`)
	}
	var calls []asbuiltCall
	run := func(op string, args []wire.CallArgument) error {
		calls = append(calls, asbuiltCall{op, args})
		return nil
	}
	root := buildBindingTree(b, members, run)
	if err := executeAsbuiltTree(root, []string{"a", "--arg-help", "1", "--arg-arg-help", "2"}); err != nil {
		t.Fatal(err)
	}
	root = buildBindingTree(b, members, run)
	if err := executeAsbuiltTree(root, []string{"c", "--y", "3"}); err != nil {
		t.Fatal(err)
	}
	root = buildBindingTree(b, members, run)
	if out, err := runAsbuilt(t, root, "b", "--help"); err != nil || !strings.Contains(out, "--arg-arg-x") {
		t.Errorf("b --help (%v):\n%s", err, out)
	}
	if len(calls) != 2 {
		t.Fatalf("calls %+v, want 2", calls)
	}
	j0, _ := json.Marshal(calls[0].args)
	j1, _ := json.Marshal(calls[1].args)
	if string(j0) != `[{"name":"arg-help","value":"1"},{"name":"help","value":"2"}]` || calls[1].op != "p/c" || string(j1) != `[{"name":"y","value":"3"}]` {
		t.Errorf("calls %s %s %+v", j0, j1, calls)
	}
}

func TestBindingTable(t *testing.T) {
	asbuilt, ok := bindingNamed("asbuilt")
	if !ok || asbuilt.CallPrefix != "sys/packages/asbuilt/" || !strings.HasSuffix(asbuilt.Authority, "/openapi.v0.yaml") {
		t.Errorf("asbuilt binding = %+v", asbuilt)
	}
	stdlib, ok := bindingNamed("stdlib")
	if !ok || stdlib.CallPrefix+"reflect" != reflectOp {
		t.Errorf("stdlib binding %+v does not call reflect at %s", stdlib, reflectOp)
	}
	// Every fixture member's authority is in the table, matched on id alone.
	for _, m := range asbuiltFixture(t) {
		found := false
		for _, b := range bindings {
			found = found || b.Authority == m.PackageAuthority.ID
		}
		if !found {
			t.Errorf("%s: authority %q has no binding", m.MemberName, m.PackageAuthority.ID)
		}
	}
}

func TestAsbuiltNamesMatchInAnyCase(t *testing.T) {
	for _, argv := range [][]string{
		{"getIssue", "xx-foo"},
		{"getissue", "xx-foo"},
		{"GETISSUE", "xx-foo"},
		{"ListIssues", "--limit", "1"},
	} {
		root, calls := asbuiltTree(t)
		if out, err := runAsbuilt(t, root, argv...); err != nil || len(*calls) != 1 {
			t.Errorf("%q: err=%v calls=%d: %s", argv, err, len(*calls), out)
		}
	}
	root, _ := asbuiltTree(t)
	out, _ := runAsbuilt(t, root, "--help")
	if !strings.Contains(out, "  getIssue ") || strings.Contains(out, "  getissue ") {
		t.Errorf("help should list the spec spelling getIssue:\n%s", out)
	}
	if cobra.EnableCaseInsensitive {
		t.Error("executeAsbuiltTree left cobra.EnableCaseInsensitive on")
	}
}

// TestAsbuiltTypeStringJSONType pins the help rendering of BeadSchema's
// json-type arm (gastownhall/bdp#653) beside the pre-RC4 json-schema arm.
func TestAsbuiltTypeStringJSONType(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"kind":"json-type","jsonSchema":{"kind":"inline","text":"{}"}}`, "json-type {}"},
		{`{"kind":"json-type","jsonSchema":{"kind":"url","url":"https://example.test/s.json"}}`, "json-type https://example.test/s.json"},
		{`{"kind":"json-type","jsonSchema":{"kind":"inline","text":"{}"},"id":"v0/Issue"}`, "json-type v0/Issue"},
		{`{"kind":"json-type"}`, "json-type"},
		{`{"kind":"json-schema","text":"{}"}`, "json-schema {}"},
		{`{"kind":"array","element":{"kind":"json-type","jsonSchema":{"kind":"inline","text":"{}"}}}`, "array of json-type {}"},
	} {
		if got := asbuiltTypeString(json.RawMessage(tc.in)); got != tc.want {
			t.Errorf("asbuiltTypeString(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
