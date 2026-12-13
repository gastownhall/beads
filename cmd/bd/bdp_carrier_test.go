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

// Each generic command, with its main flags, goes as the operation where
// the service offers it, else as the primitive, else it is refused (Donna,
// 2026-12-10: "If operation is there, use it. If not, if primitive is
// there, use it. Else fail."). On a service that offers both, the carrier
// is the operation exactly where an operation carries the command.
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
		line                   string
		run                    func() (bool, error)
		both, primitive, opnly string
	}{
		{"kv get KEY", func() (bool, error) { return bdpKVGet(ctxGeneric, "color") }, "op stdlib/kv/get", "get", "op stdlib/kv/get"},
		{"kv set KEY VALUE", func() (bool, error) { return bdpKVSet(ctxGeneric, "color", "blue") }, "op stdlib/kv/set", "put", "op stdlib/kv/set"},
		{"kv clear KEY", func() (bool, error) { return bdpKVClear(ctxGeneric, "color") }, "op stdlib/kv/clear", "put", "op stdlib/kv/clear"},
		{"kv list", func() (bool, error) { return bdpKVList(ctxGeneric, "") }, "op stdlib/kv/list", "list", "op stdlib/kv/list"},
		{"kv list --prefix P", func() (bool, error) { return bdpKVList(ctxGeneric, "app.") }, "op stdlib/kv/list", "list", "op stdlib/kv/list"},
		{"remember TEXT --key KEY", func() (bool, error) { memoryKeyFlag = "gate"; return bdpRemember(ctxGeneric, "Run the gate") }, "op memory/remember", "put", "op memory/remember"},
		{"remember KEY (a read)", func() (bool, error) { memoryKeyFlag = ""; return bdpRemember(ctxGeneric, "gate") }, "op memory/recall", "get", "op memory/recall"},
		{"recall KEY", func() (bool, error) { return bdpRecall(ctxGeneric, "gate") }, "op memory/recall", "get", "op memory/recall"},
		{"memories", func() (bool, error) { return bdpMemories(ctxGeneric, "") }, "op memory/memories", "list", "op memory/memories"},
		{"memories SEARCH", func() (bool, error) { return bdpMemories(ctxGeneric, "gate") }, "op memory/memories", "list", "op memory/memories"},
		{"forget KEY", func() (bool, error) { return bdpForget(ctxGeneric, "gate") }, "op memory/forget", "delete", "op memory/forget"},
		{"stale", func() (bool, error) { return bdpStale(ctxGeneric, stale(), 30, "", 5) }, "op stdlib/query", "list", "refused"},
		{"stale --status S", func() (bool, error) { return bdpStale(ctxGeneric, stale(), 30, "in_progress", 5) }, "op stdlib/query", "list", "refused"},
		{"comments ID", func() (bool, error) { return bdpComments(ctxGeneric, "bd-1", false) }, "list", "list", "refused"},
		{"label list ID", func() (bool, error) { return bdpLabelList(ctxGeneric, "bd-1") }, "list", "list", "refused"},
		{"label list-all", func() (bool, error) { return bdpLabelListAll(ctxGeneric) }, "list", "list", "refused"},
		{"tag ID LABEL", func() (bool, error) { return bdpTag(ctxGeneric, "bd-1", "x") }, "put", "put", "refused"},
		{"versions ID", func() (bool, error) { return bdpVersions(ctxGeneric, "bd-1") }, "revisions", "revisions", "error"},
		{"count", func() (bool, error) { return bdpCount(ctxGeneric, count()) }, "op stdlib/count", "refused", "refused"},
		{"search TEXT", func() (bool, error) { return bdpSearch(ctxGeneric, search(), "bd-5q") }, "op stdlib/query", "refused", "refused"},
		{"duplicates", func() (bool, error) { return bdpDuplicates(ctxGeneric, false, false) }, "op stdlib/duplicates", "refused", "refused"},
		{"lint", func() (bool, error) { return bdpLint(ctxGeneric, nil, "", "") }, "op stdlib/lint", "refused", "refused"},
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
		// The operation wins wherever the service offers one for the line:
		// on "both" the carrier is an operation exactly where it is one on a
		// service that offers the operations alone, except where that
		// service cannot spell the line's filter (it has no list).
		hasOperation := strings.HasPrefix(tc.opnly, "op ") || tc.opnly == "refused" && strings.HasPrefix(tc.both, "op ")
		if strings.HasPrefix(got["both"], "op ") != hasOperation {
			t.Errorf("%s: on a service with both it went as %q, and an operation carries it is %v", tc.line, got["both"], hasOperation)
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
	// With no count to call, it is the list of every label, counted here.
	noCount := newGenericService(t, `{"call":{},"list":{"conditions":["isType"]}}`, nil)
	reqs, _, _, code = noCount.run(false, func() (bool, error) { return bdpLabelListAll(ctxGeneric) })
	expectOne(t, "label list-all with no count", reqs, code, `GET /-/list?where=[{"exact":false,"kind":"isType","type":"stdlib/Label"}]`, 0)
}

// manyNameCase is one service for TestRoutedShowManyName and
// TestRoutedDeleteManyName: the standard library members it reflects, by
// their member names, and the start of the one request bd sends, with the
// operation's path and the name of the argument that carries the ids. An
// empty want is a refusal that names every name, newest first.
type manyNameCase struct {
	name    string
	members []string
	want    string
}

// runManyNames runs line on a service offering each case's names, beside
// the standard library's query, and checks what bd sent or refused. names
// are the qualified names the refusal gives, newest first.
func runManyNames(t *testing.T, core string, cmd *cobra.Command, line []string, answer string, names []string, cases []manyNameCase) {
	t.Helper()
	for _, tc := range cases {
		members := []bdproute.Member{{Authority: stdlibAuthority, Name: "query"}}
		for _, m := range tc.members {
			members = append(members, bdproute.Member{Authority: stdlibAuthority, Name: m})
		}
		svc := newGenericService(t, core, members)
		svc.answers(200, answer)
		reqs, _, errOut, code := svc.run(false, routedOn(t, svc, cmd, line[0], line[1:]...))
		if tc.want != "" {
			if len(reqs) != 1 || !strings.HasPrefix(reqs[0], tc.want) {
				t.Errorf("%s %s: exit %d, requests %q; want one %s", line[0], tc.name, code, reqs, tc.want)
			}
			continue
		}
		at, ordered := -1, code == bdpExitNotSupported && len(reqs) == 0
		for _, name := range names {
			next := strings.Index(errOut, "operation "+name+",")
			ordered = ordered && next > at
			at = next
		}
		if !ordered {
			t.Errorf("%s %s: exit %d, requests %q, stderr %q; want a refusal naming %s in that order", line[0], tc.name, code, reqs, errOut, strings.Join(names, ", "))
		}
	}
}

// bd show with several ids is one call of the standard library's show,
// stdlib/show (bdp-cli §6.2, gastownhall/bdp#739), with the ids as refs. A
// service that has not moved to it is sent an earlier name: the draft's
// showResources, with the ids as resources, or showMany or getMany, with
// them as refs. The newest name a service offers wins, and with none bd
// refuses, naming stdlib/show first.
func TestRoutedShowManyName(t *testing.T) {
	const (
		showNew   = `POST /sys/packages/stdlib/show/-/call {"arguments":[{"name":"refs","value":[{"id":"a"},{"id":"b"}]}]}`
		resources = `POST /sys/packages/stdlib/showResources/-/call {"arguments":[{"name":"resources","value":[{"id":"a"},{"id":"b"}]}]}`
		showMany  = `POST /sys/packages/stdlib/showMany/-/call {"arguments":[{"name":"refs","value":[{"id":"a"},{"id":"b"}]}]}`
		getMany   = `POST /sys/packages/stdlib/getMany/-/call {"arguments":[{"name":"refs","value":[{"id":"a"},{"id":"b"}]}]}`
	)
	runManyNames(t, readsCore, showCmd, []string{"show", "a", "b"},
		`{"outcome":{"kind":"success","value":{"found":[],"missing":[{"ref":{"id":"a"}},{"ref":{"id":"b"}}]}}}`,
		[]string{bdproute.ShowOperation, bdproute.ShowResourcesOperation, bdproute.ShowManyOperation, bdproute.GetManyOperation},
		[]manyNameCase{
			{"new only", []string{"show"}, showNew},
			{"new and today's", []string{"showMany", "show"}, showNew},
			{"every name", []string{"getMany", "showMany", "showResources", "show"}, showNew},
			{"draft only", []string{"showResources"}, resources},
			{"showMany only", []string{"showMany"}, showMany},
			{"getMany only", []string{"getMany"}, getMany},
			{"draft and getMany", []string{"getMany", "showResources"}, resources},
			{"both old", []string{"getMany", "showMany"}, showMany},
			{"neither", nil, ""},
		})
}

// bd delete with several ids is one call of the standard library's
// delete, stdlib/delete (bdp-cli §6.2, gastownhall/bdp#739), with the ids
// as refs. A service that has not moved to it is sent an earlier name: the
// draft's deleteResources, with the ids as resources, or deleteMany, with
// them as refs. The newest name wins, and with none bd refuses, naming
// stdlib/delete first.
func TestRoutedDeleteManyName(t *testing.T) {
	const (
		deleteNew  = `POST /sys/packages/stdlib/delete/-/call {"arguments":[{"name":"refs","value":[{"id":"a"},{"id":"b"}]}`
		resources  = `POST /sys/packages/stdlib/deleteResources/-/call {"arguments":[{"name":"resources","value":[{"id":"a"},{"id":"b"}]}`
		deleteMany = `POST /sys/packages/stdlib/deleteMany/-/call {"arguments":[{"name":"refs","value":[{"id":"a"},{"id":"b"}]}`
	)
	runManyNames(t, writesCore, deleteCmd, []string{"delete", "a", "b", "--force"},
		`{"outcome":{"kind":"success","value":[{"ref":{"id":"a"},"status":"deleted","rev":"r9"},{"ref":{"id":"b"},"status":"deleted","rev":"r9"}]}}`,
		[]string{bdproute.DeleteOperation, bdproute.DeleteResourcesOperation, bdproute.DeleteManyOperation},
		[]manyNameCase{
			{"new only", []string{"delete"}, deleteNew},
			{"new and today's", []string{"deleteMany", "delete"}, deleteNew},
			{"draft only", []string{"deleteResources"}, resources},
			{"today's only", []string{"deleteMany"}, deleteMany},
			{"draft and today's", []string{"deleteMany", "deleteResources"}, resources},
			{"neither", nil, ""},
		})
}

// A stdlib facade is never sent to the issue package's operation of the
// same bare name: on a service whose issue package alone reflects show
// and delete, several ids are refused, and nothing is sent.
func TestRoutedFacadeIgnoresIssueNames(t *testing.T) {
	for _, tc := range []struct {
		core string
		cmd  *cobra.Command
		line []string
		op   string
	}{
		{readsCore, showCmd, []string{"show", "a", "b"}, bdproute.ShowOperation},
		{writesCore, deleteCmd, []string{"delete", "a", "b", "--force"}, bdproute.DeleteOperation},
	} {
		svc := newGenericService(t, tc.core, []bdproute.Member{
			{Authority: stdlibAuthority, Name: "query"},
			{Authority: bdproute.AuthorityIssue, Name: "show"},
			{Authority: bdproute.AuthorityIssue, Name: "delete"},
		})
		reqs, _, errOut, code := svc.run(false, routedOn(t, svc, tc.cmd, tc.line[0], tc.line[1:]...))
		if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "operation "+tc.op+",") {
			t.Errorf("%s on issue/%s only: exit %d, requests %q, stderr %q; want a refusal naming %s", tc.line[0], tc.line[0], code, reqs, errOut, tc.op)
		}
	}
}
