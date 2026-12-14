package bdproute

import (
	"encoding/json"
	"strings"
	"testing"
)

func caps(t *testing.T, doc string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatalf("capabilities fixture: %v", err)
	}
	return m
}

const allConditions = `["compare","matches","has","missing","contains","containsAny","excludes","isType"]`

// The four kinds of service the design measures against.
func readOnly(t *testing.T) Profile {
	return NewProfile("read-only", caps(t, `{"get":{"selector":true},"enumerate":{"conditions":`+allConditions+`,"selector":true,"sort":true},"export":{}}`), false, nil)
}

func store(t *testing.T) Profile {
	return NewProfile("store", caps(t, `{"call":{},"get":{"selector":false},"enumerate":{"conditions":`+allConditions+`,"selector":false,"sort":false},
		"create":{},"patch":{"ifRevision":false,"precondition":true},"put":{},"delete":{"ifRevision":false,"precondition":true}}`),
		true, []Member{{AuthorityStdlib, "reflect"}})
}

func asBuilt(t *testing.T) Profile {
	return NewProfile("as-built", caps(t, `{"call":{},"get":{"selector":false},"pull":{}}`),
		true, []Member{{AuthorityStdlib, "reflect"}, {AuthorityAsBuilt, "getIssue"}, {AuthorityAsBuilt, "updateIssue"}})
}

func stage2(t *testing.T) Profile {
	pr := NewProfile("stage 2", caps(t, `{"call":{},"get":{"selector":true},"enumerate":{"conditions":`+allConditions+`,"selector":true,"sort":true},
		"create":{},"patch":{"ifRevision":true},"put":{},"delete":{"ifRevision":true,"dryRun":true}}`),
		true, []Member{
			{AuthorityStdlib, "reflect"}, {AuthorityStdlib, "getMany"}, {AuthorityStdlib, "deleteMany"}, {AuthorityStdlib, "query"},
			{AuthorityStdlib, "graph"}, {AuthorityStdlib, "createResource"}, {AuthorityStdlib, "updateResource"},
			{AuthorityIssue + ".md", "claimIssue"}, {AuthorityIssue + ".md", "closeIssue"}, {AuthorityIssue + ".md", "listReadyWork"},
		})
	return pr
}

func TestNewProfileSettlesTheIssueModel(t *testing.T) {
	for _, tc := range []struct {
		pr   Profile
		want Model
	}{
		{readOnly(t), ModelNone},
		{store(t), ModelNone},
		{asBuilt(t), ModelAsBuilt},
		{stage2(t), ModelIssue},
	} {
		if tc.pr.Model != tc.want {
			t.Errorf("%s: issue model %q, want %q", tc.pr.Service, tc.pr.Model, tc.want)
		}
	}
	// A service that hosts both models is routed as the issue package.
	both := NewProfile("both", nil, true, []Member{{AuthorityAsBuilt, "getIssue"}, {AuthorityIssue, "closeIssue"}})
	if both.Model != ModelIssue {
		t.Errorf("both packages: issue model %q, want %q", both.Model, ModelIssue)
	}
	// Without reflect, reported members say nothing.
	blind := NewProfile("blind", nil, false, []Member{{AuthorityIssue, "closeIssue"}})
	if blind.Model != ModelNone || blind.HasOperation("closeIssue") {
		t.Errorf("no reflect: model %q, closeIssue offered %v; want none and false", blind.Model, blind.HasOperation("closeIssue"))
	}
}

func TestAdvertises(t *testing.T) {
	pr := readOnly(t)
	for need, want := range map[string]bool{
		"list.sort":               true,
		"list.conditions.matches": true,
		"list.conditions.regex":   false,
		"list.dryRun":             false,
		"patch.ifRevision":        false,
		"list":                    false,
	} {
		if got := pr.Advertises(need); got != want {
			t.Errorf("Advertises(%q) = %v, want %v", need, got, want)
		}
	}
}

func TestChoose(t *testing.T) {
	profiles := map[string]func(*testing.T) Profile{"read-only": readOnly, "store": store, "as-built": asBuilt, "stage 2": stage2}
	for _, tc := range []struct {
		name    string
		command string
		flags   string
		ids     int
		// want maps a profile to the carrier, or to "refuse: <substring>".
		want map[string]string
	}{
		{"a bare show is one get", "show", "", 1, map[string]string{
			"read-only": "get", "store": "get", "as-built": "as-built", "stage 2": "get"}},
		{"display flags change nothing", "show", "long short", 1, map[string]string{
			"read-only": "get", "store": "get"}},
		{"several ids need getMany", "show", "", 2, map[string]string{
			"read-only": "refuse: no reflect", "store": "refuse: needs the operation stdlib/getMany, which this service does not offer", "stage 2": "call stdlib/getMany"}},
		{"comments ride the selector", "show", "include-comments", 1, map[string]string{
			"read-only": "get", "store": "refuse: get.selector", "stage 2": "get"}},
		{"relationships can be turned off on any service", "show", "no-inbound no-outbound no-relationships", 1, map[string]string{
			"read-only": "get", "store": "get", "stage 2": "get"}},
		{"dependents typed as a demand need a service that returns them", "show", "include-dependents", 1, map[string]string{
			"read-only": "refuse: get.relationships", "store": "refuse: get.relationships"}},
		{"children wait on the issue package", "show", "children", 1, map[string]string{
			"read-only": "refuse: does not project yet", "stage 2": "refuse: does not project yet"}},
		{"as-of has no BDP form", "show", "as-of", 1, map[string]string{
			"stage 2": "refuse: no BDP form"}},
		{"refs with several ids has no single request", "show", "refs", 2, map[string]string{
			"stage 2": "refuse: no single request"}},

		{"conditions are one list", "list", "status assignee limit", 0, map[string]string{
			"read-only": "list", "store": "list", "as-built": "as-built", "stage 2": "list"}},
		{"sort falls back to query", "list", "status sort", 0, map[string]string{
			"read-only": "list", "store": "refuse: query", "stage 2": "list"}},
		{"a label pattern is a query", "list", "label-regex status", 0, map[string]string{
			"read-only": "refuse: no reflect", "stage 2": "call stdlib/query"}},
		{"ready is the issue package's", "list", "ready priority", 0, map[string]string{
			"store": "refuse: issue/listReadyWork", "stage 2": "call issue/listReadyWork"}},
		{"ready and a label pattern have no single request", "list", "ready label-regex", 0, map[string]string{
			"stage 2": "refuse: no single request"}},
		{"offset is not portable", "list", "offset", 0, map[string]string{
			"read-only": "refuse: no BDP form"}},

		{"plain fields are one create", "create", "title priority type", 0, map[string]string{
			"read-only": "refuse: does not offer create", "store": "create", "stage 2": "create"}},
		{"labels need createResource", "create", "title labels", 0, map[string]string{
			"store": "refuse: stdlib/createResource", "stage 2": "call stdlib/createResource"}},
		{"status is plain where nothing manages it", "create", "title status", 0, map[string]string{
			"store": "create", "stage 2": "call stdlib/createResource"}},
		{"parent has no declared operation", "create", "title parent", 0, map[string]string{
			"store": "refuse: no operation that can carry it yet", "stage 2": "refuse: no operation that can carry it yet"}},

		{"plain fields are one patch", "update", "title priority if-status", 1, map[string]string{
			"read-only": "refuse: does not offer patch", "store": "patch", "as-built": "as-built", "stage 2": "patch"}},
		{"if-revision needs the capability", "update", "title if-revision", 1, map[string]string{
			"store": "refuse: patch.ifRevision", "stage 2": "patch"}},
		{"several ids need updateResource", "update", "title", 2, map[string]string{
			"store": "refuse: stdlib/update", "stage 2": "call stdlib/updateResource"}},
		{"status is managed where the issue package is hosted", "update", "status", 1, map[string]string{
			"store": "patch", "stage 2": "call stdlib/updateResource"}},
		{"a bare claim is claimIssue", "update", "claim", 1, map[string]string{
			"store": "refuse: issue/claimIssue", "stage 2": "call issue/claimIssue"}},
		{"a claim beside a field write is updateResource", "update", "claim title", 1, map[string]string{
			"stage 2": "call stdlib/updateResource"}},
		{"labels need updateResource", "update", "add-label", 1, map[string]string{
			"store": "refuse: stdlib/updateResource", "stage 2": "call stdlib/updateResource"}},
		{"a storage class change has no operation", "update", "ephemeral", 1, map[string]string{
			"stage 2": "refuse: no operation that can carry it yet"}},

		{"one id is one delete", "delete", "force", 1, map[string]string{
			"read-only": "refuse: does not offer delete", "store": "delete", "as-built": "as-built", "stage 2": "delete"}},
		{"dry-run needs the capability", "delete", "dry-run", 1, map[string]string{
			"store": "refuse: delete.dryRun", "stage 2": "delete"}},
		{"several ids need deleteMany", "delete", "force", 3, map[string]string{
			"store": "refuse: stdlib/deleteMany", "stage 2": "call stdlib/deleteMany"}},
		{"bd's cascade is not Core's", "delete", "cascade force", 1, map[string]string{
			"stage 2": "refuse: no operation that can carry it yet"}},

		{"an unknown flag is refused everywhere", "update", "no-such-flag", 1, map[string]string{
			"store": "refuse: no routing rule", "as-built": "refuse: no routing rule"}},
	} {
		plan, err := BuildPlan(tc.command, strings.Fields(tc.flags), tc.ids)
		if err != nil {
			t.Fatalf("%s: BuildPlan: %v", tc.name, err)
		}
		for name, want := range tc.want {
			r := Choose(plan, profiles[name](t))
			if refusal, ok := strings.CutPrefix(want, "refuse: "); ok {
				if r.Carrier != "" || !strings.Contains(strings.Join(r.Refused, "\n"), refusal) {
					t.Errorf("%s on %s: carrier %q, refused %q; want a refusal naming %q", tc.name, name, r.Carrier, r.Refused, refusal)
				}
				continue
			}
			if r.Carrier != want || len(r.Refused) > 0 {
				t.Errorf("%s on %s: carrier %q, refused %q; want carrier %q", tc.name, name, r.Carrier, r.Refused, want)
			}
		}
	}
}

// One command is one request: a Route never has both a carrier and a
// refusal, and never neither.
func TestChooseAlwaysOneCarrierOrARefusal(t *testing.T) {
	profiles := []Profile{readOnly(t), store(t), asBuilt(t), stage2(t)}
	for command, rules := range Rules {
		for flag := range rules {
			for _, ids := range []int{1, 2} {
				plan, err := BuildPlan(command, []string{flag}, ids)
				if err != nil {
					t.Fatal(err)
				}
				for _, pr := range profiles {
					r := Choose(plan, pr)
					if (r.Carrier == "") == (len(r.Refused) == 0) {
						t.Errorf("%s --%s (%d ids) on %s: carrier %q, refused %q", command, flag, ids, pr.Service, r.Carrier, r.Refused)
					}
				}
			}
		}
	}
}

func TestBuildPlan(t *testing.T) {
	if _, err := BuildPlan("close", nil, 1); err == nil {
		t.Error("BuildPlan(close): no error for a command that is not routed")
	}
	plan, err := BuildPlan("update", []string{"title", "status", "priority", "stdin", "bogus"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Unknown) != 1 || plan.Unknown[0] != "bogus" {
		t.Errorf("unknown flags %q, want [bogus]", plan.Unknown)
	}
	// The command's own step, then one step per distinct rule: title and
	// priority share one.
	var got []string
	for _, s := range plan.Steps {
		got = append(got, s.Kind+" "+strings.Join(s.Flags, ",")+" "+string(s.Class))
	}
	want := []string{"write fields ×2  G", "write fields --priority,--title P", "write fields --status D", "client only --stdin R"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("plan steps:\n got %q\nwant %q", got, want)
	}
}

// The table's totals are the ones gastownhall/bdp#737 reports. Hidden
// aliases are not counted: the report covers the flags help shows.
//
// Building bd list's flags (2026-12-10) moved two of them out of the
// primitive class: --wisp-type, since no type in the issue package declares
// a wisp type, and --no-pinned, since "false or not there" is an OR.
// --where, the general filter, is one more primitive flag.
func TestRuleTotals(t *testing.T) {
	want := map[string]map[Class]int{
		// --output-mode is one client-only flag on each. list and history
		// have --cursor, a primitive flag.
		"show":    {Primitive: 5, Projection: 1, Generic: 2, Issue: 1, ClientOnly: 9, NotPortable: 1},
		"list":    {Primitive: 48, Projection: 7, Generic: 4, Issue: 1, ClientOnly: 8, NotPortable: 1},
		"create":  {Primitive: 24, Generic: 4, Issue: 9, ClientOnly: 7, NotPortable: 2},
		"update":  {Primitive: 19, Generic: 5, Issue: 11, ClientOnly: 5},
		"delete":  {Primitive: 3, Issue: 1, ClientOnly: 2},
		"history": {Primitive: 1, ClientOnly: 1, NotPortable: 1},
		// query's own flags are arguments of the operation it calls; its
		// --cursor is a pull.
		"query":  {Primitive: 1, Generic: 4, ClientOnly: 3, NotPortable: 1},
		"export": {Primitive: 6, ClientOnly: 4, NotPortable: 3},
	}
	for command, classes := range want {
		got := map[Class]int{}
		for flag, r := range Rules[command] {
			if _, isAlias := Aliases[command][flag]; !isAlias {
				got[r.Class]++
			}
		}
		for _, class := range []Class{Primitive, Projection, Generic, Issue, ClientOnly, NotPortable} {
			if got[class] != classes[class] {
				t.Errorf("%s class %s: %d flags, want %d", command, class, got[class], classes[class])
			}
		}
	}
}

// A show's route says whether the resource's relationships ride the get,
// and when they do not, that bd show will say so.
func TestShowRouteNamesItsRelationships(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pr    func(*testing.T) Profile
		flags []string
		want  string
	}{
		{"both ways, with a summary", edged, nil,
			"its inbound and outbound relationships as get.relationships, at most 50 each way, with the title, status and priority of the far end of each"},
		{"references only", narrow, nil, "with a reference to the far end of each"},
		{"one direction", narrow, []string{"no-inbound"}, "its outbound relationships"},
		{"the other direction", narrow, []string{"no-outbound"}, "its inbound relationships"},
		{"a service that cannot", kebab, nil, "relationships not shown, and bd show says so"},
		{"turned off", edged, []string{"no-relationships"}, ""},
		{"both directions turned off", edged, []string{"no-inbound", "no-outbound"}, ""},
	} {
		plan, err := BuildPlan("show", tc.flags, 1)
		if err != nil {
			t.Fatal(err)
		}
		rt := Choose(plan, tc.pr(t))
		got := strings.Join(rt.With, "\n")
		if rt.Carrier != "get" || (tc.want == "") != (!strings.Contains(got, "relationships")) || !strings.Contains(got, tc.want) {
			t.Errorf("%s: carrier %q with %q, want a get naming %q", tc.name, rt.Carrier, got, tc.want)
		}
	}
}

// The trial of list as an operation (gastownhall/bdp#804) is the client's
// choice. It changes how bd list is carried and nothing else, and only
// where the service reflects the operation and offers call.
func TestChooseListAsOperation(t *testing.T) {
	plan, err := BuildPlan("list", []string{"priority-max"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	with := func(pr Profile, core string, members ...Member) Profile {
		out := NewProfile(pr.Service, caps(t, core), true, members)
		out.ListAsOperation = true
		return out
	}
	const lists = `"enumerate":{"conditions":` + allConditions + `,"selector":true,"sort":true}`
	offered := with(store(t), `{"call":{},`+lists+`}`, Member{AuthorityStdlib, "reflect"}, Member{AuthorityStdlib, ListOperation})

	off := offered
	off.ListAsOperation = false
	if rt := Choose(plan, off); rt.Carrier != "list" {
		t.Errorf("with the setting off, the carrier is %q (refused %v), want list", rt.Carrier, rt.Refused)
	}

	rt := Choose(plan, offered)
	if rt.Carrier != CarrierListOperation || len(rt.Refused) != 0 {
		t.Fatalf("carrier %q, refused %v; want %q", rt.Carrier, rt.Refused, CarrierListOperation)
	}
	// The route still says what each flag became, and says what comes back.
	if len(rt.With) != 2 || !strings.Contains(rt.With[0], "--priority-max") || !strings.Contains(rt.With[1], "a channel only when more remain") {
		t.Errorf("with %q", rt.With)
	}

	for name, pr := range map[string]Profile{
		"not reflected": with(store(t), `{"call":{},`+lists+`}`, Member{AuthorityStdlib, "reflect"}),
		"no call":       with(store(t), `{`+lists+`}`, Member{AuthorityStdlib, "reflect"}, Member{AuthorityStdlib, ListOperation}),
	} {
		if rt := Choose(plan, pr); rt.Carrier != "" || len(rt.Refused) != 1 {
			t.Errorf("%s: carrier %q, refused %v; want one refusal", name, rt.Carrier, rt.Refused)
		}
	}

	// A flag no single request carries is refused as before: the trial
	// does not widen what bd list can say.
	ready, err := BuildPlan("list", []string{"ready"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rt := Choose(ready, offered); rt.Carrier == CarrierListOperation {
		t.Errorf("--ready went to the list operation: %+v", rt)
	}
}
