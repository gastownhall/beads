package bdproute

import (
	"strings"
	"testing"
)

// facadeService is a service whose standard library and issue package
// both reflect update and create, as gastownhall/bdp#739 expects them to,
// plus the facade's show and delete under stdlib's names (bdp-cli §6.2).
func facadeService(t *testing.T, stdlib, issue []string) Profile {
	t.Helper()
	members := []Member{{AuthorityStdlib, "reflect"}}
	for _, n := range stdlib {
		members = append(members, Member{AuthorityStdlib, n})
	}
	for _, n := range issue {
		members = append(members, Member{AuthorityIssue, n})
	}
	return NewProfile("facade", caps(t, `{"call":{},"get":{"selector":true},"enumerate":{"selector":true,"sort":true},
		"create":{},"patch":{"ifRevision":true},"put":{},"delete":{"ifRevision":true,"dryRun":true}}`), true, members)
}

// TestHasOperationQualifiesByPackage: an operation is found only in the
// package its qualified name names. A bare name names no package and is
// never found; the same member name in stdlib and issue are two operations.
func TestHasOperationQualifiesByPackage(t *testing.T) {
	pr := facadeService(t, []string{"show", "update", "kv/get"}, []string{"update", "claimIssue"})
	for _, tc := range []struct {
		op   string
		want bool
	}{
		{"stdlib/show", true},
		{"stdlib/update", true},
		{"issue/update", true},
		{"issue/claimIssue", true},
		{"stdlib/kv/get", true},
		{"issue/show", false},
		{"stdlib/claimIssue", false},
		{"stdlib/create", false},
		{"issue/create", false},
		{"show", false},
		{"update", false},
		{"stdlib/", false},
		{"asbuilt/getIssue", false},
	} {
		if got := pr.HasOperation(tc.op); got != tc.want {
			t.Errorf("HasOperation(%q) = %v, want %v", tc.op, got, tc.want)
		}
	}
}

// TestFacadeNames: the facade is stdlib/show, /delete, /update and
// /create, and each routed command's routine is its facade operation.
func TestFacadeNames(t *testing.T) {
	want := []string{"stdlib/show", "stdlib/delete", "stdlib/update", "stdlib/create"}
	if strings.Join(Facade, " ") != strings.Join(want, " ") {
		t.Errorf("Facade = %v, want %v", Facade, want)
	}
	for cmd, op := range map[string]string{"show": "stdlib/show", "delete": "stdlib/delete", "update": "stdlib/update", "create": "stdlib/create", "list": "stdlib/query"} {
		if got := Commands[cmd].Routine; got != op {
			t.Errorf("bd %s's routine is %q, want %q", cmd, got, op)
		}
	}
	for _, op := range Facade {
		for _, earlier := range earlierRoutineNames[op] {
			if pkg, name, ok := strings.Cut(earlier, "/"); !ok || name == "" || (pkg != PackageStdlib && pkg != PackageIssue) {
				t.Errorf("%s's earlier name %q is not qualified by a package", op, earlier)
			}
		}
	}
}

// TestFacadePrefersTheNewName: several ids go as the facade's new name
// where the service reflects it, fall back to the newest earlier name it
// reflects (stdlib/showMany and stdlib/deleteMany on today's services), and
// are refused, naming every name, where it reflects none.
func TestFacadePrefersTheNewName(t *testing.T) {
	show, _ := BuildPlan("show", nil, 2)
	del, _ := BuildPlan("delete", []string{"force"}, 2)
	for _, tc := range []struct {
		name   string
		stdlib []string
		plan   Plan
		want   string
	}{
		{"show, the new name only", []string{"show"}, show, "call stdlib/show"},
		{"show, new and old", []string{"show", "showMany", "getMany"}, show, "call stdlib/show"},
		{"show, today's service", []string{"showMany"}, show, "call stdlib/showMany"},
		{"show, the draft and today's", []string{"showResources", "showMany"}, show, "call stdlib/showResources"},
		{"show, the oldest", []string{"getMany"}, show, "call stdlib/getMany"},
		{"delete, the new name only", []string{"delete"}, del, "call stdlib/delete"},
		{"delete, new and old", []string{"delete", "deleteMany"}, del, "call stdlib/delete"},
		{"delete, today's service", []string{"deleteMany"}, del, "call stdlib/deleteMany"},
	} {
		r := Choose(tc.plan, facadeService(t, tc.stdlib, nil))
		if r.Carrier != tc.want || len(r.Refused) > 0 {
			t.Errorf("%s: carrier %q, refused %q; want %q", tc.name, r.Carrier, r.Refused, tc.want)
		}
	}

	r := Choose(show, facadeService(t, nil, nil))
	got := strings.Join(r.Refused, "\n")
	for _, n := range []string{"stdlib/show", "stdlib/showResources", "stdlib/showMany", "stdlib/getMany"} {
		if !strings.Contains(got, n) {
			t.Errorf("show of two on a service with none: refused %q, want it to name %s", r.Refused, n)
		}
	}
}

// TestFacadeIgnoresTheIssuePackagesSameName: a stdlib facade is never
// carried by the issue package's operation of the same bare name. A service
// whose issue package alone reflects show, delete or update has no facade
// for several ids.
func TestFacadeIgnoresTheIssuePackagesSameName(t *testing.T) {
	pr := facadeService(t, nil, []string{"show", "delete", "update", "create"})
	for _, tc := range []struct {
		command string
		flags   []string
	}{
		{"show", nil},
		{"delete", []string{"force"}},
		{"update", []string{"add-label"}},
		{"create", []string{"title", "labels"}},
	} {
		ids := 2
		if tc.command == "update" {
			ids = 1
		}
		if tc.command == "create" {
			ids = 0
		}
		plan, err := BuildPlan(tc.command, tc.flags, ids)
		if err != nil {
			t.Fatal(err)
		}
		r := Choose(plan, pr)
		if r.Carrier != "" || !strings.Contains(strings.Join(r.Refused, "\n"), "stdlib/"+tc.command) {
			t.Errorf("bd %s on a service with only issue/%s: carrier %q, refused %q; want a refusal naming stdlib/%s",
				tc.command, tc.command, r.Carrier, r.Refused, tc.command)
		}
	}
}

// TestManyArgument: show and delete take their ids as refs, as did the
// names before the stdlib draft; the draft's names took them as resources.
func TestManyArgument(t *testing.T) {
	for op, want := range map[string]string{
		ShowOperation:            "refs",
		DeleteOperation:          "refs",
		ShowManyOperation:        "refs",
		GetManyOperation:         "refs",
		DeleteManyOperation:      "refs",
		ShowResourcesOperation:   "resources",
		DeleteResourcesOperation: "resources",
	} {
		if got := ManyArgument(op); got != want {
			t.Errorf("ManyArgument(%q) = %q, want %q", op, got, want)
		}
	}
}
