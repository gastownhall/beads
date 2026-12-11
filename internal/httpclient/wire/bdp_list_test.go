package wire

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestBDPEnumerateSendsTheParameters: a list is GET {base}/-/enumerate
// (gastownhall/bdp#819), carrying each parameter it is given under
// core.lumen#enumerate's own name and none it is not, and the page, with
// its channel and cursor, comes back as the service wrote it. enumerate
// takes no after: its later pages are pulls of the channel.
func TestBDPEnumerateSendsTheParameters(t *testing.T) {
	const page = `{"items":[{"id":{"id":"a/b"},"type":"t","body":{"title":"x"}}],"channel":{"id":"sys/channels/c9"},"cursor":"p1"}`
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, page)
	})
	res, err := c.List(context.Background(), ListParams{
		Where:  json.RawMessage(`[{"kind":"has","field":["title"]}]`),
		Select: json.RawMessage(`{"include":["/body/title"]}`),
		Sort:   json.RawMessage(`[{"field":["id","id"]}]`),
		Limit:  5,
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if res.Status != 200 || string(res.Page) != page || res.Problem != nil {
		t.Errorf("got status %d page %s problem %s", res.Status, res.Page, res.Problem)
	}
	got := rec.at(t, 0)
	if got.method != http.MethodGet || got.rawPath != "/-/enumerate" {
		t.Errorf("sent %s %s, want GET /-/enumerate", got.method, got.rawPath)
	}
	q, err := url.ParseQuery(got.rawQuery)
	if err != nil {
		t.Fatalf("query %q: %v", got.rawQuery, err)
	}
	want := url.Values{
		"where":  {`[{"kind":"has","field":["title"]}]`},
		"select": {`{"include":["/body/title"]}`},
		"sort":   {`[{"field":["id","id"]}]`},
		"limit":  {"5"},
	}
	if len(q) != len(want) {
		t.Errorf("query = %v, want %v", q, want)
	}
	for k, v := range want {
		if q.Get(k) != v[0] {
			t.Errorf("query %s = %q, want %q", k, q.Get(k), v[0])
		}
	}
	if _, err := c.List(context.Background(), ListParams{After: "c1"}); err == nil {
		t.Error("enumerate sent an after")
	}
	if rec.count() != 1 {
		t.Errorf("made %d requests, want 1", rec.count())
	}
}

// TestBDPListSendsTheParameters: on a service from before
// gastownhall/bdp#819 (OldList), list is GET {base}/-/list, carrying each
// parameter it is given under core.lumen#list's own name and none it is
// not, and the page comes back as the service wrote it.
func TestBDPListSendsTheParameters(t *testing.T) {
	const page = `{"items":[{"id":{"id":"a/b"},"type":"t","body":{"title":"x"}}],"cursor":"c2","head":false}`
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, page)
	})
	res, err := c.List(context.Background(), ListParams{
		Where:   json.RawMessage(`[{"kind":"has","field":["title"]}]`),
		Select:  json.RawMessage(`{"include":["/body/title"]}`),
		Limit:   5,
		After:   "c1",
		OldList: true,
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if res.Status != 200 || string(res.Page) != page || res.Problem != nil {
		t.Errorf("got status %d page %s problem %s", res.Status, res.Page, res.Problem)
	}
	got := rec.at(t, 0)
	if got.method != http.MethodGet || got.rawPath != "/-/list" {
		t.Errorf("sent %s %s, want GET /-/list", got.method, got.rawPath)
	}
	q, err := url.ParseQuery(got.rawQuery)
	if err != nil {
		t.Fatalf("query %q: %v", got.rawQuery, err)
	}
	want := url.Values{
		"where":  {`[{"kind":"has","field":["title"]}]`},
		"select": {`{"include":["/body/title"]}`},
		"limit":  {"5"},
		"after":  {"c1"},
	}
	if len(q) != len(want) {
		t.Errorf("query = %v, want %v", q, want)
	}
	for k, v := range want {
		if q.Get(k) != v[0] {
			t.Errorf("query %s = %q, want %q", k, q.Get(k), v[0])
		}
	}

	c2, rec2 := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"items":[],"head":true}`)
	})
	if _, err := c2.List(context.Background(), ListParams{OldList: true}); err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := rec2.at(t, 0); got.rawQuery != "" {
		t.Errorf("a list with no parameters sent the query %q", got.rawQuery)
	}
}

// TestBDPListKeepsTheProblem: a refusal is the service's Problem, kept
// verbatim beside its status, not an error.
func TestBDPListKeepsTheProblem(t *testing.T) {
	const problem = `{"type":"tag:bdp.dev,2026:problem/capability-not-supported","status":405,"code":"capability-not-supported"}`
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = io.WriteString(w, problem)
	})
	res, err := c.List(context.Background(), ListParams{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if res.Status != 405 || string(res.Problem) != problem || res.Page != nil {
		t.Errorf("got status %d page %s problem %s", res.Status, res.Page, res.Problem)
	}
}

// TestBDPListIsBDPOnly: a v0 client has no list primitive to send.
func TestBDPListIsBDPOnly(t *testing.T) {
	c, rec := newTestClient(t, Options{}, nil, func(http.ResponseWriter, *http.Request) {})
	if _, err := c.List(context.Background(), ListParams{}); err == nil {
		t.Error("a v0 client sent list")
	}
	if rec.count() != 0 {
		t.Errorf("a v0 client made %d requests", rec.count())
	}
}

// A space in a query value travels as %20, never as "+": a service that
// reads the query by the URI rules would take "+" for a plus. A literal
// plus stays %2B.
func TestBDPQuerySpaceIsPercentEncoded(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[]}`)
	})
	where := `[{"kind":"compare","field":["body","title"],"op":"eq","value":"a b+c"}]`
	if _, err := c.List(context.Background(), ListParams{Where: json.RawMessage(where)}); err != nil {
		t.Fatalf("List: %v", err)
	}
	got := rec.at(t, 0).rawQuery
	q, err := url.ParseQuery(got)
	if err != nil || q.Get("where") != where {
		t.Errorf("the query %q does not read back as the filter: %q, %v", got, q.Get("where"), err)
	}
	if strings.Contains(got, "+") || !strings.Contains(got, "a%20b%2Bc") {
		t.Errorf("the query %q: want the space as %%20 and the plus as %%2B", got)
	}
}
