package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/bdproute"
)

// The three services the carrier table runs each generic command against:
// one that offers Core's primitives and reflects the standard library's
// and the memory package's operations, one with the primitives only, and
// one with the operations only.
const (
	carrierPrimitives = `"get":{},"put":{},"create":{},"revisions":{},"pull":{},"delete":{"precondition":true},` +
		`"list":{"conditions":["compare","matches","has","missing","isType"],"sort":true}`
	carrierBoth          = `{"call":{},` + carrierPrimitives + `}`
	carrierPrimitiveOnly = `{` + carrierPrimitives + `}`
	carrierOperationOnly = `{"call":{}}`
)

var carrierMembers = []bdproute.Member{
	{Authority: stdlibAuthority, Name: "kv/get"}, {Authority: stdlibAuthority, Name: "kv/set"},
	{Authority: stdlibAuthority, Name: "kv/clear"}, {Authority: stdlibAuthority, Name: "kv/list"},
	{Authority: stdlibAuthority, Name: bdproute.QueryOperation}, {Authority: stdlibAuthority, Name: bdproute.CountOperation},
	{Authority: stdlibAuthority, Name: bdproute.DuplicatesOperation}, {Authority: stdlibAuthority, Name: bdproute.LintOperation},
	{Authority: memoryAuthority, Name: "remember"}, {Authority: memoryAuthority, Name: "recall"},
	{Authority: memoryAuthority, Name: "memories"}, {Authority: memoryAuthority, Name: "forget"},
}

// carrierOf names how a command was sent, from the requests it sent: the
// operation it called ("op stdlib/kv/get"), the primitive it sent ("get"),
// or, when it sent neither, "refused" for bd's refusal (exit 3) and
// "error" for any other exit. Reading what the service offers again is
// not the command.
func carrierOf(reqs []string, code int) string {
	for _, r := range reqs {
		method, rest, _ := strings.Cut(r, " ")
		path, _, _ := strings.Cut(rest, " ")
		path, _, _ = strings.Cut(path, "?")
		switch {
		case path == "/sys/capabilities" || strings.Contains(path, "/stdlib/reflect/"):
			continue
		case strings.HasSuffix(path, "/-/call"):
			return "op " + strings.TrimSuffix(strings.TrimPrefix(path, "/sys/packages/"), "/-/call")
		case method == "GET" && path == "/-/list":
			return "list"
		case method == "GET" && strings.HasSuffix(path, "/-/revisions"):
			return "revisions"
		case method == "POST" && path == "/-/create":
			return "create"
		default:
			return strings.ToLower(method)
		}
	}
	if code == bdpExitNotSupported {
		return "refused"
	}
	return "error"
}

// Each generic command, with its main flags, goes as the primitive where
// the service offers it and that one request answers the command line by
// itself, and as the operation where it does not (Donna, 2026-12-10,
// gastownhall/bdp#810 decision 1). On a service that offers both, the
// carrier is the primitive exactly where the line fits it.
func TestGenericCarrierTable(t *testing.T) {
	oldKey := memoryKeyFlag
	t.Cleanup(func() { memoryKeyFlag = oldKey })
	cmdOf := func(register func(*cobra.Command), args ...string) func() *cobra.Command {
		return func() *cobra.Command { return freshFlags(t, register, args...) }
	}
	stale, count, search := cmdOf(staleFlags), cmdOf(registerCountFlags), cmdOf(searchFlags)
	// stale, count, search, duplicates and lint spell their filter in the
	// conditions the service's list advertises, operation or not, so a
	// service with no list cannot be asked them: their "operation only"
	// column is a refusal before any carrier is picked.
	for _, tc := range []struct {
		line string
		run  func() (bool, error)
		// fits says the primitive answers the line by itself.
		fits                   bool
		both, primitive, opnly string
	}{
		{"kv get KEY", func() (bool, error) { return bdpKVGet(ctxGeneric, "color") }, true, "get", "get", "op stdlib/kv/get"},
		{"kv set KEY VALUE", func() (bool, error) { return bdpKVSet(ctxGeneric, "color", "blue") }, true, "put", "put", "op stdlib/kv/set"},
		{"kv clear KEY", func() (bool, error) { return bdpKVClear(ctxGeneric, "color") }, true, "put", "put", "op stdlib/kv/clear"},
		{"kv list", func() (bool, error) { return bdpKVList(ctxGeneric, "") }, true, "list", "list", "op stdlib/kv/list"},
		{"kv list --prefix P", func() (bool, error) { return bdpKVList(ctxGeneric, "app.") }, true, "list", "list", "op stdlib/kv/list"},
		{"kv list --prefix P*, a glob metacharacter", func() (bool, error) { return bdpKVList(ctxGeneric, "app*") }, false, "op stdlib/kv/list", "refused", "op stdlib/kv/list"},
		{"remember TEXT --key KEY", func() (bool, error) { memoryKeyFlag = "gate"; return bdpRemember(ctxGeneric, "Run the gate") }, true, "put", "put", "op memory/remember"},
		{"remember KEY (a read)", func() (bool, error) { memoryKeyFlag = ""; return bdpRemember(ctxGeneric, "gate") }, true, "get", "get", "op memory/recall"},
		{"recall KEY", func() (bool, error) { return bdpRecall(ctxGeneric, "gate") }, true, "get", "get", "op memory/recall"},
		{"memories", func() (bool, error) { return bdpMemories(ctxGeneric, "") }, true, "list", "list", "op memory/memories"},
		{"memories SEARCH", func() (bool, error) { return bdpMemories(ctxGeneric, "gate") }, false, "op memory/memories", "refused", "op memory/memories"},
		{"forget KEY", func() (bool, error) { return bdpForget(ctxGeneric, "gate") }, true, "delete", "delete", "op memory/forget"},
		{"stale", func() (bool, error) { return bdpStale(ctxGeneric, stale(), 30, "", 5) }, true, "list", "list", "refused"},
		{"stale --status S", func() (bool, error) { return bdpStale(ctxGeneric, stale(), 30, "in_progress", 5) }, true, "list", "list", "refused"},
		{"comments ID", func() (bool, error) { return bdpComments(ctxGeneric, "bd-1", false) }, true, "list", "list", "refused"},
		{"label list ID", func() (bool, error) { return bdpLabelList(ctxGeneric, "bd-1") }, true, "list", "list", "refused"},
		{"label list-all", func() (bool, error) { return bdpLabelListAll(ctxGeneric) }, false, "refused", "refused", "refused"},
		{"tag ID LABEL", func() (bool, error) { return bdpTag(ctxGeneric, "bd-1", "x") }, true, "put", "put", "refused"},
		{"versions ID", func() (bool, error) { return bdpVersions(ctxGeneric, "bd-1") }, true, "revisions", "revisions", "error"},
		{"count", func() (bool, error) { return bdpCount(ctxGeneric, count()) }, false, "op stdlib/count", "refused", "refused"},
		{"search TEXT", func() (bool, error) { return bdpSearch(ctxGeneric, search(), "bd-5q") }, false, "op stdlib/query", "refused", "refused"},
		{"duplicates", func() (bool, error) { return bdpDuplicates(ctxGeneric, false, false) }, false, "op stdlib/duplicates", "refused", "refused"},
		{"lint", func() (bool, error) { return bdpLint(ctxGeneric, nil, "", "") }, false, "op stdlib/lint", "refused", "refused"},
	} {
		got := map[string]string{}
		for _, p := range []struct {
			name, core string
			members    []bdproute.Member
		}{
			{"both", carrierBoth, carrierMembers},
			{"primitive", carrierPrimitiveOnly, nil},
			{"operation", carrierOperationOnly, carrierMembers},
		} {
			svc := newGenericService(t, p.core, p.members)
			reqs, _, _, code := svc.run(false, tc.run)
			got[p.name] = carrierOf(reqs, code)
		}
		if got["both"] != tc.both || got["primitive"] != tc.primitive || got["operation"] != tc.opnly {
			t.Errorf("%s: both %q, primitive only %q, operation only %q; want %q, %q, %q",
				tc.line, got["both"], got["primitive"], got["operation"], tc.both, tc.primitive, tc.opnly)
		}
		onPrimitive := got["both"] != "refused" && got["both"] != "error" && !strings.HasPrefix(got["both"], "op ")
		if onPrimitive != tc.fits {
			t.Errorf("%s: on a service with both it went as %q, and the primitive fits it is %v", tc.line, got["both"], tc.fits)
		}
	}
}

// bd memories SEARCH is the operation, with the search as its searchText:
// the service narrows, and bd prints what it answers. bd label list-all,
// under the grouped count's trial, is one count of the labels grouped by
// name.
func TestGenericOperationArguments(t *testing.T) {
	svc := newGenericService(t, carrierOperationOnly, carrierMembers)
	svc.answers(200, `{"outcome":{"kind":"success","value":[{"ref":{"id":"gate"},"title":"Run the gate"},{"ref":{"id":"other"},"title":"Unrelated"}]}}`)
	reqs, out, _, code := svc.run(true, func() (bool, error) { return bdpMemories(ctxGeneric, "GATE") })
	expectOne(t, "memories GATE", reqs, code, `POST /sys/packages/memory/memories/-/call {"arguments":[{"name":"searchText","value":"GATE"}]}`, 0)
	if !strings.Contains(out, `"other"`) {
		t.Errorf("memories GATE --json filtered the service's answer on bd's side: %s", out)
	}

	trialGroupedCount(t)
	withList := newGenericService(t, `{"call":{},"list":{"conditions":["isType"]}}`, carrierMembers)
	withList.answers(200, `{"outcome":{"kind":"success","value":{"total":3,"groups":[{"key":"x","count":2},{"key":"y","count":1}]}}}`)
	reqs, out, _, code = withList.run(true, func() (bool, error) { return bdpLabelListAll(ctxGeneric) })
	expectOne(t, "label list-all", reqs, code, `POST /sys/packages/stdlib/count/-/call {"arguments":[{"name":"where","value":{"kind":"all","of":[{"condition":{"exact":false,"kind":"isType","type":"stdlib/Label"},"kind":"cond"}]}},{"name":"groupBy","value":["body","name"]}]}`, 0)
	if !strings.Contains(out, `"label": "x"`) || !strings.Contains(out, `"count": 2`) {
		t.Errorf("label list-all --json printed %s", out)
	}
	// With no count to call, it is refused.
	noCount := newGenericService(t, `{"call":{},"list":{"conditions":["isType"]}}`, nil)
	reqs, _, errOut, code := noCount.run(false, func() (bool, error) { return bdpLabelListAll(ctxGeneric) })
	if code != bdpExitNotSupported || !strings.Contains(errOut, "operation count") {
		t.Errorf("label list-all with no count: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}
