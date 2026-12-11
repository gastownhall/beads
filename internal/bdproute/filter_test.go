package bdproute

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var filterNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func queryJSON(t *testing.T, req Request) string {
	t.Helper()
	raw, err := json.Marshal(req.Query)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A bd list the service's own list cannot order is the same list as one
// query: the flat filter as an "all" of its conditions, and the order.
func TestLowerListAsQuery(t *testing.T) {
	pr := querying(t)
	req, err := LowerListAsQuery(Input{Command: "list", Now: filterNow, Flags: map[string][]string{
		"sort": {"title"}, "limit": {"3"}, "assignee": {"sam"}, "empty-description": {"true"}}}, pr)
	if err != nil {
		t.Fatal(err)
	}
	if req.Primitive != "call" || req.Operation != QueryOperation || req.Limit != 3 || len(req.Where) != 0 {
		t.Errorf("request is %+v", req)
	}
	want := `{"kind":"all","of":[` + frameTypes + "," +
		cond(`{"field":["body","assignee"],"kind":"compare","op":"eq","value":"sam"}`) + "," +
		cond(`{"field":["body","closedAt"],"kind":"missing"}`) + "," +
		`{"kind":"any","of":[` + cond(`{"field":["body","description"],"kind":"missing"}`) + "," +
		cond(`{"field":["body","description"],"kind":"compare","op":"eq","value":""}`) + `]}]}`
	if got := queryJSON(t, req); got != want {
		t.Errorf("query\n got %s\nwant %s", got, want)
	}
	sort, _ := json.Marshal(req.Sort)
	if string(sort) != `[{"field":["body","title"]},{"field":["id","id"]}]` {
		t.Errorf("sort is %s", sort)
	}

	// The plain lowering still refuses the order where list does not sort.
	if _, err := Lower(Input{Command: "list", Now: filterNow, Flags: map[string][]string{"sort": {"title"}}}, pr); err == nil {
		t.Error("a sorted list lowered to a list that does not sort")
	}
	// The next page of a list that went as a query is a pull of its channel.
	next, err := Lower(Input{Command: "list", Now: filterNow, Flags: map[string][]string{"cursor": {EncodeResume("sys/channels/c1", "p2")}, "limit": {"2"}}}, pr)
	if err != nil || next.Primitive != "pull" || next.Channel != "sys/channels/c1" || next.After != "p2" || next.Limit != 2 {
		t.Errorf("resume is %+v, %v", next, err)
	}
	// A bare cursor is a service's own, from before enumerate
	// (gastownhall/bdp#819): this service enumerates, so it is refused.
	if plain, err := Lower(Input{Command: "list", Now: filterNow, Flags: map[string][]string{"cursor": {"abc"}}}, pr); err == nil {
		t.Errorf("a bare cursor on a service that enumerates lowered to %+v", plain)
	}
}

// bd count, bd search and bd stale filter as bd list does: the same flag
// is the same test, and a flag with no single-request form is refused
// with its reason.
func TestLowerFilter(t *testing.T) {
	pr := querying(t)
	req, err := LowerFilter(map[string][]string{"all": {"true"}, "status": {"open"}, "exclude-status": {"blocked,deferred"}, "priority-max": {"1"}}, nil, pr, filterNow)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"kind":"all","of":[` + frameTypes + "," +
		cond(`{"field":["body","priority"],"kind":"compare","op":"le","value":1}`) + "," +
		cond(`{"field":["body","status"],"kind":"compare","op":"eq","value":"open"}`) + "," +
		`{"expr":` + cond(`{"field":["body","status"],"kind":"compare","op":"eq","value":"blocked"}`) + `,"kind":"not"},` +
		`{"expr":` + cond(`{"field":["body","status"],"kind":"compare","op":"eq","value":"deferred"}`) + `,"kind":"not"}]}`
	if got := queryJSON(t, req); got != want {
		t.Errorf("query\n got %s\nwant %s", got, want)
	}

	// With no flags but --all: every issue, closed ones too.
	all, err := LowerFilter(map[string][]string{"all": {"true"}}, nil, pr, filterNow)
	if err != nil || queryJSON(t, all) != `{"kind":"all","of":[`+frameTypes+`]}` {
		t.Errorf("all is %s, %v", queryJSON(t, all), err)
	}

	for flag, reason := range map[string]string{
		"label":    "does not project yet",
		"parent":   "does not project yet",
		"offset":   "no BDP form",
		"ready":    "no single request",
		"by-magic": "no form bd can send",
	} {
		_, err := LowerFilter(map[string][]string{flag: {"x"}}, nil, pr, filterNow)
		var refusal *RefusalError
		if !errors.As(err, &refusal) || !strings.Contains(refusal.Reason, reason) || !strings.Contains(refusal.Reason, "--"+flag) {
			t.Errorf("--%s: %v, want a refusal saying %q", flag, err, reason)
		}
	}
	// A leaf the service's list does not advertise is still a need.
	narrow := NewProfile("narrow", caps(t, `{"call":{},"enumerate":{"conditions":["compare","is-type"]}}`), true, []Member{{AuthorityStdlib, QueryOperation}})
	var needs *NeedsError
	if _, err := LowerFilter(map[string][]string{"title": {"x"}}, nil, narrow, filterNow); !errors.As(err, &needs) || needs.Need != "list.conditions.matches" {
		t.Errorf("a matches leaf on a service without it: %v", err)
	}
}

func TestSearchNode(t *testing.T) {
	title := cond(`{"field":["body","title"],"kind":"matches","pattern":"bd-5q","using":"substring"}`)
	want := `{"kind":"any","of":[` + title + `,{"kind":"all","of":[` +
		cond(`{"field":["id","id"],"kind":"compare","op":"ge","value":"bd-5q"}`) + "," +
		cond(`{"field":["id","id"],"kind":"compare","op":"lt","value":"bd-5r"}`) + `]}]}`
	raw, _ := json.Marshal(SearchNode("bd-5q"))
	if string(raw) != want {
		t.Errorf("search node\n got %s\nwant %s", raw, want)
	}
	// Text with a space is no id: the title alone.
	raw, _ = json.Marshal(SearchNode("login bug"))
	if string(raw) != cond(`{"field":["body","title"],"kind":"matches","pattern":"login bug","using":"substring"}`) {
		t.Errorf("search node for text is %s", raw)
	}
}

func TestLowerShowMany(t *testing.T) {
	req, err := LowerShowMany(Input{Command: "show", IDs: []string{"a", "b"}, Flags: map[string][]string{"no-relationships": {"true"}}})
	if err != nil || req.Operation != GetManyOperation || strings.Join(req.Refs, ",") != "a,b" || req.NotShown == "" {
		t.Errorf("request is %+v, %v", req, err)
	}
	var refusal *RefusalError
	if _, err := LowerShowMany(Input{Command: "show", IDs: []string{"a", "b"}, Flags: map[string][]string{"include-comments": {"true"}}}); !errors.As(err, &refusal) {
		t.Errorf("--include-comments with several ids: %v", err)
	}
	if _, err := LowerShowMany(Input{Command: "show", IDs: []string{"a@r1", "b"}}); !errors.As(err, &refusal) {
		t.Errorf("a pinned revision among several ids: %v", err)
	}
}

func TestGroupPath(t *testing.T) {
	if got := strings.Join(GroupPath("status"), "/"); got != "body/status" {
		t.Errorf("status groups by %s", got)
	}
	if got := strings.Join(GroupPath("type"), "/"); got != "type" {
		t.Errorf("type groups by %s", got)
	}
	if GroupPath("label") != nil {
		t.Error("label has a group path, and a label is not a property")
	}
}

// What bd duplicates and bd find-duplicates send beside the filter: the
// set is the issues that are not closed, said as a negation so an issue
// with no status is kept, and "content" is native bd's own member lists.
func TestDuplicateAndSimilarPieces(t *testing.T) {
	got, err := json.Marshal(NotClosedNode())
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"expr":{"condition":{"field":["body","status"],"kind":"compare","op":"eq","value":"closed"},"kind":"cond"},"kind":"not"}`; string(got) != want {
		t.Errorf("NotClosedNode\n got %s\nwant %s", got, want)
	}
	fields, _ := json.Marshal(DuplicateFields())
	if want := `[["body","title"],["body","description"],["body","design"],["body","acceptanceCriteria"],["body","status"]]`; string(fields) != want {
		t.Errorf("DuplicateFields\n got %s\nwant %s", fields, want)
	}
	fields, _ = json.Marshal(SimilarFields())
	if want := `[["body","title"],["body","description"]]`; string(fields) != want {
		t.Errorf("SimilarFields\n got %s\nwant %s", fields, want)
	}
}
