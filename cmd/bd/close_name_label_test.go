//go:build cgo

package main

// OPS-1413, "names are labels": an assignee set only by name (`bd create -a
// agent-x`, never claimed, status open) is a label, not a lock. Any actor
// closes such a bead without --force, on the local embedded route and on a
// served (`bd connect`) route behind a gateway that stamps the caller's
// verified subject as the actor — where no subject ever equals a plain name,
// so before this rule nobody could close the bead at all.
//
// The assignee fence still guards a LIVE claim (in_progress): a non-holder's
// close is refused, and a batch close settles each id under the same rule.

import (
	"bytes"
	"context"
	"encoding/json"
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
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/types"
)

func TestCloseNameOnlyAssigneeIsALabelEmbedded(t *testing.T) {
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "nl")

	t.Run("name-only bead closes for another actor", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "name only", "--type", "task", "-a", "agent-x", "--actor", "alice")
		if issue.Status != types.StatusOpen || issue.Assignee != "agent-x" {
			t.Fatalf("seed %s = %s/%q, want open/agent-x", issue.ID, issue.Status, issue.Assignee)
		}
		bdClose(t, bd, dir, issue.ID, "--reason", "names are labels", "--actor", "bob")
		if got := bdShow(t, bd, dir, issue.ID); got.Status != types.StatusClosed || got.Assignee != "agent-x" {
			t.Errorf("after bob's unforced close %s = %s/%q, want closed and still labelled agent-x", issue.ID, got.Status, got.Assignee)
		}
	})

	t.Run("claimed bead still refuses a non-holder", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "claimed", "--type", "task", "--actor", "alice")
		bdUpdate(t, bd, dir, issue.ID, "--claim", "--actor", "alice")
		stdout, stderr, exit := bdRunStreams(t, bd, dir, "close", issue.ID, "--reason", "not mine", "--actor", "bob")
		if exit != 1 {
			t.Fatalf("bob's close of alice's claim %s exited %d, want 1\nstdout:\n%s\nstderr:\n%s", issue.ID, exit, stdout, stderr)
		}
		if want := `cannot close ` + issue.ID + `: assignee is "alice", actor is "bob"; reclaim or use --force to override`; !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks the not-assignee sentence %q:\n%s", want, stderr)
		}
		if got := bdShow(t, bd, dir, issue.ID); got.Status != types.StatusInProgress || got.Assignee != "alice" {
			t.Errorf("after the refused close %s = %s/%q, want in_progress/alice", issue.ID, got.Status, got.Assignee)
		}
		bdClose(t, bd, dir, issue.ID, "--reason", "abandoned", "--actor", "bob", "--force")
		if got := bdShow(t, bd, dir, issue.ID); got.Status != types.StatusClosed {
			t.Errorf("after bob's forced close %s is %s, want closed", issue.ID, got.Status)
		}
	})

	t.Run("batch close settles each id under the same rule", func(t *testing.T) {
		named := bdCreate(t, bd, dir, "batch name only", "--type", "task", "-a", "agent-x", "--actor", "alice")
		held := bdCreate(t, bd, dir, "batch claimed", "--type", "task", "--actor", "alice")
		bdUpdate(t, bd, dir, held.ID, "--claim", "--actor", "alice")
		stdout, stderr, exit := bdRunStreams(t, bd, dir, "close", named.ID, held.ID, "--reason", "batch", "--actor", "bob")
		if exit != 1 {
			t.Fatalf("bob's batch close exited %d, want 1 (the claim refuses)\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		if !strings.Contains(stderr, `cannot close `+held.ID+`: assignee is "alice", actor is "bob"`) {
			t.Errorf("stderr does not refuse the claim %s:\n%s", held.ID, stderr)
		}
		if strings.Contains(stdout+stderr, `cannot close `+named.ID+`:`) {
			t.Errorf("batch refuses the name-only bead %s\nstdout:\n%s\nstderr:\n%s", named.ID, stdout, stderr)
		}
		if got := bdShow(t, bd, dir, named.ID); got.Status != types.StatusClosed {
			t.Errorf("name-only %s after the batch is %s, want closed", named.ID, got.Status)
		}
		if got := bdShow(t, bd, dir, held.ID); got.Status != types.StatusInProgress || got.Assignee != "alice" {
			t.Errorf("claimed %s after the batch = %s/%q, want in_progress/alice", held.ID, got.Status, got.Assignee)
		}
	})
}

func TestCloseNameOnlyAssigneeIsALabelServed(t *testing.T) {
	bd := buildEmbeddedBD(t)
	upstream := nameLabelServe(t)

	const (
		aliceSubject = "sp_alice-0001"
		bobSubject   = "sp_bob-0002"
	)
	alice := newNameLabelClient(t, bd, upstream, "alice", aliceSubject, "local-alice")
	bob := newNameLabelClient(t, bd, upstream, "bob", bobSubject, "local-bob")

	nameOnly := func(t *testing.T, title string) string {
		t.Helper()
		id := alice.create(t, bd, title, "-a", "agent-x")
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "agent-x" {
			t.Fatalf("seed %s = %s/%q, want open/agent-x", id, status, assignee)
		}
		return id
	}
	claimed := func(t *testing.T, title string) string {
		t.Helper()
		id := alice.create(t, bd, title)
		alice.mustRun(t, bd, "update", id, "--claim", "--json")
		if status, assignee := alice.row(t, bd, id); status != "in_progress" || assignee != aliceSubject {
			t.Fatalf("claimed %s = %s/%q, want in_progress/%q (the gateway stamps the claim)", id, status, assignee, aliceSubject)
		}
		return id
	}

	t.Run("name-only bead closes for another subject", func(t *testing.T) {
		id := nameOnly(t, "name only")
		bob.mustRun(t, bd, "close", id, "--reason", "names are labels")
		if status, assignee := alice.row(t, bd, id); status != "closed" || assignee != "agent-x" {
			t.Errorf("after bob's unforced close %s = %s/%q, want closed and still labelled agent-x", id, status, assignee)
		}
	})

	t.Run("name-only bead closes for its creator", func(t *testing.T) {
		id := nameOnly(t, "name only, creator")
		alice.mustRun(t, bd, "close", id, "--reason", "done")
		if status, _ := alice.row(t, bd, id); status != "closed" {
			t.Errorf("after the creator's unforced close %s is %s, want closed", id, status)
		}
	})

	t.Run("claimed bead still refuses a non-holder", func(t *testing.T) {
		id := claimed(t, "claimed")
		stdout, stderr, err := bob.run(t, bd, "close", id, "--reason", "not mine")
		if err == nil {
			t.Fatalf("a non-holder's close of a live claim succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !strings.Contains(stderr, `assignee is "`+aliceSubject+`"`) {
			t.Errorf("the refusal does not name the holder %q:\n%s", aliceSubject, stderr)
		}
		if status, _ := alice.row(t, bd, id); status != "in_progress" {
			t.Errorf("after the refused close %s is %s, want in_progress", id, status)
		}
		bob.mustRun(t, bd, "close", id, "--reason", "abandoned", "--force")
		if status, _ := alice.row(t, bd, id); status != "closed" {
			t.Errorf("after bob's forced close %s is %s, want closed", id, status)
		}
	})

	t.Run("batch close settles each id under the same rule", func(t *testing.T) {
		named := nameOnly(t, "batch name only")
		held := claimed(t, "batch claimed")
		stdout, stderr, err := bob.run(t, bd, "close", named, held, "--reason", "batch")
		if err == nil {
			t.Fatalf("a batch with a non-holder's close of a live claim succeeded\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !strings.Contains(stderr, `assignee is "`+aliceSubject+`"`) {
			t.Errorf("the batch refusal does not name the holder %q:\n%s", aliceSubject, stderr)
		}
		if status, _ := alice.row(t, bd, named); status != "closed" {
			t.Errorf("name-only %s after the batch is %s, want closed", named, status)
		}
		if status, assignee := alice.row(t, bd, held); status != "in_progress" || assignee != aliceSubject {
			t.Errorf("claimed %s after the batch = %s/%q, want in_progress/%q", held, status, assignee, aliceSubject)
		}
	})
}

// nameLabelServe starts an in-process bd serve over a fresh embedded store and
// returns its base URL.
func nameLabelServe(t *testing.T) *url.URL {
	t.Helper()
	ctx := context.Background()
	st, err := embeddeddolt.Open(ctx, t.TempDir(), "beads", "main")
	if err != nil {
		t.Fatalf("open the served store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SetConfig(ctx, "issue_prefix", "nl"); err != nil {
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
		Workspace:         domain.ContextInfo{ProjectID: "proj-name-label", Database: "beads"},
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

// newNameLabelGateway is a double of a hosted gateway's body policy (Beads
// Cloud): every write's `actor`/`author` member is overwritten with the
// caller's verified subject before it reaches bd serve.
func newNameLabelGateway(t *testing.T, upstream *url.URL, subject string) string {
	t.Helper()
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Body != nil {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "gateway: read body", http.StatusBadRequest)
				return
			}
			body = stampNameLabelActor(body, subject)
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			r.Header.Set("Content-Length", strconv.Itoa(len(body)))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func stampNameLabelActor(body []byte, subject string) []byte {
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

// nameLabelClient is one person's http workspace: a `bd connect` to their own
// gateway, with a local actor that is not the gateway's subject.
type nameLabelClient struct {
	name string
	dir  string
	env  []string
}

func newNameLabelClient(t *testing.T, bd string, upstream *url.URL, name, subject, localActor string) *nameLabelClient {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	initGitRepoAt(t, dir)
	c := &nameLabelClient{name: name, dir: dir, env: append(bdEnv(dir), "BEADS_ACTOR="+localActor)}
	c.mustRun(t, bd, "connect", newNameLabelGateway(t, upstream, subject), "--json")
	return c
}

func (c *nameLabelClient) run(t *testing.T, bd string, args ...string) (string, string, error) {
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

func (c *nameLabelClient) mustRun(t *testing.T, bd string, args ...string) string {
	t.Helper()
	stdout, stderr, err := c.run(t, bd, args...)
	if err != nil {
		t.Fatalf("[%s] bd %s failed: %v\nstdout:\n%s\nstderr:\n%s", c.name, strings.Join(args, " "), err, stdout, stderr)
	}
	return stdout
}

func (c *nameLabelClient) create(t *testing.T, bd, title string, extra ...string) string {
	t.Helper()
	args := append([]string{"create", title, "--type", "task", "--json"}, extra...)
	out := c.mustRun(t, bd, args...)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil || created.ID == "" {
		t.Fatalf("[%s] parse create: %v\n%s", c.name, err, out)
	}
	return created.ID
}

func (c *nameLabelClient) row(t *testing.T, bd, id string) (status, assignee string) {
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
