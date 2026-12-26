//go:build cgo

package main

// A revision-guarded write (--if-revision) to a server that cannot honor the
// guard reports the machine code conditional_write_unsupported and exits 1.
// That code is what Gas City's conditional-write classifier latches on to stop
// sending the guard (gascity internal/beads/bdstore_conditional.go).
//
// Beads Cloud's cells are such servers. Their BDP backend keeps opaque
// per-resource revisions, so they refuse an update, close, reopen or delete that
// carries bd's integer expected_version with 501 Not Implemented, code
// "unsupported", before writing anything. bd used to read every 501 as a
// server fault: exit 1 with no code, which a caller cannot tell apart from a
// write that failed for any other reason.
//
// Each case runs the real bd binary against an in-process bd serve, through a
// gateway double that refuses guarded writes the way a cell does and forwards
// everything else.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// guardRefusingGateway fronts a bd serve and answers every write whose body
// carries expected_version as a cell does: 501, code "unsupported", nothing
// forwarded. It forwards every other request and counts the writes it refused.
type guardRefusingGateway struct {
	url string

	mu      sync.Mutex
	refused []string
}

func newGuardRefusingGateway(t *testing.T, upstream *url.URL) *guardRefusingGateway {
	t.Helper()
	g := &guardRefusingGateway{}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			proxy.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "gateway: read body", http.StatusBadRequest)
			return
		}
		if bytes.Contains(body, []byte(`"expected_version"`)) {
			g.mu.Lock()
			g.refused = append(g.refused, r.Method+" "+r.URL.Path)
			g.mu.Unlock()
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = fmt.Fprintf(w, `{"type":"about:blank","title":"Not Implemented","status":501,"code":"unsupported",`+
				`"detail":"operation \"%s(ExpectedVersion)\" is not supported by the bdp backend","request_id":"cell_unsupportedtest"}`,
				cellGuardedOp(r))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

// cellGuardedOp names the role method a cell reports refusing, as its detail
// spells it.
func cellGuardedOp(r *http.Request) string {
	switch {
	case strings.HasSuffix(r.URL.Path, ":close"):
		return "Close"
	case strings.HasSuffix(r.URL.Path, ":reopen"):
		return "Reopen"
	case strings.HasSuffix(r.URL.Path, ":delete"):
		return "Delete"
	default:
		return "Update"
	}
}

// take returns the writes refused since the last take and clears the log.
func (g *guardRefusingGateway) take() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.refused
	g.refused = nil
	return out
}

func TestHTTPGuardedWriteToAServerThatCannotHonorTheGuard(t *testing.T) {
	bd := buildEmbeddedBD(t)
	gateway := newGuardRefusingGateway(t, holderGuardServe(t))

	dir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	initGitRepoAt(t, dir)
	env := append(bdEnv(dir), "BEADS_ACTOR=unsupported-guard-test",
		"XDG_CACHE_HOME="+filepath.Join(dir, ".cache"),
		"BEADS_HTTP_POLICY_CACHE_TTL=off")
	run := func(args ...string) (string, string, error) {
		return runBDBinary(bd, dir, env, args...)
	}
	mustRun := func(t *testing.T, args ...string) string {
		t.Helper()
		stdout, stderr, err := run(args...)
		if err != nil {
			t.Fatalf("bd %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
		}
		return stdout
	}
	mustRun(t, "connect", gateway.url, "--json")

	create := func(t *testing.T, title string) string {
		t.Helper()
		var created struct {
			ID string `json:"id"`
		}
		out := mustRun(t, "create", title, "--type", "task", "--json")
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil || created.ID == "" {
			t.Fatalf("parse create: %v\n%s", err, out)
		}
		return created.ID
	}
	// row reads what the server holds: the status, the title and the revision
	// token a guarded write names.
	row := func(t *testing.T, id string) (status, title, revision string) {
		t.Helper()
		var rows []struct {
			Status   string `json:"status"`
			Title    string `json:"title"`
			Revision string `json:"revision"`
		}
		out := mustRun(t, "show", id, "--json")
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("parse show %s: %v\n%s", id, err, out)
		}
		if rows[0].Revision == "" {
			t.Fatalf("bd show %s --json carried no revision to guard on:\n%s", id, out)
		}
		return rows[0].Status, rows[0].Title, rows[0].Revision
	}
	// refusedAsUnsupported checks a guarded write's report: exit 1, never 13
	// (ExitGuardMismatch tells a caller a racer won), and the machine body Gas
	// City reads, naming the issue.
	refusedAsUnsupported := func(t *testing.T, id, stderr string, err error) {
		t.Helper()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			t.Fatalf("exit = %v, want exit status 1\nstderr:\n%s", err, stderr)
		}
		var body struct {
			Code             string `json:"code"`
			ID               string `json:"id"`
			ExpectedRevision *int64 `json:"expected_revision"`
		}
		if jerr := json.Unmarshal([]byte(lastJSONLine(t, stderr)), &body); jerr != nil {
			t.Fatalf("decode the --json refusal: %v\nstderr:\n%s", jerr, stderr)
		}
		if body.Code != ifRevisionCodeUnsupported || body.ID != id {
			t.Errorf("refusal body = %+v, want code %q for %s\nstderr:\n%s", body, ifRevisionCodeUnsupported, id, stderr)
		}
		if body.ExpectedRevision != nil {
			t.Errorf("expected_revision = %d, want it absent on an unsupported-backend refusal", *body.ExpectedRevision)
		}
		if !strings.Contains(stderr, "conditional write unsupported") {
			t.Errorf("the human line does not say the guard is unsupported:\n%s", stderr)
		}
	}
	// refusedOnce checks that exactly one guarded write reached the gateway:
	// the refusal came from the server, and it was not resent.
	refusedOnce := func(t *testing.T, fragment string) {
		t.Helper()
		refused := gateway.take()
		if len(refused) != 1 || !strings.Contains(refused[0], fragment) {
			t.Errorf("the gateway refused %v, want one guarded write to %s", refused, fragment)
		}
	}

	t.Run("close", func(t *testing.T) {
		gateway.take()
		id := create(t, "guarded close")
		_, _, rev := row(t, id)
		_, stderr, err := run("close", id, "--if-revision", rev, "--reason", "done", "--json")
		refusedAsUnsupported(t, id, stderr, err)
		refusedOnce(t, ":close")
		if status, _, _ := row(t, id); status != "open" {
			t.Errorf("after the refused close %s is %s, want open", id, status)
		}
	})

	t.Run("update", func(t *testing.T) {
		gateway.take()
		id := create(t, "guarded update")
		_, _, rev := row(t, id)
		_, stderr, err := run("update", id, "--if-revision", rev, "--title", "renamed under a guard", "--json")
		refusedAsUnsupported(t, id, stderr, err)
		refusedOnce(t, "/"+id)
		if _, title, _ := row(t, id); title != "guarded update" {
			t.Errorf("after the refused update %s is titled %q, want the original title", id, title)
		}
	})

	t.Run("reopen", func(t *testing.T) {
		gateway.take()
		id := create(t, "guarded reopen")
		mustRun(t, "close", id, "--reason", "done", "--json")
		_, _, rev := row(t, id)
		_, stderr, err := run("reopen", id, "--if-revision", rev, "--json")
		refusedAsUnsupported(t, id, stderr, err)
		refusedOnce(t, ":reopen")
		if status, _, _ := row(t, id); status != "closed" {
			t.Errorf("after the refused reopen %s is %s, want closed", id, status)
		}
	})

	t.Run("assign", func(t *testing.T) {
		gateway.take()
		id := create(t, "guarded assign")
		_, _, rev := row(t, id)
		_, stderr, err := run("assign", id, "someone-else", "--if-revision", rev, "--json")
		refusedAsUnsupported(t, id, stderr, err)
		refusedOnce(t, "/"+id)
		var rows []struct {
			Assignee string `json:"assignee"`
		}
		out := mustRun(t, "show", id, "--json")
		if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); jerr != nil || len(rows) != 1 {
			t.Fatalf("parse show %s: %v\n%s", id, jerr, out)
		}
		if rows[0].Assignee != "" {
			t.Errorf("after the refused assign %s is assigned to %q, want nobody", id, rows[0].Assignee)
		}
	})

	t.Run("delete", func(t *testing.T) {
		gateway.take()
		id := create(t, "guarded delete")
		_, _, rev := row(t, id)
		_, stderr, err := run("delete", id, "--if-revision", rev, "--force", "--json")
		refusedAsUnsupported(t, id, stderr, err)
		refusedOnce(t, ":delete")
		if status, _, _ := row(t, id); status != "open" {
			t.Errorf("after the refused delete %s is %s, want it still open", id, status)
		}
	})

	t.Run("the same write without a guard goes through", func(t *testing.T) {
		gateway.take()
		// The gateway refuses only the guard, so the refusal above is about the
		// guard and nothing else.
		id := create(t, "unguarded close")
		mustRun(t, "close", id, "--reason", "done", "--json")
		if refused := gateway.take(); len(refused) != 0 {
			t.Errorf("the gateway refused %v, want nothing: no write carried a guard", refused)
		}
		if status, _, _ := row(t, id); status != "closed" {
			t.Errorf("after the unguarded close %s is %s, want closed", id, status)
		}
	})
}
