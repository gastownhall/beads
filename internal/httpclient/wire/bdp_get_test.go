package wire

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestParsePathID: a path id is used exactly as given; the malformed shapes
// gastownhall/beads#8715 names are selector errors, never repaired.
func TestParsePathID(t *testing.T) {
	for _, ok := range []string{"issues/team-a/bd-42", "a/b", "issues/x-y/z.json", "issues/50%25-done", "issues/%2D/a"} {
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
	for _, bad := range []string{"/issues/a", "issues/a/", "issues//a", "issues/./a", "issues/../a", "issues/-/a", "issues/a?rev=1", "issues/a#x",
		"issues/50%-done", "a%zz/b", "issues/a%", "issues/a%2"} {
		if _, err := ParsePathID(bad); err == nil {
			t.Errorf("ParsePathID(%q) accepted a malformed path id", bad)
		}
	}
}

// TestBDPMalformedEscapeNeverReachesTheService: url.URL.JoinPath answers a
// path that does not unescape with the base itself, so a path id or an
// operation path holding a stray "%" used to be sent to the scope's root: a
// get printed the discovery document as the resource, and a put or delete
// was aimed at the scope (#8731 review). Every primitive refuses it before
// sending anything, and resolve refuses it for any caller.
func TestBDPMalformedEscapeNeverReachesTheService(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":"0.2.3"}`)
	})
	ctx := context.Background()
	const id = "issues/50%-done"
	sends := map[string]func() error{
		"get":    func() error { _, err := c.Get(ctx, id); return err },
		"getRef": func() error { _, err := c.GetRef(ctx, Ref{ID: id, Rev: "r1"}); return err },
		"put":    func() error { _, err := c.Put(ctx, id, []byte(`{"type":"note"}`), WriteGuards{}); return err },
		"patch":  func() error { _, err := c.Patch(ctx, id, []byte(`[]`), WriteGuards{}); return err },
		"delete": func() error { _, err := c.Delete(ctx, id, WriteGuards{}, DeleteOptions{}); return err },
		"revisions": func() error {
			_, err := c.Revisions(ctx, id, RevisionsParams{})
			return err
		},
		"pull": func() error {
			s, err := c.Pull(ctx, id, "")
			if s != nil {
				s.Close()
			}
			return err
		},
		"call": func() error { _, err := c.Call(ctx, "sys/packages/a%zz", nil); return err },
	}
	for name, send := range sends {
		if err := send(); err == nil || !strings.Contains(err.Error(), "percent-escape") {
			t.Errorf("%s: err = %v, want the malformed percent-escape refused", name, err)
		}
	}
	if n := rec.count(); n != 0 {
		t.Fatalf("the service got %d requests; a malformed escape must never be sent (first: %s %s)", n, rec.at(t, 0).method, rec.at(t, 0).path)
	}
	if u, err := c.resolve("issues/a%zz/-/revisions", nil); err == nil {
		t.Errorf("resolve(issues/a%%zz/-/revisions) = %s; want a refusal, not the base", u)
	}
	if u, err := c.resolve("issues/50%25-done", nil); err != nil || !strings.HasSuffix(u.String(), "/issues/50%25-done") {
		t.Errorf("resolve(issues/50%%25-done) = %v, %v; want the escaped path kept", u, err)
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
