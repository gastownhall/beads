package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/bdproute"
)

// The writes that are another command's routed form, or that change
// several resources, against a stand-in for a native BDP service: each is
// one request, and what cannot be one is refused before anything is sent.

const writesCore = `{"call":{},"get":{},"create":{},"put":{},"patch":{"ifRevision":true,"precondition":true},` +
	`"delete":{"cascade":true,"precondition":true},"import":{},"list":{"conditions":["compare","isType","has"]}}`

var writesMembers = []bdproute.Member{{Authority: stdlibAuthority, Name: "batch"}, {Authority: stdlibAuthority, Name: "deleteMany"}}

const (
	batchCall      = "POST /sys/packages/stdlib/batch/-/call "
	deleteManyCall = "POST /sys/packages/stdlib/deleteMany/-/call "
)

// batchAnswer is a batch's answer: one outcome for each item, under the
// ids given (separated by spaces).
func batchAnswer(ids string, outcomes ...string) string {
	items := make([]string, 0, len(outcomes))
	for i, id := range strings.Fields(ids) {
		items = append(items, `{"id":"`+id+`","outcome":`+outcomes[i]+`}`)
	}
	return `{"outcome":{"kind":"success","value":[` + strings.Join(items, ",") + `]}}`
}

const (
	itemOK       = `{"kind":"success","value":{"id":"x","rev":"r2"}}`
	itemMissing  = `{"kind":"fault","problem":{"status":404,"code":"resource-not-found","title":"Resource not found"}}`
	itemCanceled = `{"kind":"canceled","reason":"rolled-back"}`
)

// bd priority is bd update --priority: one patch, and the native line.
func TestGenericPriority(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpPriority([]string{"bd-1", "1"}) })
	expectOne(t, "priority", reqs, code, `PATCH /bd-1 [{"op":"add","path":"/body/priority","value":1}]`, 0)
	if !strings.Contains(out, "Set priority of bd-1 to P1\n") {
		t.Errorf("priority printed %q", out)
	}
	// --json is the write's own answer.
	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpPriority([]string{"bd-1", "P0"}) })
	expectOne(t, "priority --json", reqs, code, `PATCH /bd-1 [{"op":"add","path":"/body/priority","value":0}]`, 0)
	if !strings.Contains(out, `"rev":"r1"`) {
		t.Errorf("priority --json printed %q", out)
	}
	// A priority bd does not have is refused here, and nothing is sent.
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpPriority([]string{"bd-1", "9"}) })
	if code != bdpExitLocal || len(reqs) != 0 || !strings.Contains(errOut, "priority") {
		t.Errorf("priority 9: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

var quickFlags = copyFlags(quickCmd)

// bd q is bd create: one create, and only the new id on stdout.
func TestGenericQuick(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	svc.answers(201, `{"id":"bd-new","rev":"r1"}`)
	reqs, out, _, code := svc.run(false, func() (bool, error) {
		return bdpQuick(freshFlags(t, quickFlags, "-p", "1", "-t", "bug"), []string{"Fix", "login"})
	})
	expectOne(t, "q", reqs, code, `POST /-/create {"body":{"priority":1,"status":"open","title":"Fix login"},"type":"issue/bug"}`, 0)
	if out != "bd-new\n" {
		t.Errorf("q printed %q, want only the id", out)
	}
	// The defaults are bd create's.
	reqs, _, _, code = svc.run(false, func() (bool, error) { return bdpQuick(freshFlags(t, quickFlags), []string{"T"}) })
	expectOne(t, "q with defaults", reqs, code, `POST /-/create {"body":{"priority":2,"status":"open","title":"T"},"type":"issue/task"}`, 0)

	// --labels and --parent are refused for bd create's reason.
	for flag, reason := range map[string]string{"--labels": "createResource", "--parent": "--parent"} {
		reqs, _, errOut, code := svc.run(false, func() (bool, error) {
			return bdpQuick(freshFlags(t, quickFlags, flag, "x"), []string{"T"})
		})
		if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, reason) || !strings.Contains(errOut, "bd create cannot be sent") {
			t.Errorf("q %s: exit %d, requests %q, stderr %q", flag, code, reqs, errOut)
		}
	}
}

// Several ids in one bd delete are one deleteMany. Each id has its own
// outcome; one that was not there does not stop the others, and the exit
// says so.
func TestRoutedDeleteMany(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	const refs = `{"name":"refs","value":[{"id":"a"},{"id":"b"},{"id":"c"}]}`
	svc.answers(200, `{"outcome":{"kind":"success","value":[{"ref":{"id":"a"},"status":"deleted","rev":"r9"},`+
		`{"ref":{"id":"b"},"status":"not-found"},{"ref":{"id":"c"},"status":"blocked","reason":"has-dependents"}]}}`)
	reqs, out, errOut, code := svc.run(false, routedOn(t, svc, deleteCmd, "delete", "a", "b", "c", "a", "--force"))
	expectOne(t, "delete of three", reqs, code, deleteManyCall+`{"arguments":[`+refs+`,{"name":"cascade","value":true}]}`, 1)
	if !strings.Contains(out, "Deleted 1 issue(s)\n  a\n") {
		t.Errorf("delete printed %q", out)
	}
	if !strings.Contains(errOut, "Issue b not found\n") || !strings.Contains(errOut, "Issue c was not deleted: has-dependents\n") {
		t.Errorf("delete said %q of the ids it did not delete", errOut)
	}
	// --json is the outcomes as the service gave them.
	_, out, _, _ = svc.run(true, routedOn(t, svc, deleteCmd, "delete", "a", "b", "c", "--force"))
	var outcomes []map[string]any
	if err := json.Unmarshal([]byte(out), &outcomes); err != nil || len(outcomes) != 3 || outcomes[2]["status"] != "blocked" {
		t.Errorf("delete --json printed %s", out)
	}

	// Without --force it is a preview, as natively: deleteMany's dry run.
	svc.answers(200, `{"outcome":{"kind":"success","value":[{"ref":{"id":"a"},"status":"would-delete"},{"ref":{"id":"b"},"status":"would-delete"}]}}`)
	reqs, out, _, code = svc.run(false, routedOn(t, svc, deleteCmd, "delete", "a", "b"))
	expectOne(t, "delete preview", reqs, code, deleteManyCall+`{"arguments":[{"name":"refs","value":[{"id":"a"},{"id":"b"}]},{"name":"dryRun","value":true}]}`, 0)
	if !strings.Contains(out, "Would delete: 2 issues\n  a\n  b\n") || !strings.Contains(out, "nothing was deleted") {
		t.Errorf("delete preview printed %q", out)
	}

	// Without deleteMany several ids are refused, naming it.
	bare := newGenericService(t, writesCore, []bdproute.Member{{Authority: stdlibAuthority, Name: "batch"}})
	reqs, _, errOut, code = bare.run(false, routedOn(t, bare, deleteCmd, "delete", "a", "b", "--force"))
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "deleteMany") {
		t.Errorf("delete of two without deleteMany: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

// Several ids in one bd update are one atomic batch of one patch each.
func TestRoutedUpdateMany(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	const patch = `{"name":"patch","value":[{"op":"add","path":"/body/title","value":"T"}]}`
	const call = batchCall + `{"arguments":[{"name":"items","value":[` +
		`{"id":"1","op":"patch","arguments":[{"name":"resource","value":{"id":"a"}},` + patch + `]},` +
		`{"id":"2","op":"patch","arguments":[{"name":"resource","value":{"id":"b"}},` + patch + `]}]},{"name":"atomic","value":true}]}`
	svc.answers(200, batchAnswer("1 2", `{"kind":"success","value":{"id":"a","rev":"r2"}}`, `{"kind":"success","value":{"id":"b","rev":"r3"}}`))
	reqs, out, _, code := svc.run(false, routedOn(t, svc, updateCmd, "update", "a", "b", "--title", "T"))
	expectOne(t, "update of two", reqs, code, call, 0)
	if !strings.Contains(out, "Updated issue: a\n") || !strings.Contains(out, "Updated issue: b\n") {
		t.Errorf("update printed %q", out)
	}
	_, out, _, _ = svc.run(true, routedOn(t, svc, updateCmd, "update", "a", "b", "--title", "T"))
	var written []map[string]string
	if err := json.Unmarshal([]byte(out), &written); err != nil || len(written) != 2 || written[1]["rev"] != "r3" {
		t.Errorf("update --json printed %s", out)
	}

	// One id that fails stops them all, and bd names it.
	svc.answers(200, batchAnswer("1 2", itemCanceled, itemMissing))
	reqs, _, errOut, code := svc.run(false, routedOn(t, svc, updateCmd, "update", "a", "b", "--title", "T"))
	expectOne(t, "update of two, one missing", reqs, code, call, bdpExitClientError)
	if !strings.Contains(errOut, "nothing was changed") || !strings.Contains(errOut, "the update of b failed") {
		t.Errorf("a failed batch said %q", errOut)
	}
	// An answer that does not account for every item is not a success.
	svc.answers(200, batchAnswer("1", itemOK))
	if _, _, _, code = svc.run(false, routedOn(t, svc, updateCmd, "update", "a", "b", "--title", "T")); code != bdpExitLocal {
		t.Errorf("a batch answer one result short: exit %d, want %d", code, bdpExitLocal)
	}

	// One revision cannot guard two resources; without batch or
	// updateResource two ids are refused, naming both.
	reqs, _, errOut, code = svc.run(false, routedOn(t, svc, updateCmd, "update", "a", "b", "--title", "T", "--if-revision", "r1"))
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "--if-revision") {
		t.Errorf("update of two with --if-revision: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
	bare := newGenericService(t, writesCore, []bdproute.Member{{Authority: stdlibAuthority, Name: "deleteMany"}})
	reqs, _, errOut, code = bare.run(false, routedOn(t, bare, updateCmd, "update", "a", "b", "--title", "T"))
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "batch") {
		t.Errorf("update of two without batch: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

// bd label with several issues or labels is one batch: puts that all land
// or none, or deletes that each stand alone.
func TestGenericLabelsMany(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	put := func(n, issue, label string) string {
		return `{"id":"` + n + `","op":"put","arguments":[{"name":"resource","value":{"id":"labels/` + issue + `/` + label + `"}},{"name":"type","value":"stdlib/Label"},` +
			`{"name":"body","value":{"name":"` + label + `","target":{"id":"` + issue + `"}}}]}`
	}
	svc.answers(200, batchAnswer("4 3 2 1", itemOK, itemOK, itemOK, itemOK))
	reqs, out, _, code := svc.run(false, func() (bool, error) {
		return bdpLabelEdit(ctxGeneric, "label add", []string{"a", "b"}, []string{"x", "y"}, labelOperationAdded)
	})
	expectOne(t, "add of four", reqs, code, batchCall+`{"arguments":[{"name":"items","value":[`+
		put("1", "a", "x")+","+put("2", "a", "y")+","+put("3", "b", "x")+","+put("4", "b", "y")+`]},{"name":"atomic","value":true}]}`, 0)
	if !strings.Contains(out, "Added labels 'x', 'y' to a\n") || !strings.Contains(out, "Added labels 'x', 'y' to b\n") {
		t.Errorf("add printed %q", out)
	}
	// An add that fails changes nothing, and bd names the pair.
	svc.answers(200, batchAnswer("1 2", itemCanceled, itemMissing))
	_, _, errOut, code := svc.run(false, func() (bool, error) {
		return bdpLabelEdit(ctxGeneric, "label add", []string{"a", "b"}, []string{"x"}, labelOperationAdded)
	})
	if code != bdpExitClientError || !strings.Contains(errOut, `the label "x" on b failed`) {
		t.Errorf("a failed add: exit %d, stderr %q", code, errOut)
	}

	// A remove is not atomic, and each delete applies only to a live
	// label: one that finds none is reported as unchanged.
	del := func(n, issue, label string) string {
		return `{"id":"` + n + `","op":"delete","arguments":[{"name":"resource","value":{"id":"labels/` + issue + `/` + label + `"}},` +
			`{"name":"precondition","value":[{"field":["body","name"],"kind":"has"}]}]}`
	}
	svc.answers(200, batchAnswer("2 1", itemMissing, itemOK))
	reqs, out, _, code = svc.run(true, func() (bool, error) {
		return bdpLabelEdit(ctxGeneric, "label remove", []string{"a", "b"}, []string{"x"}, labelOperationRemoved)
	})
	expectOne(t, "remove of two", reqs, code, batchCall+`{"arguments":[{"name":"items","value":[`+del("1", "a", "x")+","+del("2", "b", "x")+`]}]}`, 0)
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 2 || rows[0]["status"] != "removed" || rows[1]["status"] != "unchanged" {
		t.Errorf("remove --json printed %s", out)
	}
	// A delete the service refused for another reason is a failure.
	svc.answers(200, batchAnswer("1 2", itemOK, `{"kind":"fault","problem":{"status":403,"code":"forbidden"}}`))
	_, _, errOut, code = svc.run(false, func() (bool, error) {
		return bdpLabelEdit(ctxGeneric, "label remove", []string{"a", "b"}, []string{"x"}, labelOperationRemoved)
	})
	if code != bdpExitClientError || !strings.Contains(errOut, `the label "x" on b was not removed`) {
		t.Errorf("a refused remove: exit %d, stderr %q", code, errOut)
	}

	// Without batch several writes are refused, naming it.
	bare := newGenericService(t, writesCore, nil)
	reqs, _, errOut, code = bare.run(false, func() (bool, error) {
		return bdpLabelEdit(ctxGeneric, "label add", []string{"a", "b"}, []string{"x"}, labelOperationAdded)
	})
	if code != bdpExitNotSupported || !strings.Contains(errOut, "batch") {
		t.Errorf("add of two without batch: exit %d, stderr %q", code, errOut)
	}
	for _, r := range reqs {
		if strings.HasPrefix(r, "PUT ") || strings.HasPrefix(r, batchCall) {
			t.Errorf("add of two without batch sent %q", r)
		}
	}
}

func batchOps(t *testing.T, script string) []batchOp {
	t.Helper()
	ops, err := parseBatchScript(strings.NewReader(script))
	if err != nil {
		t.Fatal(err)
	}
	return ops
}

// bd batch is one atomic batch of its lines: an update is bd update's
// patch and a create is bd create's. A line that is issue behavior refuses
// the whole batch before anything is sent.
func TestGenericBatch(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	const script = "# two lines\nupdate bd-1 priority=1 title=\"New title\"\n\ncreate bug 0 Crash on start\n"
	const call = batchCall + `{"arguments":[{"name":"items","value":[` +
		`{"id":"2","op":"patch","arguments":[{"name":"resource","value":{"id":"bd-1"}},{"name":"patch","value":[` +
		`{"op":"add","path":"/body/priority","value":1},{"op":"add","path":"/body/title","value":"New title"}]}]},` +
		`{"id":"4","op":"create","arguments":[{"name":"type","value":"issue/bug"},{"name":"body","value":{"priority":0,"status":"open","title":"Crash on start"}}]}]},` +
		`{"name":"atomic","value":true}]}`
	svc.answers(200, batchAnswer("2 4", `{"kind":"success","value":{"id":"bd-1","rev":"r2"}}`, `{"kind":"success","value":{"id":"bd-9","rev":"r1"}}`))
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpBatch(ctxGeneric, batchOps(t, script), false) })
	expectOne(t, "batch", reqs, code, call, 0)
	if out != "batch: 2 operations committed\n  line 2: update bd-1\n  line 4: create bd-9\n" {
		t.Errorf("batch printed %q", out)
	}
	_, out, _, _ = svc.run(true, func() (bool, error) { return bdpBatch(ctxGeneric, batchOps(t, script), false) })
	var doc struct {
		Operations int             `json:"operations"`
		Status     string          `json:"status"`
		Results    []batchOpResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Operations != 2 || doc.Status != "ok" || len(doc.Results) != 2 ||
		doc.Results[1] != (batchOpResult{Line: 4, Op: "create", Target: "bd-9"}) {
		t.Errorf("batch --json printed %s", out)
	}

	// A line that fails stops them all, and bd prints the line.
	svc.answers(200, batchAnswer("2 4", itemMissing, itemCanceled))
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpBatch(ctxGeneric, batchOps(t, script), false) })
	expectOne(t, "batch with a missing target", reqs, code, call, bdpExitClientError)
	if !strings.Contains(errOut, `line 2 (update bd-1 priority=1 title="New title") failed`) || !strings.Contains(errOut, "nothing was changed") {
		t.Errorf("a failed batch said %q", errOut)
	}

	// What a batch of plain writes does not carry refuses it whole.
	for name, tc := range map[string]struct{ script, want string }{
		"close":      {"update bd-1 priority=1\nclose bd-2 done\n", "line 2 (close bd-2 done): close is an issue operation"},
		"dep add":    {"dep add bd-1 bd-2\n", "line 1 (dep add bd-1 bd-2): dep add is an issue operation"},
		"dep remove": {"dep remove bd-1 bd-2\n", "line 1 (dep remove bd-1 bd-2): dep remove is an issue operation"},
		"assignee=":  {"update bd-1 assignee=bob\n", "line 1 (update bd-1 assignee=bob): assignee= is issue behavior"},
		"force=":     {"update bd-1 status=closed force=true\n", "line 1 (update bd-1 status=closed force=true): force= is issue behavior"},
	} {
		reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpBatch(ctxGeneric, batchOps(t, tc.script), false) })
		if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, tc.want) {
			t.Errorf("batch with %s: exit %d, requests %q, stderr %q", name, code, reqs, errOut)
		}
	}
	reqs, _, errOut, code = svc.run(false, func() (bool, error) { return bdpBatch(ctxGeneric, batchOps(t, script), true) })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "--message") {
		t.Errorf("batch -m: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}

	// Without batch the lines are refused, naming it.
	bare := newGenericService(t, writesCore, nil)
	reqs, _, errOut, code = bare.run(false, func() (bool, error) { return bdpBatch(ctxGeneric, batchOps(t, script), false) })
	if code != bdpExitNotSupported || !strings.Contains(errOut, "operation batch") {
		t.Errorf("batch without the operation: exit %d, stderr %q", code, errOut)
	}
	for _, r := range reqs {
		if strings.HasPrefix(r, "PATCH ") || strings.HasPrefix(r, "POST /-/create") {
			t.Errorf("batch without the operation sent %q", r)
		}
	}
}

// bd import sends a BDP export stream, whole, as one import. A file of
// bd's own issue rows is not one, and is refused with a sentence.
func TestGenericImport(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	const stream = `{"kind":"export-begin","scope":"/","cursor":"c1"}` + "\n" + `{"id":{"id":"a","rev":"r1"},"type":"issue/task","body":{"title":"T"}}` + "\n" + `{"kind":"export-end","count":1}` + "\n"
	run := func(input string, dedup, allowStale, dryRun, jsonOut bool) ([]string, string, string, int) {
		return svc.run(jsonOut, func() (bool, error) {
			return bdpImport(ctxGeneric, strings.NewReader(input), "in.jsonl", dedup, allowStale, dryRun)
		})
	}
	svc.answers(200, `{"acceptedThrough":1,"credit":10,"results":[{"kind":"accepted","ordinal":1}],"complete":true,"tallies":{"imported":1,"skipped":0,"conflicts":[]}}`)
	reqs, _, errOut, code := run(stream, false, false, false, false)
	expectOne(t, "import", reqs, code, "POST /-/import "+stream, 0)
	if !strings.Contains(errOut, "Imported 1 resources from in.jsonl\n") {
		t.Errorf("import said %q", errOut)
	}
	// The strategy is Core's, as query parameters.
	svc.answers(200, `{"acceptedThrough":1,"credit":10,"results":[],"complete":true,"tallies":{"imported":2,"skipped":3,"conflicts":[]}}`)
	reqs, out, _, code := run(stream, true, true, true, true)
	expectOne(t, "import with a strategy", reqs, code, "POST /-/import?allowStale=true&dedup=true&dryRun=true "+stream, 0)
	// The count is the records applied, under its own name: a service
	// cannot say which were new, so the answer has no "created".
	var result bdpImportResultJSON
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Imported != 2 || result.Skipped != 3 || !result.DryRun || result.Source != "in.jsonl" || strings.Contains(out, `"created"`) {
		t.Errorf("import --json printed %s", out)
	}
	// A record the service did not take is named, and the exit says so.
	svc.answers(200, `{"acceptedThrough":2,"credit":10,"results":[],"complete":true,"tallies":{"imported":1,"skipped":0,"conflicts":[{"ordinal":2,"id":{"id":"b"},"reason":"stale"}]}}`)
	_, _, errOut, code = run(stream, false, false, false, false)
	if code != bdpExitClientError || !strings.Contains(errOut, "Rejected record 2 (b): stale\n") {
		t.Errorf("import with a conflict: exit %d, stderr %q", code, errOut)
	}
	// A refusal is the service's.
	svc.answers(400, `{"status":400,"code":"invalid-parameter","title":"bad stream"}`)
	if _, _, _, code = run(stream, false, false, false, false); code != bdpExitClientError {
		t.Errorf("a refused import: exit %d, want %d", code, bdpExitClientError)
	}

	// A projected export is the service's to refuse; bd sends it, and
	// says what a refusal is likely about.
	const projected = `{"kind":"export-begin","scope":"/","cursor":"c1","projected":true}` + "\n"
	reqs, _, errOut, code = run(projected, false, false, false, false)
	expectOne(t, "import of a projected export", reqs, code, "POST /-/import "+projected, bdpExitClientError)
	if !strings.Contains(errOut, "in.jsonl is a projected export") {
		t.Errorf("a refused projected export said %q", errOut)
	}
	// A filtered export holds whole resources: a refusal of one is not
	// about it being filtered, so bd adds no hint.
	const filtered = `{"kind":"export-begin","scope":"/","cursor":"c1","filtered":true}` + "\n"
	reqs, _, errOut, code = run(filtered, false, false, false, false)
	expectOne(t, "import of a filtered export", reqs, code, "POST /-/import "+filtered, bdpExitClientError)
	if strings.Contains(errOut, "Hint:") {
		t.Errorf("a refused filtered export hinted %q", errOut)
	}

	// What is not a BDP export stream is refused, and nothing is sent.
	for name, tc := range map[string]struct{ input, want string }{
		"bd's own rows": {`{"id":"bd-1","title":"T","status":"open"}` + "\n", "not a BDP export stream"},
		"an empty file": {"", "not a BDP export stream"},
	} {
		reqs, _, errOut, code := run(tc.input, false, false, false, false)
		if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, tc.want) {
			t.Errorf("import of %s: exit %d, requests %q, stderr %q", name, code, reqs, errOut)
		}
	}
	// A service without import is refused, naming the primitive.
	bare := newGenericService(t, `{"get":{},"put":{}}`, nil)
	reqs, _, errOut, code = bare.run(false, func() (bool, error) {
		return bdpImport(ctxGeneric, strings.NewReader(stream), "in.jsonl", false, false, false)
	})
	if code != bdpExitNotSupported || !strings.Contains(errOut, "primitive import") {
		t.Errorf("import where it is not offered: exit %d, stderr %q", code, errOut)
	}
	for _, r := range reqs {
		if strings.HasPrefix(r, "POST /-/import") {
			t.Errorf("import where it is not offered sent %q", r)
		}
	}
}

// trialEdit turns bd edit's trial on for one test, with edit standing in
// for the editor.
func trialEdit(t *testing.T, edit func(field, current string) (string, string, error)) {
	oldOn, oldText := bdpEditOn, bdpEditText
	t.Cleanup(func() { bdpEditOn, bdpEditText = oldOn, oldText })
	bdpEditOn = func() bool { return true }
	bdpEditText = edit
}

// bd edit is refused unless its trial is on. With it, it is one get, the
// editor, and one patch that applies only to the revision that was read.
func TestGenericEdit(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpEdit(ctxGeneric, "bd-1", "description") })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "bd update bd-1 --description TEXT") || !strings.Contains(errOut, bdpEditKey) {
		t.Errorf("edit without the trial: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}

	var sawField, sawCurrent string
	trialEdit(t, func(field, current string) (string, string, error) {
		sawField, sawCurrent = field, current
		return "New text", "", nil
	})
	svc.answer = func(method, _, _ string) (int, string) {
		if method == "GET" {
			return 200, `{"id":{"id":"bd-1","rev":"r7"},"type":"issue/task","body":{"title":"T","acceptanceCriteria":"Old text"}}`
		}
		return 200, `{"id":"bd-1","rev":"r8"}`
	}
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpEdit(ctxGeneric, "bd-1", "acceptance_criteria") })
	if code != 0 || len(reqs) != 2 || reqs[0] != "GET /bd-1" || reqs[1] != `PATCH /bd-1 [{"op":"add","path":"/body/acceptanceCriteria","value":"New text"}]` {
		t.Fatalf("edit: exit %d, requests %q", code, reqs)
	}
	if svc.ifMatch[1] != `"r7"` {
		t.Errorf("the patch carried If-Match %q, want the revision that was read", svc.ifMatch[1])
	}
	if sawField != "acceptance_criteria" || sawCurrent != "Old text" || !strings.Contains(out, "Updated acceptance criteria for issue: bd-1") {
		t.Errorf("the editor saw %q of %q; edit printed %q", sawCurrent, sawField, out)
	}

	// The same text is no write.
	trialEdit(t, func(_, current string) (string, string, error) { return current, "", nil })
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpEdit(ctxGeneric, "bd-1", "title") })
	if code != 0 || len(reqs) != 1 || !strings.Contains(out, "No changes made") {
		t.Errorf("edit that changed nothing: exit %d, requests %q, stdout %q", code, reqs, out)
	}
	// A resource that changed meanwhile is not overwritten.
	trialEdit(t, func(string, string) (string, string, error) { return "Mine", "/tmp/kept.txt", nil })
	svc.answer = func(method, _, _ string) (int, string) {
		if method == "GET" {
			return 200, `{"id":{"id":"bd-1","rev":"r7"},"type":"issue/task","body":{"title":"T"}}`
		}
		return 412, `{"status":412,"code":"revision-mismatch"}`
	}
	_, _, errOut, code = svc.run(false, func() (bool, error) { return bdpEdit(ctxGeneric, "bd-1", "title") })
	if code != bdpExitClientError || !strings.Contains(errOut, "changed while it was being edited") || !strings.Contains(errOut, "/tmp/kept.txt") {
		t.Errorf("edit of a resource that moved: exit %d, stderr %q", code, errOut)
	}

	// Without the guard the trial does not write blind.
	unguarded := newGenericService(t, `{"get":{},"patch":{}}`, nil)
	reqs, _, errOut, code = unguarded.run(false, func() (bool, error) { return bdpEdit(ctxGeneric, "bd-1", "title") })
	if code != bdpExitNotSupported || !strings.Contains(errOut, "patch.ifRevision") {
		t.Errorf("edit without patch.ifRevision: exit %d, stderr %q", code, errOut)
	}
	for _, r := range reqs {
		if strings.HasPrefix(r, "PATCH ") {
			t.Errorf("edit without patch.ifRevision sent %q", r)
		}
	}
}

// bd note is refused, saying what it waits on and what to run instead.
func TestGenericNoteIsRefused(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpNoteRefused("bd-1") })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "updateResource") || !strings.Contains(errOut, "bd update bd-1 --notes TEXT") {
		t.Errorf("note: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

// bd create-form's values are bd create's flags: one create, or bd
// create's refusal for a value no single request carries.
func TestGenericCreateForm(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	svc.answers(201, `{"id":"bd-new","rev":"r1"}`)
	fv := &createFormValues{Title: "T", Description: "D", IssueType: "feature", Priority: 1}
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpCreateForm(fv) })
	expectOne(t, "create-form", reqs, code, `POST /-/create {"body":{"description":"D","priority":1,"status":"open","title":"T"},"type":"issue/feature"}`, 0)
	if !strings.Contains(out, "Created issue: bd-new") || !strings.Contains(out, "Priority: P1") {
		t.Errorf("create-form printed %q", out)
	}
	fv.Labels = []string{"x"}
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpCreateForm(fv) })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "--labels") {
		t.Errorf("create-form with labels: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

// gated is a command at path with bd's global flags, and args parsed.
func gated(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	return freshFlags(t, func(cmd *cobra.Command) {
		for _, name := range append([]string{"actor"}, bdpLocalBackendFlags...) {
			if name == "db" || name == "database" || name == "actor" || name == "dolt-auto-commit" {
				cmd.Flags().String(name, "", "")
			} else {
				cmd.Flags().Bool(name, false, "")
			}
		}
	}, args...)
}

// A flag about a local database is refused on every command sent to a BDP
// service, and --actor on those that write. A flag that was not given is
// nothing, and so is any flag outside a BDP workspace.
func TestBDPFlagGate(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	for _, tc := range []struct {
		path string
		args []string
		want string
	}{
		{"kv set", []string{"--actor", "bob"}, "--actor"},
		{"update", []string{"--actor", "bob"}, "--actor"},
		{"batch", []string{"--actor", "bob"}, "--actor"},
		{"kv get", []string{"--actor", "bob"}, ""},
		{"list", []string{"--actor", "bob"}, ""},
		{"list", []string{"--sandbox"}, "--sandbox"},
		{"kv set", []string{"--db", "/x/.beads"}, "--db"},
		{"show", []string{"--database", "other"}, "--database"},
		{"count", []string{"--global"}, "--global"},
		{"create", []string{"--dolt-auto-commit", "on"}, "--dolt-auto-commit"},
		{"search", []string{"--ignore-schema-skew"}, "--ignore-schema-skew"},
		{"update", nil, ""},
	} {
		var err error
		_, _, errOut, code := svc.run(false, func() (bool, error) {
			err = bdpFlagGate(gated(t, tc.args...), tc.path)
			return true, err
		})
		switch {
		case tc.want == "" && (err != nil || errOut != ""):
			t.Errorf("bd %s %v: refused (%v, %q), want it let through", tc.path, tc.args, err, errOut)
		case tc.want != "" && (code != bdpExitNotSupported || !strings.Contains(errOut, "does not take "+tc.want+" ")):
			t.Errorf("bd %s %v: exit %d, stderr %q; want a refusal of %s", tc.path, tc.args, code, errOut, tc.want)
		}
	}
	if len(svc.got) != 0 {
		t.Errorf("the gate sent %q", svc.got)
	}
}

// Every command --actor is refused on is one this design sends.
func TestBDPWritingCommandsAreClassed(t *testing.T) {
	for path := range bdpWritingCommands {
		row, ok := bdpClassOf(path)
		if !ok || (row.Class != bdpClassRouted && row.Class != bdpClassGeneric) {
			t.Errorf("bd %s is named as a writing command but is not routed or generic (%+v)", path, row)
		}
	}
}

// The commands hand themselves to their BDP forms.
func TestGenericWritesAreWired(t *testing.T) {
	svc := newGenericService(t, writesCore, writesMembers)
	oldCtx := rootCtx
	t.Cleanup(func() { rootCtx = oldCtx })
	rootCtx = ctxGeneric
	svc.answers(200, `{"id":"bd-1","rev":"r2"}`)
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
		want string
	}{
		{priorityCmd, []string{"bd-1", "1"}, "PATCH /bd-1"},
		{quickCmd, []string{"T"}, "POST /-/create"},
	} {
		reqs, _, _, code := svc.run(false, func() (bool, error) { return true, tc.cmd.RunE(tc.cmd, tc.args) })
		if code != 0 || len(reqs) != 1 || !strings.HasPrefix(reqs[0], tc.want) {
			t.Errorf("bd %s: exit %d, requests %q, want one starting %q", tc.cmd.Name(), code, reqs, tc.want)
		}
	}
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{noteCmd, []string{"bd-1", "text"}},
		{editCmd, []string{"bd-1"}},
	} {
		reqs, _, _, code := svc.run(false, func() (bool, error) { return true, tc.cmd.RunE(tc.cmd, tc.args) })
		if code != bdpExitNotSupported || len(reqs) != 0 {
			t.Errorf("bd %s: exit %d, requests %q, want a refusal and no request", tc.cmd.Name(), code, reqs)
		}
	}
	svc.answers(200, batchAnswer("1 2", itemOK, itemOK))
	reqs, _, _, code := svc.run(false, func() (bool, error) { return true, labelAddCmd.RunE(labelAddCmd, []string{"a", "b", "x"}) })
	if code != 0 || len(reqs) != 1 || !strings.HasPrefix(reqs[0], batchCall) {
		t.Errorf("bd label add a b x: exit %d, requests %q", code, reqs)
	}
}
