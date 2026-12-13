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
	storeissueops "github.com/steveyegge/beads/internal/storage/issueops"
)

// holderGuardServe starts an in-process bd serve over a fresh embedded store
// and returns its base URL.
func holderGuardServe(t *testing.T) *url.URL {
	t.Helper()
	base, _ := holderGuardServeWithStore(t)
	return base
}

// holderGuardServeWithStore is holderGuardServe that also hands back the
// served store, for a case that must plant state no CLI verb reaches (a
// template's is_template column, say) through the store's own connection.
func holderGuardServeWithStore(t *testing.T) (*url.URL, *embeddeddolt.EmbeddedDoltStore) {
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

func (g *holderGuardGateway) mark() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.writes)
}

// writesSince returns the writes forwarded since mark, for asserting a
// command's exact write footprint rather than only the presence of one.
func (g *holderGuardGateway) writesSince(mark int) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.writes[mark:]...)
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
	upstream, reference := holderGuardServeWithStore(t)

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

	// `bd unclaim` releases through the served Releaser role: the holder's
	// own release is the server's to authorize (it compares the stamped
	// actor), and it must be the only write the command sends.
	t.Run("unclaim", func(t *testing.T) {
		id := claimed(t, "held for release")

		mark := alice.gateway.mark()
		stdout, stderr, err := alice.run(t, bd, "unclaim", id)
		if err != nil {
			t.Fatalf("the holder's unclaim failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if strings.Contains(stderr, "not supported by the http backend") {
			t.Errorf("the unclaim was refused by the http backend:\n%s", stderr)
		}
		writes := alice.gateway.writesSince(mark)
		if len(writes) != 1 || !strings.Contains(writes[0], ":release") {
			t.Errorf("the unclaim sent %d writes %v, want exactly one :release", len(writes), writes)
		}
		if !strings.Contains(stdout, "✓ Unclaimed "+id) {
			t.Errorf("the unclaim does not print the release line:\n%s", stdout)
		}
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "" {
			t.Errorf("after the holder's unclaim %s = %s/%q, want open/unassigned", id, status, assignee)
		}
	})

	// The stranger's release is the server's refusal, but the wire's
	// already_claimed carries no holder, so the CLI re-reads the row to name
	// the holder in the local route's words — and --force releases a foreign
	// claim, as it does locally. Closed and unheld rows keep the local route's
	// plain refusals rather than the server's flattened not_releasable prose.
	t.Run("unclaim refusals", func(t *testing.T) {
		id := claimed(t, "held by another")

		mark := bob.gateway.mark()
		stdout, stderr, err := bob.run(t, bd, "unclaim", id)
		if err == nil {
			t.Fatalf("a non-holder's unclaim succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !bob.gateway.sawWrite(mark, ":release") {
			t.Errorf("the non-holder's unclaim never reached the server: the CLI refused it on its own\nstderr:\n%s", stderr)
		}
		if !strings.Contains(stderr, "Error unclaiming "+id+": issue claimed by a different actor: "+id+" is held by "+aliceSubject) {
			t.Errorf("the refusal is not the local NotOwner sentence naming the holder %q:\n%s", aliceSubject, stderr)
		}
		if strings.Contains(stderr, `held by ""`) {
			t.Errorf("the refusal names an empty holder:\n%s", stderr)
		}
		if status, assignee := alice.row(t, bd, id); status != "in_progress" || assignee != aliceSubject {
			t.Errorf("after the refused unclaim %s = %s/%q, want in_progress/%q", id, status, assignee, aliceSubject)
		}

		stdout, stderr, err = bob.run(t, bd, "unclaim", id, "--force")
		if err != nil {
			t.Fatalf("a non-holder's --force unclaim failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "" {
			t.Errorf("after the forced unclaim %s = %s/%q, want open/unassigned", id, status, assignee)
		}

		closedID := claimed(t, "released then closed")
		alice.mustRun(t, bd, "close", closedID, "--reason", "done")
		stdout, stderr, err = alice.run(t, bd, "unclaim", closedID)
		if err == nil {
			t.Fatalf("the closed issue's unclaim succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !strings.Contains(stderr, "cannot unclaim closed issue "+closedID) {
			t.Errorf("the closed refusal is not the local sentence:\n%s", stderr)
		}

		unheldID := alice.create(t, bd, "never claimed")
		stdout, stderr, err = bob.run(t, bd, "unclaim", unheldID)
		if err == nil {
			t.Fatalf("the unheld issue's unclaim succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !strings.Contains(stderr, "issue "+unheldID+" is not assigned") {
			t.Errorf("the unheld refusal is not the local sentence:\n%s", stderr)
		}
	})

	// A conditional release names the holder it expects, and the server's
	// compare-and-set is the only judge: a missed expectation writes nothing
	// and exits 1 (not 13), while naming the real holder releases even for a
	// caller who does not hold the claim — the expectation replaces the fence.
	t.Run("unclaim --if-assignee", func(t *testing.T) {
		id := claimed(t, "held under a name")

		mark := bob.gateway.mark()
		stdout, stderr, err := bob.run(t, bd, "unclaim", id, "--if-assignee", "carol")
		if err == nil {
			t.Fatalf("a missed --if-assignee released the claim\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 13 {
			t.Errorf("a missed --if-assignee exited 13, want 1:\n%s", stderr)
		} else if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Errorf("a missed --if-assignee exited %v, want 1:\n%s", err, stderr)
		}
		if !strings.Contains(stderr, "Error unclaiming "+id+": assignee mismatch: "+id+" is held by \""+aliceSubject+"\", expected \"carol\"") {
			t.Errorf("the mismatch does not name the holder and the expectation in the local words:\n%s", stderr)
		}
		if !bob.gateway.sawWrite(mark, ":release") {
			t.Errorf("the missed --if-assignee never reached the server: the CLI refused it on its own\nstderr:\n%s", stderr)
		}
		if writes := bob.gateway.writesSince(mark); len(writes) != 1 {
			t.Errorf("a missed --if-assignee sent writes %v, want only the refused release", writes)
		}
		if status, assignee := alice.row(t, bd, id); status != "in_progress" || assignee != aliceSubject {
			t.Errorf("after the missed --if-assignee %s = %s/%q, want in_progress/%q", id, status, assignee, aliceSubject)
		}

		mark = bob.gateway.mark()
		stdout, stderr, err = bob.run(t, bd, "unclaim", id, "--if-assignee", aliceSubject)
		if err != nil {
			t.Fatalf("a matching --if-assignee failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !bob.gateway.sawWrite(mark, ":release") {
			t.Errorf("the matching --if-assignee never reached the server:\n%s", stderr)
		}
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "" {
			t.Errorf("after the matching --if-assignee %s = %s/%q, want open/unassigned", id, status, assignee)
		}
	})

	// The reason rides as a comment through the served comment operation,
	// authored by the stamped subject, and --json prints the re-read row the
	// embedded route prints.
	t.Run("unclaim --reason --json", func(t *testing.T) {
		id := claimed(t, "released with a reason")

		mark := alice.gateway.mark()
		stdout, stderr, err := alice.run(t, bd, "unclaim", id, "--reason", "handing back", "--json")
		if err != nil {
			t.Fatalf("the reasoned unclaim failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		writes := alice.gateway.writesSince(mark)
		if len(writes) != 2 || !strings.Contains(writes[0], ":release") || !strings.Contains(writes[1], "/comments") {
			t.Errorf("the reasoned unclaim sent writes %v, want the release then one comment", writes)
		}

		var rows []struct {
			Status   string `json:"status"`
			Assignee string `json:"assignee"`
			Comments []struct {
				Author string `json:"author"`
				Text   string `json:"text"`
			} `json:"comments"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("parse the unclaim's --json output: %v\n%s", err, stdout)
		}
		if rows[0].Status != "open" || rows[0].Assignee != "" {
			t.Errorf("the --json row = %s/%q, want open/unassigned", rows[0].Status, rows[0].Assignee)
		}

		out := alice.mustRun(t, bd, "show", id, "--json", "--include-comments")
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("parse show %s: %v\n%s", id, err, out)
		}
		if len(rows[0].Comments) != 1 {
			t.Fatalf("the unclaim left %d comments, want exactly one:\n%s", len(rows[0].Comments), out)
		}
		if got := rows[0].Comments[0]; got.Author != aliceSubject || got.Text != "handing back" {
			t.Errorf("the reason comment = %q by %q, want %q by %q (the gateway stamps the author)",
				got.Text, got.Author, "handing back", aliceSubject)
		}
	})

	// `bd duplicate` and `bd supersede` land the edge and the close as ONE
	// all-or-nothing batch request — a refused close cannot leave the link
	// behind — and send no separate dependency write or :close.
	t.Run("duplicate", func(t *testing.T) {
		src := alice.create(t, bd, "the duplicate")
		dst := alice.create(t, bd, "the canonical")

		mark := alice.gateway.mark()
		stdout, stderr, err := alice.run(t, bd, "duplicate", src, "--of", dst)
		if err != nil {
			t.Fatalf("bd duplicate failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if writes := alice.gateway.writesSince(mark); len(writes) != 1 || !strings.Contains(writes[0], ":batchApply") {
			t.Errorf("bd duplicate sent writes %v, want exactly one :batchApply", writes)
		}
		if !strings.Contains(stdout, "✓ Marked "+src+" as duplicate of "+dst+" (closed)") {
			t.Errorf("bd duplicate does not print the local line:\n%s", stdout)
		}
		if status, _ := alice.row(t, bd, src); status != "closed" {
			t.Errorf("after bd duplicate %s is %s, want closed", src, status)
		}
		if out := alice.mustRun(t, bd, "show", src, "--json"); !strings.Contains(out, dst) {
			t.Errorf("after bd duplicate %s carries no edge to %s:\n%s", src, dst, out)
		}
	})

	t.Run("supersede", func(t *testing.T) {
		src := alice.create(t, bd, "the superseded")
		dst := alice.create(t, bd, "the replacement")

		mark := alice.gateway.mark()
		stdout, stderr, err := alice.run(t, bd, "supersede", src, "--with", dst)
		if err != nil {
			t.Fatalf("bd supersede failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if writes := alice.gateway.writesSince(mark); len(writes) != 1 || !strings.Contains(writes[0], ":batchApply") {
			t.Errorf("bd supersede sent writes %v, want exactly one :batchApply", writes)
		}
		if !strings.Contains(stdout, "✓ Marked "+src+" as superseded by "+dst+" (closed)") {
			t.Errorf("bd supersede does not print the local line:\n%s", stdout)
		}
		if status, _ := alice.row(t, bd, src); status != "closed" {
			t.Errorf("after bd supersede %s is %s, want closed", src, status)
		}
		if out := alice.mustRun(t, bd, "show", src, "--json"); !strings.Contains(out, dst) {
			t.Errorf("after bd supersede %s carries no edge to %s:\n%s", src, dst, out)
		}
	})

	// A template's close is the one guard no force bypasses, so a duplicate
	// or supersede naming a template is refused ATOMICALLY: neither the edge
	// nor the close lands, and the refusal keeps the local close prefix with
	// the server's reason. The CLI marks the is_template column directly —
	// no verb reaches it.
	markTemplate := func(id string) {
		t.Helper()
		if err := reference.RunEventsMaintenanceTx(context.Background(), func(ctx context.Context, tx storeissueops.DBTX) error {
			res, err := tx.ExecContext(ctx, "UPDATE issues SET is_template = 1 WHERE id = ?", id)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("mark %s a template: %d rows affected (err %v), want 1", id, n, err)
			}
			return nil
		}); err != nil {
			t.Fatalf("mark %s a template: %v", id, err)
		}
	}
	t.Run("duplicate refuses atomically", func(t *testing.T) {
		for _, cmd := range []struct {
			name   string
			prefix string
			args   func(src, dst string) []string
		}{
			{"duplicate", "failed to close duplicate:", func(src, dst string) []string { return []string{"duplicate", src, "--of", dst} }},
			{"supersede", "failed to close superseded issue:", func(src, dst string) []string { return []string{"supersede", src, "--with", dst} }},
		} {
			t.Run(cmd.name, func(t *testing.T) {
				src := alice.create(t, bd, "the "+cmd.name+" template")
				dst := alice.create(t, bd, "the "+cmd.name+" target")
				markTemplate(src)

				mark := alice.gateway.mark()
				stdout, stderr, err := alice.run(t, bd, cmd.args(src, dst)...)
				if err == nil {
					t.Fatalf("bd %s of a template succeeded\nstdout:\n%s\nstderr:\n%s", cmd.name, stdout, stderr)
				}
				if !strings.Contains(stderr, cmd.prefix) {
					t.Errorf("the refusal does not carry %q:\n%s", cmd.prefix, stderr)
				}
				if !alice.gateway.sawWrite(mark, ":batchApply") {
					t.Errorf("the refused bd %s never reached the server:\n%s", cmd.name, stderr)
				}
				if status, _ := alice.row(t, bd, src); status != "open" {
					t.Errorf("after the refused bd %s the template %s is %s, want open", cmd.name, src, status)
				}
				if out := alice.mustRun(t, bd, "show", src, "--json"); strings.Contains(out, dst) {
					t.Errorf("after the refused bd %s the template %s carries an edge to %s:\n%s", cmd.name, src, dst, out)
				}
			})
		}
	})
}
