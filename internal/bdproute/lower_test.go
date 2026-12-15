package bdproute

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var lowerNow = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

func lowered(t *testing.T, pr Profile, command string, ids []string, title string, flags map[string][]string) (string, error) {
	t.Helper()
	req, err := Lower(Input{Command: command, IDs: ids, Title: title, Flags: flags, Now: lowerNow}, pr)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), nil
}

// kebab is a service that advertises Core's condition spellings and guards.
func kebab(t *testing.T) Profile {
	return NewProfile("kebab", caps(t, `{"get":{"selector":true},"enumerate":{"conditions":["compare","has","missing","is-type"]},
		"create":{},"patch":{"ifRevision":true,"precondition":true},"delete":{"ifRevision":true,"precondition":true,"dryRun":true}}`), false, nil)
}

// capped is a service whose list sorts, takes a selector and states its
// largest page.
func capped(t *testing.T) Profile {
	return NewProfile("capped", caps(t, `{"enumerate":{"conditions":["compare","has","missing","is-type"],"selector":true,"sort":true,"maxLimit":200}}`), false, nil)
}

// hiddenInfra is the infrastructure types bd list leaves out by default,
// and hidden is those and gates: what a list of every issue type carries
// after its type condition.
const (
	hiddenInfra = `{"field":["type"],"kind":"compare","op":"ne","value":"issue/agent"},{"field":["type"],"kind":"compare","op":"ne","value":"issue/role"},{"field":["type"],"kind":"compare","op":"ne","value":"issue/message"}`
	hidden      = `{"field":["type"],"kind":"compare","op":"ne","value":"issue/gate"},` + hiddenInfra
)

// edged is a service that returns a resource's relationships with it, and a
// summary of the resource at the far end of each (the gastownhall/bdp#770
// sketch). narrow returns a reference to the far end and nothing more.
func edged(t *testing.T) Profile {
	return NewProfile("edged", caps(t, `{"get":{"selector":true,"relationships":true,"relationshipsFar":true}}`), false, nil)
}

func narrow(t *testing.T) Profile {
	return NewProfile("narrow", caps(t, `{"get":{"selector":true,"relationships":true}}`), false, nil)
}

// unguarded is a service whose patch takes no precondition.
func unguarded(t *testing.T) Profile {
	return NewProfile("unguarded", caps(t, `{"patch":{}}`), false, nil)
}

// cascading is a service that tracks structural edges and reaps them.
func cascading(t *testing.T) Profile {
	return NewProfile("cascading", caps(t, `{"delete":{"referentialIntegrity":true,"cascade":true}}`), false, nil)
}

func TestLowerRequests(t *testing.T) {
	one := func(v string) []string { return []string{v} }
	for _, tc := range []struct {
		name    string
		pr      func(*testing.T) Profile
		command string
		ids     []string
		title   string
		flags   map[string][]string
		want    string
	}{
		// Core lists revisions oldest first, so bd reads the whole history
		// in its one request and keeps the newest itself.
		{"history is the resource's revisions, the largest page", edged, "history", []string{"bd-1"}, "", nil,
			`{"primitive":"revisions","id":"bd-1","limit":100000}`},
		{"history --limit keeps the newest", edged, "history", []string{"bd-1"}, "", map[string][]string{"limit": one("5")},
			`{"primitive":"revisions","id":"bd-1","limit":100000,"keep":5}`},
		// edged states no enumerate, so it is a service from before
		// gastownhall/bdp#819, whose list resumes by its own cursor.
		{"a list resumed sends its cursor and a page size, and nothing of the query", edged, "list", nil, "", map[string][]string{"cursor": one("c1")},
			`{"primitive":"list","limit":50,"after":"c1","oldList":true}`},
		{"the page size may differ on a later page", edged, "list", nil, "", map[string][]string{"cursor": one("c1"), "limit": one("7")},
			`{"primitive":"list","limit":7,"after":"c1","oldList":true}`},
		{"a list resumed with the cursor bd printed is one pull of the channel it holds", kebab, "list", nil, "", map[string][]string{"cursor": one(EncodeResume("sys/channels/c9", "p2"))},
			`{"primitive":"pull","limit":50,"after":"p2","channel":"sys/channels/c9"}`},
		{"history --limit 0 is every revision: the largest page, never a limit of 0", kebab, "history", []string{"bd-1"}, "", map[string][]string{"limit": one("0")},
			`{"primitive":"revisions","id":"bd-1","limit":100000}`},
		{"list --limit 0 is every row: the largest page, never a limit of 0", capped, "list", nil, "", map[string][]string{"limit": one("0"), "type": one("bug")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue/bug"}},{"field":["body","closedAt"],"kind":"missing"}],"limit":200,"sort":[{"field":["body","priority"]},{"field":["id","id"]}]}`},
		{"show asks for every relationship, both ways, with a summary of each far end", edged, "show", []string{"bd-1"}, "", nil,
			`{"primitive":"get","id":"bd-1",` +
				`"outbound":{"limit":50,"far":{"include":["/body/title","/body/status","/body/priority"]}},` +
				`"inbound":{"limit":50,"far":{"include":["/body/title","/body/status","/body/priority"]}}}`},
		{"a service that returns references only is not asked for more", narrow, "show", []string{"bd-1"}, "", nil,
			`{"primitive":"get","id":"bd-1","outbound":{"limit":50},"inbound":{"limit":50}}`},
		{"--no-inbound leaves that direction off", narrow, "show", []string{"bd-1"}, "", map[string][]string{"no-inbound": one("true")},
			`{"primitive":"get","id":"bd-1","outbound":{"limit":50}}`},
		{"--no-outbound leaves that direction off", narrow, "show", []string{"bd-1"}, "", map[string][]string{"no-outbound": one("true")},
			`{"primitive":"get","id":"bd-1","inbound":{"limit":50}}`},
		{"--no-relationships is the bare get", edged, "show", []string{"bd-1"}, "", map[string][]string{"no-relationships": one("true")},
			`{"primitive":"get","id":"bd-1"}`},
		{"both directions off is the bare get too", edged, "show", []string{"bd-1"}, "", map[string][]string{"no-inbound": one("true"), "no-outbound": one("true")},
			`{"primitive":"get","id":"bd-1"}`},
		{"--include-dependents adds nothing to the default", narrow, "show", []string{"bd-1"}, "", map[string][]string{"include-dependents": one("true")},
			`{"primitive":"get","id":"bd-1","outbound":{"limit":50},"inbound":{"limit":50}}`},
		{"where the service cannot return relationships, show is still sent, and says so", kebab, "show", []string{"bd-1"}, "", nil,
			`{"primitive":"get","id":"bd-1","notShown":"this service has no way to return a resource's relationships with it in one request"}`},
		{"nothing is left out when nothing was wanted", kebab, "show", []string{"bd-1"}, "", map[string][]string{"no-relationships": one("true")},
			`{"primitive":"get","id":"bd-1"}`},
		{"an older revision has no relationships of its own", edged, "show", []string{"bd-1@r3"}, "", nil,
			`{"primitive":"get","id":"bd-1@r3","notShown":"relationships are read at the current revision only, and this names an older one"}`},
		{"@current is the current revision", narrow, "show", []string{"bd-1@current"}, "", nil,
			`{"primitive":"get","id":"bd-1@current","outbound":{"limit":50},"inbound":{"limit":50}}`},
		{"show can expand comments", kebab, "show", []string{"bd-1"}, "", map[string][]string{"include-comments": one("true"), "no-relationships": one("true")},
			`{"primitive":"get","id":"bd-1","expand":["comments"]}`},

		{"a bare list is the open issues", kebab, "list", nil, "", nil,
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},` + hidden + `,{"field":["body","closedAt"],"kind":"missing"}],"limit":50}`},
		{"a service that says isType gets its form", store, "list", nil, "", nil,
			`{"primitive":"list","where":[{"exact":false,"kind":"isType","type":"issue"},` + hidden + `,{"field":["body","closedAt"],"kind":"missing"}],"limit":50}`},
		{"a status condition shows closed issues too", kebab, "list", nil, "", map[string][]string{"status": one("closed"), "limit": one("5")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},` + hidden + `,{"field":["body","status"],"kind":"compare","op":"eq","value":"closed"}],"limit":5}`},
		{"several statuses are one in", kebab, "list", nil, "", map[string][]string{"status": {"open,blocked", "in_progress"}},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},` + hidden + `,{"field":["body","status"],"kind":"compare","op":"in","value":["open","blocked","in_progress"]}],"limit":50}`},
		// A --type names one type, so the default exclusions are not sent.
		// --all with no --limit lifts the page size; kebab states no largest
		// page, so it has no ceiling and bd sends a limit past any it prints.
		{"a type narrows the type condition", kebab, "list", nil, "", map[string][]string{"type": one("bug"), "priority-max": one("P1"), "all": one("true")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue/bug"}},{"field":["body","priority"],"kind":"compare","op":"le","value":1}],"limit":100000}`},
		{"times compare the envelope or the body", kebab, "list", nil, "", map[string][]string{"created-after": one("2026-12-01"), "no-assignee": one("true")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},` + hidden + `,{"field":["createdAt"],"kind":"compare","op":"gt","value":"2026-12-01T00:00:00Z"},{"field":["body","assignee"],"kind":"missing"},{"field":["body","closedAt"],"kind":"missing"}],"limit":50}`},
		// Native bd matches a metadata field as text: key=1 finds 1 and "1".
		{"a metadata field that reads as a number matches both spellings", kebab, "list", nil, "", map[string][]string{
			"metadata-field": {"team=platform", "n=1", "on=true", "gone=null"}, "all": one("true")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},` + hidden + `,{"field":["metadata","team"],"kind":"compare","op":"eq","value":"platform"},{"field":["metadata","n"],"kind":"compare","op":"in","value":["1",1]},{"field":["metadata","on"],"kind":"compare","op":"in","value":["true",true]},{"field":["metadata","gone"],"kind":"compare","op":"in","value":["null",null]}],"limit":100000}`},
		{"--where is any test on any property, beside the shorthand", kebab, "list", nil, "", map[string][]string{
			"where": {"estimate<=90", "missing /metadata/team", "/type!=issue/chore"}, "priority-max": one("1"), "type": one("task")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue/task"}},{"field":["body","priority"],"kind":"compare","op":"le","value":1},{"field":["body","estimate"],"kind":"compare","op":"le","value":90},{"field":["metadata","team"],"kind":"missing"},{"field":["type"],"kind":"compare","op":"ne","value":"issue/chore"},{"field":["body","closedAt"],"kind":"missing"}],"limit":50}`},
		{"a --where on status or closedAt shows closed issues too", kebab, "list", nil, "", map[string][]string{"where": {"status in closed,done"}, "type": one("task")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue/task"}},{"field":["body","status"],"kind":"compare","op":"in","value":["closed","done"]}],"limit":50}`},
		{"closed-after is a test on closedAt, so it shows closed issues", kebab, "list", nil, "", map[string][]string{"closed-after": one("2026-12-01"), "type": one("task")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue/task"}},{"field":["body","closedAt"],"kind":"compare","op":"gt","value":"2026-12-01T00:00:00Z"}],"limit":50}`},
		{"exclude-type adds to the hidden types, and include-gates lifts one", kebab, "list", nil, "", map[string][]string{"exclude-type": {"bug,epic"}, "include-gates": one("true")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},{"field":["type"],"kind":"compare","op":"ne","value":"issue/bug"},{"field":["type"],"kind":"compare","op":"ne","value":"issue/epic"},` + hiddenInfra + `,{"field":["body","closedAt"],"kind":"missing"}],"limit":50}`},
		{"include-all-types hides nothing", kebab, "list", nil, "", map[string][]string{"include-all-types": one("true"), "include-templates": one("true"), "include-ephemeral": one("true")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},{"field":["body","closedAt"],"kind":"missing"}],"limit":50}`},
		{"pinned, a molecule type, a spec prefix and overdue are compares", kebab, "list", nil, "", map[string][]string{
			"all": one("true"), "mol-type": one("swarm"), "overdue": one("true"), "pinned": one("true"), "spec": one("docs/")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},` + hidden + `,{"field":["body","molType"],"kind":"compare","op":"eq","value":"swarm"},{"field":["body","dueAt"],"kind":"compare","op":"lt","value":"2026-12-09T10:00:00Z"},{"field":["body","pinned"],"kind":"compare","op":"eq","value":true},{"field":["body","specId"],"kind":"compare","op":"ge","value":"docs/"},{"field":["body","specId"],"kind":"compare","op":"lt","value":"docs0"},{"field":["body","closedAt"],"kind":"missing"}],"limit":100000}`},
		{"where the service sorts, the order is native bd's, and --all asks for its largest page", capped, "list", nil, "", map[string][]string{"all": one("true")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},` + hidden + `],"limit":200,"sort":[{"field":["body","priority"]},{"field":["id","id"]}]}`},
		{"--sort created is newest first, and --reverse turns it round", capped, "list", nil, "", map[string][]string{"sort": one("created"), "reverse": one("true"), "status": one("open")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue"}},` + hidden + `,{"field":["body","status"],"kind":"compare","op":"eq","value":"open"}],"limit":50,"sort":[{"field":["createdAt"]},{"field":["id","id"]}]}`},
		{"--sort id needs no tie-break", capped, "list", nil, "", map[string][]string{"sort": one("id"), "reverse": one("true"), "type": one("bug")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue/bug"}},{"field":["body","closedAt"],"kind":"missing"}],"limit":50,"sort":[{"field":["id","id"],"direction":"desc"}]}`},
		{"--brief is the selector's omit where list takes a selector", capped, "list", nil, "", map[string][]string{"brief": one("true"), "skip-labels": one("true"), "type": one("bug")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue/bug"}},{"field":["body","closedAt"],"kind":"missing"}],"limit":50,"sort":[{"field":["body","priority"]},{"field":["id","id"]}],"omit":["/body/description","/body/design","/body/acceptanceCriteria","/body/notes","/body/payload","/body/waiters","/body/labels"]}`},
		{"elsewhere bd leaves the members out of the answer itself", kebab, "list", nil, "", map[string][]string{"skip-labels": one("true"), "type": one("bug")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue/bug"}},{"field":["body","closedAt"],"kind":"missing"}],"limit":50,"omit":["/body/labels"],"omitHere":true}`},
		{"--deps and --include-comments expand on the one list", capped, "list", nil, "", map[string][]string{"deps": one("all"), "include-comments": one("true"), "type": one("bug"), "sort": one("priority")},
			`{"primitive":"list","where":[{"kind":"is-type","match":"is-a","type":{"type":"issue/bug"}},{"field":["body","closedAt"],"kind":"missing"}],"limit":50,"expand":["dependencies","comments"],"sort":[{"field":["body","priority"]},{"field":["id","id"]}]}`},

		{"create fills bd's defaults", kebab, "create", nil, "A title", nil,
			`{"primitive":"create","type":"issue/task","body":{"priority":2,"status":"open","title":"A title"}}`},
		{"create maps flags to Issue properties", kebab, "create", nil, "", map[string][]string{
			"title": one("T"), "type": one("bug"), "priority": one("p0"), "acceptance": one("done when"), "estimate": one("90"),
			"id": one("bd-7"), "due": one("2026-12-25"), "metadata": one(`{"k":1}`)},
			`{"primitive":"create","type":"issue/bug","requestedId":"bd-7","body":{"acceptanceCriteria":"done when","dueAt":"2026-12-25T00:00:00Z","estimatedMinutes":90,"priority":0,"status":"open","title":"T"},"metadata":{"k":1}}`},
		{"an issue created closed is created whole", kebab, "create", nil, "Done", map[string][]string{"status": one("closed")},
			`{"primitive":"create","type":"issue/task","body":{"closedAt":"2026-12-09T10:00:00Z","priority":2,"status":"closed","title":"Done"}}`},

		{"update is one patch, its guards beside it", kebab, "update", []string{"bd-1"}, "", map[string][]string{
			"title": one("New"), "priority": one("1"), "if-status": one("open"), "if-revision": one("r9"), "set-metadata": {"a/b=1"}},
			`{"primitive":"patch","id":"bd-1","patch":[{"op":"add","path":"/body/priority","value":1},{"op":"add","path":"/metadata/a~1b","value":"1"},{"op":"add","path":"/body/title","value":"New"}],"precondition":[{"field":["body","status"],"kind":"compare","op":"eq","value":"open"}],"ifRevision":"r9"}`},
		{"a guard is a test step where no precondition is taken", unguarded, "update", []string{"bd-1"}, "", map[string][]string{"title": one("New"), "if-status": one("open"), "if-assignee": one("me")},
			`{"primitive":"patch","id":"bd-1","patch":[{"op":"test","path":"/body/assignee","value":"me"},{"op":"test","path":"/body/status","value":"open"},{"op":"add","path":"/body/title","value":"New"}]}`},
		{"a type change patches /type", kebab, "update", []string{"bd-1"}, "", map[string][]string{"type": one("feature")},
			`{"primitive":"patch","id":"bd-1","patch":[{"op":"add","path":"/type","value":"issue/feature"}]}`},
		{"closing writes the close fields, guarded", kebab, "update", []string{"bd-1"}, "", map[string][]string{"status": one("closed")},
			`{"primitive":"patch","id":"bd-1","patch":[{"op":"add","path":"/body/status","value":"closed"},{"op":"add","path":"/body/closedAt","value":"2026-12-09T10:00:00Z"}],"precondition":[{"field":["body","closedAt"],"kind":"missing"}]}`},
		{"any other status is guarded against a closed issue", kebab, "update", []string{"bd-1"}, "", map[string][]string{"status": one("blocked")},
			`{"primitive":"patch","id":"bd-1","patch":[{"op":"add","path":"/body/status","value":"blocked"}],"precondition":[{"field":["body","closedAt"],"kind":"missing"}]}`},
		{"if-assignee empty is a precondition", kebab, "update", []string{"bd-1"}, "", map[string][]string{"assignee": one("me"), "if-assignee": one("")},
			`{"primitive":"patch","id":"bd-1","patch":[{"op":"add","path":"/body/assignee","value":"me"}],"precondition":[{"field":["body","assignee"],"kind":"missing"}]}`},

		{"delete without force is a dry run", kebab, "delete", []string{"bd-1"}, "", nil,
			`{"primitive":"delete","id":"bd-1","dryRun":true}`},
		{"delete --force is a plain delete where nothing is tracked", kebab, "delete", []string{"bd-1"}, "", map[string][]string{"force": one("true"), "if-revision": one("r2")},
			`{"primitive":"delete","id":"bd-1","ifRevision":"r2"}`},
		{"delete --force reaps the blocking edges where the service can", cascading, "delete", []string{"bd-1"}, "", map[string][]string{"force": one("true")},
			`{"primitive":"delete","id":"bd-1","cascade":true}`},
	} {
		got, err := lowered(t, tc.pr(t), tc.command, tc.ids, tc.title, tc.flags)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
}

func TestLowerRefusals(t *testing.T) {
	one := func(v string) []string { return []string{v} }
	// A service with no guards and no is-type.
	bare := NewProfile("bare", caps(t, `{"enumerate":{"conditions":["compare"]},"patch":{},"delete":{}}`), false, nil)
	for _, tc := range []struct {
		name    string
		pr      Profile
		command string
		ids     []string
		flags   map[string][]string
		needs   bool
		want    string
	}{
		{"listing issues needs a type condition", bare, "list", nil, nil, true, "list.conditions.is-type"},
		{"a set of ids needs the in comparison, which is compare", NewProfile("no compare", caps(t, `{"enumerate":{"conditions":["is-type","missing"]}}`), false, nil), "list", nil, map[string][]string{"id": {"a", "b"}}, true, "list.conditions.compare"},
		{"a resumed list takes no filter again", bare, "list", nil, map[string][]string{"cursor": one("c1"), "priority-max": one("1")}, false, "--priority-max cannot be given with it"},
		{"nor an order", bare, "list", nil, map[string][]string{"cursor": one("c1"), "sort": one("title")}, false, "--sort cannot be given with it"},
		{"history has no audit events over BDP", bare, "history", []string{"a"}, map[string][]string{"events": one("true")}, false, "--events"},
		{"a condition the service lacks", kebab(t), "list", nil, map[string][]string{"title-contains": one("x")}, true, "list.conditions.matches"},
		{"a status change needs the guard", bare, "update", []string{"a"}, map[string][]string{"status": one("open")}, true, "patch.precondition"},
		{"a preview needs the dry run", bare, "delete", []string{"a"}, nil, true, "delete.dryRun"},
		{"two ids are not one request", kebab(t), "show", []string{"a", "b"}, nil, false, "takes one id"},
		{"a flag bd has not built", capped(t), "list", nil, map[string][]string{"format": one("dot")}, false, "cannot send --format over BDP yet"},
		{"an order where the service does not sort", kebab(t), "list", nil, map[string][]string{"reverse": one("true")}, true, "list.sort"},
		{"an expansion where list takes no selector", kebab(t), "list", nil, map[string][]string{"deps": one("")}, true, "list.selector"},
		{"a --where the service lacks the condition for", kebab(t), "list", nil, map[string][]string{"where": one("title matches x")}, true, "list.conditions.matches"},
		{"a --where that is no test", kebab(t), "list", nil, map[string][]string{"where": one("priority")}, false, "FIELD OP VALUE"},
		{"a molecule type that is none", kebab(t), "list", nil, map[string][]string{"mol-type": one("herd")}, false, "want swarm, patrol or work"},
		{"a sort field that is none", capped(t), "list", nil, map[string][]string{"sort": one("mood")}, false, "--sort \"mood\""},
		{"a type to exclude that is no type", kebab(t), "list", nil, map[string][]string{"exclude-type": one("a/b")}, false, "want one issue type"},
		{"a bad priority", kebab(t), "update", []string{"a"}, map[string][]string{"priority": one("9")}, false, "priority from 0 to 4"},
		{"an update with nothing to change", kebab(t), "update", []string{"a"}, map[string][]string{"if-status": one("open")}, false, "something to change"},
		{"a create with no title", kebab(t), "create", nil, nil, false, "needs a title"},
	} {
		_, err := lowered(t, tc.pr, tc.command, tc.ids, "", tc.flags)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want one naming %q", tc.name, err, tc.want)
			continue
		}
		var needs *NeedsError
		if errors.As(err, &needs) != tc.needs {
			t.Errorf("%s: a missing-capability error is %v, want %v (%v)", tc.name, !tc.needs, tc.needs, err)
		}
	}

	// Where the issue package is hosted, bd adds no close fields and no
	// guard of its own: the package manages status.
	got, err := lowered(t, stage2(t), "update", []string{"a"}, "", map[string][]string{"title": one("x")})
	if err != nil || strings.Contains(got, "precondition") {
		t.Errorf("update on a hosting service: %s, %v", got, err)
	}
}

func TestPrefixEnd(t *testing.T) {
	for prefix, want := range map[string]string{
		"docs/":                "docs0",
		"a":                    "b",
		"a\U0010FFFF":          "b",
		"\U0010FFFF":           "",
		"a\uD7FF":              "a\uE000",
		"spec-\u00e9":          "spec-\u00ea",
		"\U0010FFFF\U0010FFFF": "",
	} {
		if got := prefixEnd(prefix); got != want {
			t.Errorf("prefixEnd(%q) = %q, want %q", prefix, got, want)
		}
		// Every string that starts with the prefix sorts below its end.
		if want != "" && !(prefix+"\U0010FFFF" < want) {
			t.Errorf("prefixEnd(%q) = %q does not bound the prefix", prefix, want)
		}
	}
}

// TestLowerBareCursorOnEnumerate: since gastownhall/bdp#819 a list
// continues by a pull of the channel its first page named, so a bare
// cursor (a service's own, from before then) is refused on a service that
// enumerates, and still sent as after to one that lists.
func TestLowerBareCursorOnEnumerate(t *testing.T) {
	one := func(v string) []string { return []string{v} }
	_, err := lowered(t, kebab(t), "list", nil, "", map[string][]string{"cursor": one("c1")})
	if err == nil || !strings.Contains(err.Error(), "not a cursor bd printed") {
		t.Errorf("bd list --cursor c1 on a service that enumerates: got %v, want a refusal", err)
	}
	old := NewProfile("old", caps(t, `{"list":{"conditions":["compare","missing","is-type"]},"revisions":{}}`), false, nil)
	got, err := lowered(t, old, "list", nil, "", map[string][]string{"cursor": one("c1")})
	if err != nil || got != `{"primitive":"list","limit":50,"after":"c1","oldList":true}` {
		t.Errorf("bd list --cursor c1 on a service that lists: got %s, %v", got, err)
	}
	got, err = lowered(t, old, "list", nil, "", map[string][]string{"type": one("bug")})
	if err != nil || !strings.Contains(got, `"oldList":true`) {
		t.Errorf("bd list on a service that lists is sent as list: got %s, %v", got, err)
	}
}
