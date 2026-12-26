//go:build cgo

package main

// A bd process on an http workspace (`bd connect`) sends a write again when a
// hosted gateway refused it without sending it on: a 503 whose problem has
// code `unavailable` and reason `not_forwarded` (the gateway's admission had
// no free slot). Nothing reached the server, so the resend is the write's first
// delivery. Any other refusal of a write is reported, never resent: the same
// 503 without the reason makes no claim, and a 502 outcome_unknown is a write
// that may have been applied.
//
// Each case runs the real bd binary against an in-process bd serve through a
// gateway double that refuses writes the way the hosted gateway does and never
// forwards a refused one. It checks the exit, how many times the write was
// sent, that every send carried the same body, and what the server holds.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// gatewayNotForwardedBody is gascity/beads-team-server#563's
	// v0gw.NotForwarded, member for member.
	gatewayNotForwardedBody = `{"status":503,"title":"Service Unavailable","code":"unavailable",` +
		`"detail":"the gateway's request slots for this project are in use, so this request was not sent and nothing was performed; retry after the indicated delay",` +
		`"reason":"not_forwarded","request_id":"v0gw_writeretrytest"}`
	gatewayUnavailableBody = `{"status":503,"title":"Service Unavailable","code":"unavailable",` +
		`"detail":"the project's beads service is unavailable; retry after the indicated delay","request_id":"v0gw_writeretrytest"}`
	gatewayOutcomeUnknownBody = `{"status":502,"title":"Bad Gateway","code":"outcome_unknown",` +
		`"detail":"the write may have been applied; check before retrying","request_id":"v0gw_writeretrytest"}`
)

// refusingWriteGateway fronts a bd serve. When armed it answers the next
// `times` writes with status, body and a Retry-After of retryAfter, as the
// hosted gateway answers, without forwarding them, and forwards everything
// else. A write is any request but a GET, a HEAD and the POST batch get, which
// is a read. It records every write it saw and each write's body.
type refusingWriteGateway struct {
	url string

	mu          sync.Mutex
	times       int
	status      int
	body        string
	retryAfter  string
	refused     int
	writes      []string
	writeBodies [][]byte
}

func newRefusingWriteGateway(t *testing.T, upstream *url.URL) *refusingWriteGateway {
	t.Helper()
	g := &refusingWriteGateway{}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || strings.HasSuffix(r.URL.Path, ":batchGet") {
			proxy.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "gateway: read body", http.StatusBadRequest)
			return
		}
		g.mu.Lock()
		g.writes = append(g.writes, r.Method+" "+r.URL.Path)
		g.writeBodies = append(g.writeBodies, body)
		refuse := g.times > 0
		status, answer, retryAfter := g.status, g.body, g.retryAfter
		if refuse {
			g.times--
			g.refused++
		}
		g.mu.Unlock()
		if refuse {
			w.Header().Set("Content-Type", "application/problem+json")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Request-Id", "v0gw_writeretrytest")
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

// arm clears the log and refuses the next times writes with status, body and
// a Retry-After of retryAfter ("" for none).
func (g *refusingWriteGateway) arm(times, status int, body, retryAfter string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.times, g.status, g.body, g.retryAfter = times, status, body, retryAfter
	g.refused, g.writes, g.writeBodies = 0, nil, nil
}

// seen returns how many writes were refused since arm, every write seen, and
// whether every write carried the same body.
func (g *refusingWriteGateway) seen() (refused int, writes []string, sameBody bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	sameBody = true
	for _, b := range g.writeBodies {
		if !bytes.Equal(b, g.writeBodies[0]) {
			sameBody = false
		}
	}
	return g.refused, append([]string(nil), g.writes...), sameBody
}

func TestHTTPWriteResendsOnlyWhatTheGatewayNeverForwarded(t *testing.T) {
	bd := buildEmbeddedBD(t)
	gateway := newRefusingWriteGateway(t, holderGuardServe(t))

	dir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	initGitRepoAt(t, dir)
	env := append(bdEnv(dir), "BEADS_ACTOR=write-retry-test",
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
	// titled counts the issues titled title, closed ones included.
	titled := func(t *testing.T, title string) int {
		t.Helper()
		var rows []struct {
			Title string `json:"title"`
		}
		out := mustRun(t, "list", "--all", "--json")
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil {
			t.Fatalf("parse list: %v\n%s", err, out)
		}
		n := 0
		for _, r := range rows {
			if r.Title == title {
				n++
			}
		}
		return n
	}
	status := func(t *testing.T, id string) string {
		t.Helper()
		var rows []struct {
			Status string `json:"status"`
		}
		out := mustRun(t, "show", id, "--json")
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("parse show %s: %v\n%s", id, err, out)
		}
		return rows[0].Status
	}

	// Every case leaves the gateway forwarding, whatever it consumed.
	disarm := func(t *testing.T) { t.Cleanup(func() { gateway.arm(0, 0, "", "") }) }

	t.Run("a create the gateway did not forward twice is sent a third time and made once", func(t *testing.T) {
		disarm(t)
		const title = "created after two refusals"
		gateway.arm(2, http.StatusServiceUnavailable, gatewayNotForwardedBody, "0")
		stdout, stderr, err := run("create", title, "--type", "task", "--json")
		refused, writes, same := gateway.seen()
		if err != nil {
			t.Fatalf("bd create: %v\nstderr:\n%s\nwrites: %v", err, stderr, writes)
		}
		if refused != 2 || len(writes) != 3 || !same {
			t.Errorf("refused %d, sent %v (same body %v); want 2 refusals, then the same create once more", refused, writes, same)
		}
		if strings.TrimSpace(stdout) == "" {
			t.Error("bd create printed nothing")
		}
		if n := titled(t, title); n != 1 {
			t.Errorf("the server holds %d issues titled %q, want 1", n, title)
		}
	})

	t.Run("a claim the gateway did not forward is sent again and lands", func(t *testing.T) {
		disarm(t)
		id := create(t, "claimed after a refusal")
		// The gateway's own Retry-After, honored: the resend waits a second.
		gateway.arm(1, http.StatusServiceUnavailable, gatewayNotForwardedBody, "1")
		start := time.Now()
		_, stderr, err := run("update", id, "--claim", "--json")
		refused, writes, same := gateway.seen()
		if err != nil {
			t.Fatalf("bd update --claim: %v\nstderr:\n%s\nwrites: %v", err, stderr, writes)
		}
		if refused != 1 || len(writes) != 2 || !same {
			t.Errorf("refused %d, sent %v (same body %v); want 1 refusal, then the same claim once more", refused, writes, same)
		}
		if waited := time.Since(start); waited < time.Second {
			t.Errorf("the claim landed %v after its refusal, want the gateway's 1s Retry-After honored", waited)
		}
		if got := status(t, id); got != "in_progress" {
			t.Errorf("after the claim: status %q, want in_progress", got)
		}
	})

	t.Run("a close the gateway did not forward is sent again and lands", func(t *testing.T) {
		disarm(t)
		id := create(t, "closed after a refusal")
		gateway.arm(1, http.StatusServiceUnavailable, gatewayNotForwardedBody, "0")
		_, stderr, err := run("close", id, "--json")
		refused, writes, same := gateway.seen()
		if err != nil {
			t.Fatalf("bd close: %v\nstderr:\n%s\nwrites: %v", err, stderr, writes)
		}
		if refused != 1 || len(writes) != 2 || !same {
			t.Errorf("refused %d, sent %v (same body %v); want 1 refusal, then the same close once more", refused, writes, same)
		}
		if got := status(t, id); got != "closed" {
			t.Errorf("after the close: status %q, want closed", got)
		}
	})

	t.Run("a gateway that keeps refusing gets three sends and the command fails", func(t *testing.T) {
		disarm(t)
		const title = "never forwarded"
		gateway.arm(100, http.StatusServiceUnavailable, gatewayNotForwardedBody, "0")
		stdout, stderr, err := run("create", title, "--type", "task", "--json")
		refused, writes, _ := gateway.seen()
		if err == nil {
			t.Fatalf("bd create succeeded through a gateway that refused every send (writes: %v)", writes)
		}
		if refused != 3 || len(writes) != 3 {
			t.Errorf("refused %d of %v, want 3 sends, all refused", refused, writes)
		}
		// --json reports the failure as an {"error": ...} object on stdout.
		if !strings.Contains(stdout+stderr, "503 unavailable") {
			t.Errorf("output = %q %q, want the gateway's 503", stdout, stderr)
		}
		if n := titled(t, title); n != 0 {
			t.Errorf("the server holds %d issues titled %q, want 0", n, title)
		}
	})

	t.Run("the same 503 without not_forwarded is not resent", func(t *testing.T) {
		disarm(t)
		const title = "refused without the marker"
		gateway.arm(1, http.StatusServiceUnavailable, gatewayUnavailableBody, "5")
		_, _, err := run("create", title, "--type", "task", "--json")
		refused, writes, _ := gateway.seen()
		if err == nil {
			t.Fatalf("bd create succeeded on a 503 it should not have resent (writes: %v)", writes)
		}
		if refused != 1 || len(writes) != 1 {
			t.Errorf("refused %d, sent %v; want the create sent once", refused, writes)
		}
		if n := titled(t, title); n != 0 {
			t.Errorf("the server holds %d issues titled %q, want 0", n, title)
		}
	})

	t.Run("a 502 outcome_unknown is not resent", func(t *testing.T) {
		disarm(t)
		const title = "outcome unknown"
		gateway.arm(1, http.StatusBadGateway, gatewayOutcomeUnknownBody, "")
		stdout, stderr, err := run("create", title, "--type", "task", "--json")
		refused, writes, _ := gateway.seen()
		if err == nil {
			t.Fatalf("bd create succeeded on a 502 outcome_unknown (writes: %v)", writes)
		}
		if refused != 1 || len(writes) != 1 {
			t.Errorf("refused %d, sent %v; want the create sent once", refused, writes)
		}
		if !strings.Contains(stdout+stderr, "outcome_unknown") {
			t.Errorf("output = %q %q, want the gateway's outcome_unknown", stdout, stderr)
		}
	})
}
