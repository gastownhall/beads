package httpapi

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/issueops"
)

const bdpReflectPath = BDPMountPath + "/" + bdpReflectCall + "/-/call"

// reflectMembers posts a reflect call with args and returns the Reply's
// members, failing the test on anything but a success.
func (ts *testServer) reflectMembers(t *testing.T, args [][2]string) []bdpMember {
	t.Helper()
	status, raw := ts.send(t, http.MethodPost, bdpReflectPath, bdpCallBody(t, args), nil)
	var reply struct {
		Outcome struct {
			Kind  string          `json:"kind"`
			Value json.RawMessage `json:"value"`
		} `json:"outcome"`
		Cause  string `json:"cause"`
		CallID string `json:"callId"`
	}
	if status != http.StatusOK || json.Unmarshal(raw, &reply) != nil || reply.Outcome.Kind != "success" {
		t.Fatalf("reflect %v = %d %s", args, status, raw)
	}
	if reply.CallID == "" || reply.Cause != reply.CallID {
		t.Errorf("reflect %v: callId %q cause %q", args, reply.CallID, reply.Cause)
	}
	var members []bdpMember
	if err := json.Unmarshal(reply.Outcome.Value, &members); err != nil {
		t.Fatalf("reflect %v: value is not a member list: %v\n%s", args, err, reply.Outcome.Value)
	}
	return members
}

// TestBDPReflectListsWhatCallAnswers: an unfiltered reflect lists reflect
// itself, then exactly the operations `call` answers on sys/packages/asbuilt/,
// each in bdp-rs's shape for the same package.
func TestBDPReflectListsWhatCallAnswers(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth})
	table, err := bdpCallTable()
	if err != nil {
		t.Fatal(err)
	}
	members := ts.reflectMembers(t, nil)
	if len(members) != len(table)+1+len(bdpCatalog().Ops()) {
		t.Fatalf("unexpected total members %d", len(members))
	}
	members = members[:len(table)+1]
	self := members[0]
	if self.MemberName != "reflect" || self.PackageAuthority != (bdpAuthorityRef{Scope: "uri", ID: bdpStdlibAuthority}) ||
		self.Pure == nil || !*self.Pure || self.Safe == nil || !*self.Safe || len(self.Signature.Parameters) != 2 {
		t.Errorf("reflect's own member = %+v", self)
	}
	pos := map[string]int{}
	for i, m := range members[1:] {
		if table[m.MemberName] == nil {
			t.Errorf("%s is listed but not callable", m.MemberName)
		}
		if m.PackageAuthority != (bdpAuthorityRef{Scope: "uri", ID: bdpV0Authority}) || m.Signature.Async != "no" || m.Pure != nil {
			t.Errorf("%s: authority %+v async %q pure %v", m.MemberName, m.PackageAuthority, m.Signature.Async, m.Pure)
		}
		if got, want := m.Safe != nil, table[m.MemberName].method == http.MethodGet; got != want {
			t.Errorf("%s: safe stated %v, method %s", m.MemberName, got, table[m.MemberName].method)
		}
		pos[m.MemberName] = i
	}
	// The document's order: the issue collection before one issue.
	if !(pos[OpListIssues] < pos[OpCreateIssue] && pos[OpCreateIssue] < pos[OpGetIssue] && pos[OpGetIssue] < pos[OpUpdateIssue]) {
		t.Errorf("members are not in the document's order: %v", pos)
	}

	params := func(name string) map[string]bdpParamDecl {
		out := map[string]bdpParamDecl{}
		for _, p := range members[1+pos[name]].Signature.Parameters {
			out[p.Name] = p
		}
		return out
	}
	get := params(OpGetIssue)
	if id := get["id"]; id.Required == nil || !*id.Required || string(id.Type) != bdpAnySchema {
		t.Errorf("getIssue id = %+v", id)
	}
	if q, ok := get["include_comments"]; !ok || q.Required != nil {
		t.Errorf("getIssue include_comments = %+v, %v", q, ok)
	}
	create := params(OpCreateIssue)
	if string(create["title"].Type) != bdpAnySchema || string(create["labels"].Type) != bdpAnyArraySchema {
		t.Errorf("createIssue title %s labels %s", create["title"].Type, create["labels"].Type)
	}
	if first := members[1+pos[OpCreateIssue]].Signature.Parameters[0].Name; first != "actor" {
		t.Errorf("createIssue's first body member is %q, want the document's first, actor", first)
	}
}

// TestBDPReflectFilters: memberType and authority narrow the list.
func TestBDPReflectFilters(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth})
	all := len(ts.reflectMembers(t, nil))
	for _, tc := range []struct {
		name string
		args [][2]string
		want int
	}{
		{"types", [][2]string{{"memberType", `"type"`}}, 0},
		{"channels", [][2]string{{"memberType", `"channel"`}}, 0},
		{"operations", [][2]string{{"memberType", `"operation"`}}, all},
		{"stdlib by url", [][2]string{{"authority", `"` + bdpStdlibAuthority + `"`}}, 1},
		{"asbuilt by ref", [][2]string{{"authority", `{"scope":"uri","id":"` + bdpV0Authority + `"}`}}, all - 1 - len(bdpCatalog().Ops())},
		{"asbuilt at a rev it does not state", [][2]string{{"authority", `{"scope":"uri","id":"` + bdpV0Authority + `","rev":"c9d5848a9"}`}}, 0},
		{"another authority", [][2]string{{"authority", `"https://example.test/p"`}}, 0},
		{"both", [][2]string{{"authority", `"` + bdpStdlibAuthority + `"`}, {"memberType", `"operation"`}}, 1},
	} {
		if got := len(ts.reflectMembers(t, tc.args)); got != tc.want {
			t.Errorf("%s: %d members, want %d", tc.name, got, tc.want)
		}
	}
}

// TestBDPReflectRefusesWhatCannotRun: a bad argument is a bare Problem, and
// reflect never ran.
func TestBDPReflectRefusesWhatCannotRun(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth})
	for _, tc := range []struct {
		name, body, code string
	}{
		{"unknown argument", bdpCallBody(t, [][2]string{{"kind", `"operation"`}}), "invalid-parameter"},
		{"repeat", bdpCallBody(t, [][2]string{{"memberType", `"type"`}, {"memberType", `"type"`}}), "invalid-parameter"},
		{"memberType value", bdpCallBody(t, [][2]string{{"memberType", `"op"`}}), "invalid-parameter"},
		{"authority kind", bdpCallBody(t, [][2]string{{"authority", `7`}}), "invalid-parameter"},
		{"authority rev kind", bdpCallBody(t, [][2]string{{"authority", `{"id":"x","rev":7}`}}), "invalid-parameter"},
		{"async", `{"idempotencyKey":"k","arguments":[],"async":true}`, "invalid-parameter"},
		{"no arguments", `{"idempotencyKey":"k"}`, "malformed-request"},
		{"not JSON", `{`, "malformed-request"},
	} {
		status, raw := ts.send(t, http.MethodPost, bdpReflectPath, tc.body, nil)
		var p struct{ Code string }
		if status != http.StatusBadRequest || json.Unmarshal(raw, &p) != nil || p.Code != tc.code {
			t.Errorf("%s: %d %s, want 400 %s", tc.name, status, raw, tc.code)
		}
	}
}

func TestBDPReflectCLI(t *testing.T) {
	reader := &roleReader{page: issueops.IssuePage{Items: countedPage()[:1]}}
	ts := newTestServer(t, rolesConfig(Config{Reader: reader, Protocol: ServeProtocolBoth, ReflectedCommands: []ReflectedCommand{
		{Path: "bd list", Status: "projected", Implemented: true, Runnable: true, Flags: []ReflectedFlag{{Name: "limit", Type: "int", Short: "n"}}},
		{Path: "bd kv", Status: "group"},
		{Path: "bd kv list", Status: "unavailable", Runnable: true},
	}}))
	members := ts.reflectMembers(t, [][2]string{{"authority", `"` + ReflectedCLIAuthority + `"`}})
	if len(members) != 3 {
		t.Fatalf("members: %v", members)
	}
	for i, want := range []string{"projected", "group", "unavailable"} {
		m := members[i]
		if m.Metadata == nil || m.Metadata.Extern.CLI.Status != want || m.Metadata.Extern.CLI.Implemented != (i == 0) || m.PackageAuthority.ID != ReflectedCLIAuthority {
			t.Errorf("%s: %+v", want, m)
		}
	}
	if members[2].MemberName != "bd/kv/list" || len(members[0].Metadata.Extern.CLI.Flags) != 1 || members[0].Metadata.Extern.CLI.Flags[0].Name != "limit" {
		t.Fatal("lost hierarchy or flags")
	}
	list := members[0]
	if list.Metadata.Extern.CLI.Binding != "stdlib/list" || len(list.Signature.Parameters) < 2 || list.Signature.Parameters[1].Name != "limit" {
		t.Fatalf("wrong list binding: %+v", list)
	}
	if code, body := ts.bdpPkgCall(t, list.MemberName, "limit", "1"); code != 200 || body["outcome"].(map[string]any)["kind"] != "success" {
		t.Fatalf("list: %d %v", code, body)
	}
	if len(reader.list) != 1 || reader.list[0].Limit == nil || *reader.list[0].Limit != 1 {
		t.Fatalf("Go reader got %+v", reader.list)
	}
	if code, _ := ts.bdpPkgCall(t, list.MemberName, "limit", `"bad"`); code != 400 {
		t.Errorf("invalid limit: %d", code)
	}
	if code, _ := ts.bdpPkgCall(t, members[2].MemberName); code != 404 {
		t.Errorf("unavailable: %d", code)
	}
	for _, args := range [][][2]string{
		{{"authority", `"` + ReflectedCLIAuthority + `"`}, {"memberType", `"type"`}},
		{{"authority", `{"id":"urn:beads:cli:reflected","rev":"other"}`}},
	} {
		if got := ts.reflectMembers(t, args); len(got) != 0 {
			t.Fatalf("filter %v returned %v", args, got)
		}
	}
}

// Check the complete installed values, including typed nested fields, aliases
// and parameter metadata. Installation state must agree with actual dispatch.
func TestBDPReflectInstalledPackages(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBDP})
	status, raw := ts.send(t, http.MethodPost, bdpReflectPath, bdpCallBody(t, nil), nil)
	var reply struct {
		Outcome struct{ Value []json.RawMessage }
	}
	if status != http.StatusOK || json.Unmarshal(raw, &reply) != nil {
		t.Fatalf("invalid reflection HTTP %d", status)
	}
	seen := map[string]bool{}
	mounted := 0
	for _, item := range reply.Outcome.Value {
		var row struct {
			ID          struct{ ID string }
			Implemented *bool
		}
		if err := json.Unmarshal(item, &row); err != nil {
			t.Fatal(err)
		}
		if row.ID.ID == "" {
			continue
		}
		path := strings.TrimPrefix(row.ID.ID, bdpPackagePrefix)
		op := bdpCatalog().Op(path)
		if op == nil || seen[path] || row.ID.ID != bdpPackagePrefix+path {
			t.Fatalf("unexpected installed member %s", row.ID.ID)
		}
		seen[path] = true
		runnable := row.Implemented == nil || *row.Implemented
		if runnable != (bdpServedOps[path] != nil) {
			t.Errorf("binding mismatch for %s", path)
		}
		if runnable {
			mounted++
		}
		var got, want map[string]any
		if json.Unmarshal(item, &got) != nil || json.Unmarshal(op.Member, &want) != nil {
			t.Fatal(path)
		}
		for _, key := range []string{"id", "storageClass", "implemented"} {
			delete(got, key)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s changed during installation", path)
		}
	}
	if len(seen) != len(bdpCatalog().Ops()) || mounted != len(bdpServedOps) {
		t.Fatalf("installed %d, runnable %d", len(seen), mounted)
	}
	t.Logf("installed %d operations, %d runnable", len(seen), mounted)
}
