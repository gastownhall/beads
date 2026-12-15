package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

func TestPathIDSelectors(t *testing.T) {
	for _, tc := range []struct {
		args, ids []string
		path, bad bool
	}{
		{args: []string{"bd-1"}},
		{args: nil, ids: []string{"bd-1"}},
		{args: []string{"issues/a"}, path: true},
		{args: []string{"issues/a", "issues/b"}, path: true},
		{args: []string{"issues/a", "bd-1"}, path: true, bad: true},
		{args: []string{"issues/a"}, ids: []string{"x"}, path: true, bad: true},
		// --id stays literal: a "/" there is never a path id.
		{args: nil, ids: []string{"a/b"}},
	} {
		path, err := pathIDSelectors(tc.args, tc.ids)
		if path != tc.path || (err != nil) != tc.bad {
			t.Errorf("pathIDSelectors(%q, %q) = %v, %v; want %v, refused=%v", tc.args, tc.ids, path, err, tc.path, tc.bad)
		}
	}
}

// pathIDWorkspace connects a fresh workspace over BDP to a fake native BDP
// service holding one resource, issues/team-a/bd-42.
func pathIDWorkspace(t *testing.T, protocol string) {
	t.Helper()
	isolateBeadsDirForTest(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/issues/team-a/bd-42" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":{"id":"issues/team-a/bd-42"},"type":"beads/Issue","body":{"title":"path id issue"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"type":"tag:bdp.dev,2026:problem/resource-not-found","title":"Resource not found","status":404,"code":"resource-not-found"}`)
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := httpclient.SaveTarget(beadsDir, httpclient.Target{BaseURL: base, Protocol: protocol, V0NotOffered: protocol == string(wire.ProtocolBDP)}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"http"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_DIR", beadsDir)
}

// TestShowPathIDReadsTheBDPResource: bd show <path id> --json on a
// workspace connected over BDP reads the resource with get and prints the
// representations as an array; a missing one exits 3 with its Problem.
func TestShowPathIDReadsTheBDPResource(t *testing.T) {
	pathIDWorkspace(t, string(wire.ProtocolBDP))
	oldJSON := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = oldJSON })

	out := captureStdout(t, func() error { return runShowPathIDs([]string{"issues/team-a/bd-42"}) })
	var reps []map[string]any
	if err := json.Unmarshal([]byte(out), &reps); err != nil {
		t.Fatalf("output %q is not a JSON array: %v", out, err)
	}
	if len(reps) != 1 || reps[0]["id"].(map[string]any)["id"] != "issues/team-a/bd-42" || reps[0]["type"] != "beads/Issue" {
		t.Errorf("representations = %v", reps)
	}

	var runErr error
	out = captureStdout(t, func() error { runErr = runShowPathIDs([]string{"issues/team-a/nope"}); return nil })
	if code, ok := exitCodeFromError(runErr); !ok || code != showExitNotFound {
		t.Errorf("missing resource: err %v, want exit %d", runErr, showExitNotFound)
	}
	var problem struct {
		Problem struct{ Code string } `json:"problem"`
	}
	if err := json.Unmarshal([]byte(out), &problem); err != nil || problem.Problem.Code != "resource-not-found" {
		t.Errorf("missing resource output %q, want its Problem", out)
	}
}

// TestShowPathIDNeedsBDP: a workspace connected over v0 has no resource for a
// path id to name, so bd show refuses before sending anything.
func TestShowPathIDNeedsBDP(t *testing.T) {
	pathIDWorkspace(t, "v0")
	oldJSON := jsonOutput
	jsonOutput = false
	t.Cleanup(func() { jsonOutput = oldJSON })
	if err := runShowPathIDs([]string{"issues/team-a/bd-42"}); err == nil {
		t.Error("bd show <path id> ran over a v0 connection")
	}
}

func TestUnpinnedBDIDs(t *testing.T) {
	got, err := unpinnedBDIDs([]string{"bd-1", "bd-2@current", "bd-3@unpinned"})
	if err != nil || strings.Join(got, " ") != "bd-1 bd-2 bd-3" {
		t.Errorf("unpinnedBDIDs = %q, %v; want the IDs, unpinned", got, err)
	}
	for _, args := range [][]string{{"bd-1@r7"}, {"bd-1", "bd-2@r7"}, {"bd-1@"}, {"bd-1@a@b"}} {
		if got, err := unpinnedBDIDs(args); err == nil {
			t.Errorf("unpinnedBDIDs(%q) = %q; want a refusal", args, got)
		}
	}
}

func TestStaleBDPTargetDoesNotRoute(t *testing.T) {
	pathIDWorkspace(t, string(wire.ProtocolBDP))
	if _, ok := bdpNativeTarget(); !ok {
		t.Fatal("connected workspace did not select BDP")
	}
	dir := os.Getenv("BEADS_DIR")
	t.Chdir(filepath.Dir(dir))
	t.Setenv("BD_EXPERIMENTAL_ASDESIRED", "1")
	for _, metadata := range []string{`{"backend":"dolt"}`, `{}`, `{`, ""} {
		file := filepath.Join(dir, "metadata.json")
		if metadata == "" {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(file, []byte(metadata), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := bdpNativeHere(true); ok {
			t.Errorf("class gate selected stale target for %q", metadata)
		}
		if _, ok := packageTarget(); ok {
			t.Errorf("package selected stale target for %q", metadata)
		}
		if handled, err := runRouted(updateCmd, "update", []string{"pr-1"}); handled || err != nil {
			t.Errorf("routed stale update for %q: %v, %v", metadata, handled, err)
		}
	}
}
