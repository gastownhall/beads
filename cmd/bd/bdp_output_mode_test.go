package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/types"
)

// --output-mode json on the commands a BDP service carries: the routed
// eight and the ones that are not about issues. Each prints the service's
// own answer and nothing of bd's native shape, and --json alone prints
// what it always has, whatever the bdp.output-mode setting says.

// What the stand-in answers with. One value has <, > and &: bd prints a
// string as the service wrote it, and does not escape it again.
const (
	outModeResource = `{"id":{"id":"kv/color","rev":"r1"},"type":"stdlib/KvEntry","body":{"value":"<blue & green>"}}`
	outModeOther    = `{"id":{"id":"kv/size","rev":"r4"},"type":"stdlib/KvEntry","body":{"value":"9"}}`
	outModeWrite    = `{"id":"x1","rev":"r2"}`
	outModeDelete   = `{"rev":"r9","cascaded":[],"dryRun":false}`
	outModeItems    = `{"items":[` + outModeResource + `,` + outModeOther + `]}`
	outModeSignpost = `{"protocol":"bdp","version":"0.2.3"}`
	outModeAck      = `{"acceptedThrough":1,"credit":10,"results":[{"kind":"accepted","ordinal":1}],"complete":true,"tallies":{"imported":1,"skipped":0,"conflicts":[]}}`
	outModeQuery    = `{"initial":[` + readsRow + `]}`
	outModeRows     = `{"items":[` + readsRow + `]}`
	outModeStream   = `{"kind":"export-begin","scope":"/","cursor":"c1"}` + "\n" + `{"id":{"id":"a","rev":"r1"},"type":"issue/task","body":{"title":"T"}}` + "\n" + `{"kind":"export-end","count":1}` + "\n"
)

const outModeCore = `{"call":{},"pull":{},"get":{},"put":{},"create":{},"patch":{"ifRevision":true,"precondition":true},` +
	`"delete":{"cascade":true,"precondition":true},"revisions":{},"import":{},"export":{},` +
	`"list":{"conditions":["compare","matches","has","missing","isType"]}}`

// outModeOpsCore is outModeCore without the primitives bd kv and the
// memory commands would send: where a service offers both, the primitive
// goes first, so the operations are seen only where it is not offered.
const outModeOpsCore = `{"call":{},"pull":{},"create":{},"patch":{"ifRevision":true,"precondition":true},` +
	`"revisions":{},"import":{},"export":{},` +
	`"list":{"conditions":["compare","matches","has","missing","isType"]}}`

// outModeMembers is every operation the commands here bind to.
func outModeMembers() []bdproute.Member {
	var members []bdproute.Member
	for _, name := range []string{"query", "count", "getMany", "deleteMany", "batch", "duplicates", "similar", "lint", "kv/get", "kv/set", "kv/clear", "kv/list"} {
		members = append(members, bdproute.Member{Authority: stdlibAuthority, Name: name})
	}
	for _, name := range []string{"remember", "recall", "memories", "forget"} {
		members = append(members, bdproute.Member{Authority: memoryAuthority, Name: name})
	}
	return members
}

// outModeRow is one command: how it is run, what the service answers, and
// what --output-mode json then prints.
type outModeRow struct {
	name string
	// run is the command. flags is added to a routed command's own line.
	run func(flags ...string) (bool, error)
	// answer is the body of every answer; answerBy picks one by request.
	answer   string
	answerBy func(method, path, query string) (int, string)
	// want is what is printed: JSON, or for an export the stream.
	want string
	// stream says want is printed as it is, not as indented JSON.
	stream bool
}

// outModeValue wraps a value as a call's successful outcome.
func outModeValue(value string) string {
	return `{"outcome":{"kind":"success","value":` + value + `}}`
}

// outModePretty is how --output-mode json prints the JSON value v.
func outModePretty(t *testing.T, v string) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Indent(&buf, []byte(v), "", "  "); err != nil {
		t.Fatalf("%s is not JSON: %v", v, err)
	}
	return buf.String() + "\n"
}

// outModeStable takes out what differs from one run of a command to the
// next: a time, and how long a ping took.
var outModeUnstable = regexp.MustCompile(`\d{4}-\d\d-\d\dT[0-9:.]+(Z|[+-]\d\d:\d\d)?|_ms":\s*\d+`)

func outModeStable(s string) string { return outModeUnstable.ReplaceAllString(s, "~") }

// outModeFlag sets --output-mode for the length of one run.
func outModeFlag(t *testing.T, mode string) func() {
	t.Helper()
	old := bdpOutputModeFlag
	bdpOutputModeFlag = mode
	return func() { bdpOutputModeFlag = old }
}

// outModeGeneric is the commands that are not about issues, on a service
// that offers the primitives alone (ops false) or the operations too.
func outModeGeneric(t *testing.T, ops bool) []outModeRow {
	gen := func(fn func() (bool, error)) func(...string) (bool, error) {
		return func(...string) (bool, error) { return fn() }
	}
	// said prints a new comment as bd comment does.
	said := func(c *types.Comment) error {
		if jsonOutput {
			return outputJSON(c)
		}
		fmt.Printf("Comment added to %s\n", c.IssueID)
		return nil
	}
	if ops {
		batchValue := `[{"id":"2","outcome":{"kind":"success","value":{"id":"bd-1","rev":"r2"}}},{"id":"4","outcome":{"kind":"success","value":{"id":"bd-9","rev":"r1"}}}]`
		labelsValue := `[{"id":"1","outcome":{"kind":"success","value":{"id":"l1","rev":"r1"}}},{"id":"2","outcome":{"kind":"success","value":{"id":"l2","rev":"r1"}}}]`
		grouped := `{"total":6,"groups":[{"key":"open","count":4},{"key":"closed","count":2}]}`
		labelsGrouped := `{"total":3,"groups":[{"key":"x","count":2},{"key":"y","count":1}]}`
		return []outModeRow{
			{name: "kv get", run: gen(func() (bool, error) { return bdpKVGet(ctxGeneric, "color") }), answer: outModeValue(`{"key":"color","value":"<blue & green>"}`), want: `{"key":"color","value":"<blue & green>"}`},
			{name: "kv set", run: gen(func() (bool, error) { return bdpKVSet(ctxGeneric, "color", "blue") }), answer: outModeValue(`{"key":"color","value":"blue"}`), want: `{"key":"color","value":"blue"}`},
			{name: "kv clear", run: gen(func() (bool, error) { return bdpKVClear(ctxGeneric, "color") }), answer: outModeValue(`{"rev":"r3"}`), want: `{"rev":"r3"}`},
			// A prefix holding a glob metacharacter has no list condition, so
			// even where list is offered it is the operation.
			{name: "kv list --prefix c*", run: gen(func() (bool, error) { return bdpKVList(ctxGeneric, "c*") }), answer: outModeValue(`[{"key":"color","value":"blue"}]`), want: `[{"key":"color","value":"blue"}]`},
			{name: "remember", run: gen(func() (bool, error) { return bdpRemember(ctxGeneric, "Always run the gate first") }), answer: outModeValue(`{"title":"Always run the gate first","body":"Always run the gate first"}`), want: `{"title":"Always run the gate first","body":"Always run the gate first"}`},
			{name: "recall", run: gen(func() (bool, error) { return bdpRecall(ctxGeneric, "gate") }), answer: outModeValue(`{"title":"T","body":"B"}`), want: `{"title":"T","body":"B"}`},
			// A search is the operation's: no list filter says it.
			{name: "memories SEARCH", run: gen(func() (bool, error) { return bdpMemories(ctxGeneric, "gate") }), answer: outModeValue(`[{"ref":{"id":"gate"},"title":"T"}]`), want: `[{"ref":{"id":"gate"},"title":"T"}]`},
			{name: "forget", run: gen(func() (bool, error) { return bdpForget(ctxGeneric, "gate") }), answer: outModeValue(`"r9"`), want: `"r9"`},
			{name: "count", run: gen(func() (bool, error) { return bdpCount(ctxGeneric, freshFlags(t, copyFlags(countCmd))) }), answer: outModeValue(`7`), want: `7`},
			{name: "search", run: gen(func() (bool, error) { return bdpSearch(ctxGeneric, freshFlags(t, copyFlags(searchCmd)), "x") }), answer: outModeValue(outModeQuery), want: outModeRows},
			{name: "stale", run: gen(func() (bool, error) { return bdpStale(ctxGeneric, freshFlags(t, copyFlags(staleCmd)), 30, "", 50) }), answer: outModeValue(outModeQuery), want: outModeRows},
			{name: "status", run: gen(func() (bool, error) { return bdpStatus(ctxGeneric, false) }), answer: outModeValue(grouped), want: grouped},
			{name: "label list-all", run: gen(func() (bool, error) { return bdpLabelListAll(ctxGeneric) }), answer: outModeValue(labelsGrouped), want: labelsGrouped},
			{name: "duplicates", run: gen(func() (bool, error) { return bdpDuplicates(ctxGeneric, false, false) }), answer: outModeValue(`[{"members":[{"id":"a"},{"id":"b"}]}]`), want: `[{"members":[{"id":"a"},{"id":"b"}]}]`},
			{name: "find-duplicates", run: gen(func() (bool, error) {
				return bdpFindDuplicates(ctxGeneric, freshFlags(t, copyFlags(findDuplicatesCmd)), "mechanical", 0.5, "", 50)
			}), answer: outModeValue(`[{"a":{"id":"a"},"b":{"id":"b"},"score":0.9,"reason":"same title"}]`), want: `[{"a":{"id":"a"},"b":{"id":"b"},"score":0.9,"reason":"same title"}]`},
			{name: "lint", run: gen(func() (bool, error) { return bdpLint(ctxGeneric, nil, "", "") }), answer: outModeValue(`[{"resource":{"id":"a"},"findings":["no description"]}]`), want: `[{"resource":{"id":"a"},"findings":["no description"]}]`},
			{name: "batch", run: gen(func() (bool, error) {
				return bdpBatch(ctxGeneric, batchOps(t, "# two lines\nupdate bd-1 priority=1\n\ncreate bug 0 Crash on start\n"), false)
			}), answer: outModeValue(batchValue), want: batchValue},
			{name: "label add, two labels", run: gen(func() (bool, error) {
				return bdpLabelEdit(ctxGeneric, "label add", []string{"bd-1"}, []string{"a", "b"}, labelOperationAdded)
			}), answer: outModeValue(labelsValue), want: labelsValue},
		}
	}
	twoPages := func(_, _, query string) (int, string) {
		if strings.Contains(query, "after=") {
			return 200, `{"items":[` + outModeOther + `],"head":true}`
		}
		return 200, `{"items":[` + outModeResource + `],"cursor":"c2"}`
	}
	fv := &createFormValues{Title: "T", IssueType: "task", Priority: 2}
	return []outModeRow{
		{name: "kv get", run: gen(func() (bool, error) { return bdpKVGet(ctxGeneric, "color") }), answer: outModeResource, want: outModeResource},
		{name: "kv set", run: gen(func() (bool, error) { return bdpKVSet(ctxGeneric, "color", "blue") }), answer: outModeWrite, want: outModeWrite},
		{name: "kv clear", run: gen(func() (bool, error) { return bdpKVClear(ctxGeneric, "color") }), answer: outModeWrite, want: outModeWrite},
		{name: "kv list", run: gen(func() (bool, error) { return bdpKVList(ctxGeneric, "") }), answerBy: twoPages, want: outModeItems},
		{name: "remember", run: gen(func() (bool, error) { return bdpRemember(ctxGeneric, "Always run the gate first") }), answer: outModeWrite, want: outModeWrite},
		{name: "recall", run: gen(func() (bool, error) { return bdpRecall(ctxGeneric, "gate") }), answer: `{"id":{"id":"gate","rev":"r1"},"type":"memory/Memory","body":{"title":"T","body":"B"}}`, want: `{"id":{"id":"gate","rev":"r1"},"type":"memory/Memory","body":{"title":"T","body":"B"}}`},
		{name: "memories", run: gen(func() (bool, error) { return bdpMemories(ctxGeneric, "") }), answerBy: twoPages, want: outModeItems},
		{name: "forget", run: gen(func() (bool, error) { return bdpForget(ctxGeneric, "gate") }), answer: outModeDelete, want: outModeDelete},
		{name: "comments", run: gen(func() (bool, error) { return bdpComments(ctxGeneric, "bd-1", false) }), answerBy: twoPages, want: outModeItems},
		{name: "comment", run: gen(func() (bool, error) { return bdpCommentAdd(ctxGeneric, "comment", "bd-1", "", "hello", said) }), answer: outModeWrite, want: outModeWrite},
		{name: "comments add", run: gen(func() (bool, error) { return bdpCommentAdd(ctxGeneric, "comments add", "bd-1", "", "hello", said) }), answer: outModeWrite, want: outModeWrite},
		{name: "label add", run: gen(func() (bool, error) {
			return bdpLabelEdit(ctxGeneric, "label add", []string{"bd-1"}, []string{"urgent"}, labelOperationAdded)
		}), answer: outModeWrite, want: outModeWrite},
		{name: "label remove", run: gen(func() (bool, error) {
			return bdpLabelEdit(ctxGeneric, "label remove", []string{"bd-1"}, []string{"urgent"}, labelOperationRemoved)
		}), answer: outModeDelete, want: outModeDelete},
		{name: "label list", run: gen(func() (bool, error) { return bdpLabelList(ctxGeneric, "bd-1") }), answerBy: twoPages, want: outModeItems},
		{name: "tag", run: gen(func() (bool, error) { return bdpTag(ctxGeneric, "bd-1", "urgent") }), answer: outModeWrite, want: outModeWrite},
		{name: "versions", run: gen(func() (bool, error) { return bdpVersions(ctxGeneric, "bd-1") }), answerBy: twoPages, want: outModeItems},
		{name: "ping", run: gen(func() (bool, error) { return bdpPing(ctxGeneric) }), answer: outModeSignpost, want: outModeSignpost},
		{name: "events tail", run: gen(func() (bool, error) { return bdpEvents(ctxGeneric, "events tail", 0, 0, false) }), answerBy: twoPages, want: outModeItems},
		{name: "events export", run: gen(func() (bool, error) { return bdpEvents(ctxGeneric, "events export", 0, 0, false) }), answerBy: twoPages, want: outModeItems},
		{name: "import", run: gen(func() (bool, error) {
			return bdpImport(ctxGeneric, strings.NewReader(outModeStream), "in.jsonl", false, false, false)
		}), answer: outModeAck, want: outModeAck},
		{name: "edit", run: gen(func() (bool, error) { return bdpEdit(ctxGeneric, "bd-1", "description") }), answerBy: func(method, _, _ string) (int, string) {
			if method == http.MethodGet {
				return 200, `{"id":{"id":"bd-1","rev":"r1"},"type":"issue/task","body":{"title":"T","description":"old"}}`
			}
			return 200, outModeWrite
		}, want: outModeWrite},
		{name: "priority", run: gen(func() (bool, error) { return bdpPriority([]string{"bd-1", "1"}) }), answer: outModeWrite, want: outModeWrite},
		{name: "q", run: gen(func() (bool, error) { return bdpQuick(freshFlags(t, copyFlags(quickCmd)), []string{"T"}) }), answer: outModeWrite, want: outModeWrite},
		{name: "create-form", run: gen(func() (bool, error) { return bdpCreateForm(fv) }), answer: outModeWrite, want: outModeWrite},
	}
}

// outModeRouted is the eight routed commands.
func outModeRouted(t *testing.T, svc *genericService) []outModeRow {
	routed := func(from *cobra.Command, command string, args ...string) func(...string) (bool, error) {
		return func(flags ...string) (bool, error) {
			return routedOn(t, svc, from, command, append(append([]string{}, args...), flags...)...)()
		}
	}
	page := `{"items":[` + readsRow + `],"head":true}`
	return []outModeRow{
		{name: "show", run: routed(showCmd, "show", "bd-5q1"), answer: readsRow, want: readsRow},
		{name: "list", run: routed(listCmd, "list"), answer: page, want: page},
		{name: "create", run: routed(createCmd, "create", "T"), answer: outModeWrite, want: outModeWrite},
		{name: "update", run: routed(updateCmd, "update", "bd-5q1", "--title", "New"), answer: outModeWrite, want: outModeWrite},
		{name: "delete", run: routed(deleteCmd, "delete", "bd-5q1", "--force"), answer: outModeDelete, want: outModeDelete},
		{name: "history", run: routed(historyCmd, "history", "bd-5q1"), answer: page, want: page},
		{name: "query", run: routed(queryCmd, "query", "priority<=1"), answer: outModeValue(outModeQuery), want: outModeRows},
		{name: "export", run: routed(exportCmd, "export"), answer: outModeStream, want: outModeStream, stream: true},
	}
}

// outModeCheck runs every row three ways. Under --output-mode json it
// prints exactly the service's answer. Under --json alone it prints the
// same thing whether or not the bdp.output-mode setting says json. And
// with neither flag, the setting alone picks the service's answer.
func outModeCheck(t *testing.T, svc *genericService, rows []outModeRow) {
	t.Helper()
	answerWith := func(row outModeRow) {
		svc.answer = row.answerBy
		if row.answerBy == nil {
			svc.answers(200, row.answer)
		}
	}
	wanted := func(row outModeRow) string {
		if row.stream {
			return row.want
		}
		return outModePretty(t, row.want)
	}
	// The settings are loaded for both halves, so the one thing that
	// differs between them is the output-mode setting.
	initConfigForTest(t)
	if got := config.GetString(bdpOutputModeKey); got != "" {
		t.Fatalf("the setting %s reads %q before the test sets it", bdpOutputModeKey, got)
	}
	underJSON := map[string]string{}
	for _, row := range rows {
		answerWith(row)
		reset := outModeFlag(t, "json")
		reqs, out, errOut, code := svc.run(false, func() (bool, error) { return row.run("--output-mode", "json") })
		reset()
		if code != 0 || len(reqs) == 0 || out != wanted(row) {
			t.Errorf("%s --output-mode json: exit %d, requests %q, stderr %q\n got %q\nwant %q", row.name, code, reqs, errOut, out, wanted(row))
		}
		if strings.Contains(out, "schema_version") {
			t.Errorf("%s --output-mode json printed a native key: %s", row.name, out)
		}
		_, out, _, code = svc.run(true, func() (bool, error) { return row.run() })
		if code != 0 || out == "" {
			t.Errorf("%s --json: exit %d, printed %q", row.name, code, out)
		}
		underJSON[row.name] = outModeStable(out)
	}

	t.Setenv("BD_BDP_OUTPUT_MODE", "json")
	initConfigForTest(t)
	if got := config.GetString(bdpOutputModeKey); got != "json" {
		t.Fatalf("the setting %s reads %q with BD_BDP_OUTPUT_MODE=json, so this checks nothing", bdpOutputModeKey, got)
	}
	for _, row := range rows {
		answerWith(row)
		_, out, _, _ := svc.run(true, func() (bool, error) { return row.run() })
		if outModeStable(out) != underJSON[row.name] {
			t.Errorf("%s --json changed with BD_BDP_OUTPUT_MODE=json:\n got %q\nwant %q", row.name, out, underJSON[row.name])
		}
		_, out, _, code := svc.run(false, func() (bool, error) { return row.run() })
		if code != 0 || out != wanted(row) {
			t.Errorf("%s with BD_BDP_OUTPUT_MODE=json and no flag: exit %d\n got %q\nwant %q", row.name, code, out, wanted(row))
		}
	}
}

func TestOutputModeJSONPrintsTheServicesAnswer(t *testing.T) {
	t.Run("primitives", func(t *testing.T) {
		svc := newGenericService(t, outModeCore, nil)
		trialEdit(t, func(_, _ string) (string, string, error) { return "new", "", nil })
		outModeCheck(t, svc, outModeGeneric(t, false))
	})
	t.Run("operations", func(t *testing.T) {
		svc := newGenericService(t, outModeOpsCore, outModeMembers())
		trialGroupedCount(t)
		outModeCheck(t, svc, outModeGeneric(t, true))
	})
	t.Run("routed", func(t *testing.T) {
		svc := newGenericService(t, outModeCore, outModeMembers())
		outModeCheck(t, svc, outModeRouted(t, svc))
	})
}

// A refusal by the service prints its Problem as JSON and exits 4, also
// where the native command reads the same answer as "nothing there". An
// explicit text wins over --json, a mode these commands do not have sends
// nothing, and outside a BDP service the flag is refused.
func TestOutputModeRefusalsAndPrecedence(t *testing.T) {
	svc := newGenericService(t, outModeCore, nil)
	const problem = `{"type":"tag:bdp.dev,2026:problem/resource-not-found","status":404,"code":"resource-not-found"}`
	get := func() (bool, error) { return bdpKVGet(ctxGeneric, "none") }

	svc.answers(404, problem)
	reset := outModeFlag(t, "json")
	reqs, out, _, code := svc.run(false, get)
	expectOne(t, "kv get of a key not set", reqs, code, "GET /kv/none", bdpExitClientError)
	if out != outModePretty(t, problem) {
		t.Errorf("a refusal printed %q, want the Problem", out)
	}
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpForget(ctxGeneric, "none") })
	if code != bdpExitClientError || len(reqs) != 1 || out != outModePretty(t, problem) {
		t.Errorf("forget of a key not there: exit %d, requests %q, printed %q", code, reqs, out)
	}
	reset()

	reset = outModeFlag(t, "raw")
	svc.answers(200, outModeResource)
	_, out, _, code = svc.run(false, get)
	if code != 0 || out != outModeResource+"\n" {
		t.Errorf("--output-mode raw: exit %d, printed %q", code, out)
	}
	reset()

	reset = outModeFlag(t, "text")
	_, out, _, code = svc.run(true, get)
	if code != 0 || out != "<blue & green>\n" {
		t.Errorf("--output-mode text beside --json: exit %d, printed %q", code, out)
	}
	reset()

	reset = outModeFlag(t, "markdown")
	reqs, out, errOut, code := svc.run(false, get)
	if code != bdpExitLocal || len(reqs) != 0 || out != "" || !strings.Contains(errOut, "text, json, raw") {
		t.Errorf("--output-mode markdown: exit %d, requests %q, printed %q, stderr %q", code, reqs, out, errOut)
	}
	reset()

	// A workspace that is not connected to a BDP service.
	bdpNativeTarget = func() (httpclient.Target, bool) { return httpclient.Target{}, false }
	reset = outModeFlag(t, "json")
	for name, fn := range map[string]func() (bool, error){
		"kv get": get, "ping": func() (bool, error) { return bdpPing(ctxGeneric) },
		"priority": func() (bool, error) { return bdpPriority([]string{"bd-1", "1"}) },
	} {
		reqs, _, errOut, code = svc.run(false, fn)
		if code != 1 || len(reqs) != 0 || !strings.Contains(errOut, "--output-mode applies only in a workspace connected to a BDP service") {
			t.Errorf("%s --output-mode json outside a BDP service: exit %d, requests %q, stderr %q", name, code, reqs, errOut)
		}
	}
	reset()
	// Without the flag the command is not taken here: it runs natively.
	if handled, err := bdpKVGet(ctxGeneric, "none"); handled || err != nil {
		t.Errorf("without the flag: handled %v, err %v; want the native command to run", handled, err)
	}
}
