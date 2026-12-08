package wire

import (
	"context"
	"io"
	"net/http"
	"testing"
)

// TestParsePathID: a path id is used exactly as given; the malformed shapes
// gastownhall/beads#8715 names are selector errors, never repaired.
func TestParsePathID(t *testing.T) {
	for _, ok := range []string{"issues/team-a/bd-42", "a/b", "issues/x-y/z.json"} {
		if !IsPathID(ok) {
			t.Errorf("IsPathID(%q) = false", ok)
		}
		if got, err := ParsePathID(ok); err != nil || got != ok {
			t.Errorf("ParsePathID(%q) = %q, %v", ok, got, err)
		}
	}
	if IsPathID("bd-42") {
		t.Error("IsPathID(bd-42) = true; a bd ID has no \"/\"")
	}
	for _, bad := range []string{"/issues/a", "issues/a/", "issues//a", "issues/./a", "issues/../a", "issues/-/a", "issues/a?rev=1", "issues/a#x"} {
		if _, err := ParsePathID(bad); err == nil {
			t.Errorf("ParsePathID(%q) accepted a malformed path id", bad)
		}
	}
}

// TestBDPGetReadsTheResource: Get is GET {base}/{id}; a 2xx answer is the
// representation, any other answer is its Problem.
func TestBDPGetReadsTheResource(t *testing.T) {
	const rep = `{"id":{"id":"issues/team-a/bd-42"},"type":"beads/Issue","body":{"title":"hello"}}`
	var gotMethod, gotPath string
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		if r.URL.Path == "/issues/team-a/bd-42" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, rep)
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"type":"tag:bdp.dev,2026:problem/resource-not-found","status":404}`)
	})
	res, err := c.Get(context.Background(), "issues/team-a/bd-42")
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodGet || gotPath != "/issues/team-a/bd-42" {
		t.Errorf("request = %s %s, want GET /issues/team-a/bd-42", gotMethod, gotPath)
	}
	if res.Status != 200 || string(res.Representation) != rep || res.Problem != nil {
		t.Errorf("result = %d %s %s, want 200 and the representation", res.Status, res.Representation, res.Problem)
	}

	res, err = c.Get(context.Background(), "issues/team-a/nope")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 404 || res.Representation != nil || len(res.Problem) == 0 {
		t.Errorf("result = %d %s %s, want 404 and its Problem", res.Status, res.Representation, res.Problem)
	}

	if _, err := c.Get(context.Background(), "issues//a"); err == nil {
		t.Error("Get sent a malformed path id")
	}
}

// TestBDPGetNeedsBDP: a v0 client has no `get`.
func TestBDPGetNeedsBDP(t *testing.T) {
	c, rec := newTestClient(t, Options{}, nil, func(http.ResponseWriter, *http.Request) {})
	if _, err := c.Get(context.Background(), "issues/a"); err == nil {
		t.Error("a v0 client answered get")
	}
	if n := rec.count(); n != 0 {
		t.Errorf("a v0 client sent %d requests for get", n)
	}
}
