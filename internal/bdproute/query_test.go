package bdproute

import (
	"encoding/json"
	"strings"
	"testing"
)

// querying is a service that offers the standard library's query, reached
// with call and continued with pull, and Core's export.
func querying(t *testing.T) Profile {
	return NewProfile("querying", caps(t, `{"call":{},"pull":{},"export":{"revisions":true,"selector":false},
		"enumerate":{"conditions":["compare","matches","has","missing","is-type"]}}`),
		true, []Member{{AuthorityStdlib, "reflect"}, {AuthorityStdlib, QueryOperation}})
}

func test(field, op, value string) Expr {
	return Expr{Kind: "test", Field: field, Op: op, Value: value}
}

func cond(c string) string { return `{"condition":` + c + `,"kind":"cond"}` }

// The frame bd query puts round every expression: issues, without the gate
// and infrastructure types, and open ones.
var (
	frameTypes = cond(`{"kind":"is-type","match":"is-a","type":{"type":"issue"}}`) + "," +
		cond(`{"field":["type"],"kind":"compare","op":"ne","value":"issue/gate"}`) + "," +
		cond(`{"field":["type"],"kind":"compare","op":"ne","value":"issue/agent"}`) + "," +
		cond(`{"field":["type"],"kind":"compare","op":"ne","value":"issue/role"}`) + "," +
		cond(`{"field":["type"],"kind":"compare","op":"ne","value":"issue/message"}`)
	frameOpen = frameTypes + "," + cond(`{"field":["body","closedAt"],"kind":"missing"}`)
)

func TestLowerQuery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		expr  Expr
		flags map[string][]string
		// open says the frame keeps closed issues out; want is the
		// expression's own node, after the frame.
		open bool
		want string
	}{
		{"a comparison", test("priority", "<=", "1"), nil, true,
			cond(`{"field":["body","priority"],"kind":"compare","op":"le","value":1}`)},
		{"and, or and not are all, any and not", Expr{Kind: "and", Of: []Expr{
			test("assignee", "=", "sam"),
			{Kind: "or", Of: []Expr{test("priority", "=", "P0"), {Kind: "not", Of: []Expr{test("title", "=", "x y")}}}}}}, nil, true,
			`{"kind":"all","of":[` + cond(`{"field":["body","assignee"],"kind":"compare","op":"eq","value":"sam"}`) + `,{"kind":"any","of":[` +
				cond(`{"field":["body","priority"],"kind":"compare","op":"eq","value":0}`) + `,{"expr":` +
				cond(`{"field":["body","title"],"kind":"matches","pattern":"x y","using":"substring"}`) + `,"kind":"not"}]}]}`},
		// Core's "ne" never matches a resource that lacks the member, so
		// != is the negation of the equality, which does.
		{"!= is not-equal, and holds where the member is absent", test("assignee", "!=", "sam"), nil, true,
			`{"expr":` + cond(`{"field":["body","assignee"],"kind":"compare","op":"eq","value":"sam"}`) + `,"kind":"not"}`},
		{"none is a missing member", test("assignee", "=", "none"), nil, true,
			cond(`{"field":["body","assignee"],"kind":"missing"}`)},
		{"a false flag is the negation of the true one", test("pinned", "=", "false"), nil, true,
			`{"expr":` + cond(`{"field":["body","pinned"],"kind":"compare","op":"eq","value":true}`) + `,"kind":"not"}`},
		{"a type is a type test", test("type", "=", "bug"), nil, true,
			cond(`{"kind":"is-type","match":"is-a","type":{"type":"issue/bug"}}`)},
		{"a wildcard id is a glob on the id's text", test("id", "=", "bd-*"), nil, true,
			cond(`{"field":["id","id"],"kind":"matches","pattern":"bd-*","using":"glob"}`)},
		{"a span is that long ago", Expr{Kind: "test", Field: "updated", Op: ">", Value: "7d", Duration: true}, nil, true,
			cond(`{"field":["provenance","committedAt"],"kind":"compare","op":"gt","value":"2026-12-02T10:00:00Z"}`)},
		{"a date with = is its whole day", test("created", "=", "2026-12-01"), nil, true,
			`{"kind":"all","of":[` + cond(`{"field":["createdAt"],"kind":"compare","op":"ge","value":"2026-12-01T00:00:00Z"}`) + `,` +
				cond(`{"field":["createdAt"],"kind":"compare","op":"lt","value":"2026-12-02T00:00:00Z"}`) + `]}`},
		{"a metadata key", test("metadata.team", "=", "core"), nil, true,
			cond(`{"field":["metadata","team"],"kind":"compare","op":"eq","value":"core"}`)},
		{"a test on status lifts the open-only frame", test("status", "=", "Closed"), nil, false,
			cond(`{"field":["body","status"],"kind":"compare","op":"eq","value":"closed"}`)},
		{"so does --all", test("priority", "=", "2"), map[string][]string{"all": {"true"}}, false,
			cond(`{"field":["body","priority"],"kind":"compare","op":"eq","value":2}`)},
	} {
		raw, err := loweredQuery(t, querying(t), &tc.expr, tc.flags)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		frame := frameTypes
		if tc.open {
			frame = frameOpen
		}
		want := `"query":{"kind":"all","of":[` + frame + `,` + tc.want + `]}`
		if !strings.Contains(raw, want) {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, raw, want)
		}
		if !strings.Contains(raw, `"primitive":"call"`) || !strings.Contains(raw, `"operation":"query"`) {
			t.Errorf("%s: not a call of query: %s", tc.name, raw)
		}
	}
}

func loweredQuery(t *testing.T, pr Profile, expr *Expr, flags map[string][]string) (string, error) {
	t.Helper()
	if flags == nil {
		flags = map[string][]string{}
	}
	req, err := Lower(Input{Command: "query", Flags: flags, Query: expr, Now: lowerNow}, pr)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), nil
}

// The order and the page size are the call's own arguments. The default
// order is bd list's: priority, then id.
func TestLowerQueryOrderAndSize(t *testing.T) {
	expr := test("priority", "=", "2")
	for _, tc := range []struct {
		flags map[string][]string
		want  string
	}{
		{nil, `"limit":50,"sort":[{"field":["body","priority"]},{"field":["id","id"]}]`},
		{map[string][]string{"sort": {"title"}, "reverse": {"true"}, "limit": {"7"}},
			`"limit":7,"sort":[{"field":["body","title"],"direction":"desc"},{"field":["id","id"]}]`},
		// A limit of 0 is everything: no limit is sent, since the call
		// takes 1 or more.
		{map[string][]string{"limit": {"0"}}, `"sort":[{"field":["body","priority"]},{"field":["id","id"]}]`},
	} {
		raw, err := loweredQuery(t, querying(t), &expr, tc.flags)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(raw, tc.want) || (tc.flags["limit"] != nil && tc.flags["limit"][0] == "0" && strings.Contains(raw, `"limit"`)) {
			t.Errorf("%v:\n got %s\nwant %s", tc.flags, raw, tc.want)
		}
	}
}

// A later page is one pull of the channel, by the channel and a cursor
// alone. The cursor bd hands out holds both.
func TestLowerQueryResume(t *testing.T) {
	first := EncodeResume("sys/channels/c1", "")
	raw, err := loweredQuery(t, querying(t), nil, map[string][]string{"cursor": {first}, "limit": {"5"}})
	if err != nil {
		t.Fatal(err)
	}
	if raw != `{"primitive":"pull","limit":5,"channel":"sys/channels/c1"}` {
		t.Errorf("the channel's first page: %s", raw)
	}
	raw, err = loweredQuery(t, querying(t), nil, map[string][]string{"cursor": {EncodeResume("sys/channels/c1", "p9")}})
	if err != nil {
		t.Fatal(err)
	}
	if raw != `{"primitive":"pull","limit":50,"after":"p9","channel":"sys/channels/c1"}` {
		t.Errorf("a later page: %s", raw)
	}

	expr := test("priority", "=", "2")
	for name, in := range map[string]Input{
		"an expression with the cursor":  {Command: "query", Query: &expr, Flags: map[string][]string{"cursor": {first}}},
		"an order with the cursor":       {Command: "query", Flags: map[string][]string{"cursor": {first}, "sort": {"title"}}},
		"a list's cursor":                {Command: "query", Flags: map[string][]string{"cursor": {"bGFzdC1pZA"}}},
		"a cursor that names no channel": {Command: "query", Flags: map[string][]string{"cursor": {"q1.e30"}}},
	} {
		if _, err := Lower(in, querying(t)); err == nil {
			t.Errorf("%s: lowered, want an error", name)
		}
	}
}

func TestLowerQueryRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		expr Expr
		pr   func(*testing.T) Profile
		want string
	}{
		{"a label is a resource beside the issue", test("label", "=", "urgent"), querying, "the field label has no test bd can send yet"},
		{"a parent is a relationship", Expr{Kind: "or", Of: []Expr{test("priority", "=", "1"), test("parent", "=", "bd-1")}}, querying, "the field parent has no test bd can send yet"},
		{"a condition the service does not take", test("title", "=", "x"), kebab, "list.conditions.matches"},
		{"an unknown field", test("nosuch", "=", "1"), querying, "unknown field: nosuch"},
		{"an operator the field does not take", test("status", "<", "open"), querying, "status takes = and !="},
		{"a priority out of range", test("priority", "=", "9"), querying, "want a priority from 0 to 4"},
	} {
		_, err := loweredQuery(t, tc.pr(t), &tc.expr, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want one naming %q", tc.name, err, tc.want)
		}
	}
}

// bd query is the operation or nothing: there is no primitive to fall back
// to, and a later page needs pull.
func TestChooseQuery(t *testing.T) {
	plan := func(flags ...string) Plan {
		p, err := BuildPlan("query", flags, 0)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if rt := Choose(plan("sort"), querying(t)); rt.Carrier != "call query" || len(rt.Refused) != 0 {
		t.Errorf("carrier %q, refused %v; want call query", rt.Carrier, rt.Refused)
	}
	if rt := Choose(plan("cursor", "limit"), querying(t)); rt.Carrier != "pull" {
		t.Errorf("with --cursor the carrier is %q (refused %v), want pull", rt.Carrier, rt.Refused)
	}
	noPull := NewProfile("no pull", caps(t, `{"call":{},"enumerate":{}}`), true, []Member{{AuthorityStdlib, QueryOperation}})
	for name, tc := range map[string]struct {
		pr    Profile
		flags []string
		want  string
	}{
		"no query operation":  {store(t), nil, "which this service does not offer"},
		"no reflect":          {readOnly(t), nil, "reached with call, which this service does not offer"},
		"no pull for a later": {noPull, []string{"cursor"}, "read with pull, which this service does not offer"},
		"--offset":            {querying(t), []string{"offset"}, "--offset has no BDP form"},
	} {
		rt := Choose(plan(tc.flags...), tc.pr)
		if rt.Carrier != "" || len(rt.Refused) != 1 || !strings.Contains(rt.Refused[0], tc.want) {
			t.Errorf("%s: carrier %q, refused %v; want a refusal naming %q", name, rt.Carrier, rt.Refused, tc.want)
		}
	}
}

func TestLowerExport(t *testing.T) {
	const types = `{"kind":"is-type","match":"is-a","type":{"type":"issue"}},{"field":["type"],"kind":"compare","op":"ne","value":"issue/gate"}`
	for _, tc := range []struct {
		name  string
		flags map[string][]string
		want  string
	}{
		// Native bd export writes issues, without gates and infrastructure.
		{"the default is bd's own set", nil, `{"primitive":"export","where":[` + types + `,` + hiddenInfra + `]}`},
		{"--include-infra keeps the infrastructure types", map[string][]string{"include-infra": {"true"}}, `{"primitive":"export","where":[` + types + `]}`},
		// No filter at all is a true backup: the stream is not marked partial.
		{"--all is everything, with no filter", map[string][]string{"all": {"true"}}, `{"primitive":"export"}`},
		{"--where adds a test, and --limit cuts the stream", map[string][]string{"where": {"priority<=1"}, "limit": {"2"}, "all": {"true"}},
			`{"primitive":"export","where":[{"field":["body","priority"],"kind":"compare","op":"le","value":1}],"limit":2}`},
		{"--revisions is every revision, with no filter", map[string][]string{"revisions": {"true"}}, `{"primitive":"export","revisions":true}`},
		// The filter travels only on the first request.
		{"--cursor is the cursor alone", map[string][]string{"cursor": {"c7"}}, `{"primitive":"export","after":"c7"}`},
		{"--cursor may change the size", map[string][]string{"cursor": {"c7"}, "limit": {"9"}}, `{"primitive":"export","limit":9,"after":"c7"}`},
	} {
		raw, err := lowered(t, querying(t), "export", nil, "", tc.flags)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if raw != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, raw, tc.want)
		}
	}
	for name, flags := range map[string]map[string][]string{
		"--cursor with a filter":    {"cursor": {"c7"}, "where": {"priority=1"}},
		"--cursor with --all":       {"cursor": {"c7"}, "all": {"true"}},
		"--revisions with a filter": {"revisions": {"true"}, "where": {"priority=1"}},
		"a limit of 0":              {"limit": {"0"}},
	} {
		if raw, err := lowered(t, querying(t), "export", nil, "", flags); err == nil {
			t.Errorf("%s: lowered to %s, want an error", name, raw)
		}
	}
}

func TestChooseExport(t *testing.T) {
	plan := func(flags ...string) Plan {
		p, err := BuildPlan("export", flags, 0)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if rt := Choose(plan("where", "limit"), querying(t)); rt.Carrier != "export" || len(rt.Refused) != 0 {
		t.Errorf("carrier %q, refused %v; want export", rt.Carrier, rt.Refused)
	}
	for name, tc := range map[string]struct {
		pr    Profile
		flags []string
		want  string
	}{
		"no export":                {store(t), nil, "this service does not offer export"},
		"revisions not advertised": {readOnly(t), []string{"revisions"}, "--revisions needs export.revisions"},
		"--scrub":                  {querying(t), []string{"scrub"}, "--scrub has no BDP form"},
	} {
		rt := Choose(plan(tc.flags...), tc.pr)
		if rt.Carrier != "" || len(rt.Refused) != 1 || !strings.Contains(rt.Refused[0], tc.want) {
			t.Errorf("%s: carrier %q, refused %v; want a refusal naming %q", name, rt.Carrier, rt.Refused, tc.want)
		}
	}
}
