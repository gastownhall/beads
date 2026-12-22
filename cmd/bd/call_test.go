package main

import (
	"encoding/json"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

func TestBuildCallArguments(t *testing.T) {
	got, err := buildCallArguments(`{"id":"xx-foo","limit":10,"tags":["a"]}`, []string{"limit=5", "actor=me=you"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	want := `[{"name":"id","value":"xx-foo"},{"name":"limit","value":"5"},{"name":"tags","value":["a"]},{"name":"actor","value":"me=you"}]`
	if string(b) != want {
		t.Errorf("arguments\n got %s\nwant %s", b, want)
	}

	none, err := buildCallArguments("", nil)
	if err != nil || len(none) != 0 {
		t.Errorf("no flags = %v, %v; want none", none, err)
	}

	for _, tc := range []struct {
		arguments string
		args      []string
	}{
		{`[1,2]`, nil},
		{`"x"`, nil},
		{`{"a":1`, nil},
		{`{"a":1} {}`, nil},
		{`{"a":1,"a":2}`, nil},
		{"", []string{"novalue"}},
		{"", []string{"=x"}},
	} {
		if got, err := buildCallArguments(tc.arguments, tc.args); err == nil {
			t.Errorf("buildCallArguments(%q, %q) = %v, want a refusal", tc.arguments, tc.args, got)
		}
	}
}

func TestReportCallResultExitCodes(t *testing.T) {
	cases := []struct {
		name string
		res  wire.CallResult
		want int
	}{
		{"success", wire.CallResult{Status: 200, Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":1}`)}, 0},
		{"failure", wire.CallResult{Status: 409, Kind: "failure", Outcome: json.RawMessage(`{"kind":"failure","error":{"code":"conflict"}}`)}, callExitFailed},
		{"fault", wire.CallResult{Status: 404, Kind: "fault", Outcome: json.RawMessage(`{"kind":"fault","problem":{"code":"resource-not-found"}}`)}, callExitFailed},
		{"canceled", wire.CallResult{Status: 200, Kind: "canceled", Outcome: json.RawMessage(`{"kind":"canceled","reason":"r"}`)}, callExitFailed},
		{"not offered", wire.CallResult{Status: 405, NotOffered: true, Problem: json.RawMessage(`{"title":"Read-only provider"}`)}, callExitNotOffered},
		{"refused", wire.CallResult{Status: 400, Problem: json.RawMessage(`{"code":"invalid-parameter"}`)}, callExitFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := reportCallResult("x/y", "http://svc", &tc.res, "")
			code := 0
			if err != nil {
				c, ok := exitCodeFromError(err)
				if !ok {
					t.Fatalf("err %v is not an exit code", err)
				}
				code = c
			}
			if code != tc.want {
				t.Errorf("exit %d, want %d", code, tc.want)
			}
		})
	}
}

func TestProblemSummary(t *testing.T) {
	if got := problemSummary(json.RawMessage(`{"code":"c","title":"T","detail":"d"}`)); got != ": c: T: d" {
		t.Errorf("got %q", got)
	}
	if got := problemSummary(json.RawMessage(`{"code":"c","title":"c","detail":"d"}`)); got != ": c: d" {
		t.Errorf("got %q", got)
	}
	if got := problemSummary(json.RawMessage(`{}`)); got != "" {
		t.Errorf("got %q", got)
	}
}
