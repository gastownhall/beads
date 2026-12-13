//go:build cgo

package main

// On an http workspace (`bd connect`) the holder rules are the SERVER's.
//
// A hosted deployment puts bd serve behind a gateway that authenticates the
// caller and overwrites the request's `actor` member with the caller's verified
// subject before it forwards a write (Beads Cloud stamps "sp_…"/"usr_…"). The
// claim's assignee is therefore that subject, while the CLI's own actor
// (BEADS_ACTOR, git user, $USER, "unknown") is whatever the local machine
// says. A client-side holder pre-check compares the two and refuses the
// holder's own close, reassignment or hand-off; the server, which compares the
// stamped actor, would have accepted it.
//
// These cases run the real bd binary against an in-process bd serve over an
// embedded store, through a double of the gateway's stamping rule, with a
// local actor that is NOT the subject. The holder's own writes must succeed,
// and a non-holder's must reach the server and be refused there, naming the
// holder.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// holderGuardServe starts an in-process bd serve over a fresh embedded store
// and returns its base URL.
func holderGuardServe(t *testing.T) *url.URL {
	t.Helper()
	ctx := context.Background()
	beadsDir := t.TempDir()
	st, err := embeddeddolt.Open(ctx, beadsDir, "beads", "main")
	if err != nil {
		t.Fatalf("open the served store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SetConfig(ctx, "issue_prefix", "hg"); err != nil {
		t.Fatalf("set the issue prefix: %v", err)
	}
	roles, err := serveIssueRoles(st, false)
	if err != nil {
		t.Fatalf("serve roles: %v", err)
	}
	srv, err := httpapi.Listen(httpapi.Config{
		Addr:              "127.0.0.1:0",
		Stdout:            io.Discard,
		Stderr:            io.Discard,
		Reader:            roles.reader,
		Claimer:           roles.claimer,
		BatchCloser:       roles.batchCloser,
		ReadyClaimer:      roles.readyClaimer,
		Releaser:          roles.releaser,
		Lifecycle:         roles.lifecycle,
		Settings:          roles.settings,
		Stats:             roles.stats,
		CycleDetector:     roles.cycles,
		EdgeReader:        roles.edges,
		GraphCounter:      roles.edgeCounter,
		BatchGetter:       roles.batchGetter,
		LeaseReclaimer:    roles.leaseReclaimer,
		Heartbeater:       roles.heartbeater,
		BlockedLister:     roles.blockedLister,
		Relations:         roles.relations,
		Commenter:         roles.commenter,
		BlockingAnnotator: roles.blocking,
		TreeWalker:        roles.tree,
		ReadyCounter:      roles.readyCounter,
		Counter:           roles.counter,
		Querier:           roles.querier,
		Sweeper:           roles.sweeper,
		Deleter:           roles.deleter,
		BatchCreator:      roles.batchCreator,
		DependencyEditor:  roles.dependencyEditor,
		MetadataCAS:       roles.metadataCAS,
		BatchApplier:      roles.batchApplier,
		Memories:          roles.memories,
		Workspace:         domain.ContextInfo{ProjectID: "proj-holder-guard", Database: "beads"},
		SchemaVersion:     JSONSchemaVersion,
	})
	if err != nil {
		t.Fatalf("bind the in-process server: %v", err)
	}
	serveCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(serveCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the in-process server did not shut down")
		}
	})
	base, err := url.Parse("http://" + srv.Addr())
	if err != nil {
		t.Fatalf("parse the bound address: %v", err)
	}
	return base
}

// holderGuardGateway is a double of a hosted gateway's body policy: every
// write's `actor`/`author` member is overwritten with subject. It records the
// writes it forwarded, so a case can tell a server refusal from one the CLI
// made without asking.
type holderGuardGateway struct {
	subject string
	url     string

	mu     sync.Mutex
	writes []string
}

func newHolderGuardGateway(t *testing.T, upstream *url.URL, subject string) *holderGuardGateway {
	t.Helper()
	g := &holderGuardGateway{subject: subject}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			g.mu.Lock()
			g.writes = append(g.writes, r.Method+" "+r.URL.Path)
			g.mu.Unlock()
			if r.Body != nil {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "gateway: read body", http.StatusBadRequest)
					return
				}
				body = stampHolderGuardActor(body, subject)
				r.Body = io.NopCloser(bytes.NewReader(body))
				r.ContentLength = int64(len(body))
				r.Header.Set("Content-Length", strconv.Itoa(len(body)))
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

func stampHolderGuardActor(body []byte, subject string) []byte {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(body, &members); err != nil || members == nil {
		return body
	}
	encoded, _ := json.Marshal(subject)
	stamped := false
	for _, member := range []string{"actor", "author"} {
		if _, ok := members[member]; ok {
			members[member] = encoded
			stamped = true
		}
	}
	if !stamped {
		return body
	}
	out, err := json.Marshal(members)
	if err != nil {
		return body
	}
	return out
}

// sawWrite reports whether the gateway forwarded a write whose path contains
// fragment since mark (an index into the write log).
func (g *holderGuardGateway) sawWrite(mark int, fragment string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, w := range g.writes[mark:] {
		if strings.Contains(w, fragment) {
			return true
		}
	}
	return false
}

func (g *holderGuardGateway) mark() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.writes)
}

// holderGuardClient is one person's http workspace: a `bd connect` to their
// own gateway, with a local actor that is not the gateway's subject.
type holderGuardClient struct {
	name    string
	dir     string
	env     []string
	gateway *holderGuardGateway
}

func newHolderGuardClient(t *testing.T, bd string, upstream *url.URL, name, subject, localActor string) *holderGuardClient {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	initGitRepoAt(t, dir)
	c := &holderGuardClient{
		name:    name,
		dir:     dir,
		env:     append(bdEnv(dir), "BEADS_ACTOR="+localActor),
		gateway: newHolderGuardGateway(t, upstream, subject),
	}
	c.mustRun(t, bd, "connect", c.gateway.url, "--json")
	return c
}

func (c *holderGuardClient) run(t *testing.T, bd string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(bd, args...)
	cmd.Dir = c.dir
	cmd.Env = c.env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func (c *holderGuardClient) mustRun(t *testing.T, bd string, args ...string) string {
	t.Helper()
	stdout, stderr, err := c.run(t, bd, args...)
	if err != nil {
		t.Fatalf("[%s] bd %s failed: %v\nstdout:\n%s\nstderr:\n%s", c.name, strings.Join(args, " "), err, stdout, stderr)
	}
	return stdout
}

func (c *holderGuardClient) create(t *testing.T, bd, title string) string {
	t.Helper()
	out := c.mustRun(t, bd, "create", title, "--type", "task", "--json")
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil || created.ID == "" {
		t.Fatalf("[%s] parse create: %v\n%s", c.name, err, out)
	}
	return created.ID
}

func (c *holderGuardClient) row(t *testing.T, bd, id string) (status, assignee string) {
	t.Helper()
	out := c.mustRun(t, bd, "show", id, "--json")
	var rows []struct {
		Status   string `json:"status"`
		Assignee string `json:"assignee"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("[%s] parse show %s: %v\n%s", c.name, id, err, out)
	}
	return rows[0].Status, rows[0].Assignee
}

func TestHTTPWorkspaceHolderChecksAreTheServers(t *testing.T) {
	bd := buildEmbeddedBD(t)
	upstream := holderGuardServe(t)

	const (
		aliceSubject = "sp_alice-0001"
		bobSubject   = "sp_bob-0002"
	)
	// Neither local actor is the subject the gateway stamps: the documented
	// `bd connect` setup leaves BEADS_ACTOR unset, so bd's own actor is git's
	// user or "unknown".
	alice := newHolderGuardClient(t, bd, upstream, "alice", aliceSubject, "local-alice")
	bob := newHolderGuardClient(t, bd, upstream, "bob", bobSubject, "local-bob")

	claimed := func(t *testing.T, title string) string {
		t.Helper()
		id := alice.create(t, bd, title)
		alice.mustRun(t, bd, "update", id, "--claim", "--json")
		if status, assignee := alice.row(t, bd, id); status != "in_progress" || assignee != aliceSubject {
			t.Fatalf("claimed %s = %s/%q, want in_progress/%q (the gateway stamps the claim)", id, status, assignee, aliceSubject)
		}
		return id
	}

	t.Run("close", func(t *testing.T) {
		id := claimed(t, "held for close")

		mark := bob.gateway.mark()
		stdout, stderr, err := bob.run(t, bd, "close", id, "--reason", "not mine")
		if err == nil {
			t.Fatalf("a non-holder's close succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !bob.gateway.sawWrite(mark, ":batchClose") && !bob.gateway.sawWrite(mark, ":close") {
			t.Errorf("the non-holder's close never reached the server: the CLI refused it on its own\nstderr:\n%s", stderr)
		}
		if !strings.Contains(stderr, `assignee is "`+aliceSubject+`"`) {
			t.Errorf("the refusal does not name the holder %q:\n%s", aliceSubject, stderr)
		}
		if strings.Contains(stderr, "actor is") {
			t.Errorf("the served refusal names an actor the server did not compare:\n%s", stderr)
		}
		if status, _ := alice.row(t, bd, id); status != "in_progress" {
			t.Errorf("after the refused close %s is %s, want in_progress", id, status)
		}

		alice.mustRun(t, bd, "close", id, "--reason", "done")
		if status, _ := alice.row(t, bd, id); status != "closed" {
			t.Errorf("after the holder's close %s is %s, want closed", id, status)
		}
	})

	t.Run("update --assignee", func(t *testing.T) {
		id := claimed(t, "held for reassign")

		mark := bob.gateway.mark()
		stdout, stderr, err := bob.run(t, bd, "update", id, "--assignee", "carol")
		if err == nil {
			t.Fatalf("a non-holder's reassign succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !bob.gateway.sawWrite(mark, "/issues/"+id) {
			t.Errorf("the non-holder's reassign never reached the server: the CLI refused it on its own\nstderr:\n%s", stderr)
		}
		if !strings.Contains(stderr, `held by "`+aliceSubject+`"`) {
			t.Errorf("the refusal does not name the holder %q:\n%s", aliceSubject, stderr)
		}
		if _, assignee := alice.row(t, bd, id); assignee != aliceSubject {
			t.Errorf("after the refused reassign %s is held by %q, want %q", id, assignee, aliceSubject)
		}

		alice.mustRun(t, bd, "update", id, "--assignee", "dave")
		if _, assignee := alice.row(t, bd, id); assignee != "dave" {
			t.Errorf("after the holder's hand-off %s is held by %q, want dave", id, assignee)
		}
	})

	t.Run("assign", func(t *testing.T) {
		id := claimed(t, "held for assign")

		mark := bob.gateway.mark()
		stdout, stderr, err := bob.run(t, bd, "assign", id, "carol")
		if err == nil {
			t.Fatalf("a non-holder's assign succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !bob.gateway.sawWrite(mark, "/issues/"+id) {
			t.Errorf("the non-holder's assign never reached the server: the CLI refused it on its own\nstderr:\n%s", stderr)
		}
		if !strings.Contains(stderr, `held by "`+aliceSubject+`"`) {
			t.Errorf("the refusal does not name the holder %q:\n%s", aliceSubject, stderr)
		}

		alice.mustRun(t, bd, "assign", id, "erin")
		if _, assignee := alice.row(t, bd, id); assignee != "erin" {
			t.Errorf("after the holder's assign %s is held by %q, want erin", id, assignee)
		}
	})

	// A claim lost to another holder is refused by the server, whose
	// already_claimed problem names the holder; the CLI prints it as ONE line
	// in the embedded store's words, not as the wire diagnostic ("bd serve at
	// <url> answered 409 ...") plus a one-of-one batch summary.
	t.Run("update --claim lost to the holder", func(t *testing.T) {
		id := claimed(t, "held for a lost claim")

		mark := bob.gateway.mark()
		stdout, stderr, err := bob.run(t, bd, "update", id, "--claim")
		if code := holderGuardExitCode(err); code != 1 {
			t.Fatalf("a lost claim exited %d (%v), want 1\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if !bob.gateway.sawWrite(mark, "/issues/"+id) {
			t.Errorf("the lost claim never reached the server: the CLI refused it on its own\nstderr:\n%s", stderr)
		}
		want := "Error updating " + id + ": issue already claimed by " + aliceSubject + "\n"
		if stderr != want {
			t.Errorf("the lost claim's stderr =\n%q\nwant exactly\n%q", stderr, want)
		}
		if strings.Contains(stderr, "bd serve at") {
			t.Errorf("the lost claim still prints the wire diagnostic:\n%s", stderr)
		}
		if status, assignee := alice.row(t, bd, id); status != "in_progress" || assignee != aliceSubject {
			t.Errorf("after the lost claim %s = %s/%q, want in_progress/%q", id, status, assignee, aliceSubject)
		}

		// --json: the per-id failure carries the same words, prefixed as the
		// local route's failure is.
		_, stderr, err = bob.run(t, bd, "update", id, "--claim", "--json")
		if code := holderGuardExitCode(err); code != 1 {
			t.Fatalf("a lost --json claim exited %d (%v), want 1\nstderr:\n%s", code, err, stderr)
		}
		lines := strings.Split(strings.TrimRight(stderr, "\n"), "\n")
		var report struct {
			Failed []struct {
				ID            string `json:"id"`
				Error         string `json:"error"`
				GuardMismatch bool   `json:"guard_mismatch"`
			} `json:"failed"`
		}
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &report); err != nil || len(report.Failed) != 1 {
			t.Fatalf("the lost --json claim's last stderr line is not a one-failure report (%v):\n%s", err, stderr)
		}
		if got, want := report.Failed[0].Error, "updating issue: issue already claimed by "+aliceSubject; got != want || report.Failed[0].ID != id || report.Failed[0].GuardMismatch {
			t.Errorf("failed[0] = %+v, want id %s, error %q, no guard mismatch", report.Failed[0], id, want)
		}
	})

	t.Run("update --claim of an open issue assigned to another", func(t *testing.T) {
		const holder = "carol-agent"
		out := alice.mustRun(t, bd, "create", "assigned, not claimed", "--type", "task", "--assignee", holder, "--json")
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil || created.ID == "" {
			t.Fatalf("parse create: %v\n%s", err, out)
		}
		id := created.ID
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != holder {
			t.Fatalf("created %s = %s/%q, want open/%q", id, status, assignee, holder)
		}

		_, stderr, err := bob.run(t, bd, "update", id, "--claim")
		if code := holderGuardExitCode(err); code != 1 {
			t.Fatalf("a claim of an assigned row exited %d (%v), want 1\nstderr:\n%s", code, err, stderr)
		}
		want := "Error updating " + id + `: issue already claimed: already assigned to "` + holder + `" — coordinate with the holder; if their claim is abandoned (crashed agent), lease expiry will surface it for bd reclaim` + "\n"
		if stderr != want {
			t.Errorf("the refused claim's stderr =\n%q\nwant exactly\n%q", stderr, want)
		}
	})

	// Byte parity with the embedded route for a holder whose name carries
	// U+202E, a format rune neither the wire's decode strip nor the terminal
	// strip removes: both routes must spell it the same way, escaped.
	t.Run("update --claim lost to a bidi-override holder matches the embedded route", func(t *testing.T) {
		const holder = "sp_e2e-\u202eholder"
		const loser = "e2e-claim-loser"
		mallory := newHolderGuardClient(t, bd, upstream, "mallory", holder, "local-mallory")
		httpID := mallory.create(t, bd, "held by a bidi-override name")
		mallory.mustRun(t, bd, "update", httpID, "--claim", "--json")
		_, httpErr, err := bob.run(t, bd, "update", httpID, "--claim")
		if code := holderGuardExitCode(err); code != 1 {
			t.Fatalf("the http lost claim exited %d (%v), want 1\nstderr:\n%s", code, err, httpErr)
		}

		localDir, _, _ := bdInit(t, bd)
		localID := bdCreate(t, bd, localDir, "held by a bidi-override name").ID
		if _, stderr, exit := bdRunStreams(t, bd, localDir, "update", localID, "--claim", "--actor", holder); exit != 0 {
			t.Fatalf("the embedded holder's claim exited %d\nstderr:\n%s", exit, stderr)
		}
		_, localErr, exit := bdRunStreams(t, bd, localDir, "update", localID, "--claim", "--actor", loser)
		if exit != 1 {
			t.Fatalf("the embedded lost claim exited %d, want 1\nstderr:\n%s", exit, localErr)
		}

		gotHTTP := strings.ReplaceAll(httpErr, httpID, "<id>")
		gotLocal := strings.ReplaceAll(localErr, localID, "<id>")
		if gotHTTP != gotLocal {
			t.Errorf("the lost claim over http prints\n%q\nbut the embedded route prints\n%q", gotHTTP, gotLocal)
		}
		if strings.ContainsRune(httpErr, '\u202e') {
			t.Errorf("the holder's U+202E reached the terminal unescaped:\n%q", httpErr)
		}
		if n := strings.Count(httpErr, "\n"); n != 1 {
			t.Errorf("the lost claim printed %d lines, want 1:\n%q", n, httpErr)
		}
	})

	t.Run("unclaim", func(t *testing.T) {
		id := claimed(t, "held for CLI release")
		mark := bob.gateway.mark()
		if _, stderr, err := bob.run(t, bd, "unclaim", id); err == nil || !bob.gateway.sawWrite(mark, "/issues/"+id+":release") {
			t.Fatalf("want refusal from server, got %v: %s", err, stderr)
		}
		if _, _, err := alice.run(t, bd, "unclaim", id, "--if-assignee", bobSubject); err == nil {
			t.Fatal("released despite a stale holder")
		}
		if status, holder := alice.row(t, bd, id); status != "in_progress" || holder != aliceSubject {
			t.Fatalf("refused release changed %s to %s/%q", id, status, holder)
		}
		alice.mustRun(t, bd, "unclaim", id, "--if-assignee", aliceSubject, "--reason", "handoff", "--json")
		if out := alice.mustRun(t, bd, "comments", id, "--json"); !strings.Contains(out, "handoff") {
			t.Fatalf("missing release reason: %s", out)
		}
		alice.mustRun(t, bd, "update", id, "--claim")
		alice.mustRun(t, bd, "unclaim", id)
		if status, holder := alice.row(t, bd, id); status != "open" || holder != "" {
			t.Fatalf("after unclaim %s = %s/%q", id, status, holder)
		}
	})

	for _, tc := range []struct{ command, flag, edge string }{
		{"duplicate", "--of", "duplicates"},
		{"supersede", "--with", "supersedes"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			id := claimed(t, "old issue")
			target := alice.create(t, bd, "canonical issue")
			if _, _, err := bob.run(t, bd, tc.command, id, tc.flag, target); err == nil {
				t.Fatal("non-holder closed the issue")
			}
			if out := alice.mustRun(t, bd, "show", id, "--json"); strings.Contains(out, target) {
				t.Fatalf("refused close left an edge: %s", out)
			}
			alice.mustRun(t, bd, tc.command, id, tc.flag, target)
			if status, _ := alice.row(t, bd, id); status != "closed" {
				t.Fatalf("%s is %s after %s", id, status, tc.command)
			}
			if status, _ := alice.row(t, bd, target); status != "open" {
				t.Fatalf("target %s is %s", target, status)
			}
			out := alice.mustRun(t, bd, "show", id, "--json")
			if !strings.Contains(out, target) || !strings.Contains(out, tc.edge) {
				t.Fatalf("missing %s edge to %s: %s", tc.edge, target, out)
			}
		})
	}

	t.Run("release", func(t *testing.T) {
		id := claimed(t, "held for release")
		release := func(c *holderGuardClient) (int, string) {
			t.Helper()
			resp, err := http.Post(c.gateway.url+"/v0/beads/issues/"+id+":release", "application/json",
				strings.NewReader(`{"actor":"`+c.name+`-local"}`))
			if err != nil {
				t.Fatalf("[%s] POST release: %v", c.name, err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(body)
		}
		if status, body := release(bob); status != http.StatusConflict || !strings.Contains(body, `"already_claimed"`) {
			t.Errorf("a non-holder's release = %d %s, want 409 already_claimed", status, body)
		}
		if status, assignee := alice.row(t, bd, id); status != "in_progress" || assignee != aliceSubject {
			t.Errorf("after the refused release %s = %s/%q, want in_progress/%q", id, status, assignee, aliceSubject)
		}
		if status, body := release(alice); status != http.StatusOK {
			t.Errorf("the holder's release = %d %s, want 200", status, body)
		}
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "" {
			t.Errorf("after the holder's release %s = %s/%q, want open/unassigned", id, status, assignee)
		}
	})
}

// holderGuardExitCode is the exit status of a bd run: 0 for success, the
// process's code for an exit error, -1 for a process that did not run.
func holderGuardExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}
