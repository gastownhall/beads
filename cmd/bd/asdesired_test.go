package main

import (
	"fmt"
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
		if tc.path == "" {
			if err == nil || calls != 0 {
				t.Errorf("%v: expected refusal before calling, got err=%v calls=%d", tc.argv, err, calls)
			}
		} else if err != nil || calls != 1 {
			t.Errorf("%v: err=%v calls=%d", tc.argv, err, calls)
		}
	}
}
