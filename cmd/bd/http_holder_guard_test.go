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
//
// bd duplicate and bd supersede are the exception: their close is forced, as
// the local route's direct close is unguarded, and neither command has a
// --force to override a refusal. So a non-holder's bd duplicate closes the
// holder's claim on every route (the "forces the close" cases).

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
	"github.com/steveyegge/beads/internal/types"
)

// holderGuardServe starts an in-process bd serve over a fresh embedded store
// and returns its base URL.
func holderGuardServe(t *testing.T) *url.URL {
	t.Helper()
	base, _ := holderGuardServeStore(t)
	return base
}

// holderGuardServeStore is holderGuardServe that also returns the served
// store, for a case that seeds a row no CLI command can write (a template).
func holderGuardServeStore(t *testing.T) (*url.URL, *embeddeddolt.EmbeddedDoltStore) {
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
	return base, st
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

// writesSince is the gateway's write log since mark: "METHOD /path" each.
func (g *holderGuardGateway) writesSince(mark int) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.writes[mark:]...)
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
	upstream, served := holderGuardServeStore(t)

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
		// The --json failure reason is the same served refusal, holder named.
		// It is failed[].error in the report on stderr's last line. Read that
		// member: the plain refusal printed above the report names the holder
		// in every mode, and json.Marshal escapes the quotes in the member, so
		// a quoted substring match over stderr passes whatever the member says.
		stdout, stderr, err = bob.run(t, bd, "close", id, "--reason", "not mine", "--json")
		if err == nil {
			t.Fatalf("a non-holder's --json close succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		var report struct {
			Failed []struct {
				ID    string `json:"id"`
				Error string `json:"error"`
			} `json:"failed"`
		}
		if jsonErr := json.Unmarshal([]byte(lastJSONObjectLine(stderr)), &report); jsonErr != nil || len(report.Failed) != 1 || report.Failed[0].ID != id {
			t.Fatalf("the --json failure report = %+v (%v), want exactly one failure, for %s\nstderr:\n%s", report, jsonErr, id, stderr)
		}
		if reason := report.Failed[0].Error; !strings.Contains(reason, `assignee is "`+aliceSubject+`"`) || strings.Contains(reason, "actor is") {
			t.Errorf("the --json failure reason = %q, want the served refusal naming the holder %q and no actor", reason, aliceSubject)
		}
		// "actor is" has no character json.Marshal escapes, so this covers the
		// plain refusal line as well as the report.
		if strings.Contains(stderr, "actor is") {
			t.Errorf("the --json failure reason names an actor the server did not compare:\n%s", stderr)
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

	exitCode := func(err error) int {
		if err == nil {
			return 0
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return -1
	}
	notOwnerWords := func(id string) string {
		return "Error unclaiming " + id + ": issue claimed by a different actor: " + id +
			" is held by " + aliceSubject + "; coordinate with the holder"
	}

	// bd unclaim releases through the served release operation
	// (issues.release): the holder's own release succeeds although its local
	// actor is not the subject the claim stamped.
	t.Run("AC-1 unclaim by the holder", func(t *testing.T) {
		id := claimed(t, "held for the holder's unclaim")

		mark := alice.gateway.mark()
		stdout, stderr, err := alice.run(t, bd, "unclaim", id)
		if code := exitCode(err); code != 0 {
			t.Fatalf("the holder's bd unclaim exited %d (%v)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if strings.Contains(stderr, "not supported by the http backend") {
			t.Errorf("bd unclaim reached an unsupported store method:\n%s", stderr)
		}
		if want := "Unclaimed " + id; !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
		if writes := alice.gateway.writesSince(mark); len(writes) != 1 || writes[0] != "POST /v0/beads/issues/"+id+":release" {
			t.Errorf("bd unclaim's writes = %q, want exactly one POST …/issues/%s:release", writes, id)
		}
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "" {
			t.Errorf("after the holder's unclaim %s = %s/%q, want open/unassigned", id, status, assignee)
		}
	})

	// A non-holder's release reaches the server and is refused there, in the
	// local route's sentence naming the holder; --force releases it.
	t.Run("AC-2 unclaim by a non-holder", func(t *testing.T) {
		id := claimed(t, "held against a stranger's unclaim")

		mark := bob.gateway.mark()
		stdout, stderr, err := bob.run(t, bd, "unclaim", id)
		if code := exitCode(err); code != 1 {
			t.Fatalf("a non-holder's bd unclaim exited %d (%v), want 1\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if !bob.gateway.sawWrite(mark, ":release") {
			t.Errorf("the non-holder's unclaim never reached the server: the CLI refused it on its own\nstderr:\n%s", stderr)
		}
		if want := notOwnerWords(id); !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
		if status, assignee := alice.row(t, bd, id); status != "in_progress" || assignee != aliceSubject {
			t.Errorf("after the refused unclaim %s = %s/%q, want in_progress/%q", id, status, assignee, aliceSubject)
		}

		stdout, stderr, err = bob.run(t, bd, "unclaim", id, "--force")
		if code := exitCode(err); code != 0 {
			t.Fatalf("a forced bd unclaim exited %d (%v)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "" {
			t.Errorf("after the forced unclaim %s = %s/%q, want open/unassigned", id, status, assignee)
		}
	})

	// The wire's not_releasable flattens "closed" with "holds no claim"; the
	// CLI re-reads the row and prints the local route's plain refusal for each.
	t.Run("AC-2 unclaim of a closed or unheld issue", func(t *testing.T) {
		closedID := claimed(t, "claimed then closed")
		alice.mustRun(t, bd, "close", closedID, "--reason", "done")
		stdout, stderr, err := alice.run(t, bd, "unclaim", closedID)
		if code := exitCode(err); code != 1 {
			t.Fatalf("a closed issue's bd unclaim exited %d (%v), want 1\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if want := "cannot unclaim closed issue " + closedID; !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}

		unheldID := alice.create(t, bd, "never claimed")
		stdout, stderr, err = bob.run(t, bd, "unclaim", unheldID)
		if code := exitCode(err); code != 1 {
			t.Fatalf("an unheld issue's bd unclaim exited %d (%v), want 1\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if want := "issue " + unheldID + " is not assigned"; !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	})

	// --if-assignee is the server's compare-and-set: a mismatch names the
	// holder and the expectation and exits 1 (not 13); a match releases.
	t.Run("AC-3 unclaim --if-assignee", func(t *testing.T) {
		id := claimed(t, "held for a conditional unclaim")

		stdout, stderr, err := bob.run(t, bd, "unclaim", id, "--if-assignee", "carol")
		if code := exitCode(err); code != 1 {
			t.Fatalf("a mismatched bd unclaim --if-assignee exited %d (%v), want 1\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if want := `assignee mismatch: ` + id + ` is held by "` + aliceSubject + `", expected "carol"`; !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
		if status, assignee := alice.row(t, bd, id); status != "in_progress" || assignee != aliceSubject {
			t.Errorf("after the mismatched unclaim %s = %s/%q, want in_progress/%q", id, status, assignee, aliceSubject)
		}

		stdout, stderr, err = bob.run(t, bd, "unclaim", id, "--if-assignee", aliceSubject)
		if code := exitCode(err); code != 0 {
			t.Fatalf("a matching bd unclaim --if-assignee exited %d (%v)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "" {
			t.Errorf("after the matching unclaim %s = %s/%q, want open/unassigned", id, status, assignee)
		}
	})

	// The supervisor's "already released" case: the server's compare-and-set
	// refuses an issue nobody holds with a bare precondition_failed, and the
	// re-read shows no holder to name, so the CLI prints the local route's
	// sentence for an unheld issue, never the raw wire problem or `held by ""`.
	t.Run("AC-3 unclaim --if-assignee of an unheld issue", func(t *testing.T) {
		id := alice.create(t, bd, "never claimed, conditionally released")

		stdout, stderr, err := bob.run(t, bd, "unclaim", id, "--if-assignee", "carol")
		if code := exitCode(err); code != 1 {
			t.Fatalf("bd unclaim --if-assignee of an unheld issue exited %d (%v), want 1\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if want := "Error unclaiming " + id + ": issue " + id + " is not assigned"; !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
		for _, raw := range []string{"precondition_failed", `held by ""`} {
			if strings.Contains(stderr, raw) {
				t.Errorf("stderr carries %q:\n%s", raw, stderr)
			}
		}
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "" {
			t.Errorf("after the refused unclaim %s = %s/%q, want open/unassigned", id, status, assignee)
		}
	})

	// --reason is stored through the served comment operation, once, and
	// --json prints the re-read rows as the local route does.
	t.Run("AC-4 unclaim --reason --json", func(t *testing.T) {
		id := claimed(t, "held for an unclaim with a reason")

		mark := alice.gateway.mark()
		stdout, stderr, err := alice.run(t, bd, "unclaim", id, "--reason", "handing back", "--json")
		if code := exitCode(err); code != 0 {
			t.Fatalf("bd unclaim --reason --json exited %d (%v)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if strings.Contains(stderr, "failed to add reason comment") {
			t.Errorf("the reason comment was not stored:\n%s", stderr)
		}
		if !alice.gateway.sawWrite(mark, "/issues/"+id+"/comments") {
			t.Errorf("the reason never reached the served comment operation; writes: %q", alice.gateway.writesSince(mark))
		}
		var rows []struct {
			ID       string `json:"id"`
			Status   string `json:"status"`
			Assignee string `json:"assignee"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("parse bd unclaim --json: %v\n%s", err, stdout)
		}
		if rows[0].ID != id || rows[0].Status != "open" || rows[0].Assignee != "" {
			t.Errorf("bd unclaim --json printed %+v, want %s open and unassigned", rows[0], id)
		}

		out := alice.mustRun(t, bd, "comments", id, "--json")
		var comments []struct {
			Author string `json:"author"`
			Text   string `json:"text"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &comments); err != nil {
			t.Fatalf("parse bd comments --json: %v\n%s", err, out)
		}
		if len(comments) != 1 || comments[0].Text != "handing back" || comments[0].Author != aliceSubject {
			t.Errorf("comments on %s = %+v, want exactly one %q by %q", id, comments, "handing back", aliceSubject)
		}
	})

	// bd duplicate and bd supersede send the edge and the close as ONE served
	// batch (issues:batchApply), never a separate dependency or close request.
	edgeTo := func(t *testing.T, src, dst string) string {
		t.Helper()
		out := alice.mustRun(t, bd, "show", src, "--json")
		var rows []struct {
			Dependencies []struct {
				ID   string `json:"id"`
				Type string `json:"dependency_type"`
			} `json:"dependencies"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("parse show %s: %v\n%s", src, err, out)
		}
		for _, dep := range rows[0].Dependencies {
			if dep.ID == dst {
				return dep.Type
			}
		}
		return ""
	}
	for _, tc := range []struct {
		cmd, flag, depType, text string
		jsonKeys                 [2]string
	}{
		{"duplicate", "--of", "duplicates", "as duplicate of", [2]string{"duplicate", "canonical"}},
		{"supersede", "--with", "supersedes", "as superseded by", [2]string{"superseded", "replacement"}},
	} {
		t.Run("AC-6 "+tc.cmd, func(t *testing.T) {
			for _, asJSON := range []bool{false, true} {
				src := alice.create(t, bd, tc.cmd+" source")
				dst := alice.create(t, bd, tc.cmd+" target")
				args := []string{tc.cmd, src, tc.flag, dst}
				if asJSON {
					args = append(args, "--json")
				}
				mark := alice.gateway.mark()
				stdout, stderr, err := alice.run(t, bd, args...)
				if code := exitCode(err); code != 0 {
					t.Fatalf("bd %s exited %d (%v)\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), code, err, stdout, stderr)
				}
				if writes := alice.gateway.writesSince(mark); len(writes) != 1 || writes[0] != "POST /v0/beads/issues:batchApply" {
					t.Errorf("bd %s's writes = %q, want exactly one POST …/issues:batchApply", tc.cmd, writes)
				}
				if asJSON {
					var got map[string]any
					if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &got); err != nil {
						t.Fatalf("parse bd %s --json: %v\n%s", tc.cmd, err, stdout)
					}
					if got[tc.jsonKeys[0]] != src || got[tc.jsonKeys[1]] != dst || got["status"] != "closed" {
						t.Errorf("bd %s --json printed %v, want %s=%s %s=%s status=closed", tc.cmd, got, tc.jsonKeys[0], src, tc.jsonKeys[1], dst)
					}
				} else if want := "Marked " + src + " " + tc.text + " " + dst + " (closed)"; !strings.Contains(stdout, want) {
					t.Errorf("stdout lacks %q:\n%s", want, stdout)
				}
				if status, _ := alice.row(t, bd, src); status != "closed" {
					t.Errorf("after bd %s, %s is %s, want closed", tc.cmd, src, status)
				}
				if got := edgeTo(t, src, dst); got != tc.depType {
					t.Errorf("after bd %s, %s's edge to %s is %q, want %q", tc.cmd, src, dst, got, tc.depType)
				}
			}
		})
	}

	// The batch's close is FORCED, as the local route's direct close is
	// unguarded: a source alice holds and an open issue blocks still closes
	// with its edge when bob runs the command, as it does on a local
	// workspace. An unforced close would be refused by both the assignee
	// fence and the blocker policy, and neither command has a --force.
	for _, tc := range []struct{ cmd, flag, depType string }{
		{"duplicate", "--of", "duplicates"},
		{"supersede", "--with", "supersedes"},
	} {
		t.Run("AC-6 "+tc.cmd+" forces the close", func(t *testing.T) {
			src := claimed(t, tc.cmd+" source alice holds")
			blocker := alice.create(t, bd, tc.cmd+" open blocker of the source")
			alice.mustRun(t, bd, "dep", "add", src, blocker, "--json")
			dst := alice.create(t, bd, tc.cmd+" target of a held source")

			mark := bob.gateway.mark()
			stdout, stderr, err := bob.run(t, bd, tc.cmd, src, tc.flag, dst)
			if code := exitCode(err); code != 0 {
				t.Fatalf("bob's bd %s of alice's blocked claim exited %d (%v), want 0\nstdout:\n%s\nstderr:\n%s", tc.cmd, code, err, stdout, stderr)
			}
			if writes := bob.gateway.writesSince(mark); len(writes) != 1 || writes[0] != "POST /v0/beads/issues:batchApply" {
				t.Errorf("bd %s's writes = %q, want exactly one POST …/issues:batchApply", tc.cmd, writes)
			}
			if status, _ := alice.row(t, bd, src); status != "closed" {
				t.Errorf("after bob's bd %s, alice's claim %s is %s, want closed", tc.cmd, src, status)
			}
			if got := edgeTo(t, src, dst); got != tc.depType {
				t.Errorf("after bob's bd %s, %s's edge to %s is %q, want %q", tc.cmd, src, dst, got, tc.depType)
			}
		})
	}

	// A refused close refuses the whole batch: a template's close is refused
	// whatever the force, and the edge must not land without it.
	for _, tc := range []struct{ cmd, flag, prefix string }{
		{"duplicate", "--of", "failed to close duplicate: "},
		{"supersede", "--with", "failed to close superseded issue: "},
	} {
		t.Run("AC-7 "+tc.cmd+" refuses atomically", func(t *testing.T) {
			tmpl := &types.Issue{Title: tc.cmd + " template", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask, IsTemplate: true}
			if err := served.CreateIssue(context.Background(), tmpl, "test"); err != nil {
				t.Fatalf("seed a template: %v", err)
			}
			dst := alice.create(t, bd, tc.cmd+" target of a template")

			stdout, stderr, err := alice.run(t, bd, tc.cmd, tmpl.ID, tc.flag, dst)
			if code := exitCode(err); code != 1 {
				t.Fatalf("bd %s on a template exited %d (%v), want 1\nstdout:\n%s\nstderr:\n%s", tc.cmd, code, err, stdout, stderr)
			}
			if !strings.Contains(stderr, tc.prefix) {
				t.Errorf("stderr lacks %q:\n%s", tc.prefix, stderr)
			}
			if status, _ := alice.row(t, bd, tmpl.ID); status != "open" {
				t.Errorf("after the refused bd %s, template %s is %s, want open", tc.cmd, tmpl.ID, status)
			}
			if got := edgeTo(t, tmpl.ID, dst); got != "" {
				t.Errorf("after the refused bd %s, template %s carries a %q edge to %s: the batch was not atomic", tc.cmd, tmpl.ID, got, dst)
			}
		})
	}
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
