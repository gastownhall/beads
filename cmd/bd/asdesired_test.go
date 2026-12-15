package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage/depid"
)

func TestAsdesiredEdge(t *testing.T) {
	source, target := wire.Ref{ID: "bd-a"}, wire.Ref{ID: "bd-b"}
	id := depid.New(source.ID, target.ID)
	for path, format := range map[string]string{
		desiredDepAdd: `{"id":{"id":"%s"},"type":"issue/Blocks","body":{"source":{"id":"bd-a"},"target":{"id":"bd-b"}}}`,
		desiredLink:   `{"edge":{"id":"%s"},"type":"issue/Blocks","source":{"id":"bd-a"},"target":{"id":"bd-b"}}`,
	} {
		raw := fmt.Sprintf(format, id)
		if err := validateAsdesiredEdge(path, []byte(raw), source, target); err != nil {
			t.Fatal(err)
		}
		for from, to := range map[string]string{id: "another", "bd-b": "bd-c", "issue/Blocks": "issue/Related", `"bd-a"`: `"bd-a","scope":{"url":"https://elsewhere.invalid"}`} {
			bad := strings.Replace(raw, from, to, 1)
			if err := validateAsdesiredEdge(path, []byte(bad), source, target); err == nil {
				t.Errorf("accepted %s", bad)
			}
		}
	}
}

func TestAsdesiredStatistics(t *testing.T) {
	const raw = `{"total":10,"byStatus":{"open":4,"in_progress":3,"deferred":2,"closed":1},"blocked":3,"ready":1,"pinned":2,"templates":1,"gates":3,"epicsCloseable":4,"averageLeadTimeHours":1.5}`
	stats, err := asdesiredStatistics([]byte(raw))
	if err != nil || stats.TotalIssues != 10 || stats.OpenIssues != 4 || stats.InProgressIssues != 3 || stats.DeferredIssues != 2 || stats.ClosedIssues != 1 || *stats.BlockedIssues != 3 || *stats.ReadyIssues != 1 || stats.PinnedIssues != 2 || stats.TemplateIssues != 1 || stats.GateIssues != 3 || stats.EpicsEligibleForClosure != 4 || stats.AverageLeadTime != 1.5 {
		t.Fatalf("status: %+v, %v", stats, err)
	}
	for _, edit := range [][2]string{
		{`"total":10`, `"total":11`}, {`"total":10`, `"total":9`},
		{`"ready":1`, `"ready":null`}, {`"blocked":3`, `"blocked":null`},
		{`"averageLeadTimeHours":1.5`, `"averageLeadTimeHours":null`},
	} {
		bad := strings.Replace(raw, edit[0], edit[1], 1)
		if _, err := asdesiredStatistics([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestAsdesiredProjection(t *testing.T) {
	oldJSON, oldReadonly := jsonOutput, readonlyMode
	defer func() { jsonOutput, readonlyMode = oldJSON, oldReadonly }()
	ref := wire.CallArgument{Name: "ref", Value: wire.Ref{ID: "bd-a1"}}
	for _, tc := range []struct {
		argv []string
		path string
		args []wire.CallArgument
	}{
		{[]string{"list", "--limit", "0", "--json"}, "stdlib/list", []wire.CallArgument{arg("limit", 0)}},
		{[]string{"dep", "list", "bd-a1", "--direction", "up", "--json"}, "issue/dep/list", []wire.CallArgument{arg("refs", []wire.Ref{{ID: "bd-a1"}}), arg("direction", "up")}},
		{[]string{"ready", "--mol", "bd-a1", "--json"}, "issue/readyRead", []wire.CallArgument{arg("mol", wire.Ref{ID: "bd-a1"})}},
		{[]string{"ready", "--claim", "--json"}, "", nil},
		{[]string{"show", "bd-a1", "--json"}, "issue/show", []wire.CallArgument{ref}},
		{[]string{"show", "bd-a1", "--as-of", "HEAD", "--json"}, "", nil},
		{[]string{"stats", "--json"}, desiredStatus, nil},
		{[]string{"status", "--json"}, desiredStatus, nil},
		{[]string{"status", "--assigned"}, "", nil},
		{[]string{"count", "--json"}, "stdlib/count", asdesiredCountArgs(false)},
		{[]string{"count", "--include-ephemeral", "--json"}, "stdlib/count", nil},
		{[]string{"count", "--by-type"}, "", nil},
		{[]string{"types", "--json"}, "stdlib/types", nil},
		{[]string{"types", "--sections"}, "", nil},
		{[]string{"ping", "--json"}, "ops/ping", nil},
		{[]string{"config", "get", "issue_prefix", "--json"}, "ops/config/get", []wire.CallArgument{{Name: "key", Value: "issue_prefix"}}},
		{[]string{"config", "list", "--json"}, "ops/config/list", nil},
		{[]string{"config", "set", "custom.a", "x", "--json"}, "ops/config/set", []wire.CallArgument{{Name: "key", Value: "custom.a"}, {Name: "value", Value: "x"}}},
		{[]string{"config", "set", "custom.a"}, "", nil},
		{[]string{"config", "set", "custom.a", "x", "--force-git-tracked"}, "", nil},
		{[]string{"config", "get"}, "", nil},
		{[]string{"config", "unset", "custom.a", "--json"}, "ops/config/unset", []wire.CallArgument{{Name: "key", Value: "custom.a"}}},
		{[]string{"config", "unset"}, "", nil},
		{[]string{"config", "unset", "custom.a", "extra"}, "", nil},
		{[]string{"mol", "progress", "bd-a1", "--json"}, "issue/mol/progress", []wire.CallArgument{ref}},
		{[]string{"mol", "progress"}, "", nil},
		{[]string{"comments", "bd-a1", "--json"}, "stdlib/comments", []wire.CallArgument{ref}},
		{[]string{"label", "list", "bd-a1", "--json"}, "stdlib/label/list", []wire.CallArgument{ref}},
		{[]string{"state", "bd-a1", "mode", "--json"}, "issue/state", []wire.CallArgument{ref, {Name: "dimension", Value: "mode"}}},
		{[]string{"recall", "fdmem", "--json"}, "memory/recall", []wire.CallArgument{{Name: "key", Value: wire.Ref{ID: "fdmem"}}}},
		{[]string{"recall", "key@current", "--json"}, "memory/recall", []wire.CallArgument{{Name: "key", Value: wire.Ref{ID: "key@current"}}}},
		{[]string{"recall"}, "", nil},
		{[]string{"forget", "key@current", "--json"}, desiredForget, []wire.CallArgument{arg("key", wire.Ref{ID: "key@current"})}},
		{[]string{"dep", "add", "bd-a1", "bd-b2", "--json"}, desiredDepAdd, []wire.CallArgument{arg("source", wire.Ref{ID: "bd-a1"}), arg("target", wire.Ref{ID: "bd-b2"})}},
		{[]string{"link", "bd-a1", "bd-b2", "--json"}, desiredLink, []wire.CallArgument{arg("source", wire.Ref{ID: "bd-a1"}), arg("target", wire.Ref{ID: "bd-b2"})}},
		{[]string{"dep", "add", "bd-a1", "bd-b2", "--no-cycle-check"}, "", nil},
		{[]string{"link", "bd-a1", "bd-b2", "--type", "related"}, "", nil},
		{[]string{"dep", "remove", "bd-a1", "bd-b2", "--json"}, desiredDepRemove, []wire.CallArgument{arg("source", wire.Ref{ID: "bd-a1"}), arg("target", wire.Ref{ID: "bd-b2"})}},
		{[]string{"heartbeat", "bd-a1", "--json"}, desiredHeartbeat, []wire.CallArgument{ref}},
		{[]string{"heartbeat", "bd-a1", "--ttl", "2h"}, "", nil},
		{[]string{"state", "bd-a1"}, "", nil},
		{[]string{"set-state", "bd-a1", "mode=fast", "--reason", "ready", "--json"}, desiredSetState, []wire.CallArgument{ref, arg("assignment", "mode=fast"), arg("reason", "ready")}},
		{[]string{"set-state", "bd-a1"}, "", nil},
		{[]string{"label", "list", "bd-a1@"}, "", nil},
		{[]string{"label", "add", "bd-a1", "mode:active", "--json"}, desiredLabelAdd, []wire.CallArgument{arg("refs", []wire.Ref{{ID: "bd-a1"}}), arg("labels", []string{"mode:active"})}},
		{[]string{"label", "remove", "bd-a1", "x", "--json"}, desiredLabelRemove, []wire.CallArgument{arg("refs", []wire.Ref{{ID: "bd-a1"}}), arg("labels", []string{"x"})}},
		{[]string{"comments", "add", "bd-a1", "hello there", "--json"}, desiredComment, []wire.CallArgument{arg("target", wire.Ref{ID: "bd-a1"}), arg("body", "hello there")}},
		{[]string{"comments", "add", "bd-a1", "hello", "--author", "other"}, "", nil},
		{[]string{"comment", "bd-a1", "hello", "--json"}, desiredComment, []wire.CallArgument{arg("target", wire.Ref{ID: "bd-a1"}), arg("body", "hello")}},
		{[]string{"comments", "list"}, "", nil},
		{[]string{"comment", "list", "bd-a1"}, "", nil},
		{[]string{"comment", "add", "hello"}, "", nil},
		{[]string{"comment", "rm", "hello"}, "", nil},
		{[]string{"comment", "delete", "hello"}, "", nil},
		{[]string{"comments", "add", "list", "hello"}, "", nil},
		{[]string{"comments", "add", "add", "hello"}, "", nil},
		{[]string{"comments", "add", "rm", "hello"}, "", nil},
		{[]string{"comments", "add", "delete", "hello"}, "", nil},
		{[]string{"label", "add", "bd-a1"}, "", nil},
	} {
		jsonOutput = false
		calls := 0
		tree, err := asdesiredTree(func(path string, args []wire.CallArgument) error {
			calls++
			if path != tc.path || !reflect.DeepEqual(args, tc.args) || !jsonOutput {
				t.Errorf("%v: got %s %v (json=%v)", tc.argv, path, args, jsonOutput)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		tree.SetArgs(tc.argv)
		err = tree.Execute()
		// The local projection shares native pflag value bindings. Reset
		// them after every parse, including refusals such as show --as-of,
		// so subsequent cases and direct native command tests start clean.
		resetCommandFlags(rootCmd)
		if tc.path == "" {
			if err == nil || calls != 0 {
				t.Errorf("%v: expected refusal before calling, got err=%v calls=%d", tc.argv, err, calls)
			}
		} else if err != nil || calls != 1 {
			t.Errorf("%v: err=%v calls=%d", tc.argv, err, calls)
		}
	}
}

func TestAsdesiredParameters(t *testing.T) {
	tree, err := asdesiredTree(nil)
	if err != nil {
		t.Fatal(err)
	}
	var paths map[string][]desiredParameter
	if err := json.Unmarshal(desiredParameterJSON, &paths); err != nil {
		t.Fatal(err)
	}
	n := 0
	for path := range paths {
		a, _, _ := rootCmd.Find(strings.Fields(path))
		b, _, _ := tree.Find(strings.Fields(path))
		flags := func(cmd *cobra.Command) []desiredParameter {
			var out []desiredParameter
			cmd.LocalFlags().VisitAll(func(f *pflag.Flag) {
				if !f.Hidden && f.Name != "help" && f.Deprecated == "" {
					out = append(out, desiredParameter{f.Name, f.Shorthand, f.Value.Type(), f.DefValue, f.NoOptDefVal, f.Usage, f.Annotations})
				}
			})
			return out
		}
		want, got := flags(a), flags(b)
		if !reflect.DeepEqual(want, got) {
			t.Errorf("%s: CLI descriptors differ", path)
		}
		n += len(got)
	}
	if len(paths) != 92 || n != 467 {
		t.Fatalf("%d paths %d flags", len(paths), n)
	}
}
func TestAsdesiredExplicitDependencyKind(t *testing.T) {
	source, target := wire.Ref{ID: "bd-source"}, wire.Ref{ID: "bd-target"}
	id := depid.New(source.ID, target.ID)
	raw := fmt.Sprintf(`{"source":{"id":"bd-source"},"target":{"id":"bd-target"},"type":"related","edge":{"id":"%s"}}`, id)
	if err := validateDesiredEdgeKind(desiredLink, []byte(raw), source, target, "related"); err != nil {
		t.Fatal(err)
	}
	for _, edit := range [][2]string{
		{"related", "blocks"},
		{"bd-source", "bd-other"},
		{"bd-target", "bd-other"},
		{id, "wrong-id"},
		{fmt.Sprintf(`"%s"`, id), fmt.Sprintf(`"%s","rev":"v1"`, id)},
		{`"bd-source"`, `"bd-source","scope":{"url":"https://elsewhere.invalid"}`},
	} {
		bad := strings.Replace(raw, edit[0], edit[1], 1)
		if err := validateDesiredEdgeKind(desiredLink, []byte(bad), source, target, "related"); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestAsdesiredHelpInventory(t *testing.T) {
	tree, err := asdesiredTree(nil)
	if err != nil {
		t.Fatal(err)
	}
	var traffic map[string][]string
	if err := json.Unmarshal(desiredV0JSON, &traffic); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tree.SetOut(&buf)
	if err := tree.Help(); err != nil {
		t.Fatal(err)
	}
	for kind, paths := range traffic {
		for _, path := range paths {
			if !strings.Contains(buf.String(), "\n  "+fmt.Sprintf("%-22s ", path)) {
				t.Errorf("missing %s path %q", kind, path)
			}
		}
	}
}

func TestAsdesiredEntireCommandTree(t *testing.T) {
	calls := 0
	tree, err := asdesiredTree(func(string, []wire.CallArgument) error { calls++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	rows := reflectedInventory(tree)
	native := map[string]*cobra.Command{}
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		native[cmd.CommandPath()] = cmd
		for _, child := range cmd.Commands() {
			if cmd == rootCmd && child.Name() == "reflected" {
				continue
			}
			walk(child)
		}
	}
	walk(rootCmd)
	for _, row := range rows {
		c := native[row.Path]
		if c == nil {
			t.Errorf("unexpected or duplicate path %q", row.Path)
			continue
		}
		delete(native, row.Path)
		if row.Path == "bd" {
			continue
		}
		if row.Runnable != c.Runnable() {
			t.Errorf("%s runnable=%v; native=%v", row.Path, row.Runnable, c.Runnable())
		}
		if row.Status == "unavailable" {
			leaf, rest, err := tree.Find(strings.Fields(strings.TrimPrefix(row.Path, "bd ")))
			if err != nil || len(rest) != 0 || leaf.RunE == nil {
				t.Fatalf("%s missing placeholder", row.Path)
			}
			if err := leaf.RunE(leaf, nil); err == nil || !strings.Contains(err.Error(), "not implemented") {
				t.Fatalf("%s did not refuse: %v", row.Path, err)
			}
		}
	}
	for k := range native {
		t.Errorf("missing command %s", k)
	}
	if calls != 0 {
		t.Fatalf("placeholders called transport %d times", calls)
	}
}

func TestAsdesiredUnavailableHelp(t *testing.T) {
	for _, argv := range [][]string{{"graph", "--help"}, {"kv", "list", "--help"}, {"admin", "cleanup", "--help"}} {
		tree, err := asdesiredTree(nil)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		tree.SetOut(&out)
		tree.SetArgs(argv)
		if err := tree.Execute(); err != nil || !strings.Contains(out.String(), "no reflected implementation") {
			t.Errorf("%v: %v %s", argv, err, out.String())
		}
	}
}

// A synthetic member absent from both the Go command registry and catalog
// must bind and execute solely from the remote declaration.
func TestAsdesiredLiveInventory(t *testing.T) {
	for _, mode := range []string{"success", "missing", "duplicate", "incompatible", "removed flag", "unavailable", "readonly", "invalid value", "invalid output", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			var rows []liveMember
			if err := json.Unmarshal([]byte(`[
 {"packageAuthority":{"id":"urn:beads:cli:reflected"},"memberName":"bd","metadata":{"extern":{"cli":{"path":"bd","status":"group"}}}},
 {"packageAuthority":{"id":"urn:beads:cli:reflected"},"memberName":"bd/unseen","safe":true,"metadata":{"extern":{"cli":{"path":"bd unseen","implemented":true,"status":"projected","runnable":true,"binding":"example/probe"}}},"signature":{"async":"no","parameters":[{"name":"limit","type":{"kind":"json-type","jsonSchema":{"text":"{\"type\":\"integer\"}"}}}]}}
 ]`), &rows); err != nil {
				t.Fatal(err)
			}
			argv := []string{"unseen", "--limit", "2"}
			switch mode {
			case "missing":
				rows = nil
			case "duplicate":
				rows = append(rows, rows[1])
			case "incompatible":
				rows[1].Signature.Parameters[0].Type = nil
			case "removed flag":
				rows[1].Signature.Parameters = nil
			case "unavailable":
				rows[1].Metadata.Extern.CLI.Binding = ""
				argv = []string{"unseen"}
			case "readonly":
				rows[1].Safe = false
				argv = append(argv, "--readonly")
			case "invalid value":
				argv[2] = "x"
			case "invalid output":
				argv = append(argv, "--output-mode", "bad")
			case "unknown":
				argv = []string{"list"}
			}
			var out bytes.Buffer
			calls := 0
			tree, err := buildLiveTree(rows, func(path string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if path != "bd/unseen" || !safe || len(args) != 1 || args[0].Name != "limit" || args[0].Value != int64(2) {
					t.Fatalf("bad call: %s %v", path, args)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":[{"unexpected":"server-value"}]}`)}, nil
			})
			if err == nil {
				tree.SetOut(&out)
				tree.SetArgs(argv)
				err = tree.Execute()
			}
			if mode == "success" {
				if err != nil || calls != 1 || !strings.Contains(out.String(), "UNEXPECTED") || !strings.Contains(out.String(), "server-value") {
					t.Fatalf("error=%v calls=%d output=%s", err, calls, out.String())
				}
			} else if err == nil || calls != 0 {
				t.Fatalf("error=%v calls=%d", err, calls)
			}
		})
	}
}

func TestAsdesiredWholeMembers(t *testing.T) {
	raw := []json.RawMessage{
		json.RawMessage(`{"id":{"id":"sys/packages/sample/check"},"type":"operation","metadata":{"extern":{"cli":{"name":"probe","mount":"/"}}},"body":{"pure":true,"signature":{"parameters":[{"name":"scope","required":true,"type":{"kind":"union"}},{"name":"refs","type":{"kind":"array","element":{"kind":"ref"}},"metadata":{"extern":{"cli":{"positional":0,"flag":"id"}}}},{"name":"maxRows","type":{"kind":"scalar","of":"integer"},"metadata":{"extern":{"cli":{"flag":"limit"}}}}]}}}`),
		json.RawMessage(`{"id":{"id":"sys/packages/sample/disabled"},"type":"operation","metadata":{"playground":{"previewOnly":true}},"body":{}}`),
	}
	for _, args := range [][]string{{"probe", "demo-one", "--limit", "2"}, {"disabled"}} {
		rows, err := liveDeclarations(raw)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		tree, err := buildLiveTree(rows, func(route string, arguments []wire.CallArgument, safe bool) (*wire.CallResult, error) {
			calls++
			if !safe || route != "sample/check" || len(arguments) != 3 || arguments[0].Name != "scope" || arguments[0].Value != nil || arguments[1].Name != "refs" || arguments[2].Name != "maxRows" || arguments[2].Value != int64(2) {
				t.Fatalf("%s %+v", route, arguments)
			}
			return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":2}`)}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		tree.SetArgs(args)
		tree.SetOut(new(bytes.Buffer))
		err = tree.Execute()
		if args[0] == "probe" && (err != nil || calls != 1) || args[0] == "disabled" && (err == nil || calls != 0) {
			t.Fatalf("%v: %v, %d calls", args, err, calls)
		}
	}
}

func TestAsdesiredLiveNestedHelp(t *testing.T) {
	var raw []json.RawMessage
	for _, name := range []string{"add", "list", "remove"} {
		raw = append(raw, json.RawMessage(fmt.Sprintf(`{"id":{"id":"sys/packages/issue/dep/%s"},"type":"operation","metadata":{"extern":{"cli":{"mount":"/","name":"dep %s"}},"playground":{"previewOnly":true}},"body":{"about":"Dependency %s"}}`, name, name, name)))
	}
	members, err := liveDeclarations(raw)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := buildLiveTree(members, func(string, []wire.CallArgument, bool) (*wire.CallResult, error) {
		t.Fatal("help invoked an operation")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tree.SetOut(&buf)
	tree.SetArgs([]string{"dep", "--help"})
	if err := tree.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"add", "list", "remove"} {
		if !strings.Contains(buf.String(), "\n  "+name+" ") {
			t.Fatalf("missing %s: %s", name, buf.String())
		}
	}
}

func TestLivePositionalNameWithControlSequence(t *testing.T) {
	name := "id\x1b]0;title\x07"
	m := liveMember{flags: map[string]string{name: "ref"}, positions: map[string]int{name: 0}}
	m.Signature.Parameters = []reflectedParam{{Name: name, Required: true, Type: json.RawMessage(`{"kind":"json-type","jsonSchema":{"text":"{\"type\":\"string\"}"}}`)}}
	if _, err := liveParameters(&cobra.Command{Use: "show"}, m); err == nil {
		t.Fatal("accepted terminal escape in positional parameter with safe flag alias")
	}
}
