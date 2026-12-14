package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

// bdpDo sends one request to ts and returns the status, the headers and the
// decoded JSON body.
func (ts *testServer) bdpDo(t *testing.T, method, path, token string) (int, http.Header, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, ts.base+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := ts.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	var body map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("%s %s: body is not a JSON object: %v\n%s", method, path, err, raw)
		}
	}
	return resp.StatusCode, resp.Header, body
}

// TestParseServeProtocol: bd serve's --protocol accepts exactly v0, bdp and
// both, and "" is v0.
func TestParseServeProtocol(t *testing.T) {
	for in, want := range map[string]ServeProtocol{
		"": ServeProtocolV0, "v0": ServeProtocolV0, "bdp": ServeProtocolBDP, "both": ServeProtocolBoth,
	} {
		got, err := ParseServeProtocol(in)
		if err != nil || got != want {
			t.Errorf("ParseServeProtocol(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"v1", "BDP", "v-bdp", " both"} {
		if _, err := ParseServeProtocol(in); err == nil {
			t.Errorf("ParseServeProtocol(%q) accepted an unknown protocol", in)
		}
	}
}

// TestBDPDiscovery: GET on the scope's base URL is Core's ServiceDescriptor,
// with absolute links (AbsoluteHttpUrl) mirrored in the Link header, and it
// links only what the scope offers.
func TestBDPDiscovery(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth})
	for _, path := range []string{BDPMountPath, BDPMountPath + "/"} {
		status, hdr, body := ts.bdpDo(t, http.MethodGet, path, "")
		if status != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, status)
		}
		base := ts.base + BDPMountPath
		if body["version"] != bdpVersion {
			t.Errorf("GET %s: version = %v, want %s", path, body["version"], bdpVersion)
		}
		if body["base"] != base {
			t.Errorf("GET %s: base = %v, want %s", path, body["base"], base)
		}
		links, _ := body["links"].(map[string]any)
		meta := base + "/sys/capabilities"
		if links["serviceMeta"] != meta {
			t.Errorf("GET %s: links.serviceMeta = %v, want %s", path, links["serviceMeta"], meta)
		}
		changes := base + "/sys/changes"
		if links["changes"] != changes {
			t.Errorf("GET %s: links.changes = %v, want %s", path, links["changes"], changes)
		}
		if _, ok := links["serviceDesc"]; ok {
			t.Errorf("GET %s: links.serviceDesc is present, but the scope does not offer it yet", path)
		}
		if got := hdr.Get("Link"); got != "<"+meta+`>; rel="service-meta", <`+changes+`>; rel="tag:bdp.dev,2026:rel/changes"` {
			t.Errorf("GET %s: Link = %q", path, got)
		}
	}
}

// TestBDPDiscoveryRevisionIsThePins: the revision discovery advertises is the
// spec-revision of the vendored checkpoint (engdocs/design/bdp.md), and the
// version and the commit are the checkpoint's.
func TestBDPDiscoveryRevisionIsThePins(t *testing.T) {
	raw, err := os.ReadFile("../../third_party/bdp/bdp.pin")
	if err != nil {
		t.Fatalf("read the pin: %v", err)
	}
	var revision, tag, commit string
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "commit "); ok {
			commit = v
		}
		if v, ok := strings.CutPrefix(line, "spec-revision "); ok {
			revision = v
		}
		if v, ok := strings.CutPrefix(line, "tag "); ok {
			tag = v
		}
	}
	if commit != bdpSpecCommit {
		t.Errorf("bdpSpecCommit = %s, but the pin's commit is %s: a pin bump must update it", bdpSpecCommit, commit)
	}
	if revision != bdpSpecRevision {
		t.Errorf("bdpSpecRevision = %s, but the pin's spec-revision is %s: a pin bump must update it", bdpSpecRevision, revision)
	}
	if !strings.HasPrefix(tag, "bdp-core-"+bdpVersion) {
		t.Errorf("bdpVersion = %s, but the pin is %s: a pin bump must update it", bdpVersion, tag)
	}
	ts := newTestServer(t, Config{Protocol: ServeProtocolBDP})
	if _, _, body := ts.bdpDo(t, http.MethodGet, BDPMountPath+"/", ""); body["revision"] != revision {
		t.Errorf("discovery revision = %v, want the pin's %s", body["revision"], revision)
	}
}

// TestBDPCapabilities: /sys/capabilities is a rep of Core's Capabilities
// that advertises exactly what the scope serves: show, enumerate, pull,
// create, put, patch, delete, export, call, and import when the server has
// the import role; never revisions, push or cancel. Every write offers the
// state guard and none the revision guard, as an unversioned, reusable scope
// must (core.lumen#IdModel: a reusable scope offering delete advertises
// delete.precondition).
func TestBDPCapabilities(t *testing.T) {
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth})
	status, _, body := ts.bdpDo(t, http.MethodGet, BDPMountPath+"/sys/capabilities", "")
	if status != http.StatusOK {
		t.Fatalf("GET /sys/capabilities = %d, want 200", status)
	}
	id, _ := body["id"].(map[string]any)
	if id["id"] != "sys/capabilities" || body["type"] != "core/capabilities" {
		t.Errorf("envelope id = %v, type = %v", body["id"], body["type"])
	}
	b, _ := body["body"].(map[string]any)
	core, _ := b["core"].(map[string]any)
	want := map[string]string{
		"show":      `{"selector":false}`,
		"enumerate": `{"compactFilter":false,"conditions":["compare","matches","has","missing","contains","contains-any","excludes","is-type","not"],"matchModes":["substring","glob","regex"],"maxLimit":1000,"selector":false,"sort":false}`,
		"pull":      `{"filter":false,"jsonl":false,"selector":false,"sse":true}`,
		"create":    `{"clientProposedId":true,"idempotencyKey":false,"serverAllocatesId":true}`,
		"put":       `{"ifAbsent":true,"ifRevision":false,"precondition":true,"revive":false}`,
		"patch":     `{"ifRevision":false,"precondition":true}`,
		"delete":    `{"dryRun":true,"ifRevision":false,"precondition":true}`,
		"export":    `{"revisions":false,"selector":false}`,
		"import":    `{"historyRestore":false}`,
		"call":      `{"async":false}`,
	}
	for name, caps := range want {
		got, _ := json.Marshal(core[name])
		if string(got) != caps {
			t.Errorf("core.%s = %s, want %s", name, got, caps)
		}
	}
	for name := range core {
		if _, ok := want[name]; !ok {
			t.Errorf("core.%s is advertised, but this scope does not offer it", name)
		}
	}
	scope, _ := b["scope"].(map[string]any)
	if scope["revisionModel"] != "unversioned" || scope["idModel"] != "reusable" {
		t.Errorf("scope traits = %v", scope)
	}
	if sc, _ := json.Marshal(scope["storageClasses"]); string(sc) != `["durable","ephemeral"]` {
		t.Errorf("scope.storageClasses = %s, want [durable ephemeral]", sc)
	}

	// A store-shaped source without the import role offers no import.
	ts = newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP}))
	_, _, body = ts.bdpDo(t, http.MethodGet, BDPMountPath+"/sys/capabilities", "")
	b, _ = body["body"].(map[string]any)
	if core, _ := b["core"].(map[string]any); core["import"] != nil {
		t.Errorf("core.import = %v without an Importer", core["import"])
	}
	if status, _, body := ts.bdpDo(t, http.MethodPost, BDPMountPath+"/-/import", ""); status != http.StatusMethodNotAllowed || body["code"] != "capability-not-supported" {
		t.Errorf("POST /-/import without an Importer = %d %v", status, body["code"])
	}
}

// TestBDPRefusesInCoresVocabulary: under the scope, an absent resource and an
// un-offered primitive are Core Problems, not v0 problems.
func TestBDPRefusesInCoresVocabulary(t *testing.T) {
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBoth}))
	for _, tc := range []struct {
		method, path string
		status       int
		code         string
	}{
		{http.MethodGet, "/bd-1", http.StatusNotFound, "resource-not-found"},
		{http.MethodGet, "/bdp/openapi", http.StatusNotFound, "resource-not-found"},
		{http.MethodPost, "/sys/packages/asbuilt/noSuchOp/-/call", http.StatusNotFound, "resource-not-found"},
		{http.MethodGet, "/sys/packages/asbuilt/getIssue/-/call", http.StatusNotFound, "resource-not-found"},
		// The call address before gastownhall/bdp#727 is no longer an alias.
		{http.MethodPost, "/v0/getIssue/-/call", http.StatusNotFound, "resource-not-found"},
		// Core's listing before gastownhall/bdp#819 is not offered; its
		// successor's selection is not taken in a body.
		{http.MethodGet, "/-/list", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodPost, "/-/enumerate", http.StatusRequestEntityTooLarge, "request-too-large"},
		// Neither is import, on a source without the import role.
		{http.MethodPost, "/-/import", http.StatusMethodNotAllowed, "capability-not-supported"},
		// The writes: a system resource is read-only; another path is no
		// resource of this scope's, whose resources are issues.
		{http.MethodPut, "/notes/a", http.StatusBadRequest, "invalid-parameter"},
		{http.MethodPatch, "/notes/a", http.StatusNotFound, "resource-not-found"},
		{http.MethodDelete, "/notes/a", http.StatusNotFound, "resource-not-found"},
		{http.MethodDelete, "/sys/changes", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodDelete, "/sys/capabilities", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodPut, "/sys/capabilities", http.StatusMethodNotAllowed, "capability-not-supported"},
		// And revisions, on any id: this scope keeps none.
		{http.MethodGet, "/bd-1/-/revisions", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodGet, "/notes/a/-/revisions", http.StatusMethodNotAllowed, "capability-not-supported"},
		{http.MethodGet, "/sys/capabilities/-/revisions", http.StatusMethodNotAllowed, "capability-not-supported"},
		// An action that is not one, and a fence forged with %2D, are not.
		{http.MethodGet, "/notes/a/-/nope", http.StatusNotFound, "resource-not-found"},
		{http.MethodGet, "/notes/a/%2D/revisions", http.StatusNotFound, "resource-not-found"},
	} {
		status, hdr, body := ts.bdpDo(t, tc.method, BDPMountPath+tc.path, "")
		if status != tc.status || body["code"] != tc.code {
			t.Errorf("%s %s = %d %v, want %d %s", tc.method, tc.path, status, body["code"], tc.status, tc.code)
			continue
		}
		if got := hdr.Get("Content-Type"); got != "application/problem+json" {
			t.Errorf("%s %s: Content-Type = %q", tc.method, tc.path, got)
		}
		if body["type"] != bdpProblemTypePrefix+tc.code || body["retry"] != "never" || body["status"] != float64(tc.status) {
			t.Errorf("%s %s: problem = %v", tc.method, tc.path, body)
		}
	}
}

// TestBDPAsksForTheCredential: with auth configured, every BDP mount, discovery
// included, refuses a request without a valid bearer token as Core's
// unauthenticated, and answers one with it.
func TestBDPAsksForTheCredential(t *testing.T) {
	auth, _, _ := newAuthForTest(t, "good-token\n")
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Auth: auth})
	for _, path := range []string{"/", "/sys/capabilities", "/no-such"} {
		for _, token := range []string{"", "wrong-token"} {
			status, _, body := ts.bdpDo(t, http.MethodGet, BDPMountPath+path, token)
			if status != http.StatusUnauthorized || body["code"] != "unauthenticated" {
				t.Errorf("GET %s with token %q = %d %v, want 401 unauthenticated", path, token, status, body["code"])
			}
		}
	}
	if status, _, _ := ts.bdpDo(t, http.MethodGet, BDPMountPath+"/", "good-token"); status != http.StatusOK {
		t.Errorf("GET / with the token = %d, want 200", status)
	}
}

// TestServeProtocolChoosesTheSurfaces: v0 (the default) mounts no BDP route;
// bdp mounts no v0 operation but liveness; both mounts each beside the other. A surface
// that is off answers v0's unrouted 404, the default server's answer.
func TestServeProtocolChoosesTheSurfaces(t *testing.T) {
	const v0Op = "/v0/beads/context"
	for _, tc := range []struct {
		protocol    ServeProtocol
		v0, bdp     bool
		description string
	}{
		{"", true, false, "a zero Config"},
		{ServeProtocolV0, true, false, "v0"},
		{ServeProtocolBDP, false, true, "bdp"},
		{ServeProtocolBoth, true, true, "both"},
	} {
		ts := newTestServer(t, Config{Protocol: tc.protocol})
		status, _, body := ts.bdpDo(t, http.MethodGet, v0Op, "")
		if served := status == http.StatusOK; served != tc.v0 {
			t.Errorf("%s: GET %s = %d %v; v0 served = %v, want %v", tc.description, v0Op, status, body["code"], served, tc.v0)
		}
		status, _, body = ts.bdpDo(t, http.MethodGet, BDPMountPath+"/", "")
		if served := status == http.StatusOK; served != tc.bdp {
			t.Errorf("%s: GET %s/ = %d %v; BDP served = %v, want %v", tc.description, BDPMountPath, status, body["code"], served, tc.bdp)
		}
		if !tc.bdp && body["code"] != string(CodeNotFound) {
			t.Errorf("%s: GET %s/ answered %v, not v0's unrouted not_found", tc.description, BDPMountPath, body["code"])
		}
		if status, _, _ := ts.bdpDo(t, http.MethodGet, "/healthz", ""); status != http.StatusOK {
			t.Errorf("%s: GET /healthz = %d; liveness answers whatever the protocol", tc.description, status)
		}
	}
}

func TestBDPRootDiscovery(t *testing.T) {
	for _, protocol := range []ServeProtocol{ServeProtocolBDP, ServeProtocolBoth} {
		ts := newTestServer(t, Config{Protocol: protocol})
		for _, prefix := range []string{"", BDPMountPath} {
			status, _, doc := ts.bdpDo(t, http.MethodGet, prefix+"/", "")
			if status != 200 || doc["base"] != ts.base+prefix {
				t.Fatalf("discovery %s %s: %d %v", protocol, prefix, status, doc)
			}
			links := doc["links"].(map[string]any)
			if links["serviceMeta"] != ts.base+prefix+"/sys/capabilities" {
				t.Fatalf("links: %v", links)
			}
			if code, _, _ := ts.bdpDo(t, http.MethodGet, prefix+"/sys/capabilities", ""); code != 200 {
				t.Fatalf("capabilities %d", code)
			}
			if code, _ := ts.send(t, http.MethodPost, prefix+"/sys/packages/stdlib/reflect/-/call", bdpCallBody(t, nil), nil); code != 200 {
				t.Fatalf("reflect %d", code)
			}
		}
	}
}
