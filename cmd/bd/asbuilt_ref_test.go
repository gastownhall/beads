package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// refTree is the stdlib binding's tree built from one reflected operation,
// stdlib/pin, whose parameters are typed the way gastownhall/bdp#653's
// BeadSchema types a ref<T> (`{"kind":"ref"}`): a required ref, an array of
// refs, and a plain string beside them.
func refTree(t *testing.T) (*[]asbuiltCall, func(...string) error) {
	t.Helper()
	var authority json.RawMessage
	for _, m := range asbuiltFixture(t) {
		if m.MemberName == "reflect" {
			var body struct {
				PackageAuthority json.RawMessage `json:"packageAuthority"`
			}
			if err := json.Unmarshal(m.raw, &body); err != nil {
				t.Fatal(err)
			}
			authority = body.PackageAuthority
		}
	}
	if authority == nil {
		t.Fatal("the fixture has no stdlib reflect member")
	}
	raw := `{"memberName":"pin","packageAuthority":` + string(authority) + `,"signature":{"async":"no","parameters":[
		{"name":"resource","required":true,"type":{"kind":"ref","to":{"type":"beads/Issue"}}},
		{"name":"also","required":false,"type":{"kind":"array","element":{"kind":"ref"}}},
		{"name":"note","required":false,"type":{"kind":"json-type","jsonSchema":{"kind":"inline","text":"{}"}}}]}}`
	var m reflectedMember
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	b, _ := bindingNamed("stdlib")
	var calls []asbuiltCall
	root := buildBindingTree(b, []reflectedMember{m}, func(op string, args []wire.CallArgument) error {
		calls = append(calls, asbuiltCall{op, args})
		return nil
	})
	return &calls, func(argv ...string) error {
		_, err := runAsbuilt(t, root, append([]string{"pin"}, argv...)...)
		return err
	}
}

// A ref<T> parameter is read into the ResourceId object it is on the wire,
// before dispatch: `ID` is {"id"}, `ID@REV` is {"id","rev"}. A parameter of
// any other type keeps the string typed, `@` and all.
func TestAsbuiltRefArgumentsAreParsedBeforeDispatch(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"current", []string{"issues/team-a/bd-42"},
			`[{"name":"resource","value":{"id":"issues/team-a/bd-42"}}]`},
		{"pinned", []string{"issues/team-a/bd-42@r7"},
			`[{"name":"resource","value":{"id":"issues/team-a/bd-42","rev":"r7"}}]`},
		{"bd id pinned", []string{"--resource", "bd-42@r7"},
			`[{"name":"resource","value":{"id":"bd-42","rev":"r7"}}]`},
		{"array of refs", []string{"a/b", "--also", "c/d@r1", "--also", "e/f"},
			`[{"name":"resource","value":{"id":"a/b"}},{"name":"also","value":[{"id":"c/d","rev":"r1"},{"id":"e/f"}]}]`},
		{"other types stay strings", []string{"a/b", "--note", "x@y"},
			`[{"name":"resource","value":{"id":"a/b"}},{"name":"note","value":"x@y"}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, run := refTree(t)
			if err := run(tc.argv...); err != nil {
				t.Fatal(err)
			}
			if len(*calls) != 1 {
				t.Fatalf("%d calls", len(*calls))
			}
			got, _ := json.Marshal((*calls)[0].args)
			if (*calls)[0].op != "sys/packages/stdlib/pin" || string(got) != tc.want {
				t.Errorf("called %s %s; want sys/packages/stdlib/pin %s", (*calls)[0].op, got, tc.want)
			}
		})
	}
}

// A malformed ref is refused before anything is sent.
func TestAsbuiltRefArgumentRefusals(t *testing.T) {
	for _, argv := range [][]string{
		{"a/b@"},
		{"@r1"},
		{"a/b@r1@r2"},
		{"a//b"},
		{"a/b", "--also", "c/d@"},
	} {
		calls, run := refTree(t)
		err := run(argv...)
		if err == nil || len(*calls) != 0 {
			t.Errorf("%q: err=%v calls=%d; want a refusal and no call", argv, err, len(*calls))
		}
	}
}

// Help names a ref parameter's form.
func TestAsbuiltRefHelp(t *testing.T) {
	m := json.RawMessage(`{"kind":"ref"}`)
	if got := asbuiltTypeString(m); !strings.Contains(got, "ID@REV") {
		t.Errorf("help for a ref = %q", got)
	}
}

// scalarTree is refTree's binding with one operation, stdlib/page, whose
// parameters are Core scalars of each JSON kind, an array of integers, and a
// json-type with an inline integer schema (the form older services reflect).
func scalarTree(t *testing.T) (*[]asbuiltCall, func(...string) error) {
	t.Helper()
	var authority json.RawMessage
	for _, m := range asbuiltFixture(t) {
		if m.MemberName == "reflect" {
			var body struct {
				PackageAuthority json.RawMessage `json:"packageAuthority"`
			}
			if err := json.Unmarshal(m.raw, &body); err != nil {
				t.Fatal(err)
			}
			authority = body.PackageAuthority
		}
	}
	raw := `{"memberName":"page","packageAuthority":` + string(authority) + `,"signature":{"async":"no","parameters":[
		{"name":"limit","required":false,"type":{"kind":"scalar","of":"integer"}},
		{"name":"ratio","required":false,"type":{"kind":"scalar","of":"number"}},
		{"name":"all","required":false,"type":{"kind":"scalar","of":"bool"}},
		{"name":"title","required":false,"type":{"kind":"scalar","of":"string"}},
		{"name":"sizes","required":false,"type":{"kind":"array","element":{"kind":"scalar","of":"integer"}}},
		{"name":"depth","required":false,"type":{"kind":"json-type","jsonSchema":{"kind":"inline","text":"{\"type\":\"integer\"}"}}}]}}`
	var m reflectedMember
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	b, _ := bindingNamed("stdlib")
	var calls []asbuiltCall
	root := buildBindingTree(b, []reflectedMember{m}, func(op string, args []wire.CallArgument) error {
		calls = append(calls, asbuiltCall{op, args})
		return nil
	})
	return &calls, func(argv ...string) error {
		_, err := runAsbuilt(t, root, append([]string{"page"}, argv...)...)
		return err
	}
}

// A scalar parameter travels as the JSON value its type takes, not the
// string typed (gastownhall/bdp#684): `--limit 2` is the number 2, so a
// typed service does not refuse it. A string scalar stays a string.
func TestAsbuiltScalarArgumentsAreTyped(t *testing.T) {
	calls, run := scalarTree(t)
	if err := run("--limit", "2", "--ratio", "0.5", "--all", "true", "--title", "10", "--sizes", "1", "--sizes", "3", "--depth", "4"); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 {
		t.Fatalf("%d calls", len(*calls))
	}
	got, _ := json.Marshal((*calls)[0].args)
	want := `[{"name":"limit","value":2},{"name":"ratio","value":0.5},{"name":"all","value":true},{"name":"title","value":"10"},{"name":"sizes","value":[1,3]},{"name":"depth","value":4}]`
	if string(got) != want {
		t.Errorf("called with %s\nwant %s", got, want)
	}
}

// A value that is not of its scalar type is refused before anything is sent.
func TestAsbuiltScalarArgumentRefusals(t *testing.T) {
	for _, argv := range [][]string{
		{"--limit", "two"},
		{"--limit", "2.5"},
		{"--ratio", "half"},
		{"--all", "maybe"},
		{"--sizes", "1", "--sizes", "x"},
		{"--depth", "deep"},
	} {
		calls, run := scalarTree(t)
		err := run(argv...)
		if err == nil || len(*calls) != 0 {
			t.Errorf("%q: err=%v calls=%d; want a refusal and no call", argv, err, len(*calls))
		}
	}
}
