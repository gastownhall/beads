package wire

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"testing"
)

var idempotencyKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

func TestNormalizeCallOp(t *testing.T) {
	for in, want := range map[string]string{
		"sys/packages/stdlib/reflect":     "sys/packages/stdlib/reflect",
		"/sys/packages/stdlib/reflect":    "sys/packages/stdlib/reflect",
		" sys/packages/asbuilt/getIssue ": "sys/packages/asbuilt/getIssue",
	} {
		got, err := NormalizeCallOp(in)
		if err != nil || got != want {
			t.Errorf("NormalizeCallOp(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "/", "a//b", "a/../b", "a/./b", "a/-/call", "a?x=1", "a#f", "sys/50%-done", "a%zz/b", "a/b%"} {
		if got, err := NormalizeCallOp(bad); err == nil {
			t.Errorf("NormalizeCallOp(%q) = %q, want a refusal", bad, got)
		}
	}
}

func TestBDPGenericCall(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		kind        string
		notOffered  bool
		wantProblem bool
	}{
		{"success", 200, `{"outcome":{"kind":"success","value":{"ok":true}},"callId":"c1","cause":"k1"}`, "success", false, false},
		{"failure", 409, `{"outcome":{"kind":"failure","error":{"code":"conflict","status":409}}}`, "failure", false, false},
		{"fault", 404, `{"outcome":{"kind":"fault","problem":{"code":"resource-not-found","status":404}}}`, "fault", false, false},
		{"canceled", 200, `{"outcome":{"kind":"canceled","reason":"stop"}}`, "canceled", false, false},
		{"no such operation", 404, `{"type":"x","title":"no such operation","status":404,"code":"operation-not-found"}`, "", true, true},
		{"takes no calls", 405, `{"title":"Read-only provider","status":405}`, "", true, true},
		{"bad arguments", 400, `{"title":"bad arguments","status":400,"code":"invalid-parameter"}`, "", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			res, err := c.Call(context.Background(), "/sys/packages/stdlib/reflect", []CallArgument{
				{Name: "member-type", Value: json.RawMessage(`"operation"`)},
				{Name: "limit", Value: "10"},
			})
			if err != nil {
				t.Fatalf("Call: %v", err)
			}
			if res.Kind != tc.kind || res.NotOffered != tc.notOffered || (res.Problem != nil) != tc.wantProblem || res.Status != tc.status {
				t.Errorf("got kind=%q notOffered=%v problem=%s status=%d", res.Kind, res.NotOffered, res.Problem, res.Status)
			}
			if tc.kind != "" && string(res.Outcome) == "" {
				t.Errorf("no outcome kept")
			}
			got := rec.at(t, 0)
			if got.method != http.MethodPost || got.path != "/sys/packages/stdlib/reflect/-/call" {
				t.Errorf("sent %s %s", got.method, got.path)
			}
			var sent CallRequest
			if err := json.Unmarshal(got.body, &sent); err != nil {
				t.Fatalf("body: %v", err)
			}
			if !idempotencyKeyRe.MatchString(sent.IdempotencyKey) {
				t.Errorf("idempotency key %q", sent.IdempotencyKey)
			}
			if b, _ := json.Marshal(sent.Arguments); string(b) != `[{"name":"member-type","value":"operation"},{"name":"limit","value":"10"}]` {
				t.Errorf("arguments %s", b)
			}
			for k := range got.header {
				if len(k) > 3 && k[:3] == "Bd-" {
					t.Errorf("sent header %s", k)
				}
			}
		})
	}
}

func TestBDPGenericCallNoArgumentsIsAnEmptyList(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"outcome":{"kind":"success","value":null}}`)
	})
	if _, err := c.Call(context.Background(), "sys/ping", nil); err != nil {
		t.Fatal(err)
	}
	var sent map[string]json.RawMessage
	_ = json.Unmarshal(rec.at(t, 0).body, &sent)
	if string(sent["arguments"]) != "[]" {
		t.Errorf("arguments = %s, want []", sent["arguments"])
	}
}

func TestBDPGenericCallErrors(t *testing.T) {
	html, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(502)
		_, _ = io.WriteString(w, "<html>bad gateway</html>")
	})
	if _, err := html.Call(context.Background(), "x", nil); err == nil {
		t.Error("a non-JSON 502 should be an error")
	}
	empty, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	})
	if _, err := empty.Call(context.Background(), "x", nil); err == nil {
		t.Error("a 200 with no outcome should be an error")
	}
	v0, _ := newTestClient(t, Options{}, nil, func(http.ResponseWriter, *http.Request) {})
	if _, err := v0.Call(context.Background(), "x", nil); err == nil {
		t.Error("a v0 client should refuse Call")
	}
}

func TestNamedCallProfile(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"status":401,"code":"unauthenticated"}`)
	})
	args := []CallArgument{{Name: "count", Value: 2}, {Name: "item", Value: json.RawMessage(`{"id":"a"}`)}}
	_, _ = c.CallNamed(t.Context(), "sys/packages/core/create", args)
	if rec.count() != 1 {
		t.Fatalf("sent %d calls", rec.count())
	}
	if body := string(rec.at(t, 0).body); body != `{"arguments":{"count":2,"item":{"id":"a"}}}` {
		t.Fatalf("wrong profile: %s", body)
	}
	if _, err := c.CallNamed(t.Context(), "sys/packages/core/create", append(args, args[0])); err == nil || rec.count() != 1 {
		t.Fatal("sent duplicate fields")
	}
}
