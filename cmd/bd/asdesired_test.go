package main

import (
	"reflect"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

func TestAsdesiredProjection(t *testing.T) {
	oldJSON, oldReadonly := jsonOutput, readonlyMode
	defer func() { jsonOutput, readonlyMode = oldJSON, oldReadonly }()
	ref := wire.CallArgument{Name: "ref", Value: wire.Ref{ID: "bd-a1"}}
	for _, tc := range []struct {
		argv []string
		path string
		args []wire.CallArgument
	}{
		{[]string{"count", "--json"}, "stdlib/count", asdesiredCountArgs(false)},
		{[]string{"count", "--include-ephemeral", "--json"}, "stdlib/count", nil},
		{[]string{"count", "--by-type"}, "", nil},
		{[]string{"types", "--json"}, "stdlib/types", nil},
		{[]string{"types", "--sections"}, "", nil},
		{[]string{"ping", "--json"}, "ops/ping", nil},
		{[]string{"config", "get", "issue_prefix", "--json"}, "ops/config/get", []wire.CallArgument{{Name: "key", Value: "issue_prefix"}}},
		{[]string{"config", "list", "--json"}, "ops/config/list", nil},
		{[]string{"config", "get"}, "", nil},
		{[]string{"mol", "progress", "bd-a1", "--json"}, "issue/mol/progress", []wire.CallArgument{ref}},
		{[]string{"mol", "progress"}, "", nil},
		{[]string{"comments", "bd-a1", "--json"}, "stdlib/comments", []wire.CallArgument{ref}},
		{[]string{"label", "list", "bd-a1", "--json"}, "stdlib/label/list", []wire.CallArgument{ref}},
		{[]string{"state", "bd-a1", "mode", "--json"}, "issue/state", []wire.CallArgument{ref, {Name: "dimension", Value: "mode"}}},
		{[]string{"recall", "fdmem", "--json"}, "memory/recall", []wire.CallArgument{{Name: "key", Value: wire.Ref{ID: "fdmem"}}}},
		{[]string{"recall", "key@current", "--json"}, "memory/recall", []wire.CallArgument{{Name: "key", Value: wire.Ref{ID: "key@current"}}}},
		{[]string{"recall"}, "", nil},
		{[]string{"state", "bd-a1"}, "", nil},
		{[]string{"label", "list", "bd-a1@"}, "", nil},
		{[]string{"label", "add", "bd-a1", "mode:active"}, "", nil},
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
		if tc.path == "" {
			if err == nil || calls != 0 {
				t.Errorf("%v: expected refusal before calling, got err=%v calls=%d", tc.argv, err, calls)
			}
		} else if err != nil || calls != 1 {
			t.Errorf("%v: err=%v calls=%d", tc.argv, err, calls)
		}
	}
}
