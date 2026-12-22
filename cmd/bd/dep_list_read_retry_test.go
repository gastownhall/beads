//go:build cgo

package main

// A multi-id `bd dep list` on an http workspace (`bd connect`) behind a
// rate-limiting gateway, through the real binary and bd serve: the read retry
// gets the batch past a few 429s, and once it gives up the batch stops at that
// refusal instead of skipping every id.

import (
	"encoding/json"
	"fmt"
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

// depListGateway fronts a bd serve. When armed, it answers the matching
// requests with a 429 and the armed Retry-After, a set number of times or
// forever, and forwards everything else.
type depListGateway struct {
	url string

	mu         sync.Mutex
	match      func(method, path string) bool
	remaining  int // refusals left; negative refuses forever
	retryAfter string
	throttled  int
	paths      []string
}

func newDepListGateway(t *testing.T, upstream *url.URL) *depListGateway {
	t.Helper()
	g := &depListGateway{}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.paths = append(g.paths, r.Method+" "+r.URL.Path)
		limit := g.match != nil && g.remaining != 0 && g.match(r.Method, r.URL.Path)
		if limit {
			if g.remaining > 0 {
				g.remaining--
			}
			g.throttled++
		}
		retryAfter := g.retryAfter
		g.mu.Unlock()
		if limit {
			w.Header().Set("Content-Type", "application/problem+json")
			w.Header().Set("Retry-After", retryAfter)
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

// arm clears the log and refuses the next n requests that match accepts (every
// one when n is negative) with the given Retry-After.
func (g *depListGateway) arm(match func(method, path string) bool, n int, retryAfter string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.match, g.remaining, g.retryAfter, g.throttled, g.paths = match, n, retryAfter, 0, nil
}

// sent returns how many 429s were served since arm, and every request seen.
func (g *depListGateway) sent() (throttled int, paths []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.throttled, append([]string(nil), g.paths...)
}

func TestDepListOverHTTPBehindARateLimiter(t *testing.T) {
	bd := buildEmbeddedBD(t)
	gateway := newDepListGateway(t, holderGuardServe(t))

	dir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	initGitRepoAt(t, dir)
	env := append(bdEnv(dir), "BEADS_ACTOR=dep-retry-test",
		"XDG_CACHE_HOME="+filepath.Join(dir, ".cache"),
		"BEADS_HTTP_POLICY_CACHE_TTL=off")
	mustRun := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := runBDBinary(bd, dir, env, args...)
		if err != nil {
			t.Fatalf("bd %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
		}
		return stdout
	}
	mustRun("connect", gateway.url, "--json")
	var ids []string
	for i := 0; i < 3; i++ {
		var created struct {
			ID string `json:"id"`
		}
		out := mustRun("create", fmt.Sprintf("subject %d", i), "--type", "task", "--json")
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil || created.ID == "" {
			t.Fatalf("parse create: %v\n%s", err, out)
		}
		ids = append(ids, created.ID)
	}
	mustRun("dep", "add", ids[0], ids[1])
	mustRun("dep", "add", ids[1], ids[2])

	// Every read but the context and config reads, so the refusals land on
	// the dep list's own reads.
	isDepRead := func(method, path string) bool {
		return !strings.HasSuffix(path, "/v0/beads/context") && !strings.HasSuffix(path, "/v0/beads/config")
	}
	for _, direction := range []string{"down", "up"} {
		for _, tc := range []struct {
			name       string
			refusals   int
			retryAfter string
			wantOK     bool
			// wantThrottled is how many 429s the gateway serves: each refusal
			// the retry gets past, or every attempt the retry makes (3) before
			// it gives up, or one when Retry-After is past the retry's budget.
			wantThrottled int
		}{
			{"no refusal", 0, "0", true, 0},
			{"one 429 then served", 1, "0", true, 1},
			{"two 429s then served", 2, "0", true, 2},
			{"429 forever", -1, "0", false, 3},
			{"429 forever, Retry-After past the budget", -1, "30", false, 1},
		} {
			t.Run(direction+"/"+tc.name, func(t *testing.T) {
				gateway.arm(isDepRead, tc.refusals, tc.retryAfter)
				args := append([]string{"dep", "list"}, ids...)
				args = append(args, "--direction="+direction, "--json")
				cmd := exec.Command(bd, args...)
				cmd.Dir, cmd.Env = dir, env
				var stdout, stderr strings.Builder
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				err := cmd.Run()
				throttled, paths := gateway.sent()
				t.Logf("err=%v throttled=%d requests=%s\nstdout=%s\nstderr=%s", err, throttled, strings.Join(paths, ", "), strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()))
				if throttled != tc.wantThrottled {
					t.Errorf("the gateway served %d 429s, want %d", throttled, tc.wantThrottled)
				}
				if strings.Contains(stderr.String(), "(skipped)") {
					t.Errorf("stderr = %q, want no argument skipped over a refusal", stderr.String())
				}
				if tc.wantOK {
					if err != nil {
						t.Fatalf("dep list failed: %v", err)
					}
					var rows []map[string]any
					if jerr := json.Unmarshal([]byte(stdout.String()), &rows); jerr != nil || len(rows) != 2 {
						t.Errorf("stdout = %s, want a 2-row array (%v)", stdout.String(), jerr)
					}
					return
				}
				if err == nil {
					t.Fatalf("dep list succeeded behind a gateway refusing every read")
				}
				var envelope map[string]any
				if jerr := json.Unmarshal([]byte(stdout.String()), &envelope); jerr != nil {
					t.Fatalf("stdout %q is not a JSON object: %v", stdout.String(), jerr)
				}
				if msg, _ := envelope["error"].(string); !strings.Contains(msg, "429") {
					t.Errorf("envelope = %v, want an error naming the 429", envelope)
				}
			})
		}
	}
}
