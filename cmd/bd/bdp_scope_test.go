package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// scopeStandIn is a stand-in BDP service for bd bdp scope: it answers the
// descriptor and the capabilities, or refuses either one when told to.
func scopeStandIn(t *testing.T, refuse string) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		if r.URL.Path == refuse {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = io.WriteString(w, `{"code":"capability-not-supported","status":405,"title":"not offered"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, `{"version":"0.2.3","revision":"abc123"}`)
		case "/sys/capabilities":
			_, _ = io.WriteString(w, `{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":{"show":{"selector":true},"enumerate":{"maxLimit":100},"call":{}},"scope":{"name":"team-a"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":"resource-not-found","status":404}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

// runBDPScope runs bd bdp scope against scope in mode, and returns what it
// printed and its exit status.
func runBDPScope(t *testing.T, scope, mode string) (string, int) {
	t.Helper()
	bdpScopeFlag = scope
	bdpSetOutputModeForTest(t, mode)
	t.Cleanup(func() { bdpScopeFlag = "" })
	var runErr error
	out := captureStdout(t, func() error {
		runErr = bdpScopeCmd.RunE(bdpScopeCmd, nil)
		return nil
	})
	code := 0
	if runErr != nil {
		c, ok := exitCodeFromError(runErr)
		if !ok {
			t.Fatalf("err %v is not an exit code", runErr)
		}
		code = c
	}
	return out, code
}

// TestBDPScopeReadsBothDiscoveryDocuments: bd bdp scope sends GET / and
// GET /sys/capabilities and nothing else, and json prints both answers as
// the service sent them, under service and capabilities.
func TestBDPScopeReadsBothDiscoveryDocuments(t *testing.T) {
	srv, seen := scopeStandIn(t, "")
	out, code := runBDPScope(t, srv.URL, "raw")
	if code != 0 {
		t.Fatalf("exit %d, output %q", code, out)
	}
	for _, s := range *seen {
		if s != "GET /" && s != "GET /sys/capabilities" {
			t.Errorf("bd bdp scope sent %q; it sends only the two discovery reads", s)
		}
	}
	if !reflect.DeepEqual(dedupe(*seen), []string{"GET /", "GET /sys/capabilities"}) {
		t.Errorf("requests %v, want GET / then GET /sys/capabilities", *seen)
	}
	var got struct {
		Service      map[string]any `json:"service"`
		Capabilities struct {
			Type string `json:"type"`
			Body struct {
				Core  map[string]json.RawMessage `json:"core"`
				Scope map[string]any             `json:"scope"`
			} `json:"body"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("raw output is not the combined object: %v\n%s", err, out)
	}
	if got.Service["version"] != "0.2.3" || got.Service["revision"] != "abc123" {
		t.Errorf("service = %v, want the descriptor as sent", got.Service)
	}
	if got.Capabilities.Type != "core/capabilities" || len(got.Capabilities.Body.Core) != 3 || got.Capabilities.Body.Scope["name"] != "team-a" {
		t.Errorf("capabilities = %+v, want the representation as sent", got.Capabilities)
	}
}

// dedupe drops consecutive repeats: the dial may read the descriptor too.
func dedupe(in []string) []string {
	var out []string
	for _, s := range in {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}

// TestBDPScopeText: text shows the scope, the descriptor's members, then
// each capability group with one line per member, in the service's order.
func TestBDPScopeText(t *testing.T) {
	srv, _ := scopeStandIn(t, "")
	out, code := runBDPScope(t, srv.URL, "text")
	if code != 0 {
		t.Fatalf("exit %d, output %q", code, out)
	}
	want := "scope:     " + srv.URL + "\n" +
		"version:   0.2.3\n" +
		"revision:  abc123\n" +
		"\n" +
		"capabilities:\n" +
		"  core:\n" +
		"    show       {\"selector\":true}\n" +
		"    enumerate  {\"maxLimit\":100}\n" +
		"    call       {}\n" +
		"  scope:\n" +
		"    name  team-a\n"
	if out != want {
		t.Errorf("text:\n%s\nwant:\n%s", out, want)
	}
}

// TestBDPScopeRefusals: a refused discovery read exits by bdp-cli §10 (3
// for capability-not-supported), and an unreachable scope or a bad --scope
// is a local refusal (5).
func TestBDPScopeRefusals(t *testing.T) {
	for _, path := range []string{"/", "/sys/capabilities"} {
		srv, _ := scopeStandIn(t, path)
		if _, code := runBDPScope(t, srv.URL, "raw"); code != bdpExitNotSupported {
			t.Errorf("%s refused: exit %d, want %d", path, code, bdpExitNotSupported)
		}
	}
	srv, _ := scopeStandIn(t, "")
	url := srv.URL
	srv.Close()
	if _, code := runBDPScope(t, url, "raw"); code != bdpExitLocal {
		t.Errorf("unreachable scope: exit %d, want %d", code, bdpExitLocal)
	}
	if _, code := runBDPScope(t, "not a url", "raw"); code != bdpExitLocal {
		t.Errorf("bad --scope: exit %d, want %d", code, bdpExitLocal)
	}
}

// TestReflectMemberTypeFlag: bd reflect's flag is --member-type, and it
// sends stdlib.lumen's memberType parameter; --memberType is a hidden,
// deprecated spelling of the same flag, and the two cannot be combined.
func TestReflectMemberTypeFlag(t *testing.T) {
	reset := func() {
		for _, name := range []string{"member-type", "memberType", "authority"} {
			f := reflectCmd.Flags().Lookup(name)
			_ = f.Value.Set("")
			f.Changed = false
		}
	}
	reset()
	t.Cleanup(reset)

	if f := reflectCmd.Flags().Lookup("member-type"); f == nil || f.Hidden {
		t.Fatalf("--member-type: %+v, want a visible flag", f)
	}
	if f := reflectCmd.Flags().Lookup("memberType"); f == nil || !f.Hidden || !strings.Contains(f.Usage, "DEPRECATED") {
		t.Fatalf("--memberType: %+v, want a hidden deprecated alias", f)
	}

	want := []wire.CallArgument{{Name: "memberType", Value: "operation"}}
	for _, flag := range []string{"--member-type", "--memberType"} {
		reset()
		if err := reflectCmd.ParseFlags([]string{flag, "operation"}); err != nil {
			t.Fatalf("%s: %v", flag, err)
		}
		if got := reflectArguments(reflectCmd); !reflect.DeepEqual(got, want) {
			t.Errorf("%s operation sends %v, want %v", flag, got, want)
		}
	}

	reset()
	if got := reflectArguments(reflectCmd); len(got) != 0 {
		t.Errorf("no flags sends %v, want no arguments", got)
	}
	if err := reflectCmd.ParseFlags([]string{"--member-type", "type", "--memberType", "operation"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := reflectCmd.ValidateFlagGroups(); err == nil {
		t.Error("--member-type with --memberType: no error, want the two refused together")
	}
}
