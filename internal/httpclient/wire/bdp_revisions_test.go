package wire

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestBDPRevisionsSendsTheParameters: revisions is GET {base}/{id}/-/revisions,
// the id's slashes kept and the action right of the fence, carrying each
// parameter it is given under core.lumen#revisions' own name and none it is
// not; the page comes back as the service wrote it.
func TestBDPRevisionsSendsTheParameters(t *testing.T) {
	const page = `{"items":[{"id":{"id":"notes/hi","rev":"r2"},"type":"note","body":{"title":"Hi"}}],"cursor":"c2","head":false}`
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, page)
	})
	res, err := c.Revisions(context.Background(), "notes/hi", RevisionsParams{Select: []byte(`{"include":["/body/title"]}`), Limit: 2, After: "c1"})
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if res.Status != 200 || string(res.Page) != page || res.Problem != nil {
		t.Errorf("got status %d page %s problem %s", res.Status, res.Page, res.Problem)
	}
	got := rec.at(t, 0)
	if got.method != http.MethodGet || got.rawPath != "/notes/hi/-/revisions" {
		t.Errorf("sent %s %s, want GET /notes/hi/-/revisions", got.method, got.rawPath)
	}
	q, _ := url.ParseQuery(got.rawQuery)
	want := url.Values{"select": {`{"include":["/body/title"]}`}, "limit": {"2"}, "after": {"c1"}}
	if len(q) != len(want) {
		t.Errorf("query = %v, want %v", q, want)
	}
	for k, v := range want {
		if q.Get(k) != v[0] {
			t.Errorf("query %s = %q, want %q", k, q.Get(k), v[0])
		}
	}

	refused, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = io.WriteString(w, `{"status":405,"code":"capability-not-supported"}`)
	})
	res, err = refused.Revisions(context.Background(), "notes/hi", RevisionsParams{})
	if err != nil || res.Status != 405 || res.Page != nil || !strings.Contains(string(res.Problem), "capability-not-supported") {
		t.Errorf("refusal: %v %+v; want the Problem kept beside its status", err, res)
	}

	for _, bad := range []string{"notes/-/hi", "/notes/hi", "notes/hi?x=1"} {
		if _, err := c.Revisions(context.Background(), bad, RevisionsParams{}); err == nil {
			t.Errorf("Revisions(%q) was sent", bad)
		}
	}
	v0, _ := newTestClient(t, Options{}, nil, func(http.ResponseWriter, *http.Request) {})
	if _, err := v0.Revisions(context.Background(), "notes/hi", RevisionsParams{}); err == nil {
		t.Error("a v0 client sent revisions")
	}
}
