package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/types"
)

func TestAsdesiredMissingNeedsReply(t *testing.T) {
	svc := newGenericService(t, `{"call":{}}`, nil)
	conn, err := httpclient.Dial(svc.target, httpclient.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ws := bdpWorkspace{command: desiredDepRemove, conn: conn, serverURL: svc.target.String()}
	const missing = `{"code":"resource-not-found","status":404}`
	for _, tc := range []struct {
		body string
		gone bool
	}{
		{missing, false},
		{`{"outcome":{"kind":"fault","problem":` + missing + `}}`, true},
	} {
		svc.answers(404, tc.body)
		var gone bool
		_, _, _, code := svc.run(true, func() (bool, error) {
			var err error
			gone, err = ws.callOp(context.Background(), desiredDepRemove, nil, nil, allowMissingInReply)
			return true, err
		})
		if gone != tc.gone || (code == 0) != tc.gone {
			t.Fatalf("answer %s: gone=%v exit=%d", tc.body, gone, code)
		}
	}
}

// genericService stands in for the native BDP service a workspace is
// connected to. It keeps every request it is sent as one line: the method,
// the path as sent, the decoded query and the body.
type genericService struct {
	t       *testing.T
	target  httpclient.Target
	service string
	got     []string
	// ifMatch is the If-Match header of each request in got.
	ifMatch []string
	// core is what the service says it offers when it is asked.
	core string
	// answer answers every request that is not a discovery read.
	answer func(method, path, query string) (status int, body string)
}

// newGenericService starts the service and connects the test's workspace
// to it. core and members are what bd has on record about it, as read just
// now; core is also what the service answers when asked again.
func newGenericService(t *testing.T, core string, members []bdproute.Member) *genericService {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)

	svc := &genericService{t: t, core: core}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, _ := url.QueryUnescape(r.URL.RawQuery)
		b, _ := io.ReadAll(r.Body)
		// A call carries a fresh idempotency key each time; it is not part
		// of what the command says.
		var call map[string]json.RawMessage
		if strings.HasSuffix(r.URL.Path, "/-/call") && json.Unmarshal(b, &call) == nil {
			b, _ = json.Marshal(map[string]json.RawMessage{"arguments": call["arguments"]})
		}
		line := r.Method + " " + r.URL.EscapedPath()
		if q != "" {
			line += "?" + q
		}
		if len(b) > 0 {
			line += " " + string(b)
		}
		// A read of the live stream is told from a page read by its
		// transport.
		sse := r.Header.Get("Accept") == "text/event-stream"
		if sse {
			line += " (sse)"
		}
		svc.got = append(svc.got, line)
		svc.ifMatch = append(svc.ifMatch, r.Header.Get("If-Match"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/sys/capabilities":
			_, _ = io.WriteString(w, `{"id":{"id":"sys/capabilities"},"type":"capabilities","body":{"core":`+svc.core+`}}`)
		case strings.HasSuffix(r.URL.Path, "/stdlib/reflect/-/call"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":"resource-not-found","status":404}`)
		default:
			status, body := http.StatusOK, `{"id":"x","rev":"r1"}`
			if svc.answer != nil {
				status, body = svc.answer(r.Method, r.URL.Path, q)
			}
			if sse && status == http.StatusOK {
				w.Header().Set("Content-Type", "text/event-stream")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	svc.target = httpclient.Target{BaseURL: base, Protocol: "bdp", V0NotOffered: true}
	svc.service = svc.target.String()

	old := bdpNativeTarget
	bdpNativeTarget = func() (httpclient.Target, bool) { return svc.target, true }
	t.Cleanup(func() { bdpNativeTarget = old })

	svc.record(core, members, time.Now())
	return svc
}

// record stores what bd knows about the service, as read at the time at.
func (svc *genericService) record(core string, members []bdproute.Member, at time.Time) {
	svc.t.Helper()
	rec := routedProfileRecord{Service: svc.service, RecordedAt: at.UTC().Format(time.RFC3339), Reflect: members != nil, Members: members}
	if err := json.Unmarshal([]byte(core), &rec.Core); err != nil {
		svc.t.Fatal(err)
	}
	saveRoutedProfile(rec)
}

// answers makes the service answer every request with status and body.
func (svc *genericService) answers(status int, body string) {
	svc.answer = func(string, string, string) (int, string) { return status, body }
}

// run runs one command against the service. It returns the requests the
// command sent, what it printed and its exit code.
func (svc *genericService) run(jsonOut bool, fn func() (bool, error)) (reqs []string, stdout, stderr string, code int) {
	t := svc.t
	t.Helper()
	svc.got, svc.ifMatch = nil, nil
	oldJSON := jsonOutput
	jsonOutput = jsonOut
	defer func() { jsonOutput = oldJSON }()
	// captureStdout holds the lock captureStderr would take, so stderr
	// goes to a file for the length of the call.
	errFile, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	var runErr error
	var handled bool
	stdout = captureStdout(t, func() error {
		old := os.Stderr
		os.Stderr = errFile
		defer func() { os.Stderr = old }()
		handled, runErr = fn()
		return nil
	})
	_ = errFile.Close()
	raw, _ := os.ReadFile(errFile.Name())
	if !handled {
		t.Fatalf("the command was not sent to the BDP service")
	}
	if runErr != nil {
		c, ok := exitCodeFromError(runErr)
		if !ok {
			t.Fatalf("err %v is not an exit code", runErr)
		}
		code = c
	}
	return svc.got, stdout, string(raw), code
}

// expectOne fails unless the command sent exactly the request want and
// exited with code.
func expectOne(t *testing.T, name string, reqs []string, code int, want string, wantCode int) {
	t.Helper()
	if code != wantCode || len(reqs) != 1 || reqs[0] != want {
		t.Errorf("%s: exit %d, want %d; requests\n got %q\nwant [%q]", name, code, wantCode, reqs, want)
	}
}

const (
	stdlibAuthority = bdproute.AuthorityStdlib
	memoryAuthority = "https://github.com/gastownhall/bdp/blob/main/specs/src/packages/memory/memory.lumen.md"
)

var ctxGeneric = context.Background()

// bd kv on a service that offers only Core's primitives: each command is
// one request at the entry's id, and prints as it does natively.
func TestGenericKVOnPrimitives(t *testing.T) {
	svc := newGenericService(t, `{"get":{},"put":{},"delete":{},"list":{"conditions":["compare","isType"]}}`, nil)

	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpKVSet(ctxGeneric, "color", "blue") })
	expectOne(t, "set", reqs, code, `PUT /kv/color {"body":{"value":"blue"},"type":"stdlib/KvEntry"}`, 0)
	if out != "Set color = blue\n" {
		t.Errorf("set printed %q", out)
	}

	svc.answers(200, `{"id":{"id":"kv/color","rev":"r1"},"type":"stdlib/KvEntry","body":{"value":"blue"}}`)
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpKVGet(ctxGeneric, "color") })
	expectOne(t, "get", reqs, code, `GET /kv/color`, 0)
	if out != "blue\n" {
		t.Errorf("get printed %q", out)
	}
	_, out, _, _ = svc.run(true, func() (bool, error) { return bdpKVGet(ctxGeneric, "color") })
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["key"] != "color" || got["value"] != "blue" || got["found"] != true {
		t.Errorf("get --json printed %s", out)
	}

	svc.answers(404, `{"code":"resource-not-found","status":404}`)
	reqs, out, errOut, code := svc.run(false, func() (bool, error) { return bdpKVGet(ctxGeneric, "none") })
	expectOne(t, "get of a key not set", reqs, code, `GET /kv/none`, 1)
	if out != "" || !strings.Contains(errOut, "none (not set)") {
		t.Errorf("get of a key not set printed %q and %q", out, errOut)
	}
	// Clearing writes the empty value, which is "not set": a delete would
	// spend the id for good on a service that keeps revisions.
	svc.answers(200, `{"id":"kv/none"}`)
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpKVClear(ctxGeneric, "none") })
	expectOne(t, "clear", reqs, code, `PUT /kv/none {"body":{"value":""},"type":"stdlib/KvEntry"}`, 0)
	if out != "Cleared none\n" {
		t.Errorf("clear printed %q", out)
	}

	// The list is read to its end: the filter goes on the first request
	// only, and the cursor carries it from there.
	svc.answer = func(_, _, query string) (int, string) {
		if strings.Contains(query, "after=") {
			return 200, `{"items":[{"id":{"id":"kv/app.b"},"type":"stdlib/KvEntry","body":{"value":"2"}},
				{"id":{"id":"kv/app.cleared"},"type":"stdlib/KvEntry","body":{"value":""}}],"head":true}`
		}
		return 200, `{"items":[{"id":{"id":"kv/app.a"},"type":"stdlib/KvEntry","body":{"value":"1"}},
			{"id":{"id":"kv/other"},"type":"stdlib/KvEntry","body":{"value":"9"}}],"cursor":"c2"}`
	}
	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpKVList(ctxGeneric, "app.") })
	if code != 0 || len(reqs) != 2 ||
		reqs[0] != `GET /-/list?where=[{"exact":false,"kind":"isType","type":"stdlib/KvEntry"}]` || reqs[1] != `GET /-/list?after=c2` {
		t.Errorf("list: exit %d, requests %q", code, reqs)
	}
	var pairs map[string]any
	if err := json.Unmarshal([]byte(out), &pairs); err != nil || pairs["app.a"] != "1" || pairs["app.b"] != "2" || pairs["other"] != nil || pairs["app.cleared"] != nil {
		t.Errorf("list --prefix app. --json printed %s", out)
	}

	// A key that cannot be an id is refused before anything is sent.
	reqs, _, _, code = svc.run(false, func() (bool, error) { return bdpKVSet(ctxGeneric, "a//b", "v") })
	if code != bdpExitLocal || len(reqs) != 0 {
		t.Errorf("a key with an empty segment: exit %d, requests %q", code, reqs)
	}
}

// Where the service reflects the standard library's kv family, bd kv is
// the operation's call and not the primitive.
func TestGenericKVOnOperations(t *testing.T) {
	members := []bdproute.Member{
		{Authority: stdlibAuthority, Name: "kv/get"}, {Authority: stdlibAuthority, Name: "kv/set"},
		{Authority: stdlibAuthority, Name: "kv/clear"}, {Authority: stdlibAuthority, Name: "kv/list"},
	}
	svc := newGenericService(t, `{"call":{},"get":{},"put":{},"delete":{},"list":{"conditions":["compare","isType"]}}`, members)

	svc.answers(200, `{"outcome":{"kind":"success","value":{"key":"color","value":"blue"}}}`)
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpKVGet(ctxGeneric, "color") })
	expectOne(t, "get", reqs, code, `POST /sys/packages/stdlib/kv/get/-/call {"arguments":[{"name":"key","value":"color"}]}`, 0)
	if out != "blue\n" {
		t.Errorf("get printed %q", out)
	}
	// The operation says a key is not set the way get says a resource is
	// not there. That is "not set", not "no such operation".
	for _, gone := range []struct {
		status int
		body   string
	}{
		{404, `{"code":"resource-not-found","status":404}`},
		{410, `{"code":"resource-erased","status":410}`},
	} {
		svc.answers(gone.status, gone.body)
		reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpKVGet(ctxGeneric, "none") })
		if code != 1 || len(reqs) != 1 || !strings.Contains(errOut, "none (not set)") {
			t.Errorf("get of a key not set, answered %d: exit %d, %d requests, stderr %q", gone.status, code, len(reqs), errOut)
		}
	}
	// A write the service refuses as removed is a refusal, not a success.
	svc.answers(410, `{"code":"resource-erased","status":410}`)
	_, out, _, code = svc.run(false, func() (bool, error) { return bdpKVSet(ctxGeneric, "color", "blue") })
	if code != bdpExitClientError || strings.Contains(out, "Set color") {
		t.Errorf("set refused as removed: exit %d, printed %q", code, out)
	}
	svc.answers(200, `{"outcome":{"kind":"success","value":{"key":"color","value":"blue"}}}`)
	reqs, _, _, code = svc.run(false, func() (bool, error) { return bdpKVSet(ctxGeneric, "color", "blue") })
	expectOne(t, "set", reqs, code, `POST /sys/packages/stdlib/kv/set/-/call {"arguments":[{"name":"key","value":"color"},{"name":"value","value":"blue"}]}`, 0)
	reqs, _, _, code = svc.run(false, func() (bool, error) { return bdpKVClear(ctxGeneric, "color") })
	expectOne(t, "clear", reqs, code, `POST /sys/packages/stdlib/kv/clear/-/call {"arguments":[{"name":"key","value":"color"}]}`, 0)

	svc.answers(200, `{"outcome":{"kind":"success","value":[{"key":"app.a","value":"1"},{"key":"zed","value":"2"}]}}`)
	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpKVList(ctxGeneric, "app.") })
	expectOne(t, "list", reqs, code, `POST /sys/packages/stdlib/kv/list/-/call {"arguments":[{"name":"prefix","value":"app."}]}`, 0)
	if !strings.Contains(out, `"app.a": "1"`) || strings.Contains(out, "zed") {
		t.Errorf("list --prefix app. --json printed %s", out)
	}
}

// bd remember, recall, memories and forget on Core's primitives: a memory
// is the resource at its key.
func TestGenericMemoryOnPrimitives(t *testing.T) {
	const core = `{"get":{},"put":{},"delete":{"precondition":true},"list":{"conditions":["compare","isType","has"]}}`
	svc := newGenericService(t, core, nil)
	oldKey, oldForce := memoryKeyFlag, memoryForceFlag
	t.Cleanup(func() { memoryKeyFlag, memoryForceFlag = oldKey, oldForce })

	memoryKeyFlag = "gate"
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpRemember(ctxGeneric, "Always run the gate\nbefore a merge") })
	expectOne(t, "remember", reqs, code, `PUT /gate {"body":{"body":"Always run the gate\nbefore a merge","title":"Always run the gate"},"type":"memory/Memory"}`, 0)
	if !strings.HasPrefix(out, "Remembered [gate]: Always run the gate") {
		t.Errorf("remember printed %q", out)
	}

	// A bare key with no --key reads the memory: one get.
	memoryKeyFlag = ""
	const memory = `{"id":{"id":"gate","rev":"r1"},"type":"memory/Memory","body":{"title":"Always run the gate","body":"Always run the gate first"}}`
	svc.answers(200, memory)
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpRemember(ctxGeneric, "gate") })
	expectOne(t, "remember with a bare key", reqs, code, `GET /gate`, 0)
	if !strings.Contains(out, "Always run the gate first") {
		t.Errorf("remember with a bare key printed %q", out)
	}

	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpRecall(ctxGeneric, "gate") })
	expectOne(t, "recall", reqs, code, `GET /gate`, 0)
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["key"] != "gate" || got["value"] != "Always run the gate first" || got["found"] != true {
		t.Errorf("recall --json printed %s", out)
	}
	// What is at the key but is not a memory is not recalled.
	svc.answers(200, `{"id":{"id":"gate","rev":"r1"},"type":"issue/bug","body":{"title":"T","body":"not a memory"}}`)
	reqs, out, errOut, code := svc.run(false, func() (bool, error) { return bdpRecall(ctxGeneric, "gate") })
	expectOne(t, "recall of another type", reqs, code, `GET /gate`, 1)
	if out != "" || !strings.Contains(errOut, `No memory with key "gate"`) {
		t.Errorf("recall of another type printed %q and %q", out, errOut)
	}

	// The search is bd's own, applied to the whole list.
	svc.answers(200, `{"items":[`+memory+`,{"id":{"id":"dolt"},"type":"memory/Memory","body":{"title":"x","body":"Dolt hides phantoms"}}],"head":true}`)
	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpMemories(ctxGeneric, "GATE") })
	expectOne(t, "memories", reqs, code, `GET /-/list?where=[{"exact":false,"kind":"isType","type":"memory/Memory"}]`, 0)
	if !strings.Contains(out, `"gate": "Always run the gate first"`) || strings.Contains(out, "dolt") {
		t.Errorf("memories GATE --json printed %s", out)
	}

	// Forget deletes only a live memory: the guard rides the request.
	svc.answers(200, `{"rev":"r9","cascaded":[],"dryRun":false}`)
	const forget = `DELETE /gate?precondition=[{"exact":false,"kind":"isType","type":"memory/Memory"},{"field":["body","body"],"kind":"has"}]`
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpForget(ctxGeneric, "gate") })
	expectOne(t, "forget", reqs, code, forget, 0)
	if !strings.HasPrefix(out, "Forgot [gate]") {
		t.Errorf("forget printed %q", out)
	}
	for _, miss := range []int{404, 412} {
		svc.answers(miss, `{"code":"x","status":400}`)
		reqs, _, errOut, code = svc.run(false, func() (bool, error) { return bdpForget(ctxGeneric, "gate") })
		expectOne(t, "forget of no memory", reqs, code, forget, 1)
		if !strings.Contains(errOut, `No memory with key "gate"`) {
			t.Errorf("forget answered %d printed %q", miss, errOut)
		}
	}

	// A service that cannot take the guard is refused: a key is an id, and
	// an unguarded delete would take whatever else has it.
	svc.record(`{"get":{},"put":{},"delete":{},"list":{"conditions":["compare","isType"]}}`, nil, time.Now())
	reqs, _, errOut, code = svc.run(false, func() (bool, error) { return bdpForget(ctxGeneric, "gate") })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "memory/forget") {
		t.Errorf("forget with no guard: exit %d, requests %q, stderr %s", code, reqs, errOut)
	}
}

// Where the service reflects the memory package's operations, the memory
// commands are their calls.
func TestGenericMemoryOnOperations(t *testing.T) {
	members := []bdproute.Member{
		{Authority: memoryAuthority, Name: "remember"}, {Authority: memoryAuthority, Name: "recall"},
		{Authority: memoryAuthority, Name: "forget"}, {Authority: memoryAuthority, Name: "memories"},
	}
	svc := newGenericService(t, `{"call":{},"get":{},"put":{},"delete":{},"list":{"conditions":["compare","isType"]}}`, members)
	oldKey := memoryKeyFlag
	t.Cleanup(func() { memoryKeyFlag = oldKey })

	memoryKeyFlag = "gate"
	svc.answers(200, `{"outcome":{"kind":"success","value":{"id":"gate","rev":"r1"}}}`)
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpRemember(ctxGeneric, "Always run the gate") })
	expectOne(t, "remember", reqs, code, `POST /sys/packages/memory/remember/-/call {"arguments":[{"name":"title","value":"Always run the gate"},{"name":"key","value":"gate"},{"name":"body","value":"Always run the gate"}]}`, 0)
	if !strings.HasPrefix(out, "Remembered [gate]") {
		t.Errorf("remember printed %q", out)
	}
	svc.answers(200, `{"outcome":{"kind":"success","value":{"title":"t","body":"Always run the gate"}}}`)
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpRecall(ctxGeneric, "gate") })
	expectOne(t, "recall", reqs, code, `POST /sys/packages/memory/recall/-/call {"arguments":[{"name":"key","value":"gate"}]}`, 0)
	if out != "Always run the gate\n" {
		t.Errorf("recall printed %q", out)
	}
	svc.answers(200, `{"outcome":{"kind":"success","value":null}}`)
	reqs, _, _, code = svc.run(false, func() (bool, error) { return bdpForget(ctxGeneric, "gate") })
	expectOne(t, "forget", reqs, code, `POST /sys/packages/memory/forget/-/call {"arguments":[{"name":"key","value":"gate"}]}`, 0)
}

// bd comments, bd comment and bd comments add: a comment is a
// stdlib/Comment that points at the issue.
func TestGenericComments(t *testing.T) {
	svc := newGenericService(t, `{"create":{},"list":{"conditions":["compare","isType"]}}`, nil)

	svc.answers(200, `{"items":[
		{"id":{"id":"c-2"},"type":"stdlib/Comment","body":{"target":{"id":"bd-1"},"body":"second"},"createdAt":"2026-12-10T02:00:00Z",
		 "provenance":{"principals":[{"id":"urn:user:bo","displayName":"Bo"}],"committedAt":"2026-12-10T02:00:00Z"}},
		{"id":{"id":"c-1"},"type":"stdlib/Comment","body":{"target":{"id":"bd-1"},"body":"first"},"createdAt":"2026-12-10T01:02:00Z",
		 "provenance":{"principals":[{"id":"urn:user:al"}],"committedAt":"2026-12-10T01:02:00Z"}}],"head":true}`)
	const list = `GET /-/list?where=[{"exact":false,"kind":"isType","type":"stdlib/Comment"},{"field":["body","target","id"],"kind":"compare","op":"eq","value":"bd-1"}]`
	reqs, out, _, code := svc.run(true, func() (bool, error) { return bdpComments(ctxGeneric, "bd-1", false) })
	expectOne(t, "comments", reqs, code, list, 0)
	var comments []types.Comment
	if err := json.Unmarshal([]byte(out), &comments); err != nil || len(comments) != 2 ||
		comments[0].ID != "c-1" || comments[0].Text != "first" || comments[0].Author != "urn:user:al" || comments[0].IssueID != "bd-1" ||
		comments[1].ID != "c-2" || comments[1].Author != "Bo" || comments[1].CreatedAt.Format(time.RFC3339) != "2026-12-10T02:00:00Z" {
		t.Errorf("comments --json printed %s", out)
	}
	_, out, _, _ = svc.run(false, func() (bool, error) { return bdpComments(ctxGeneric, "bd-1", false) })
	if !strings.Contains(out, "Comments on bd-1:") || !strings.Contains(out, "[urn:user:al] at 2026-12-10 01:02") ||
		strings.Index(out, "first") > strings.Index(out, "second") {
		t.Errorf("comments printed %q", out)
	}
	svc.answers(200, `{"items":[],"head":true}`)
	_, out, _, _ = svc.run(false, func() (bool, error) { return bdpComments(ctxGeneric, "bd-1", false) })
	if out != "No comments on bd-1\n" {
		t.Errorf("comments on an issue with none printed %q", out)
	}

	printed := func(c *types.Comment) error { return outputJSON(c) }
	svc.answers(201, `{"id":"c-9","rev":"r1"}`)
	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpCommentAdd(ctxGeneric, "comment", "bd-1", "", "hello", printed) })
	expectOne(t, "comment", reqs, code, `POST /-/create {"body":{"body":"hello","target":{"id":"bd-1"}},"type":"stdlib/Comment"}`, 0)
	var added types.Comment
	if err := json.Unmarshal([]byte(out), &added); err != nil || added.ID != "c-9" || added.IssueID != "bd-1" || added.Text != "hello" {
		t.Errorf("comment --json printed %s", out)
	}
	// Who wrote a comment is the service's to say.
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpCommentAdd(ctxGeneric, "comments add", "bd-1", "mo", "hello", printed) })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "--author") {
		t.Errorf("--author: exit %d, requests %q, stderr %s", code, reqs, errOut)
	}
}

// bd label and bd tag: a label is the stdlib/Label whose id is made from
// its target and its name, so an add is a put and a remove is a delete.
func TestGenericLabels(t *testing.T) {
	const core = `{"put":{},"delete":{"precondition":true},"list":{"conditions":["compare","isType","has"]}}`
	svc := newGenericService(t, core, nil)

	// A target id with a slash keeps its own segment through add, list
	// and remove.
	reqs, out, _, code := svc.run(false, func() (bool, error) {
		return bdpLabelEdit(ctxGeneric, "label add", []string{"notes/a"}, []string{"needs/review"}, labelOperationAdded)
	})
	expectOne(t, "add", reqs, code, `PUT /labels/notes%252Fa/needs%252Freview {"body":{"name":"needs/review","target":{"id":"notes/a"}},"type":"stdlib/Label"}`, 0)
	if !strings.Contains(out, "Added label 'needs/review' to notes/a") {
		t.Errorf("add printed %q", out)
	}

	svc.answers(200, `{"items":[{"id":{"id":"labels/notes%2Fa/urgent"},"type":"stdlib/Label","body":{"target":{"id":"notes/a"},"name":"urgent"}},
		{"id":{"id":"labels/notes%2Fa/needs%2Freview"},"type":"stdlib/Label","body":{"target":{"id":"notes/a"},"name":"needs/review"}}],"head":true}`)
	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpLabelList(ctxGeneric, "notes/a") })
	expectOne(t, "list", reqs, code, `GET /-/list?where=[{"exact":false,"kind":"isType","type":"stdlib/Label"},{"field":["body","target","id"],"kind":"compare","op":"eq","value":"notes/a"}]`, 0)
	var names []string
	if err := json.Unmarshal([]byte(out), &names); err != nil || len(names) != 2 || names[0] != "needs/review" || names[1] != "urgent" {
		t.Errorf("list --json printed %s", out)
	}

	// The remove applies only to a live label, so a second remove is
	// reported as unchanged.
	const remove = `DELETE /labels/notes%252Fa/needs%252Freview?precondition=[{"field":["body","name"],"kind":"has"}]`
	svc.answers(200, `{"rev":"r9","cascaded":[],"dryRun":false}`)
	reqs, out, _, code = svc.run(false, func() (bool, error) {
		return bdpLabelEdit(ctxGeneric, "label remove", []string{"notes/a"}, []string{"needs/review"}, labelOperationRemoved)
	})
	expectOne(t, "remove", reqs, code, remove, 0)
	if !strings.Contains(out, "Removed label 'needs/review' from notes/a") {
		t.Errorf("remove printed %q", out)
	}
	for _, miss := range []int{404, 412} {
		svc.answers(miss, `{"code":"x","status":400}`)
		reqs, out, _, code = svc.run(true, func() (bool, error) {
			return bdpLabelEdit(ctxGeneric, "label remove", []string{"notes/a"}, []string{"needs/review"}, labelOperationRemoved)
		})
		expectOne(t, "remove of a label not there", reqs, code, remove, 0)
		if !strings.Contains(out, `"status": "unchanged"`) {
			t.Errorf("remove answered %d printed %s", miss, out)
		}
	}

	svc.answers(200, `{"items":[{"id":{"id":"labels/a/x"},"type":"stdlib/Label","body":{"target":{"id":"a"},"name":"x"}},
		{"id":{"id":"labels/b/x"},"type":"stdlib/Label","body":{"target":{"id":"b"},"name":"x"}},
		{"id":{"id":"labels/b/y"},"type":"stdlib/Label","body":{"target":{"id":"b"},"name":"y"}}],"head":true}`)
	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpLabelListAll(ctxGeneric) })
	expectOne(t, "list-all", reqs, code, `GET /-/list?where=[{"exact":false,"kind":"isType","type":"stdlib/Label"}]`, 0)
	var counts []struct {
		Label string `json:"label"`
		Count int    `json:"count"`
	}
	if err := json.Unmarshal([]byte(out), &counts); err != nil || len(counts) != 2 || counts[0].Label != "x" || counts[0].Count != 2 || counts[1].Count != 1 {
		t.Errorf("list-all --json printed %s", out)
	}

	svc.answers(200, `{"id":"x","rev":"r1"}`)
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpTag(ctxGeneric, "bd-1", "urgent") })
	expectOne(t, "tag", reqs, code, `PUT /labels/bd-1/urgent {"body":{"name":"urgent","target":{"id":"bd-1"}},"type":"stdlib/Label"}`, 0)
	if !strings.Contains(out, `Added label "urgent" to bd-1`) {
		t.Errorf("tag printed %q", out)
	}

	// Several writes are not one request, and neither are the label
	// commands that change many resources.
	for name, fn := range map[string]func() (bool, error){
		"two issues": func() (bool, error) {
			return bdpLabelEdit(ctxGeneric, "label add", []string{"bd-1", "bd-2"}, []string{"x"}, labelOperationAdded)
		},
		"two labels": func() (bool, error) {
			return bdpLabelEdit(ctxGeneric, "label remove", []string{"bd-1"}, []string{"x", "y"}, labelOperationRemoved)
		},
		"rename": func() (bool, error) { return bdpLabelRefused("label rename", "no single request") },
	} {
		reqs, _, errOut, code := svc.run(false, fn)
		if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "cannot be sent") {
			t.Errorf("%s: exit %d, requests %q, stderr %s", name, code, reqs, errOut)
		}
	}

	// A service that never reuses a removed id refuses to write the label
	// again, and bd says why.
	svc.answers(410, `{"code":"resource-erased","status":410,"title":"Resource erased"}`)
	reqs, _, errOut, code := svc.run(false, func() (bool, error) {
		return bdpLabelEdit(ctxGeneric, "label add", []string{"bd-1"}, []string{"urgent"}, labelOperationAdded)
	})
	if code == 0 || len(reqs) != 1 || !strings.Contains(errOut, "never reuses the id") {
		t.Errorf("add after a remove on a permanent-id service: exit %d, requests %q, stderr %s", code, reqs, errOut)
	}
}

// bd versions lists the resource's revisions, read to the end, in the
// native shape.
func TestGenericVersions(t *testing.T) {
	svc := newGenericService(t, `{"get":{},"revisions":{}}`, nil)
	svc.answer = func(_, _, query string) (int, string) {
		if strings.Contains(query, "after=") {
			return 200, `{"items":[{"id":{"id":"bd-1","rev":"r1"},"type":"issue","body":{},
				"provenance":{"principals":[{"id":"urn:user:al"}],"committedAt":"2026-12-09T10:00:00Z","message":"created"}}],"head":true}`
		}
		return 200, `{"items":[{"id":{"id":"bd-1","rev":"r2"},"type":"issue","body":{},
			"provenance":{"principals":[{"id":"urn:user:bo","displayName":"Bo"}],"committedAt":"2026-12-10T10:00:00Z"}}],"cursor":"c2"}`
	}
	reqs, out, _, code := svc.run(true, func() (bool, error) { return bdpVersions(ctxGeneric, "bd-1") })
	if code != 0 || len(reqs) != 2 || reqs[0] != `GET /bd-1/-/revisions` || reqs[1] != `GET /bd-1/-/revisions?after=c2` {
		t.Errorf("versions: exit %d, requests %q", code, reqs)
	}
	var got struct {
		Versions []struct {
			IssueID  string `json:"issue_id"`
			Revision int64  `json:"local_revision"`
			Actor    string `json:"change_actor"`
			Message  string `json:"change_message"`
			At       string `json:"change_at"`
		} `json:"versions"`
		Recording bool `json:"recording"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Versions) != 2 || !got.Recording ||
		got.Versions[0].Revision != 2 || got.Versions[0].Actor != "Bo" || got.Versions[0].At != "2026-12-10T10:00:00Z" ||
		got.Versions[1].Revision != 1 || got.Versions[1].Actor != "urn:user:al" || got.Versions[1].Message != "created" || got.Versions[1].IssueID != "bd-1" {
		t.Errorf("versions --json printed %s", out)
	}
	_, out, _, _ = svc.run(false, func() (bool, error) { return bdpVersions(ctxGeneric, "bd-1") })
	if !strings.Contains(out, "Versions of bd-1 (2)") || !strings.Contains(out, "created") {
		t.Errorf("versions printed %q", out)
	}

	svc.answers(404, `{"code":"resource-not-found","status":404}`)
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpVersions(ctxGeneric, "bd-404") })
	expectOne(t, "versions of no bead", reqs, code, `GET /bd-404/-/revisions`, 1)
	if !strings.Contains(errOut, "no bead bd-404") {
		t.Errorf("versions of no bead printed %q", errOut)
	}
}

// bd ping is one read of the service's signpost, and nothing else: it
// does not read what the service offers, even with nothing on record.
func TestGenericPing(t *testing.T) {
	svc := newGenericService(t, `{"get":{}}`, nil)
	dropRoutedProfile(svc.service)
	svc.answers(200, `{"version":"0.2.3","links":{"serviceMeta":"/sys/capabilities"}}`)

	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpPing(ctxGeneric) })
	expectOne(t, "ping", reqs, code, `GET /`, 0)
	if !strings.Contains(out, "bd ping: ok (") {
		t.Errorf("ping printed %q", out)
	}
	_, out, _, _ = svc.run(true, func() (bool, error) { return bdpPing(ctxGeneric) })
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["status"] != "ok" || got["total_ms"] == nil || got["query_ms"] == nil {
		t.Errorf("ping --json printed %s", out)
	}
	svc.answers(503, `{"code":"unavailable","status":503}`)
	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpPing(ctxGeneric) })
	if code != 1 || len(reqs) == 0 || !strings.Contains(out, `"status": "error"`) {
		t.Errorf("ping of a failing service: exit %d, requests %q, printed %s", code, reqs, out)
	}

	// In any other workspace the command runs as it always has.
	bdpNativeTarget = func() (httpclient.Target, bool) { return httpclient.Target{}, false }
	if handled, err := bdpPing(ctxGeneric); handled || err != nil {
		t.Errorf("ping outside a BDP workspace: handled %v, err %v", handled, err)
	}
	if handled, err := bdpKVGet(ctxGeneric, "k"); handled || err != nil {
		t.Errorf("kv get outside a BDP workspace: handled %v, err %v", handled, err)
	}
}

// Before bd refuses a command for something the record says the service
// lacks, it reads an old record again, once: a service gains capabilities.
// A recent record is trusted, and a command that is carried pays nothing.
func TestGenericStaleRecordIsRereadBeforeRefusing(t *testing.T) {
	const before = `{"get":{},"list":{"conditions":["compare","isType"]}}`
	const now = `{"get":{},"put":{},"patch":{},"list":{"conditions":["compare","isType"]}}`
	svc := newGenericService(t, before, nil)
	svc.core = now
	set := func() (bool, error) { return bdpKVSet(ctxGeneric, "color", "blue") }
	const put = `PUT /kv/color {"body":{"value":"blue"},"type":"stdlib/KvEntry"}`

	// A record read just now is trusted: bd refuses and sends nothing.
	reqs, _, errOut, code := svc.run(false, set)
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "stdlib/kv/set") {
		t.Fatalf("recent record: exit %d, requests %q, stderr %s", code, reqs, errOut)
	}
	// An old one is read again, and the command is then sent.
	svc.record(before, nil, time.Now().Add(-time.Hour))
	reqs, out, _, code := svc.run(false, set)
	if code != 0 || len(reqs) != 3 || reqs[0] != "GET /sys/capabilities" || !strings.HasSuffix(strings.Fields(reqs[1])[1], "/stdlib/reflect/-/call") || reqs[2] != put {
		t.Fatalf("old record: exit %d, requests %q", code, reqs)
	}
	if out != "Set color = blue\n" {
		t.Errorf("set printed %q", out)
	}
	// What it read is kept, so the next command is its one request.
	reqs, _, _, code = svc.run(false, set)
	expectOne(t, "after the re-read", reqs, code, put, 0)

	// The same holds for a routed command: bd update needs patch.
	svc.record(before, nil, time.Now().Add(-time.Hour))
	routed := func() (bool, error) {
		cmd := &cobra.Command{Use: "update"}
		registerCommonIssueFlags(cmd)
		cmd.Flags().String("status", "", "")
		cmd.Flags().String("title", "", "")
		cmd.Flags().String("if-status", "", "")
		cmd.Flags().StringSlice("add-label", nil, "")
		cmd.Flags().StringArray("id", nil, "")
		cmd.Flags().String("from-file", "", "")
		if err := cmd.ParseFlags([]string{"bd-1", "--title", "New"}); err != nil {
			t.Fatal(err)
		}
		return true, routedRun(cmd, "update", cmd.Flags().Args(), svc.target)
	}
	reqs, _, _, code = svc.run(false, routed)
	if code != 0 || len(reqs) != 3 || reqs[0] != "GET /sys/capabilities" || reqs[2] != `PATCH /bd-1 [{"op":"add","path":"/body/title","value":"New"}]` {
		t.Errorf("routed update on an old record: exit %d, requests %q", code, reqs)
	}
	// A service that still lacks it is refused after the one re-read.
	svc.core = before
	svc.record(before, nil, time.Now().Add(-time.Hour))
	reqs, _, _, code = svc.run(false, routed)
	if code != bdpExitNotSupported || len(reqs) != 2 {
		t.Errorf("routed update the service still cannot take: exit %d, requests %q", code, reqs)
	}
}

// The commands themselves reach the BDP path: each is run as bd runs it,
// and sends its one request.
func TestGenericCommandsAreWired(t *testing.T) {
	const core = `{"get":{},"put":{},"create":{},"delete":{"precondition":true},"revisions":{},"list":{"conditions":["compare","isType","has"]}}`
	svc := newGenericService(t, core, nil)
	svc.answer = func(method, path, _ string) (int, string) {
		switch {
		case path == "/-/list" || strings.HasSuffix(path, "/-/revisions"):
			return 200, `{"items":[],"head":true}`
		case method == http.MethodGet && path != "/":
			return 404, `{"code":"resource-not-found","status":404}`
		case method == http.MethodDelete:
			return 200, `{"rev":"r9","cascaded":[],"dryRun":false}`
		}
		return 200, `{"id":"x","rev":"r1"}`
	}
	oldKey, oldPrefix, oldCtx := memoryKeyFlag, kvListPrefix, rootCtx
	t.Cleanup(func() { memoryKeyFlag, kvListPrefix, rootCtx = oldKey, oldPrefix, oldCtx })
	memoryKeyFlag, kvListPrefix, rootCtx = "", "", context.Background()

	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
		want string
	}{
		{kvSetCmd, []string{"k", "v"}, "PUT /kv/k"},
		{kvGetCmd, []string{"k"}, "GET /kv/k"},
		{kvClearCmd, []string{"k"}, "PUT /kv/k"},
		{kvListCmd, nil, "GET /-/list"},
		{rememberCmd, []string{"Always run the gate first"}, "PUT /always-run-the-gate-first"},
		{recallCmd, []string{"gate"}, "GET /gate"},
		{memoriesCmd, nil, "GET /-/list"},
		{forgetCmd, []string{"gate"}, "DELETE /gate"},
		{commentsCmd, []string{"bd-1"}, "GET /-/list"},
		{commentCmd, []string{"bd-1", "hello"}, "POST /-/create"},
		{commentsAddCmd, []string{"bd-1", "hello"}, "POST /-/create"},
		{labelAddCmd, []string{"bd-1", "urgent"}, "PUT /labels/bd-1/urgent"},
		{labelRemoveCmd, []string{"bd-1", "urgent"}, "DELETE /labels/bd-1/urgent"},
		{labelListCmd, []string{"bd-1"}, "GET /-/list"},
		{labelListAllCmd, nil, "GET /-/list"},
		{tagCmd, []string{"bd-1", "urgent"}, "PUT /labels/bd-1/urgent"},
		{versionsCmd, []string{"bd-1"}, "GET /bd-1/-/revisions"},
		{pingCmd, nil, "GET /"},
	} {
		reqs, _, errOut, code := svc.run(false, func() (bool, error) { return true, tc.cmd.RunE(tc.cmd, tc.args) })
		if len(reqs) != 1 || !strings.HasPrefix(reqs[0]+" ", tc.want+" ") && !strings.HasPrefix(reqs[0], tc.want+"?") {
			t.Errorf("%s %s: exit %d, requests %q, want one %s; stderr %s", tc.cmd.CommandPath(), strings.Join(tc.args, " "), code, reqs, tc.want, errOut)
		}
	}
	// The label commands that change many resources send nothing.
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{labelRenameCmd, []string{"old", "new"}},
		{labelPropagateCmd, []string{"bd-1", "urgent"}},
	} {
		reqs, _, _, code := svc.run(false, func() (bool, error) { return true, tc.cmd.RunE(tc.cmd, tc.args) })
		if code != bdpExitNotSupported || len(reqs) != 0 {
			t.Errorf("%s: exit %d, requests %q", tc.cmd.CommandPath(), code, reqs)
		}
	}
}
