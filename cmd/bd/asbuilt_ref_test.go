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
