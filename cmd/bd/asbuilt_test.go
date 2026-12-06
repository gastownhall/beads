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

// asbuiltFixture is a recorded sys/stdlib/reflect answer from a bdp serve
// fronting a bd serve (rust:v0): reflect itself plus bd's 45 v0 operations.
func asbuiltFixture(t *testing.T) []reflectedOp {
	t.Helper()
	raw, err := os.ReadFile("testdata/asbuilt/reflect_rust_v0.json")
	if err != nil {
		t.Fatal(err)
	}
	var o struct {
		Kind  string        `json:"kind"`
		Value []reflectedOp `json:"value"`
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
	var calls []asbuiltCall
	root := buildAsbuiltTree(asbuiltFixture(t), func(op string, args []wire.CallArgument) error {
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
	// The 45 v0 operations mount directly, beside the one sys group.
	names := " " + strings.Join(childNames(asbuilt), " ") + " "
	if n := len(asbuilt.Commands()); n != 46 || !strings.Contains(names, " sys ") || !strings.Contains(names, " getIssue ") || strings.Contains(names, " v0 ") {
		t.Errorf("asbuilt has %d children %q, want 45 v0 operations and sys, no v0", n, names)
	}
	reflect, _, _ := root.Find([]string{"asbuilt", "sys", "stdlib", "reflect"})
	if reflect.Name() != "reflect" || !reflect.Runnable() {
		t.Errorf("sys stdlib reflect = %q runnable=%v", reflect.Name(), reflect.Runnable())
	}
	// Every operation is a leaf at its path, and every leaf is an operation.
	leaves := 0
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		for _, k := range c.Commands() {
			if len(k.Commands()) == 0 {
				leaves++
				shown := strings.TrimPrefix(strings.ReplaceAll(k.CommandPath(), " ", "/"), "bd/asbuilt/")
				if !strings.Contains(shown, "/") {
					shown = "v0/" + shown
				}
				if k.Short != shown {
					t.Errorf("leaf %q says it calls %q", k.CommandPath(), k.Short)
				}
			}
			walk(k)
		}
	}
	walk(asbuilt)
	if leaves != 46 {
		t.Errorf("%d leaves, want 46", leaves)
	}
}

func TestAsbuiltLeafMapping(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		op   string
		want string
	}{
		{"positional", []string{"getIssue", "xx-foo"}, "v0/getIssue", `[{"name":"id","value":"xx-foo"}]`},
		{"required as a flag", []string{"getIssue", "--id", "xx-foo", "--brief_deps", "true"}, "v0/getIssue",
			`[{"name":"id","value":"xx-foo"},{"name":"brief_deps","value":"true"}]`},
		{"literal param", []string{"sys", "stdlib", "reflect", "--member-type", "operation"}, "sys/stdlib/reflect",
			`[{"name":"member-type","value":"operation"}]`},
		{"array param repeats", []string{"listIssues", "--status", "open", "--status", "closed", "--limit", "5"}, "v0/listIssues",
			`[{"name":"status","value":["open","closed"]},{"name":"limit","value":"5"}]`},
		{"no params", []string{"health"}, "v0/health", `null`},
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
	if err != nil || !strings.Contains(out, "  sys ") || !strings.Contains(out, "  getIssue ") || strings.Contains(out, "  v0 ") {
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
		"Calls v0/getIssue",
		"Effects: safe",
		"id  json-schema {}, required",
		"include_comments  json-schema {}",
		"--brief_deps string",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("getIssue --help lacks %q:\n%s", want, out)
		}
	}

	root, _ = asbuiltTree(t)
	out, _ = runAsbuilt(t, root, "sys", "stdlib", "reflect", "--help")
	if !strings.Contains(out, `member-type  literal "operation", required`) || !strings.Contains(out, "Effects: idempotent, safe") {
		t.Errorf("reflect --help:\n%s", out)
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
	ops := []reflectedOp{}
	add := func(id, typ, body string) {
		var o reflectedOp
		o.ID.ID, o.Type, o.Body = id, typ, json.RawMessage(body)
		ops = append(ops, o)
	}
	add("a/b", "core/operation", `{"signature":{"parameters":[{"name":"help","type":{"kind":"json-schema","text":"{}"}}]}}`)
	add("a/b/c", "core/operation", `{}`)
	add("x", "core/type", `{}`)
	add("", "core/operation", `{}`)
	var calls []asbuiltCall
	root := buildAsbuiltTree(ops, func(op string, args []wire.CallArgument) error {
		calls = append(calls, asbuiltCall{op, args})
		return nil
	})
	asbuilt, _, _ := root.Find([]string{"asbuilt"})
	if got := strings.Join(childNames(asbuilt), " "); got != "a" {
		t.Errorf("children %q, want only a (non-operations and empty ids skipped)", got)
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
	b, _ := json.Marshal(calls[0].args)
	if calls[0].op != "a/b" || calls[1].op != "a/b/c" || string(b) != `[{"name":"help","value":"x"}]` {
		t.Errorf("calls %+v", calls)
	}
}

func TestAsbuiltNamesMatchInAnyCase(t *testing.T) {
	for _, argv := range [][]string{
		{"getIssue", "xx-foo"},
		{"getissue", "xx-foo"},
		{"GETISSUE", "xx-foo"},
		{"SYS", "Stdlib", "REFLECT", "--member-type", "operation"},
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
