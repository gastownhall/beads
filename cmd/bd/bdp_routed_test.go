package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient"
)

// Each request the router lowers a command to is sent as exactly one HTTP
// request, in Core's wire form.
func TestRoutedSendIsOneRequest(t *testing.T) {
	type seen struct{ method, path, query, ctype, ifMatch, body string }
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		q, _ := url.QueryUnescape(r.URL.RawQuery)
		// A call carries a fresh idempotency key each time; it is not
		// part of what the command says.
		var call map[string]json.RawMessage
		if strings.HasSuffix(r.URL.Path, "/-/call") && json.Unmarshal(b, &call) == nil {
			b, _ = json.Marshal(map[string]json.RawMessage{"arguments": call["arguments"]})
		}
		got = append(got, seen{r.Method, r.URL.Path, q, r.Header.Get("Content-Type"), r.Header.Get("If-Match"), string(b)})
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/-/list" || r.URL.Path == "/-/enumerate" || strings.HasSuffix(r.URL.Path, "/-/revisions") || strings.HasSuffix(r.URL.Path, "/-/pull"):
			_, _ = io.WriteString(w, `{"items":[],"head":true}`)
		case strings.HasSuffix(r.URL.Path, "/-/call"):
			_, _ = io.WriteString(w, `{"outcome":{"kind":"success","value":{"initial":[],"channel":{"id":"sys/channels/c1"}}}}`)
		case r.URL.Path == "/-/export":
			w.Header().Set("Content-Type", "application/jsonl")
			_, _ = io.WriteString(w, `{"kind":"export-begin"}`+"\n")
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"id":{"id":"bd-1"},"type":"issue","body":{"title":"T"}}`)
		case r.Method == http.MethodDelete:
			_, _ = io.WriteString(w, `{"rev":"r9","cascaded":[],"dryRun":false}`)
		default:
			_, _ = io.WriteString(w, `{"id":"bd-1","rev":"r1"}`)
		}
	}))
	t.Cleanup(srv.Close)
	conn, serverURL, err := dialBDPScope(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	missingClosedAt := bdproute.Condition{"kind": "missing", "field": []string{"body", "closedAt"}}
	for _, tc := range []struct {
		name string
		req  bdproute.Request
		want seen
	}{
		{"get", bdproute.Request{Primitive: "get", ID: "bd-1"},
			seen{method: "GET", path: "/bd-1"}},
		{"list", bdproute.Request{Primitive: "list", Limit: 5, Where: []bdproute.Condition{missingClosedAt}},
			seen{method: "GET", path: "/-/enumerate", query: `limit=5&where=[{"field":["body","closedAt"],"kind":"missing"}]`}},
		// Its later page is one pull of the channel the first answer named.
		{"list resumed", bdproute.Request{Primitive: "pull", Channel: "sys/channels/c1", After: "p1", Limit: 5},
			seen{method: "GET", path: "/sys/channels/c1/-/pull", query: `after=p1&limit=5`}},
		// A service from before gastownhall/bdp#819 lists, and resumes by
		// its own cursor, which carries the query.
		{"list on a service from before enumerate", bdproute.Request{Primitive: "list", Limit: 5, Where: []bdproute.Condition{missingClosedAt}, OldList: true},
			seen{method: "GET", path: "/-/list", query: `limit=5&where=[{"field":["body","closedAt"],"kind":"missing"}]`}},
		{"list resumed on a service from before enumerate", bdproute.Request{Primitive: "list", Limit: 5, After: "c1", OldList: true},
			seen{method: "GET", path: "/-/list", query: `after=c1&limit=5`}},
		{"history resumed", bdproute.Request{Primitive: "pull", Channel: "sys/channels/c2", After: "p2", Limit: 3, History: true},
			seen{method: "GET", path: "/sys/channels/c2/-/pull", query: `after=p2&limit=3`}},
		{"revisions", bdproute.Request{Primitive: "revisions", ID: "bd-1", Limit: 3, After: "c2"},
			seen{method: "GET", path: "/bd-1/-/revisions", query: `after=c2&limit=3`}},
		// bd query is one call: the expression, the order and the size
		// travel in it, the order spelled as the operation spells it.
		{"query", bdproute.Request{Primitive: "call", Operation: "query", Limit: 5,
			Query: bdproute.Node{"kind": "cond", "condition": bdproute.Condition{"kind": "missing", "field": []string{"body", "closedAt"}}},
			Sort:  []bdproute.SortKey{{Field: []string{"body", "title"}, Direction: "desc"}, {Field: []string{"id", "id"}}}},
			seen{method: "POST", path: "/sys/packages/stdlib/query/-/call", ctype: "application/json",
				body: `{"arguments":[{"name":"where","value":{"condition":{"field":["body","closedAt"],"kind":"missing"},"kind":"cond"}},` +
					`{"name":"sort","value":[{"field":["body","title"],"order":"desc"},{"field":["id","id"],"order":"asc"}]},{"name":"limit","value":5}]}`}},
		// Its later page is one pull of the channel: a position and a size.
		{"query resumed", bdproute.Request{Primitive: "pull", Channel: "sys/channels/c1", After: "p2", Limit: 5},
			seen{method: "GET", path: "/sys/channels/c1/-/pull", query: `after=p2&limit=5`}},
		{"export", bdproute.Request{Primitive: "export", Limit: 2, Where: []bdproute.Condition{missingClosedAt}},
			seen{method: "GET", path: "/-/export", query: `limit=2&where=[{"field":["body","closedAt"],"kind":"missing"}]`}},
		{"export of every revision", bdproute.Request{Primitive: "export", Revisions: true},
			seen{method: "GET", path: "/-/export", query: `revisions=true`}},
		{"export resumed", bdproute.Request{Primitive: "export", After: "c9"},
			seen{method: "GET", path: "/-/export", query: `after=c9`}},
		{"create", bdproute.Request{Primitive: "create", Type: "issue/bug", RequestedID: "bd-1",
			Body: map[string]any{"title": "T", "status": "open", "priority": 2}, Metadata: map[string]any{"k": "v"}},
			seen{method: "POST", path: "/-/create", ctype: "application/json",
				body: `{"body":{"priority":2,"status":"open","title":"T"},"metadata":{"k":"v"},"requestedId":{"kind":"exact","value":"bd-1"},"type":"issue/bug"}`}},
		{"patch with its guards", bdproute.Request{Primitive: "patch", ID: "bd-1", IfRevision: "r3",
			Patch:        []bdproute.PatchOp{{"op": "add", "path": "/body/status", "value": "closed"}},
			Precondition: []bdproute.Condition{missingClosedAt}},
			seen{method: "PATCH", path: "/bd-1", query: `precondition=[{"field":["body","closedAt"],"kind":"missing"}]`,
				ctype: "application/json-patch+json", ifMatch: `"r3"`, body: `[{"op":"add","path":"/body/status","value":"closed"}]`}},
		{"delete as a dry run", bdproute.Request{Primitive: "delete", ID: "bd-1", DryRun: true},
			seen{method: "DELETE", path: "/bd-1", query: "dryRun=true"}},
		{"delete that reaps", bdproute.Request{Primitive: "delete", ID: "bd-1", Cascade: true},
			seen{method: "DELETE", path: "/bd-1", query: "cascade=true"}},
	} {
		got = nil
		var sendErr error
		_ = captureStdout(t, func() error { sendErr = routedSend(context.Background(), conn, "raw", serverURL, tc.req); return nil })
		if sendErr != nil {
			t.Errorf("%s: %v", tc.name, sendErr)
			continue
		}
		// Discovery is bd connect's; nothing but the request itself is sent.
		if len(got) != 1 {
			t.Errorf("%s: %d requests, want 1: %+v", tc.name, len(got), got)
			continue
		}
		if got[0] != tc.want {
			t.Errorf("%s:\n sent %+v\n want %+v", tc.name, got[0], tc.want)
		}
	}
}

// bd query prints its reply as a page: the first rows as items and, only
// when a channel carries more, one cursor that holds the channel. A pull's
// own cursor is rewrapped the same way, and its last page has none.
func TestRoutedQueryPrintsAPageWithOneCursor(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	conn, serverURL, err := dialBDPScope(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	row := `{"id":{"id":"bd-1"},"type":"issue","body":{"title":"T"}}`
	call := bdproute.Request{Primitive: "call", Operation: "query", Query: bdproute.Node{"kind": "all", "of": []bdproute.Node{}}}
	pull := bdproute.Request{Primitive: "pull", Channel: "sys/channels/c1"}
	for _, tc := range []struct {
		name, answer string
		req          bdproute.Request
		channel      string
		after        string
	}{
		{"a reply with a channel", `{"outcome":{"kind":"success","value":{"initial":[` + row + `],"channel":{"id":"sys/channels/c1"}}}}`, call, "sys/channels/c1", ""},
		{"a reply that is the whole result", `{"outcome":{"kind":"success","value":{"initial":[` + row + `]}}}`, call, "", ""},
		{"a page with more after it", `{"items":[` + row + `],"cursor":"p2"}`, pull, "sys/channels/c1", "p2"},
		{"the last page", `{"items":[` + row + `]}`, pull, "", ""},
	} {
		answer = tc.answer
		var sendErr error
		out := captureStdout(t, func() error { sendErr = routedSend(context.Background(), conn, "raw", serverURL, tc.req); return nil })
		if sendErr != nil {
			t.Errorf("%s: %v", tc.name, sendErr)
			continue
		}
		var page struct {
			Items  []json.RawMessage `json:"items"`
			Cursor string            `json:"cursor"`
		}
		if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Items) != 1 {
			t.Errorf("%s: printed %q, want a page of one row (%v)", tc.name, out, err)
			continue
		}
		if tc.channel == "" {
			if page.Cursor != "" {
				t.Errorf("%s: printed the cursor %q, want none", tc.name, page.Cursor)
			}
			continue
		}
		channel, after, err := bdproute.DecodeResume(page.Cursor)
		if err != nil || channel != tc.channel || after != tc.after {
			t.Errorf("%s: the cursor %q holds (%q, %q, %v), want (%q, %q)", tc.name, page.Cursor, channel, after, err, tc.channel, tc.after)
		}
	}
}

// bd export writes the lines as the service wrote them. A part that is not
// the last names its cursor on stderr, and a part that continues an earlier
// one is added to the end of the file.
func TestRoutedExportWritesThePartsAsOneFile(t *testing.T) {
	part := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/jsonl")
		if r.URL.Query().Get("after") == "" {
			w.Header().Set("BDP-Cursor", "c2")
			_, _ = io.WriteString(w, `{"kind":"export-begin"}`+"\n"+`{"id":{"id":"a"}}`+"\n")
		} else {
			_, _ = io.WriteString(w, `{"id":{"id":"b"}}`+"\n"+`{"kind":"export-end","count":2}`+"\n")
		}
		part++
	}))
	t.Cleanup(srv.Close)
	conn, serverURL, err := dialBDPScope(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "out.jsonl")
	routedExportOutput = file
	t.Cleanup(func() { routedExportOutput = "" })

	var sendErr error
	stderr := captureStderr(t, func() {
		sendErr = routedSend(context.Background(), conn, "raw", serverURL, bdproute.Request{Primitive: "export"})
	})
	if sendErr != nil {
		t.Fatal(sendErr)
	}
	if !strings.Contains(stderr, "bd export --cursor c2") {
		t.Errorf("the first part's stderr %q does not say how to continue", stderr)
	}
	stderr = captureStderr(t, func() {
		sendErr = routedSend(context.Background(), conn, "raw", serverURL, bdproute.Request{Primitive: "export", After: "c2"})
	})
	if sendErr != nil {
		t.Fatal(sendErr)
	}
	if strings.Contains(stderr, "--cursor") {
		t.Errorf("the last part's stderr %q names a cursor", stderr)
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"kind":"export-begin"}` + "\n" + `{"id":{"id":"a"}}` + "\n" + `{"id":{"id":"b"}}` + "\n" + `{"kind":"export-end","count":2}` + "\n"
	if string(got) != want || part != 2 {
		t.Errorf("after %d requests the file holds:\n%s\nwant:\n%s", part, got, want)
	}
}

// bd query's expression reaches the router as its own tree: a run of ANDs
// is one node, and a span keeps its mark.
func TestRoutedParseQuery(t *testing.T) {
	expr, err := routedParseQuery([]string{"status=open AND priority<=1 AND", "(updated>7d OR NOT assignee=none)"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(expr)
	// The comparison operators, as typed rather than as JSON escapes them.
	got := strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(string(raw))
	want := `{"Kind":"and","Of":[` +
		`{"Kind":"test","Of":null,"Field":"status","Op":"=","Value":"open","Duration":false},` +
		`{"Kind":"test","Of":null,"Field":"priority","Op":"<=","Value":"1","Duration":false},` +
		`{"Kind":"or","Of":[{"Kind":"test","Of":null,"Field":"updated","Op":">","Value":"7d","Duration":true},` +
		`{"Kind":"not","Of":[{"Kind":"test","Of":null,"Field":"assignee","Op":"=","Value":"none","Duration":false}],"Field":"","Op":"","Value":"","Duration":false}],` +
		`"Field":"","Op":"","Value":"","Duration":false}],"Field":"","Op":"","Value":"","Duration":false}`
	if got != want {
		t.Errorf("parsed to\n%s\nwant\n%s", got, want)
	}
	if _, err := routedParseQuery([]string{"status="}); err == nil {
		t.Error("an expression with no value parsed")
	}
}

// bd history's rows are one resource's revisions, so in text they lead
// with what differs between them: the revision and when it was committed.
func TestRoutedHistoryTextLeadsWithTheRevision(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[
			{"id":{"id":"bd-1","rev":"r1"},"type":"issue","body":{"title":"T"},"provenance":{"committedAt":"2026-12-10T11:57:34Z"}},
			{"id":{"id":"bd-1","rev":"r2"},"type":"issue","body":{"title":"T"},"provenance":{"committedAt":"2026-12-10T12:03:15Z"}}],"head":true}`)
	}))
	t.Cleanup(srv.Close)
	conn, serverURL, err := dialBDPScope(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var sendErr error
	out := captureStdout(t, func() error {
		sendErr = routedSend(context.Background(), conn, "text", serverURL, bdproute.Request{Primitive: "revisions", ID: "bd-1"})
		return nil
	})
	if sendErr != nil {
		t.Fatal(sendErr)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "REV") || !strings.Contains(lines[0], "COMMITTED") {
		t.Fatalf("want a header that leads with REV and has COMMITTED, got:\n%s", out)
	}
	for i, want := range []string{"r1", "r2"} {
		if !strings.HasPrefix(lines[i+1], want) || !strings.Contains(lines[i+1], "2026-12-10T1") {
			t.Errorf("row %d: want it to lead with %s and carry its commit time, got %q", i+1, want, lines[i+1])
		}
	}
}

// A routed command, end to end against a service that offers Core's
// primitives and nothing of bd's: the first command in a workspace reads
// what the service offers, every later one is its one request, and a
// command no single request can carry sends nothing.
func TestRoutedRunAgainstANativeService(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)

	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, _ := url.QueryUnescape(r.URL.RawQuery)
		b, _ := io.ReadAll(r.Body)
		line := r.Method + " " + r.URL.Path
		if q != "" {
			line += "?" + q
		}
		if len(b) > 0 {
			line += " " + string(b)
		}
		got = append(got, line)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/sys/capabilities":
			_, _ = io.WriteString(w, `{"id":{"id":"sys/capabilities"},"type":"capabilities","body":{"core":{"get":{},
				"list":{"conditions":["compare","has","missing","is-type"]},"create":{},
				"patch":{"ifRevision":true,"precondition":true},"delete":{"ifRevision":true}}}}`)
		case strings.HasSuffix(r.URL.Path, "/-/call"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":"resource-not-found","status":404}`)
		case r.Method == http.MethodPatch && strings.Contains(q, `"closedAt"`):
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, `{"code":"precondition-failed","status":412}`)
		default:
			_, _ = io.WriteString(w, `{"id":"bd-1","rev":"r2"}`)
		}
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	run := func(t *testing.T, argv ...string) (requests []string, stderr string, code int) {
		t.Helper()
		got = nil
		cmd := &cobra.Command{Use: "update"}
		registerCommonIssueFlags(cmd)
		cmd.Flags().String("status", "", "")
		cmd.Flags().String("title", "", "")
		cmd.Flags().String("if-status", "", "")
		cmd.Flags().StringSlice("add-label", nil, "")
		cmd.Flags().StringArray("id", nil, "")
		cmd.Flags().String("from-file", "", "")
		if err := cmd.ParseFlags(argv); err != nil {
			t.Fatal(err)
		}
		// captureStdout holds the lock captureStderr would take, so stderr
		// goes to a file for the length of the call.
		errFile, err := os.CreateTemp(t.TempDir(), "stderr")
		if err != nil {
			t.Fatal(err)
		}
		var runErr error
		_ = captureStdout(t, func() error {
			old := os.Stderr
			os.Stderr = errFile
			defer func() { os.Stderr = old }()
			runErr = routedRun(cmd, "update", cmd.Flags().Args(), httpclient.Target{BaseURL: base, Protocol: "bdp", V0NotOffered: true})
			return nil
		})
		_ = errFile.Close()
		raw, _ := os.ReadFile(errFile.Name())
		stderr = string(raw)
		if runErr != nil {
			c, ok := exitCodeFromError(runErr)
			if !ok {
				t.Fatalf("err %v is not an exit code", runErr)
			}
			code = c
		}
		return got, stderr, code
	}

	// The first command reads the service, then sends its request.
	reqs, _, code := run(t, "bd-1", "--title", "New")
	const patch = `PATCH /bd-1 [{"op":"add","path":"/body/title","value":"New"}]`
	if code != 0 || len(reqs) != 3 || reqs[0] != "GET /sys/capabilities" || !strings.HasSuffix(strings.Fields(reqs[1])[1], "/-/call") || reqs[2] != patch {
		t.Fatalf("first command: exit %d, requests %q", code, reqs)
	}
	// From then on a command is one request.
	if reqs, _, code = run(t, "bd-1", "--title", "New"); code != 0 || len(reqs) != 1 || reqs[0] != patch {
		t.Errorf("second command: exit %d, requests %q", code, reqs)
	}
	// A guard rides the same request.
	reqs, _, code = run(t, "bd-1", "--title", "New", "--if-status", "open")
	if code != 0 || len(reqs) != 1 || reqs[0] != `PATCH /bd-1?precondition=[{"field":["body","status"],"kind":"compare","op":"eq","value":"open"}] [{"op":"add","path":"/body/title","value":"New"}]` {
		t.Errorf("guarded command: exit %d, requests %q", code, reqs)
	}
	// A status change carries bd's own guard, and a 412 says which.
	reqs, stderr, code := run(t, "bd-1", "--status", "blocked")
	if code != bdpExitClientError || len(reqs) != 1 || !strings.Contains(reqs[0], `precondition=[{"field":["body","closedAt"],"kind":"missing"}]`) ||
		!strings.Contains(stderr, "only if it is not closed") {
		t.Errorf("status change on a closed issue: exit %d, requests %q, stderr %s", code, reqs, stderr)
	}
	// What no single request carries is refused before anything is sent.
	reqs, stderr, code = run(t, "bd-1", "--add-label", "x")
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(stderr, "updateResource") {
		t.Errorf("a label: exit %d, requests %q, stderr %s", code, reqs, stderr)
	}
	if reqs, stderr, code = run(t, "bd-1", "bd-2", "--title", "New"); code != bdpExitNotSupported || len(reqs) != 0 {
		t.Errorf("two ids: exit %d, requests %q, stderr %s", code, reqs, stderr)
	}
}

func TestRoutedProfileRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	const service = "http://bdp.example"
	if _, ok := loadRoutedProfile(service); ok {
		t.Fatal("a record before any was saved")
	}
	saveRoutedProfile(routedProfileRecord{
		Service: service,
		Core:    map[string]json.RawMessage{"get": json.RawMessage(`{"selector":true}`), "list": json.RawMessage(`{"sort":false}`)},
		Reflect: true,
		Members: []bdproute.Member{{Authority: bdproute.AuthorityStdlib, Name: "reflect"}, {Authority: bdproute.AuthorityIssue, Name: "closeIssue"}},
	})
	rec, ok := loadRoutedProfile(service)
	if !ok {
		t.Fatal("no record after saving one")
	}
	pr := rec.profile()
	if !pr.Advertises("get.selector") || pr.Advertises("list.sort") || pr.Model != bdproute.ModelIssue || !pr.HasOperation("closeIssue") {
		t.Errorf("the record does not rebuild the profile: %+v", pr)
	}
	if _, ok := loadRoutedProfile("http://other.example"); ok {
		t.Error("another service's record was loaded")
	}
	dropRoutedProfile(service)
	if _, ok := loadRoutedProfile(service); ok {
		t.Error("the record survived being dropped")
	}
}

// routedInput reads a parsed command line: aliases become their flags,
// client-only flags stay out of the request, and ids and the title come
// from the arguments.
func TestRoutedInput(t *testing.T) {
	parse := func(t *testing.T, command string, argv ...string) (*cobra.Command, []string) {
		t.Helper()
		cmd := &cobra.Command{Use: command}
		registerCommonIssueFlags(cmd)
		cmd.Flags().String("status", "", "")
		cmd.Flags().String("title", "", "")
		cmd.Flags().StringSlice("add-label", nil, "")
		cmd.Flags().StringArray("id", nil, "")
		cmd.Flags().String("from-file", "", "")
		cmd.Flags().Bool("allow-empty-description", false, "")
		cmd.Flags().Bool("long", false, "")
		if err := cmd.ParseFlags(argv); err != nil {
			t.Fatal(err)
		}
		return cmd, cmd.Flags().Args()
	}
	flagsOf := func(in bdproute.Input) string {
		var out []string
		for f, v := range in.Flags {
			out = append(out, f+"="+strings.Join(v, ","))
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}

	cmd, args := parse(t, "update", "bd-1", "--message", "the text", "--status", "closed", "--add-label", "a,b", "--allow-empty-description")
	in, plan, err := routedInput(cmd, "update", args)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(plan)
	if got := flagsOf(in); got != "add-label=a,b description=the text status=closed" {
		t.Errorf("update flags: %s", got)
	}
	if got := strings.Join(plan, " "); got != "add-label allow-empty-description description status" {
		t.Errorf("update plan flags: %s", got)
	}
	if len(in.IDs) != 1 || in.IDs[0] != "bd-1" {
		t.Errorf("update ids: %q", in.IDs)
	}

	cmd, args = parse(t, "create", "A title", "--design", "the design")
	in, plan, err = routedInput(cmd, "create", args)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(plan)
	if in.Title != "A title" || flagsOf(in) != "design=the design" || strings.Join(plan, " ") != "design title" {
		t.Errorf("create: title %q flags %s plan %q", in.Title, flagsOf(in), plan)
	}

	cmd, args = parse(t, "show", "bd-1", "--id", "bd--2", "--long")
	in, _, err = routedInput(cmd, "show", args)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(in.IDs, " ") != "bd-1 bd--2" || len(in.Flags) != 0 {
		t.Errorf("show: ids %q flags %s", in.IDs, flagsOf(in))
	}

	cmd, args = parse(t, "update")
	if _, _, err := routedInput(cmd, "update", args); err == nil || !strings.Contains(err.Error(), "needs an id") {
		t.Errorf("update with no id: %v", err)
	}
	cmd, args = parse(t, "list", "stray")
	if _, _, err := routedInput(cmd, "list", args); err == nil || !strings.Contains(err.Error(), "no arguments") {
		t.Errorf("list with an argument: %v", err)
	}
}
