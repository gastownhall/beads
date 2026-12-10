package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/bdproute"
)

// bd duplicates, bd find-duplicates and bd lint against a stand-in for a
// native BDP service: each is one call of its standard library operation,
// and what it prints has the native shape, with the members an answer of
// references cannot fill left empty.

var findsMembers = []bdproute.Member{
	{Authority: stdlibAuthority, Name: "duplicates"}, {Authority: stdlibAuthority, Name: "similar"},
	{Authority: stdlibAuthority, Name: "lint"},
}

// The test neither command sends unless a status is asked for: not closed.
const findsNotClosed = `{"expr":{"condition":{"field":["body","status"],"kind":"compare","op":"eq","value":"closed"},"kind":"cond"},"kind":"not"}`

var findDuplicatesFlags = copyFlags(findDuplicatesCmd)

func TestGenericDuplicates(t *testing.T) {
	svc := newGenericService(t, readsCore, findsMembers)
	const request = `POST /sys/packages/stdlib/duplicates/-/call {"arguments":[{"name":"type","value":"issue"},` +
		`{"name":"fields","value":[["body","title"],["body","description"],["body","design"],["body","acceptanceCriteria"],["body","status"]]},` +
		`{"name":"where","value":{"kind":"all","of":[` + readsFrame + `,` + findsNotClosed + `]}}]}`

	// Two groups come back; one has a single member and is no group.
	const answer = `{"outcome":{"kind":"success","value":[` +
		`{"members":[{"id":"bd-b2","rev":"r1"},{"id":"bd-a1","rev":"r2"},"bd-c3"],"contentKey":"k1"},` +
		`{"members":[{"id":"bd-z9"}]}]}}`
	svc.answers(200, answer)
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpDuplicates(ctxGeneric, false, false) })
	expectOne(t, "duplicates", reqs, code, request, 0)
	for _, want := range []string{
		"Found 1 duplicate group(s)", "Group 1:", "→ bd-a1\n", "  bd-b2\n", "  bd-c3\n",
		"Duplicate: bd-b2 bd-c3 (same content as bd-a1)", "bd close bd-b2 bd-c3 && bd dep add bd-b2 bd-c3 bd-a1 --type related",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("duplicates printed no %q:\n%s", want, out)
		}
	}
	// The status and priority are not in the answer, and the flag bd
	// refuses here is not suggested.
	for _, not := range []string{"P0", "weight=", "--auto-merge", "bd-z9"} {
		if strings.Contains(out, not) {
			t.Errorf("duplicates printed %q:\n%s", not, out)
		}
	}

	_, out, _, code = svc.run(true, func() (bool, error) { return bdpDuplicates(ctxGeneric, false, false) })
	var got struct {
		Groups int `json:"duplicate_groups"`
		List   []struct {
			Title  any      `json:"title"`
			Target string   `json:"suggested_target"`
			Others []string `json:"suggested_sources"`
			Issues []struct {
				ID       string `json:"id"`
				Title    any    `json:"title"`
				Status   any    `json:"status"`
				Priority any    `json:"priority"`
				Target   bool   `json:"is_merge_target"`
			} `json:"issues"`
		} `json:"groups"`
		Commands []string `json:"merge_commands"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.Groups != 1 || len(got.List) != 1 {
		t.Fatalf("duplicates --json: exit %d, %v: %s", code, err, out)
	}
	g := got.List[0]
	if g.Target != "bd-a1" || strings.Join(g.Others, " ") != "bd-b2 bd-c3" || len(g.Issues) != 3 || g.Title != nil || got.Commands != nil {
		t.Errorf("duplicates --json group: %+v, commands %q", g, got.Commands)
	}
	for _, issue := range g.Issues {
		if issue.Title != nil || issue.Status != nil || issue.Priority != nil || issue.Target != (issue.ID == "bd-a1") {
			t.Errorf("duplicates --json issue: %+v", issue)
		}
	}

	// --dry-run lists the merges and makes none: still the one read.
	svc.answers(200, answer)
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpDuplicates(ctxGeneric, true, true) })
	expectOne(t, "duplicates --auto-merge --dry-run", reqs, code, request, 0)
	if !strings.Contains(out, "Dry run - would execute 1 merge(s)") {
		t.Errorf("duplicates --auto-merge --dry-run printed:\n%s", out)
	}
	_, out, _, _ = svc.run(true, func() (bool, error) { return bdpDuplicates(ctxGeneric, false, true) })
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Commands) != 1 || !strings.Contains(got.Commands[0], "# Duplicate: bd-b2 bd-c3 (same content as bd-a1)") {
		t.Errorf("duplicates --dry-run --json commands: %q (%v)", got.Commands, err)
	}

	// Merging closes and links issues: refused, nothing sent.
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpDuplicates(ctxGeneric, true, false) })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "--auto-merge") {
		t.Errorf("duplicates --auto-merge: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}

	// No group of two or more: the native "none" answer, in both modes.
	svc.answers(200, `{"outcome":{"kind":"success","value":[{"members":[{"id":"bd-z9"}]}]}}`)
	_, out, _, code = svc.run(false, func() (bool, error) { return bdpDuplicates(ctxGeneric, false, false) })
	if code != 0 || out != "No duplicates found!\n" {
		t.Errorf("duplicates with none: exit %d, printed %q", code, out)
	}
	_, out, _, _ = svc.run(true, func() (bool, error) { return bdpDuplicates(ctxGeneric, false, false) })
	var none map[string]any
	if err := json.Unmarshal([]byte(out), &none); err != nil || none["duplicate_groups"] != float64(0) {
		t.Errorf("duplicates with none --json printed %s", out)
	}
}

func TestGenericFindDuplicates(t *testing.T) {
	svc := newGenericService(t, readsCore, findsMembers)
	const head = `POST /sys/packages/stdlib/similar/-/call {"arguments":[{"name":"type","value":"issue"},`
	const fields = `{"name":"fields","value":[["body","title"],["body","description"]]},`

	svc.answers(200, `{"outcome":{"kind":"success","value":[`+
		`{"a":{"id":"bd-a1","rev":"r1"},"b":{"id":"bd-b2"},"score":0.82,"reason":"same login failure"},`+
		`{"a":"bd-a1","b":"bd-c3","score":0.6}]}}`)
	reqs, out, _, code := svc.run(false, func() (bool, error) {
		return bdpFindDuplicates(ctxGeneric, freshFlags(t, findDuplicatesFlags), "mechanical", 0.5, "", 50)
	})
	expectOne(t, "find-duplicates", reqs, code, head+`{"name":"mode","value":"lexical"},{"name":"threshold","value":0.5},`+fields+
		`{"name":"where","value":{"kind":"all","of":[`+readsFrame+`,`+findsNotClosed+`]}},{"name":"limit","value":50}]}`, 0)
	for _, want := range []string{
		"Found 2 potential duplicate pair(s) (threshold: 50%)", "Pair 1 (82% similar)", "Pair 2 (60% similar)",
		"Reason: same login failure", "Compare: bd show bd-a1 bd-b2", "Compare: bd show bd-a1 bd-c3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("find-duplicates printed no %q:\n%s", want, out)
		}
	}

	// The ai method is the service's semantic mode; a status narrows the
	// set in place of "not closed"; the limit caps what is printed too.
	reqs, out, _, code = svc.run(true, func() (bool, error) {
		return bdpFindDuplicates(ctxGeneric, freshFlags(t, findDuplicatesFlags, "--status", "open"), "ai", 0.4, "open", 1)
	})
	expectOne(t, "find-duplicates --method ai", reqs, code, head+`{"name":"mode","value":"semantic"},{"name":"threshold","value":0.4},`+fields+
		`{"name":"where","value":{"kind":"all","of":[`+readsFrame+
		`,{"condition":{"field":["body","status"],"kind":"compare","op":"eq","value":"open"},"kind":"cond"}]}},{"name":"limit","value":1}]}`, 0)
	var got struct {
		Count  int     `json:"count"`
		Method string  `json:"method"`
		Floor  float64 `json:"threshold"`
		Pairs  []struct {
			A      string  `json:"issue_a_id"`
			B      string  `json:"issue_b_id"`
			TitleA string  `json:"issue_a_title"`
			Score  float64 `json:"similarity"`
			Method string  `json:"method"`
			Reason string  `json:"reason"`
		} `json:"pairs"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Count != 1 || got.Method != "ai" || got.Floor != 0.4 || len(got.Pairs) != 1 {
		t.Fatalf("find-duplicates --json: %v: %s", err, out)
	}
	if p := got.Pairs[0]; p.A != "bd-a1" || p.B != "bd-b2" || p.TitleA != "" || p.Score != 0.82 || p.Method != "ai" || p.Reason != "same login failure" {
		t.Errorf("find-duplicates --json pair: %+v", p)
	}

	// --status all sends no test on the status, and no limit sends none.
	reqs, _, _, code = svc.run(true, func() (bool, error) {
		return bdpFindDuplicates(ctxGeneric, freshFlags(t, findDuplicatesFlags), "mechanical", 0.5, "all", 0)
	})
	expectOne(t, "find-duplicates --status all", reqs, code, head+`{"name":"mode","value":"lexical"},{"name":"threshold","value":0.5},`+fields+
		`{"name":"where","value":{"kind":"all","of":[`+readsFrame+`]}}]}`, 0)

	// No pairs: the native sentence.
	svc.answers(200, `{"outcome":{"kind":"success","value":[]}}`)
	_, out, _, code = svc.run(false, func() (bool, error) {
		return bdpFindDuplicates(ctxGeneric, freshFlags(t, findDuplicatesFlags), "mechanical", 0.5, "", 50)
	})
	if code != 0 || out != "No similar issues found (threshold: 50%)\n" {
		t.Errorf("find-duplicates with none: exit %d, printed %q", code, out)
	}

	// A mode the service does not offer is its refusal, exit 4.
	svc.answers(400, `{"code":"similarity-mode-unsupported","status":400}`)
	_, _, errOut, code := svc.run(false, func() (bool, error) {
		return bdpFindDuplicates(ctxGeneric, freshFlags(t, findDuplicatesFlags), "ai", 0.5, "", 50)
	})
	if code != bdpExitClientError || !strings.Contains(errOut, "similarity-mode-unsupported") {
		t.Errorf("find-duplicates with an unoffered mode: exit %d, stderr %q", code, errOut)
	}

	// bd's own model and row cap have nothing to act on: refused, nothing sent.
	for _, flag := range [][]string{{"--model", "m"}, {"--max-rows", "10"}} {
		reqs, _, errOut, code := svc.run(false, func() (bool, error) {
			return bdpFindDuplicates(ctxGeneric, freshFlags(t, findDuplicatesFlags, flag...), "ai", 0.5, "", 50)
		})
		if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, flag[0]) {
			t.Errorf("find-duplicates %s: exit %d, requests %q, stderr %q", flag[0], code, reqs, errOut)
		}
	}
}

func TestGenericLint(t *testing.T) {
	svc := newGenericService(t, readsCore, findsMembers)
	const head = `POST /sys/packages/stdlib/lint/-/call {"arguments":[{"name":"where","value":{"kind":"all","of":[`
	const open = `,{"condition":{"field":["body","status"],"kind":"compare","op":"eq","value":"open"},"kind":"cond"}`

	// With findings, the text mode exits 1, as natively; JSON exits 0.
	const answer = `{"outcome":{"kind":"success","value":[` +
		`{"resource":{"id":"bd-a1","rev":"r1"},"findings":["Acceptance Criteria","Steps to Reproduce"]},` +
		`{"resource":"bd-b2","findings":["Acceptance Criteria"]},{"resource":{"id":"bd-c3"},"findings":[]}]}}`
	svc.answers(200, answer)
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpLint(ctxGeneric, nil, "", "") })
	expectOne(t, "lint", reqs, code, head+readsFrame+open+`]}}]}`, 1)
	if out != "Template warnings (2 issues, 3 warnings):\n\nbd-a1 []: \n  ⚠ Missing: Acceptance Criteria\n  ⚠ Missing: Steps to Reproduce\n\nbd-b2 []: \n  ⚠ Missing: Acceptance Criteria\n\n" {
		t.Errorf("lint printed %q", out)
	}
	_, out, _, code = svc.run(true, func() (bool, error) { return bdpLint(ctxGeneric, nil, "", "open") })
	var got struct {
		Total   int          `json:"total"`
		Issues  int          `json:"issues"`
		Results []LintResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.Total != 3 || got.Issues != 2 || len(got.Results) != 2 ||
		got.Results[0].ID != "bd-a1" || got.Results[0].Warnings != 2 || got.Results[0].Title != "" {
		t.Errorf("lint --json: exit %d, %v: %s", code, err, out)
	}

	// --type and --status are bd list's; "all" sends no test on the status.
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpLint(ctxGeneric, nil, "bug", "all") })
	expectOne(t, "lint --type bug --status all", reqs, code,
		head+`{"condition":{"exact":false,"kind":"isType","type":"issue/bug"},"kind":"cond"}]}}]}`, 1)
	if !strings.Contains(out, "bd-a1 [bug]: ") {
		t.Errorf("lint --type bug printed %q", out)
	}

	// Ids are checked whatever their type or status.
	reqs, _, _, code = svc.run(true, func() (bool, error) { return bdpLint(ctxGeneric, []string{"bd-a1", "bd-b2"}, "bug", "closed") })
	expectOne(t, "lint of two ids", reqs, code,
		head+readsAllTypes+`,{"condition":{"field":["id","id"],"kind":"compare","op":"in","value":["bd-a1","bd-b2"]},"kind":"cond"}]}}]}`, 0)

	// Nothing found: exit 0, and no count of what was checked, which the
	// answer does not hold.
	svc.answers(200, `{"outcome":{"kind":"success","value":[]}}`)
	_, out, _, code = svc.run(false, func() (bool, error) { return bdpLint(ctxGeneric, nil, "", "") })
	if code != 0 || out != "✓ No template warnings found\n" {
		t.Errorf("lint with none: exit %d, printed %q", code, out)
	}
}

// None of the three has a primitive under it: a service that does not
// reflect the operation is refused, nothing sent.
func TestGenericFindsNeedTheOperation(t *testing.T) {
	svc := newGenericService(t, readsCore, []bdproute.Member{{Authority: stdlibAuthority, Name: "query"}})
	for name, run := range map[string]func() (bool, error){
		"duplicates": func() (bool, error) { return bdpDuplicates(ctxGeneric, false, false) },
		"similar": func() (bool, error) {
			return bdpFindDuplicates(ctxGeneric, freshFlags(t, findDuplicatesFlags), "mechanical", 0.5, "", 50)
		},
		"lint": func() (bool, error) { return bdpLint(ctxGeneric, nil, "", "") },
	} {
		reqs, _, errOut, code := svc.run(false, run)
		if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "operation "+name) {
			t.Errorf("%s without the operation: exit %d, requests %q, stderr %q", name, code, reqs, errOut)
		}
	}
}

// The three commands hand a native BDP workspace to the code above before
// they touch a store.
func TestGenericFindsAreWired(t *testing.T) {
	svc := newGenericService(t, readsCore, findsMembers)
	svc.answers(200, `{"outcome":{"kind":"success","value":[]}}`)
	oldCtx := rootCtx
	t.Cleanup(func() { rootCtx = oldCtx })
	rootCtx = context.Background()
	for _, tc := range []struct {
		name string
		run  func() error
		want string
	}{
		{"duplicates", func() error { return duplicatesCmd.RunE(freshFlags(t, copyFlags(duplicatesCmd)), nil) }, "/stdlib/duplicates/"},
		{"find-duplicates", func() error { return runFindDuplicates(freshFlags(t, findDuplicatesFlags), nil) }, "/stdlib/similar/"},
		{"lint", func() error { return lintCmd.RunE(freshFlags(t, copyFlags(lintCmd)), nil) }, "/stdlib/lint/"},
	} {
		reqs, _, _, code := svc.run(false, func() (bool, error) { return true, tc.run() })
		if code != 0 || len(reqs) != 1 || !strings.Contains(reqs[0], tc.want) {
			t.Errorf("bd %s: exit %d, requests %q", tc.name, code, reqs)
		}
	}
}
