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

// sandboxFixture is a recorded sys/stdlib/reflect answer from a bdp serve
// fronting a bd serve (rust:v0): reflect itself plus bd's 45 v0 operations.
func sandboxFixture(t *testing.T) []reflectedOp {
	t.Helper()
	raw, err := os.ReadFile("testdata/sandbox/reflect_rust_v0.json")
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

type sandboxCall struct {
	op   string
	args []wire.CallArgument
}

func sandboxTree(t *testing.T) (*cobra.Command, *[]sandboxCall) {
	t.Helper()
	var calls []sandboxCall
	root := buildSandboxTree(sandboxFixture(t), func(op string, args []wire.CallArgument) error {
		calls = append(calls, sandboxCall{op, args})
		return nil
	})
	return root, &calls
}

func runSandbox(t *testing.T, root *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append([]string{"sandbox"}, args...))
	err := root.Execute()
	return out.String(), err
}

func childNames(c *cobra.Command) []string {
	var names []string
	for _, k := range c.Commands() {
		names = append(names, k.Name())
	}
	return names
}

func TestSandboxTreeShape(t *testing.T) {
	ops := sandboxFixture(t)
	if len(ops) != 46 {
		t.Fatalf("fixture has %d operations, want 46", len(ops))
	}
	root, _ := sandboxTree(t)
	sandbox, _, err := root.Find([]string{"sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(childNames(sandbox), " "); got != "sys v0" {
		t.Errorf("sandbox children = %q, want \"sys v0\"", got)
	}
	v0, _, _ := root.Find([]string{"sandbox", "v0"})
	if n := len(v0.Commands()); n != 45 {
		t.Errorf("v0 has %d operations, want 45", n)
	}
	reflect, _, _ := root.Find([]string{"sandbox", "sys", "stdlib", "reflect"})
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
				if k.Short != strings.TrimPrefix(strings.ReplaceAll(k.CommandPath(), " ", "/"), "bd/sandbox/") {
					t.Errorf("leaf %q says it calls %q", k.CommandPath(), k.Short)
				}
			}
			walk(k)
		}
	}
	walk(sandbox)
	if leaves != 46 {
		t.Errorf("%d leaves, want 46", leaves)
	}
}

func TestSandboxLeafMapping(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		op   string
		want string
	}{
		{"positional", []string{"v0", "getIssue", "xx-foo"}, "v0/getIssue", `[{"name":"id","value":"xx-foo"}]`},
		{"required as a flag", []string{"v0", "getIssue", "--id", "xx-foo", "--brief_deps", "true"}, "v0/getIssue",
			`[{"name":"id","value":"xx-foo"},{"name":"brief_deps","value":"true"}]`},
		{"literal param", []string{"sys", "stdlib", "reflect", "--member-type", "operation"}, "sys/stdlib/reflect",
			`[{"name":"member-type","value":"operation"}]`},
		{"array param repeats", []string{"v0", "listIssues", "--status", "open", "--status", "closed", "--limit", "5"}, "v0/listIssues",
			`[{"name":"status","value":["open","closed"]},{"name":"limit","value":"5"}]`},
		{"no params", []string{"v0", "health"}, "v0/health", `null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, calls := sandboxTree(t)
			if out, err := runSandbox(t, root, tc.argv...); err != nil {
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

func TestSandboxLeafRefusals(t *testing.T) {
	for _, argv := range [][]string{
		{"v0", "getIssue"},                        // required param missing
		{"v0", "getIssue", "a", "--id", "b"},      // given twice
		{"v0", "getIssue", "a", "b"},              // too many positionals
		{"v0", "getIssue", "a", "--no-such", "x"}, // unknown flag
		{"v0", "noSuchOp"},                        // unknown command
		{"nope"},                                  // unknown top segment
	} {
		root, calls := sandboxTree(t)
		if _, err := runSandbox(t, root, argv...); err == nil || len(*calls) != 0 {
			t.Errorf("%q: err=%v calls=%d; want a refusal and no call", argv, err, len(*calls))
		}
	}
}

func TestSandboxHelp(t *testing.T) {
	root, calls := sandboxTree(t)
	out, err := runSandbox(t, root, "--help")
	if err != nil || !strings.Contains(out, "  sys ") || !strings.Contains(out, "  v0 ") {
		t.Errorf("sandbox --help (%v):\n%s", err, out)
	}

	root, _ = sandboxTree(t)
	out, _ = runSandbox(t, root, "v0", "--help")
	for _, op := range []string{"getIssue", "createIssue", "listIssues", "health"} {
		if !strings.Contains(out, "  "+op+" ") {
			t.Errorf("v0 --help lacks %s:\n%s", op, out)
		}
	}

	root, _ = sandboxTree(t)
	out, _ = runSandbox(t, root, "v0", "getIssue", "--help")
	for _, want := range []string{
		"bd sandbox v0 getIssue <id>",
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

	root, _ = sandboxTree(t)
	out, _ = runSandbox(t, root, "sys", "stdlib", "reflect", "--help")
	if !strings.Contains(out, `member-type  literal "operation", required`) || !strings.Contains(out, "Effects: idempotent, safe") {
		t.Errorf("reflect --help:\n%s", out)
	}

	root, _ = sandboxTree(t)
	out, _ = runSandbox(t, root, "v0", "listIssues", "--help")
	if !strings.Contains(out, "--status stringArray") {
		t.Errorf("listIssues --help has no repeatable --status:\n%s", out)
	}
	if len(*calls) != 0 {
		t.Errorf("help made %d calls", len(*calls))
	}
}

func TestSandboxTreeEdgeCases(t *testing.T) {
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
	var calls []sandboxCall
	root := buildSandboxTree(ops, func(op string, args []wire.CallArgument) error {
		calls = append(calls, sandboxCall{op, args})
		return nil
	})
	sandbox, _, _ := root.Find([]string{"sandbox"})
	if got := strings.Join(childNames(sandbox), " "); got != "a" {
		t.Errorf("children %q, want only a (non-operations and empty ids skipped)", got)
	}
	root.SetArgs([]string{"sandbox", "a", "b", "--arg-help", "x"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	root.SetArgs([]string{"sandbox", "a", "b", "c"})
	if err := root.Execute(); err != nil {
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
