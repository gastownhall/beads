//go:build cgo

package main

// A bd process on an http workspace (`bd connect`) comes back to a read that a
// rate-limiting gateway turned away with a 429, rather than failing the
// command. Each case below has the gateway refuse one specific read once, then
// checks that the 429 was really served, that the refused read was sent again,
// that the context was read as often as expected, and that the command still
// succeeded. Each case fails without the retry: the refused read is one the
// command cannot do without.

import (
	"encoding/json"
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

// rateLimitingGateway fronts a bd serve. When armed, it answers the first
// request that matches with a 429 and Retry-After: 0, the shape a
// rate-limiting gateway answers, and forwards everything else.
type rateLimitingGateway struct {
	url string

	mu        sync.Mutex
	match     func(method, path string) bool
	throttled int
	paths     []string
}

func newRateLimitingGateway(t *testing.T, upstream *url.URL) *rateLimitingGateway {
	t.Helper()
	g := &rateLimitingGateway{}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.paths = append(g.paths, r.Method+" "+r.URL.Path)
		limit := g.match != nil && g.match(r.Method, r.URL.Path)
		if limit {
			g.match = nil
			g.throttled++
		}
		g.mu.Unlock()
		if limit {
			w.Header().Set("Content-Type", "application/problem+json")
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"about:blank","title":"Too Many Requests","status":429,"code":"RATE_LIMITED","detail":"rate limited"}`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

// arm clears the log and refuses the next request that match accepts, once.
func (g *rateLimitingGateway) arm(match func(method, path string) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.match, g.throttled, g.paths = match, 0, nil
}

// sent returns how many 429s were served since arm, and every request seen.
func (g *rateLimitingGateway) sent() (throttled int, paths []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.throttled, append([]string(nil), g.paths...)
}

func isContextRead(method, path string) bool {
	return method == http.MethodGet && strings.HasSuffix(path, "/v0/beads/context")
}

func countRequests(paths []string, want func(method, path string) bool) int {
	n := 0
	for _, p := range paths {
		method, path, _ := strings.Cut(p, " ")
		if want(method, path) {
			n++
		}
	}
	return n
}

func runBDBinary(bd, dir string, env []string, args ...string) (string, string, error) {
	cmd := exec.Command(bd, args...)
	cmd.Dir = dir
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func TestHTTPReadRetriesARateLimitedRead(t *testing.T) {
	bd := buildEmbeddedBD(t)
	gateway := newRateLimitingGateway(t, holderGuardServe(t))

	dir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	initGitRepoAt(t, dir)
	// Both caches are off so every process reads the context itself: the
	// counts below are per process, and a borrowed context would skip the
	// read the "ready" row refuses.
	env := append(bdEnv(dir), "BEADS_ACTOR=retry-test",
		"XDG_CACHE_HOME="+filepath.Join(dir, ".cache"),
		"BEADS_HTTP_POLICY_CACHE_TTL=off",
		"BEADS_HTTP_CONTEXT_CACHE_TTL=off")
	mustRun := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := runBDBinary(bd, dir, env, args...)
		if err != nil {
			t.Fatalf("bd %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
		}
		return stdout
	}
	mustRun("connect", gateway.url, "--json")
	var created struct {
		ID string `json:"id"`
	}
	out := mustRun("create", "subject", "--type", "task", "--json")
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil || created.ID == "" {
		t.Fatalf("parse create: %v\n%s", err, out)
	}
	isShowRead := func(method, path string) bool {
		return method == http.MethodGet && strings.HasSuffix(path, "/"+created.ID)
	}
	isListRead := func(method, path string) bool {
		return method == http.MethodGet && strings.HasSuffix(path, "/v0/beads/issues")
	}

	for _, tc := range []struct {
		name string
		args []string
		// limit picks the one read the gateway refuses.
		limit func(method, path string) bool
		// contextReads is how many context reads the command makes with
		// that one refusal: one per process normally, one more when the
		// refused read was the context read itself.
		contextReads int
	}{
		// ready's first request is the handshake's context read, which
		// fails the command when it is refused and not retried.
		{"ready", []string{"ready", "--json"}, isContextRead, 2},
		// list's own read goes through dispatch. (A refused context read
		// does not test list: its first one is a probe whose failure it
		// tolerates, and a later handshake reads the context again.)
		{"list", []string{"list", "--json"}, isListRead, 1},
		// show makes no context read; its issue read is the one refused.
		{"show", []string{"show", created.ID, "--json"}, isShowRead, 0},
	} {
		gateway.arm(tc.limit)
		stdout, stderr, err := runBDBinary(bd, dir, env, tc.args...)
		throttled, paths := gateway.sent()
		t.Logf("bd %s: %d 429s served; requests: %s", tc.name, throttled, strings.Join(paths, ", "))
		if err != nil {
			t.Errorf("bd %s failed on one 429 with Retry-After: %v\nstderr:\n%s\nrequests: %s", tc.name, err, stderr, strings.Join(paths, ", "))
			continue
		}
		if throttled != 1 {
			t.Errorf("bd %s: the gateway served %d 429s, want 1 (requests: %s)", tc.name, throttled, strings.Join(paths, ", "))
		}
		if n := countRequests(paths, tc.limit); n != 2 {
			t.Errorf("bd %s sent the refused read %d times, want 2 (requests: %s)", tc.name, n, strings.Join(paths, ", "))
		}
		if n := countRequests(paths, isContextRead); n != tc.contextReads {
			t.Errorf("bd %s read the context %d times, want %d (requests: %s)", tc.name, n, tc.contextReads, strings.Join(paths, ", "))
		}
		if strings.TrimSpace(stdout) == "" {
			t.Errorf("bd %s printed nothing", tc.name)
		}
	}
}
