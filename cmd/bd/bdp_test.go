package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// TestBDPSelectorBuildsTheSelectForm: --select and the --include, --omit and
// --expand flags merge into one selector, nil when none is given, and a
// pointer that is not one is refused before anything is sent.
func TestBDPSelectorBuildsTheSelectForm(t *testing.T) {
	if sel, err := bdpSelector("", nil, nil, nil); err != nil || sel != nil {
		t.Errorf("no selector flags = %+v, %v; want nil", sel, err)
	}
	sel, err := bdpSelector(`{"include":["/body/a"],"expand":["owner"]}`, []string{"/body/b"}, []string{"/body/a/x"}, nil)
	if err != nil {
		t.Fatalf("bdpSelector: %v", err)
	}
	want := &bdpSelection{Include: []string{"/body/a", "/body/b"}, Omit: []string{"/body/a/x"}, Expand: []string{"owner"}}
	if !reflect.DeepEqual(sel, want) {
		t.Errorf("selector = %+v, want %+v", sel, want)
	}
	for _, bad := range []struct {
		sel                   string
		include, omit, expand []string
	}{
		{sel: `{"incl":["/a"]}`},
		{sel: `not json`},
		{include: []string{"body/title"}},
		{omit: []string{""}},
		{expand: []string{""}},
	} {
		if _, err := bdpSelector(bad.sel, bad.include, bad.omit, bad.expand); err == nil {
			t.Errorf("bdpSelector(%q, %v, %v, %v) was accepted", bad.sel, bad.include, bad.omit, bad.expand)
		}
	}
}

// TestBDPSelectionProjects: include keeps id, type and the named subtrees;
// omit drops subtrees but never id or type; a pointer naming nothing is
// skipped; RFC 6901 escapes are read.
func TestBDPSelectionProjects(t *testing.T) {
	rep := func() map[string]any {
		var m map[string]any
		_ = json.Unmarshal([]byte(`{"id":{"id":"a/b"},"type":"t","metadata":{"m":1},"body":{"title":"x","status":"open","a/b":2,"tags":["p","q"],"nested":{"k":1,"l":2}}}`), &m)
		return m
	}
	cases := []struct {
		name string
		sel  bdpSelection
		want string
	}{
		{"include", bdpSelection{Include: []string{"/body/title", "/body/nested/k", "/body/missing"}},
			`{"body":{"nested":{"k":1},"title":"x"},"id":{"id":"a/b"},"type":"t"}`},
		{"include escaped", bdpSelection{Include: []string{"/body/a~1b"}},
			`{"body":{"a/b":2},"id":{"id":"a/b"},"type":"t"}`},
		{"omit", bdpSelection{Omit: []string{"/metadata", "/body/tags/0", "/id", "/type", "/nope"}},
			`{"body":{"a/b":2,"nested":{"k":1,"l":2},"status":"open","tags":["q"],"title":"x"},"id":{"id":"a/b"},"type":"t"}`},
		{"include then omit", bdpSelection{Include: []string{"/body/nested"}, Omit: []string{"/body/nested/l"}},
			`{"body":{"nested":{"k":1}},"id":{"id":"a/b"},"type":"t"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := json.Marshal(tc.sel.project(rep()))
			if string(got) != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}

	page, err := (&bdpSelection{Include: []string{"/body/title"}}).projectPage(json.RawMessage(`{"items":[` + mustJSON(t, rep()) + `],"cursor":"c","head":false}`))
	if err != nil {
		t.Fatalf("projectPage: %v", err)
	}
	if want := `{"cursor":"c","head":false,"items":[{"body":{"title":"x"},"id":{"id":"a/b"},"type":"t"}]}`; string(page) != want {
		t.Errorf("projectPage = %s, want %s", page, want)
	}
}

// TestBDPPageTable: text mode shows the id and each summary column some item
// fills (bdp-cli.md §5.1), then how many were shown and the cursor.
func TestBDPPageTable(t *testing.T) {
	var buf bytes.Buffer
	err := bdpPrint(&buf, "text", json.RawMessage(`{"items":[
		{"id":{"id":"issues/a"},"type":"t","body":{"title":"First","priority":2}},
		{"id":{"id":"archive"},"type":"t","body":{"name":"Second\nline"}}
	],"cursor":"next1","head":false}`), true)
	if err != nil {
		t.Fatalf("bdpPrint: %v", err)
	}
	want := "ID        TITLE        PRIORITY\n" +
		"issues/a  First        2\n" +
		"archive   Second line  -\n" +
		"\n(2 shown; more remain: --cursor next1)\n"
	if buf.String() != want {
		t.Errorf("table:\n%s\nwant:\n%s", buf.String(), want)
	}

	buf.Reset()
	if err := bdpPrint(&buf, "text", json.RawMessage(`{"items":[],"head":true}`), true); err != nil {
		t.Fatalf("bdpPrint: %v", err)
	}
	if want := "ID\n\n(0 shown)\n"; buf.String() != want {
		t.Errorf("empty table = %q, want %q", buf.String(), want)
	}

	buf.Reset()
	if err := bdpPrint(&buf, "raw", json.RawMessage("{\n  \"items\": []\n}"), true); err != nil || buf.String() != "{\"items\":[]}\n" {
		t.Errorf("raw = %q, %v", buf.String(), err)
	}
}

// TestBDPProblemExitStatus: a refusal exits by bdp-cli.md §10, and its
// Problem is printed.
func TestBDPProblemExitStatus(t *testing.T) {
	for _, tc := range []struct {
		status  int
		problem string
		want    int
	}{
		{405, `{"code":"capability-not-supported","status":405}`, bdpExitNotSupported},
		{404, `{"code":"resource-not-found","status":404}`, bdpExitClientError},
		{400, `{"code":"invalid-parameter","status":400}`, bdpExitClientError},
		{503, `{"code":"unavailable","status":503}`, bdpExitOther},
	} {
		var buf bytes.Buffer
		err := bdpReportProblem(&buf, "raw", "list", "http://svc", tc.status, json.RawMessage(tc.problem))
		code, ok := exitCodeFromError(err)
		if !ok || code != tc.want {
			t.Errorf("%d %s: exit %d (%v), want %d", tc.status, tc.problem, code, err, tc.want)
		}
		if strings.TrimSpace(buf.String()) != tc.problem {
			t.Errorf("printed %q, want the problem", buf.String())
		}
	}
}

// TestBDPListAgainstAService runs bd bdp list against a stand-in service:
// only enumerate (and, for a selector, the capabilities) goes on the wire, the
// selector rides as `select` when the service advertises one and is applied
// by bd when it does not, and --expand without the service's selector is
// refused before list is sent.
func TestBDPListAgainstAService(t *testing.T) {
	const page = `{"items":[{"id":{"id":"a/b"},"type":"t","body":{"title":"x","status":"open"}}],"head":true}`
	// morePage is a first answer with more: the channel holds every match,
	// and the cursor is just after its one item (gastownhall/bdp#819).
	const morePage = `{"items":[{"id":{"id":"a/b"},"type":"t","body":{"title":"x"}}],"channel":{"id":"sys/channels/c9"},"cursor":"p1"}`
	const pulledPage = `{"items":[{"id":{"id":"a/c"},"type":"t","body":{"title":"y"}}]}`
	serve := func(selector bool) (*httptest.Server, *[]string) {
		var seen []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = append(seen, r.Method+" "+r.URL.RequestURI())
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sys/capabilities":
				_, _ = io.WriteString(w, `{"id":{"id":"sys/capabilities"},"type":"capabilities","body":{"core":{"get":{},"enumerate":{"conditions":[],"selector":`+map[bool]string{true: "true", false: "false"}[selector]+`,"sort":false,"compactFilter":false}}}}`)
			case "/-/enumerate":
				if r.URL.Query().Get("limit") == "1" {
					_, _ = io.WriteString(w, morePage)
					return
				}
				_, _ = io.WriteString(w, page)
			case "/sys/channels/c9/-/pull":
				_, _ = io.WriteString(w, pulledPage)
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"code":"resource-not-found","status":404}`)
			}
		}))
		t.Cleanup(srv.Close)
		return srv, &seen
	}
	run := func(t *testing.T, scope string, args ...string) (string, int) {
		t.Helper()
		bdpScopeFlag = scope
		bdpSetOutputModeForTest(t, "raw")
		bdpListWhere, bdpListLimit, bdpListCursor, bdpListSelect = "", 0, "", ""
		bdpListInclude, bdpListOmit, bdpListExpand = nil, nil, nil
		t.Cleanup(func() {
			bdpScopeFlag = ""
			bdpListWhere, bdpListLimit, bdpListCursor, bdpListSelect = "", 0, "", ""
			bdpListInclude, bdpListOmit, bdpListExpand = nil, nil, nil
		})
		for i := 0; i+1 < len(args); i += 2 {
			switch args[i] {
			case "--include":
				bdpListInclude = append(bdpListInclude, args[i+1])
			case "--expand":
				bdpListExpand = append(bdpListExpand, args[i+1])
			case "--where":
				bdpListWhere = args[i+1]
			case "--cursor":
				bdpListCursor = args[i+1]
			case "--limit":
				bdpListLimit, _ = strconv.Atoi(args[i+1])
			}
		}
		var runErr error
		out := captureStdout(t, func() error {
			runErr = bdpListCmd.RunE(bdpListCmd, nil)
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

	t.Run("plain", func(t *testing.T) {
		srv, seen := serve(true)
		out, code := run(t, srv.URL, "--where", `[{"kind":"has","field":["title"]}]`)
		if code != 0 || strings.TrimSpace(out) != page {
			t.Errorf("exit %d, out %s", code, out)
		}
		var lists []string
		for _, s := range *seen {
			if strings.HasPrefix(s, "GET /-/enumerate") {
				lists = append(lists, s)
			} else if s != "GET /" {
				t.Errorf("sent %s, which is not enumerate or discovery", s)
			}
		}
		if len(lists) != 1 || !strings.Contains(lists[0], "where="+url.QueryEscape(`[{"kind":"has","field":["title"]}]`)) {
			t.Errorf("list requests = %v", lists)
		}
	})

	t.Run("service selector", func(t *testing.T) {
		srv, seen := serve(true)
		if _, code := run(t, srv.URL, "--include", "/body/title"); code != 0 {
			t.Fatalf("exit %d", code)
		}
		last := (*seen)[len(*seen)-1]
		if !strings.Contains(last, "select="+url.QueryEscape(`{"include":["/body/title"]}`)) {
			t.Errorf("list sent %s, want the select parameter", last)
		}
	})

	t.Run("client selector", func(t *testing.T) {
		srv, seen := serve(false)
		out, code := run(t, srv.URL, "--include", "/body/title")
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		if strings.Contains((*seen)[len(*seen)-1], "select=") {
			t.Errorf("sent a selector the service does not advertise: %s", (*seen)[len(*seen)-1])
		}
		if want := `{"head":true,"items":[{"body":{"title":"x"},"id":{"id":"a/b"},"type":"t"}]}`; strings.TrimSpace(out) != want {
			t.Errorf("out %s, want %s", out, want)
		}
	})

	t.Run("expand needs the service", func(t *testing.T) {
		srv, seen := serve(false)
		if _, code := run(t, srv.URL, "--expand", "owner"); code != bdpExitLocal {
			t.Errorf("exit %d, want %d", code, bdpExitLocal)
		}
		for _, s := range *seen {
			if strings.HasPrefix(s, "GET /-/enumerate") {
				t.Errorf("enumerate was sent: %s", s)
			}
		}
	})

	t.Run("more remain: one cursor continues with a pull of the channel", func(t *testing.T) {
		srv, seen := serve(true)
		// The page is the service's, with bd's cursor, which holds the
		// channel and the position, in place of the service's own.
		cursor := bdproute.EncodeResume("sys/channels/c9", "p1")
		out, code := run(t, srv.URL, "--limit", "1")
		if want := strings.Replace(morePage, `"cursor":"p1"`, `"cursor":"`+cursor+`"`, 1); code != 0 || strings.TrimSpace(out) != want {
			t.Fatalf("exit %d, out %s, want %s", code, out, want)
		}
		out, code = run(t, srv.URL, "--cursor", cursor)
		if code != 0 || strings.TrimSpace(out) != pulledPage {
			t.Errorf("exit %d, out %s, want %s", code, out, pulledPage)
		}
		if last := (*seen)[len(*seen)-1]; last != "GET /sys/channels/c9/-/pull?after=p1" {
			t.Errorf("the next page sent %s, want the pull after the cursor", last)
		}
	})

	t.Run("bad scope", func(t *testing.T) {
		if _, code := run(t, "ftp://x"); code != bdpExitLocal {
			t.Errorf("exit %d, want %d", code, bdpExitLocal)
		}
	})
}

// The markdown mode prints an answer as markdown: a page as a table with a
// line that says how many it holds, one resource as a document. A reference
// into the scope the command dialed prints as its id alone.
func TestBDPPrintMarkdown(t *testing.T) {
	prev := bdpAnswerScope
	bdpAnswerScope = "https://example.test"
	t.Cleanup(func() { bdpAnswerScope = prev })

	var buf bytes.Buffer
	err := bdpPrint(&buf, "markdown", json.RawMessage(`{"items":[
		{"id":{"id":"bd-1","rev":"r1"},"type":"issue/task","body":{"title":"Write rows","status":"open"}},
		{"id":{"id":"notes/hi"},"type":"note","body":{"name":"Hello"}}],"cursor":"c1"}`), true)
	const page = "| id         | type       | title      | status |\n" +
		"| ---------- | ---------- | ---------- | ------ |\n" +
		"| `bd-1`     | issue/task | Write rows | open   |\n" +
		"| `notes/hi` | note       | Hello      |        |\n\n" +
		"2 shown. More remain: `--cursor c1`\n"
	if err != nil || buf.String() != page {
		t.Errorf("a page (err = %v):\n%s\nwant:\n%s", err, buf.String(), page)
	}

	buf.Reset()
	err = bdpPrint(&buf, "markdown", json.RawMessage(`{"id":{"scope":"https://example.test/","id":"a"},"type":"note",
		"body":{"name":"A","next":{"scope":"https://example.test/","id":"b"},"tags":[{"k":"x","n":1},{"k":"y"}]}}`), false)
	const one = "# A\n\n`a` · note\n\n- **next:** `b`\n\n## tags\n\n| k   | n   |\n| --- | --- |\n| x   | 1   |\n| y   |     |\n"
	if err != nil || buf.String() != one {
		t.Errorf("one resource (err = %v):\n%s\nwant:\n%s", err, buf.String(), one)
	}
}

// TestBDPProblemExit: every command maps a service's Problem to its exit
// status the same way (bdp-cli.md §10): 3 on the code
// capability-not-supported at whatever status, 4 for any other 4xx, 5 for
// the rest. The status alone never gives 3.
func TestBDPProblemExit(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		problem string
		want    int
	}{
		{"capability-not-supported at 405", 405, `{"code":"capability-not-supported","status":405}`, bdpExitNotSupported},
		{"capability-not-supported at 501", 501, `{"code":"capability-not-supported","status":501}`, bdpExitNotSupported},
		{"capability-not-supported at 400", 400, `{"code":"capability-not-supported"}`, bdpExitNotSupported},
		{"bare 501", 501, `{"title":"Not Implemented"}`, bdpExitOther},
		{"501 with no body", 501, ``, bdpExitOther},
		{"404 with no code", 404, `{"title":"Not Found"}`, bdpExitClientError},
		{"405 with no code", 405, `{"title":"Method Not Allowed"}`, bdpExitClientError},
		{"404 resource-not-found", 404, `{"code":"resource-not-found","status":404}`, bdpExitClientError},
		{"409 conflict", 409, `{"code":"conflict"}`, bdpExitClientError},
		{"500", 500, `{"code":"internal","status":500}`, bdpExitOther},
		{"503 with no code", 503, `{}`, bdpExitOther},
		{"no status: the problem's own", 0, `{"code":"invalid-parameter","status":400}`, bdpExitClientError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := bdpProblemExit(tc.status, json.RawMessage(tc.problem)); got != tc.want {
				t.Errorf("bdpProblemExit(%d, %s) = %d, want %d", tc.status, tc.problem, got, tc.want)
			}
			var p struct {
				Code string `json:"code"`
			}
			_ = json.Unmarshal([]byte(tc.problem), &p)
			if tc.status == 0 {
				return
			}
			pe := &wire.ProblemError{Status: tc.status, Code: p.Code}
			if got := bdpProblemErrorExit(pe); got != tc.want {
				t.Errorf("bdpProblemErrorExit(%d, %q) = %d, want %d", tc.status, p.Code, got, tc.want)
			}
		})
	}
}

// TestBDPOutcomeExit: a call's Outcome exits by its kind (bdp-cli.md §10),
// a fault as its Problem does.
func TestBDPOutcomeExit(t *testing.T) {
	cases := []struct {
		status  int
		outcome string
		want    int
	}{
		{200, `{"kind":"success","value":1}`, 0},
		{200, `{"kind":"canceled","reason":"asked"}`, 0},
		{409, `{"kind":"failure","error":{"code":"conflict"}}`, bdpExitClientError},
		{404, `{"kind":"fault","problem":{"code":"resource-not-found","status":404}}`, bdpExitClientError},
		{405, `{"kind":"fault","problem":{"code":"capability-not-supported","status":405}}`, bdpExitNotSupported},
		{501, `{"kind":"fault","problem":{"status":501}}`, bdpExitOther},
		{500, `{"kind":"fault","problem":{"code":"internal"}}`, bdpExitOther},
		{200, `{"kind":"something-new"}`, bdpExitOther},
	}
	for _, tc := range cases {
		if got := bdpOutcomeExit(tc.status, json.RawMessage(tc.outcome)); got != tc.want {
			t.Errorf("bdpOutcomeExit(%d, %s) = %d, want %d", tc.status, tc.outcome, got, tc.want)
		}
	}
}
