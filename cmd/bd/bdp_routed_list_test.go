package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/bdproute"
)

func TestRoutedOmit(t *testing.T) {
	page := `{"items":[{"id":{"id":"a"},"type":"issue","body":{"title":"<T> & co","notes":"n","priority":2.50,"nested":{"notes":"stays"},"labels":["x"]}},` +
		`{"id":{"id":"b"},"type":"issue","body":{"title":"U","description":null}}],"notes":"not an item","head":"h"}`
	got, err := routedOmit([]byte(page), []string{"/body/notes", "/body/description", "/body/labels"})
	if err != nil {
		t.Fatal(err)
	}
	// The members named are gone from each item and from nowhere else.
	// What stays keeps its order and its spelling.
	want := `{"items":[{"id":{"id":"a"},"type":"issue","body":{"title":"<T> & co","priority":2.50,"nested":{"notes":"stays"}}},` +
		`{"id":{"id":"b"},"type":"issue","body":{"title":"U"}}],"notes":"not an item","head":"h"}`
	if string(got) != want {
		t.Errorf("routedOmit:\n got %s\nwant %s", got, want)
	}

	if got, err := routedOmit([]byte(`{"items":[]}`), []string{"/body/notes"}); err != nil || string(got) != `{"items":[]}` {
		t.Errorf("an empty page: %s, %v", got, err)
	}
	for _, bad := range []string{`{"items":[`, `{} {}`, ``} {
		if _, err := routedOmit([]byte(bad), nil); err == nil {
			t.Errorf("routedOmit(%q) did not fail", bad)
		}
	}
}

func TestRoutedListParams(t *testing.T) {
	req := bdproute.Request{
		Primitive: "list",
		Limit:     20,
		Where:     []bdproute.Condition{{"kind": "missing", "field": []string{"body", "closedAt"}}},
		Sort:      []bdproute.SortKey{{Field: []string{"body", "priority"}}, {Field: []string{"id"}, Direction: "desc"}},
		Omit:      []string{"/body/notes"},
		Expand:    []string{"dependencies"},
	}
	p := routedListParams(req)
	if p.Limit != 20 || string(p.Where) != `[{"field":["body","closedAt"],"kind":"missing"}]` {
		t.Errorf("limit %d, where %s", p.Limit, p.Where)
	}
	if string(p.Sort) != `[{"field":["body","priority"]},{"field":["id"],"direction":"desc"}]` {
		t.Errorf("sort %s", p.Sort)
	}
	if string(p.Select) != `{"expand":["dependencies"],"omit":["/body/notes"]}` {
		t.Errorf("select %s", p.Select)
	}

	// An omit bd does on the answer is not sent, and a list with neither
	// an order nor a selector sends neither parameter.
	req.OmitHere, req.Expand, req.Sort = true, nil, nil
	p = routedListParams(req)
	if len(p.Select) != 0 || len(p.Sort) != 0 {
		t.Errorf("select %q and sort %q, want neither", p.Select, p.Sort)
	}
	if strings.Contains(string(p.Where), "notes") {
		t.Errorf("where %s", p.Where)
	}
}

// The trial of list as an operation (gastownhall/bdp#804) is one request:
// the call carries the filter, the order, the selector and the page size
// in its body, and its reply holds the first resources.
func TestRoutedSendListOperationIsOneCall(t *testing.T) {
	type seen struct{ method, path, query, body string }
	var got []seen
	const first = `[{"id":{"id":"bd-1"},"type":"issue","body":{"title":"T","notes":"n"}}]`
	status, reply := http.StatusOK, `{"outcome":{"kind":"success","value":{"initial":`+first+`,"channel":{"id":"sys/channels/abc"}}},"callId":"k"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		q, _ := url.QueryUnescape(r.URL.RawQuery)
		got = append(got, seen{r.Method, r.URL.Path, q, string(b)})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	conn, serverURL, err := dialBDPScope(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	req := bdproute.Request{
		Primitive: "list",
		Limit:     50,
		Where:     []bdproute.Condition{{"kind": "missing", "field": []string{"body", "closedAt"}}},
		Sort:      []bdproute.SortKey{{Field: []string{"body", "priority"}, Direction: "asc"}},
		Omit:      []string{"/body/notes"},
	}
	send := func() (string, string, error) {
		got = nil
		// captureStdout holds the lock captureStderr takes, so stderr goes
		// to a file for the length of the call.
		errFile, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
		if err != nil {
			t.Fatal(err)
		}
		var sendErr error
		stdout := captureStdout(t, func() error {
			old := os.Stderr
			os.Stderr = errFile
			defer func() { os.Stderr = old }()
			sendErr = routedSendListOperation(context.Background(), conn, "raw", serverURL, req)
			return nil
		})
		_ = errFile.Close()
		stderr, err := os.ReadFile(errFile.Name())
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(stdout), string(stderr), sendErr
	}
	arguments := func() map[string]string {
		var call struct {
			Arguments []struct {
				Name  string          `json:"name"`
				Value json.RawMessage `json:"value"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal([]byte(got[0].body), &call); err != nil {
			t.Fatalf("the call's body %s: %v", got[0].body, err)
		}
		args := map[string]string{}
		for _, a := range call.Arguments {
			args[a.Name] = string(a.Value)
		}
		return args
	}

	stdout, stderr, err := send()
	if err != nil {
		t.Fatal(err)
	}
	// One request, and never a pull: the first rows came with the reply.
	if len(got) != 1 || got[0].method != "POST" || got[0].path != "/sys/packages/stdlib/list/-/call" || got[0].query != "" {
		t.Fatalf("sent %+v, want one POST /sys/packages/stdlib/list/-/call", got)
	}
	// No scope is sent: left out, it is the store bd is talking to.
	want := map[string]string{
		"where":  `[{"field":["body","closedAt"],"kind":"missing"}]`,
		"sort":   `[{"field":["body","priority"],"direction":"asc"}]`,
		"select": `{"omit":["/body/notes"]}`,
		"limit":  `50`,
	}
	if args := arguments(); !reflect.DeepEqual(args, want) {
		t.Errorf("the call's arguments\n sent %v\n want %v", args, want)
	}
	// What prints is a page: the first rows as its items, and the channel.
	if stdout != `{"items":`+first+`,"channel":{"id":"sys/channels/abc"}}` {
		t.Errorf("printed %s", stdout)
	}
	if !strings.Contains(stderr, "sys/channels/abc") {
		t.Errorf("more remain and stderr does not name the channel: %q", stderr)
	}

	// No channel: the first rows are the whole result, and nothing is said.
	reply = `{"outcome":{"kind":"success","value":{"initial":` + first + `}}}`
	stdout, stderr, err = send()
	if err != nil || stdout != `{"items":`+first+`}` || stderr != "" {
		t.Errorf("the whole result: err %v, printed %s, stderr %q", err, stdout, stderr)
	}

	// A limit of 0 would ask the operation for no rows, so an unset limit
	// is left out.
	req.Limit = 0
	if _, _, err = send(); err != nil {
		t.Fatal(err)
	}
	if _, sent := arguments()["limit"]; sent {
		t.Errorf("an unset limit was sent: %s", got[0].body)
	}
	req.Limit = 50

	// A service with no selector: bd leaves the members out itself, as it
	// does for the primitive, and sends no selector.
	req.OmitHere = true
	stdout, _, err = send()
	if err != nil {
		t.Fatal(err)
	}
	if _, sent := arguments()["select"]; sent || strings.Contains(stdout, "notes") || !strings.Contains(stdout, `"title":"T"`) {
		t.Errorf("with the selector applied here: call %s, printed %s", got[0].body, stdout)
	}
	req.OmitHere = false

	// An argument the service will not take is its Problem, on the call.
	status, reply = http.StatusBadRequest, `{"type":"tag:bdp.dev,2026:problem/invalid-parameter","code":"invalid-parameter","status":400,"title":"bad","retry":"never"}`
	stdout, _, err = send()
	var exit *exitError
	if !errors.As(err, &exit) || !strings.Contains(stdout, "invalid-parameter") {
		t.Errorf("a refused argument: err %v, printed %s", err, stdout)
	}
	status = http.StatusOK

	// An answer that is not the operation's result is refused here.
	for _, bad := range []string{
		`{"outcome":{"kind":"success","value":{"id":"sys/channels/abc"}}}`,
		`{"outcome":{"kind":"success","value":{"initial":[],"channel":"sys/channels/abc"}}}`,
	} {
		reply = bad
		if _, _, err = send(); !errors.As(err, &exit) || exit.Code != bdpExitLocal {
			t.Errorf("%s: err %v, want a local refusal", bad, err)
		}
	}
}

// TestBDPResumable: since gastownhall/bdp#819 a first answer with more
// names a channel and a cursor, and the next page is a pull of that
// channel after that cursor. The cursor bd prints holds both, so --cursor
// alone continues the read; the channel member stays.
func TestBDPResumable(t *testing.T) {
	for _, tc := range []struct {
		name, page, pulled string
		want               string
	}{
		{"a first answer with more holds the channel and the cursor",
			`{"items":[{"a":1}],"channel":{"id":"sys/channels/c9"},"cursor":"p1"}`, "",
			`{"items":[{"a":1}],"channel":{"id":"sys/channels/c9"},"cursor":"` + bdproute.EncodeResume("sys/channels/c9", "p1") + `"}`},
		{"a first answer to a limit of 0 starts the channel from its first value",
			`{"items":[],"channel":{"id":"sys/channels/c9"}}`, "",
			`{"items":[],"channel":{"id":"sys/channels/c9"},"cursor":"` + bdproute.EncodeResume("sys/channels/c9", "") + `"}`},
		{"a pulled page that continues names the channel it was pulled from",
			`{"items":[{"a":2}],"cursor":"p2"}`, "sys/channels/c9",
			`{"items":[{"a":2}],"cursor":"` + bdproute.EncodeResume("sys/channels/c9", "p2") + `"}`},
		{"the last pulled page has no cursor", `{"items":[{"a":3}]}`, "sys/channels/c9", `{"items":[{"a":3}]}`},
		{"everything fit", `{"items":[{"a":1}]}`, "", `{"items":[{"a":1}]}`},
		{"a service from before #819 keeps its own cursor", `{"items":[],"cursor":"c2","head":false}`, "", `{"items":[],"cursor":"c2","head":false}`},
	} {
		got, err := bdpResumable(json.RawMessage(tc.page), tc.pulled)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
	if _, err := bdpResumable(json.RawMessage(`{"items":[],"channel":"c9"}`), ""); err == nil {
		t.Error("a channel that is not a reference was accepted")
	}
}

// TestBDPNewestFirst: Core lists revisions oldest first, and bd history
// prints them newest first, keeping the newest when --limit is given. An
// answer that says more remain does not hold the newest, so it is an
// error, not a page of the oldest.
func TestBDPNewestFirst(t *testing.T) {
	const page = `{"items":[{"r":1},{"r":2},{"r":3}],"head":true}`
	for _, tc := range []struct {
		keep int
		want string
	}{
		{0, `{"items":[{"r":3},{"r":2},{"r":1}],"head":true}`},
		{2, `{"items":[{"r":3},{"r":2}],"head":true}`},
		{5, `{"items":[{"r":3},{"r":2},{"r":1}],"head":true}`},
	} {
		got, err := bdpNewestFirst(json.RawMessage(page), tc.keep)
		if err != nil || string(got) != tc.want {
			t.Errorf("keep %d: got %s, %v; want %s", tc.keep, got, err, tc.want)
		}
	}
	if got, err := bdpNewestFirst(json.RawMessage(`{"items":[]}`), 0); err != nil || string(got) != `{"items":[]}` {
		t.Errorf("no revisions: got %s, %v", got, err)
	}
	for _, more := range []string{
		`{"items":[{"r":1}],"channel":{"id":"sys/channels/c9"},"cursor":"p1"}`,
		`{"items":[{"r":1}],"cursor":"c2"}`,
	} {
		if _, err := bdpNewestFirst(json.RawMessage(more), 0); err == nil || !strings.Contains(err.Error(), "longer than") {
			t.Errorf("%s: got %v, want the history-too-long error", more, err)
		}
	}
}
