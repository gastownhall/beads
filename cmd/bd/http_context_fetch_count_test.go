//go:build cgo

package main

// How many times one bd process asks an http workspace's server for its
// context document (GET /v0/beads/context), per command.
//
// A city that drives a hosted store spawns many short bd processes a second,
// and every one of them that handshakes pays a context read before its real
// request. Against a rate-limited gateway that read is a large share of the
// budget, so it is counted here per command: the in-process memo holds it to
// one per process, and the on-disk context cache lets a process that starts
// within the cache's TTL of another skip it entirely.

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

// contextCountingProxy fronts a bd serve and counts what crosses it.
type contextCountingProxy struct {
	url string

	mu       sync.Mutex
	contexts int
	requests int
	paths    []string
}

func newContextCountingProxy(t *testing.T, upstream *url.URL) *contextCountingProxy {
	t.Helper()
	p := &contextCountingProxy{}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isContext := r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v0/beads/context")
		p.mu.Lock()
		p.requests++
		p.paths = append(p.paths, r.Method+" "+r.URL.Path)
		if isContext {
			p.contexts++
		}
		p.mu.Unlock()
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

// reset zeroes the counters.
func (p *contextCountingProxy) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.contexts, p.requests, p.paths = 0, 0, nil
}

func (p *contextCountingProxy) counts() (contexts, requests int, paths []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.contexts, p.requests, append([]string(nil), p.paths...)
}

type contextCountClient struct {
	dir string
	env []string
}

func newContextCountClient(t *testing.T, bd, serverURL string, extraEnv ...string) *contextCountClient {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	initGitRepoAt(t, dir)
	// XDG_CACHE_HOME places the user cache dir on Linux and the BSDs,
	// LocalAppData on Windows; darwin's follows HOME (bdEnv) to
	// Library/Caches, which measureContextReads clears too.
	cache := filepath.Join(dir, ".cache")
	env := append(bdEnv(dir), "BEADS_ACTOR=counter", "XDG_CACHE_HOME="+cache, "LocalAppData="+cache)
	c := &contextCountClient{dir: dir, env: append(env, extraEnv...)}
	c.mustRun(t, bd, "connect", serverURL, "--json")
	return c
}

func (c *contextCountClient) run(bd string, args ...string) (string, string, error) {
	cmd := exec.Command(bd, args...)
	cmd.Dir = c.dir
	cmd.Env = c.env
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func (c *contextCountClient) mustRun(t *testing.T, bd string, args ...string) string {
	t.Helper()
	stdout, stderr, err := c.run(bd, args...)
	if err != nil {
		t.Fatalf("bd %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
	}
	return stdout
}

func (c *contextCountClient) create(t *testing.T, bd, title string) string {
	t.Helper()
	out := c.mustRun(t, bd, "create", title, "--type", "task", "--json")
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil || created.ID == "" {
		t.Fatalf("parse create: %v\n%s", err, out)
	}
	return created.ID
}

// contextCountCommands is the city's common command mix. Each entry builds its
// argv from a fresh issue id so writes never collide.
var contextCountCommands = []struct {
	name string
	args func(id string) []string
}{
	{"show", func(id string) []string { return []string{"show", id, "--json"} }},
	{"list", func(string) []string { return []string{"list", "--json"} }},
	{"ready", func(string) []string { return []string{"ready", "--json"} }},
	{"query", func(string) []string { return []string{"query", "status=open", "--json"} }},
	{"update", func(id string) []string { return []string{"update", id, "--notes", "n", "--json"} }},
	{"close", func(id string) []string { return []string{"close", id, "--reason", "done", "--json"} }},
	{"create", func(string) []string { return []string{"create", "c", "--type", "task", "--json"} }},
}

// measureContextReads runs each command once cold (an empty user cache dir)
// and once warm (straight after the cold run), and returns the context reads
// and total requests each made.
func measureContextReads(t *testing.T, bd string, proxy *contextCountingProxy, c *contextCountClient) map[string][4]int {
	t.Helper()
	cacheDirs := []string{filepath.Join(c.dir, ".cache"), filepath.Join(c.dir, "Library", "Caches")}
	out := map[string][4]int{}
	for _, cmd := range contextCountCommands {
		var row [4]int
		for pass := 0; pass < 2; pass++ {
			id := c.create(t, bd, "subject "+cmd.name)
			if pass == 0 {
				for _, cacheDir := range cacheDirs {
					if err := os.RemoveAll(cacheDir); err != nil {
						t.Fatalf("clear the cache dir: %v", err)
					}
				}
			}
			proxy.reset()
			c.mustRun(t, bd, cmd.args(id)...)
			contexts, requests, paths := proxy.counts()
			row[pass*2], row[pass*2+1] = contexts, requests
			t.Logf("%s pass %d: %d context / %d requests: %s", cmd.name, pass, contexts, requests, strings.Join(paths, ", "))
		}
		out[cmd.name] = row
	}
	return out
}

func contextReadTable(rows map[string][4]int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n%-8s %14s %14s\n", "command", "cold ctx/req", "warm ctx/req")
	for _, cmd := range contextCountCommands {
		r := rows[cmd.name]
		fmt.Fprintf(&b, "%-8s %8d/%-5d %8d/%-5d\n", cmd.name, r[0], r[1], r[2], r[3])
	}
	return b.String()
}

func TestHTTPCommandsReadTheContextAtMostOncePerProcess(t *testing.T) {
	bd := buildEmbeddedBD(t)
	upstream := holderGuardServe(t)
	proxy := newContextCountingProxy(t, upstream)

	// The cross-process cache off: what one process costs on its own.
	c := newContextCountClient(t, bd, proxy.url, "BEADS_HTTP_CONTEXT_CACHE_TTL=off", "BEADS_HTTP_POLICY_CACHE_TTL=off")
	rows := measureContextReads(t, bd, proxy, c)
	t.Log(contextReadTable(rows))
	for name, r := range rows {
		if r[0] > 1 || r[2] > 1 {
			t.Errorf("bd %s read the context %d (cold) / %d (warm) times in one process, want at most 1", name, r[0], r[2])
		}
	}
}

func TestHTTPCommandsReuseTheCachedContextAcrossProcesses(t *testing.T) {
	bd := buildEmbeddedBD(t)
	upstream := holderGuardServe(t)
	proxy := newContextCountingProxy(t, upstream)

	c := newContextCountClient(t, bd, proxy.url)
	rows := measureContextReads(t, bd, proxy, c)
	t.Log(contextReadTable(rows))
	for name, r := range rows {
		if r[0] > 1 {
			t.Errorf("bd %s read the context %d times cold, want at most 1", name, r[0])
		}
		// claim/close ask the server live about the external-dependency
		// policy (storage.WithLivePolicyProbe), and a create with no
		// --priority asks whether the server pins the default itself
		// (issues.create.defaultPriority, a silent capability a borrowed
		// context never answers), so a cached context does not answer for
		// them; every other command must take it from the cache.
		if name != "close" && name != "create" && r[2] != 0 {
			t.Errorf("bd %s read the context %d times warm, want 0 (the previous process cached it)", name, r[2])
		}
		if r[2] > 1 {
			t.Errorf("bd %s read the context %d times warm, want at most 1", name, r[2])
		}
	}
}
