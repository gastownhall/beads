package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// pullWorkspace connects a fresh workspace over BDP to a service whose
// sys/changes channel carries two events and whose other channels are absent.
func pullWorkspace(t *testing.T) *[]string {
	t.Helper()
	isolateBeadsDirForTest(t)
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		if r.URL.Path == "/sys/changes/-/pull" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "id: 7\ndata: {\"cursor\": \"7\",\ndata: \"v0\": {\"seq\": 7}}\n\nid: 8\ndata: {\"cursor\":\"8\"}\n\n")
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
	if err := httpclient.SaveTarget(beadsDir, httpclient.Target{BaseURL: base, Protocol: string(wire.ProtocolBDP), V0NotOffered: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"http"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_DIR", beadsDir)
	return &seen
}

// TestPullPrintsOneEventPerLine: bd pull reads sys/changes/-/pull with the
// cursor as `after` and prints each event compacted onto one line, v0 member
// and all; an absent channel (404 resource-not-found) exits 4, by bdp-cli.md
// §10.
func TestPullPrintsOneEventPerLine(t *testing.T) {
	seen := pullWorkspace(t)
	c, err := dialCaller()
	if err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() error { return runPull(context.Background(), c, wire.BDPChangesPath, "6") })
	if want := "{\"cursor\":\"7\",\"v0\":{\"seq\":7}}\n{\"cursor\":\"8\"}\n"; out != want {
		t.Errorf("output %q, want %q", out, want)
	}
	if len(*seen) == 0 || (*seen)[len(*seen)-1] != "GET /sys/changes/-/pull?after=6" {
		t.Errorf("requests %v", *seen)
	}

	var runErr error
	_ = captureStdout(t, func() error { runErr = runPull(context.Background(), c, "no/such", ""); return nil })
	if code, ok := exitCodeFromError(runErr); !ok || code != bdpExitClientError {
		t.Errorf("absent channel: err %v, want exit %d", runErr, bdpExitClientError)
	}
}
