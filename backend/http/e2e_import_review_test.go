//go:build cgo

package bdhttp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// importProxyReq is one write the import proxy saw.
type importProxyReq struct {
	Method, Path string
	DryRun       bool
	IDs          []string
}

// importProxy fronts an in-process bd serve, recording every write and
// letting a test rewrite an import answer or a listing.
type importProxy struct {
	mu        sync.Mutex
	reqs      []importProxyReq
	onImport  func(w http.ResponseWriter, forward func() *httptest.ResponseRecorder) bool
	rewriteLs func([]byte) []byte
}

func (p *importProxy) set(onImport func(http.ResponseWriter, func() *httptest.ResponseRecorder) bool, rewriteLs func([]byte) []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs, p.onImport, p.rewriteLs = nil, onImport, rewriteLs
}

func (p *importProxy) writes() []importProxyReq {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.reqs)
}

func copyRecorded(w http.ResponseWriter, rec *httptest.ResponseRecorder, body []byte) {
	for k, v := range rec.Header() {
		if k != "Content-Length" {
			w.Header()[k] = v
		}
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(body)
}

func (p *importProxy) handler(up *httputil.ReverseProxy) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			p.mu.Lock()
			rw := p.rewriteLs
			p.mu.Unlock()
			if rw != nil && r.URL.Path == "/v0/beads/issues" {
				r2 := r.Clone(context.Background())
				r2.Header.Del("Accept-Encoding")
				rec := httptest.NewRecorder()
				up.ServeHTTP(rec, r2)
				copyRecorded(w, rec, rw(rec.Body.Bytes()))
				return
			}
			up.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		rq := importProxyReq{Method: r.Method, Path: r.URL.Path}
		if r.URL.Path == "/v0/beads/issues:import" {
			var b struct {
				DryRun *bool `json:"dry_run"`
				Issues []struct {
					Issue struct {
						ID string `json:"id"`
					} `json:"issue"`
				} `json:"issues"`
			}
			_ = json.Unmarshal(body, &b)
			rq.DryRun = b.DryRun != nil && *b.DryRun
			for _, is := range b.Issues {
				rq.IDs = append(rq.IDs, is.Issue.ID)
			}
		}
		p.mu.Lock()
		p.reqs = append(p.reqs, rq)
		onImport := p.onImport
		p.mu.Unlock()
		forward := func() *httptest.ResponseRecorder {
			r2 := r.Clone(context.Background())
			r2.Body = io.NopCloser(bytes.NewReader(body))
			r2.ContentLength = int64(len(body))
			r2.Header.Del("Accept-Encoding")
			rec := httptest.NewRecorder()
			up.ServeHTTP(rec, r2)
			return rec
		}
		if onImport != nil && rq.Path == "/v0/beads/issues:import" && !rq.DryRun && onImport(w, forward) {
			return
		}
		rec := forward()
		copyRecorded(w, rec, rec.Body.Bytes())
	})
}

type importProxyEnv struct {
	bin   string
	dir   string
	proxy *importProxy
	bd    func(args ...string) bdResult
}

// connectThroughImportProxy starts a bd serve, fronts it with an importProxy
// and `bd connect`s a workspace to the proxy over the v0 wire.
func connectThroughImportProxy(t *testing.T) *importProxyEnv {
	t.Helper()
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr := startE2EServer(t)
	target, err := url.Parse("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	p := &importProxy{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: p.handler(httputil.NewSingleHostReverseProxy(target)), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	dir := t.TempDir()
	env := []string{"BEADS_ACTOR=importer"}
	// Always the v0 wire, in the BDP tier too: the proxy reads and rewrites v0
	// import bodies and problem documents. Over BDP the same pipeline runs
	// (the front-door matrix and TestE2E_ImportOverHTTP cover that tier).
	if r := runBD(t, bin, dir, env, "connect", "http://"+ln.Addr().String(), "--expect-project-id", e2eProjectID, "--json"); r.code != 0 {
		t.Fatalf("bd connect failed (exit %d): stdout=%s stderr=%s", r.code, r.stdout, r.stderr)
	}
	return &importProxyEnv{bin: bin, dir: dir, proxy: p, bd: func(args ...string) bdResult {
		t.Helper()
		return runBD(t, bin, dir, env, args...)
	}}
}

func importRowLine(id, title, extra string) string {
	return fmt.Sprintf(`{"id":%q,"title":%q,"status":"open","priority":2,"issue_type":"task","created_at":%q,"updated_at":%q%s}`,
		id, title, importE2EAt, importE2EAt, extra)
}

// terminalHazards are the runes server text must never carry to stderr.
var terminalHazards = map[string]string{"ESC": "\x1b", "BEL": "\x07", "C1 CSI": "\u009b"}

func assertNoTerminalHazards(t *testing.T, what, out string) {
	t.Helper()
	for name, s := range terminalHazards {
		if strings.Contains(out, s) {
			t.Errorf("%s: raw %s reached the terminal: %q", what, name, out)
		}
	}
}

// TestE2E_ImportOverHTTPKeepsServerTextOffTheTerminal: a hostile server's text
// (a 403 detail, skipped_dependencies, a stored status read back for the
// change summary) never reaches stderr with a control sequence in it, and a
// skipped dependency naming a row the request did not carry is refused.
func TestE2E_ImportOverHTTPKeepsServerTextOffTheTerminal(t *testing.T) {
	e := connectThroughImportProxy(t)

	hostile := "your role does not allow importIssues \x1b[31mRED\x1b[0m BEL\x07 OSC\x1b]0;pwned\x07 C1\u009b31m"
	e.proxy.set(func(w http.ResponseWriter, _ func() *httptest.ResponseRecorder) bool {
		doc, _ := json.Marshal(map[string]any{"type": "about:blank", "title": "Forbidden", "status": 403, "code": "forbidden\x1b[1m", "detail": hostile})
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write(doc)
		return true
	}, nil)
	r := e.bd("import", writeImportE2EFile(t, importRowLine("ha-1", "a", ""), importRowLine("ha-2", "b", "")))
	if r.code == 0 {
		t.Fatalf("a 403 import exited 0: %s", r.stderr)
	}
	if !strings.Contains(r.stderr, "your role does not allow importIssues") {
		t.Errorf("the 403's text is not printed: %q", r.stderr)
	}
	assertNoTerminalHazards(t, "403 detail", r.stderr)

	rewrite := func(issueID string) func(http.ResponseWriter, func() *httptest.ResponseRecorder) bool {
		return func(w http.ResponseWriter, forward func() *httptest.ResponseRecorder) bool {
			rec := forward()
			var doc map[string]any
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &doc) != nil {
				copyRecorded(w, rec, rec.Body.Bytes())
				return true
			}
			doc["skipped_dependencies"] = []map[string]string{{
				"issue_id": issueID, "depends_on_id": "x\x1b]0;owned\x07", "reason": "gone \x1b[31mRED\x1b[0m\u009b2J",
			}}
			b, _ := json.Marshal(doc)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)
			return true
		}
	}
	e.proxy.set(rewrite("hb-1"), nil)
	r = e.bd("import", writeImportE2EFile(t, importRowLine("hb-1", "a", ""), importRowLine("hb-2", "b", "")))
	if r.code != 0 {
		t.Fatalf("import with a rewritten skipped dependency: exit %d: %s", r.code, r.stderr)
	}
	if !strings.Contains(r.stderr, "Skipped dependency: hb-1 -> x]0;owned: gone [31mRED[0m2J") {
		t.Errorf("the skipped dependency is not reported stripped: %q", r.stderr)
	}
	assertNoTerminalHazards(t, "skipped dependency", r.stderr)

	e.proxy.set(rewrite("hz-9\x1b[2J"), nil)
	r = e.bd("import", writeImportE2EFile(t, importRowLine("hc-1", "a", "")))
	if r.code == 0 || !strings.Contains(r.stderr, "a row this import request did not carry") {
		t.Errorf("a skipped dependency of a row the request did not carry: exit %d stderr %q, want a refusal", r.code, r.stderr)
	}
	assertNoTerminalHazards(t, "stranger skipped dependency", r.stderr)

	// A stored status read back for the change summary.
	e.proxy.set(nil, nil)
	if r := e.bd("import", writeImportE2EFile(t, importRowLine("hs-1", "before", ""))); r.code != 0 {
		t.Fatalf("base import: %s", r.stderr)
	}
	e.proxy.set(nil, func(b []byte) []byte {
		return bytes.ReplaceAll(b, []byte(`"status":"open"`), []byte(`"status":"open\u001b]0;pwned\u0007\u001b[2J"`))
	})
	next := fmt.Sprintf(`{"id":"hs-1","title":"after","status":"in_progress","priority":2,"issue_type":"task","created_at":%q,"updated_at":"2026-03-03T03:04:05Z"}`, importE2EAt)
	r = e.bd("import", writeImportE2EFile(t, next))
	if r.code != 0 {
		t.Fatalf("update import: exit %d: %s", r.code, r.stderr)
	}
	if !strings.Contains(r.stderr, "hs-1: status open") {
		t.Errorf("the change summary is missing: %q", r.stderr)
	}
	assertNoTerminalHazards(t, "change summary", r.stderr)
}

// TestE2E_ImportOverHTTPRefusesABareImport: on a connected workspace a bare
// `bd import` never reads the workspace's tracked issues.jsonl into the server.
func TestE2E_ImportOverHTTPRefusesABareImport(t *testing.T) {
	e := connectThroughImportProxy(t)
	if err := os.WriteFile(filepath.Join(e.dir, ".beads", "issues.jsonl"), []byte(importRowLine("bare-1", "from the tracked export", "")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.proxy.set(nil, nil)
	r := e.bd("import", "--json")
	if r.code == 0 {
		t.Fatalf("bare bd import on a connected workspace exited 0: %s %s", r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout+r.stderr, "bd import -") {
		t.Errorf("the refusal does not say how to import: %s %s", r.stdout, r.stderr)
	}
	if w := e.proxy.writes(); len(w) != 0 {
		t.Errorf("a bare import sent %d writes: %+v", len(w), w)
	}
	if out := e.bd("show", "bare-1", "--json"); out.code == 0 {
		t.Errorf("the server holds bare-1 after a bare import: %s", out.stdout)
	}
}

// TestE2E_ImportOverHTTPDedupMatchesTheLocalTwin: --dedup reads every open
// title on every plane, pinned and wisp rows included, so the served run
// skips exactly what a local run of the same file skips.
func TestE2E_ImportOverHTTPDedupMatchesTheLocalTwin(t *testing.T) {
	e := connectThroughImportProxy(t)
	localDir := t.TempDir()
	local := func(args ...string) bdResult {
		t.Helper()
		return runBD(t, e.bin, localDir, []string{"BEADS_ACTOR=importer"}, args...)
	}
	if r := local("init", "--prefix", "e2e", "--quiet"); r.code != 0 {
		t.Fatalf("local init: %s %s", r.stdout, r.stderr)
	}
	for name, run := range map[string]func(args ...string) bdResult{"served": e.bd, "local": local} {
		mustRun(t, run, "create", "Dup open title", "--json")
		pinned := firstJSONField(t, mustRun(t, run, "create", "Dup pinned title", "--json").stdout, "id")
		mustRun(t, run, "update", pinned, "--status", "pinned", "--json")
		mustRun(t, run, "create", "Dup wisp title", "--ephemeral", "--json")
		closed := firstJSONField(t, mustRun(t, run, "create", "Dup closed title", "--json").stdout, "id")
		mustRun(t, run, "close", closed, "--json")
		_ = name
	}
	file := writeImportE2EFile(t,
		importRowLine("dd-1", "Dup open title", ""),
		importRowLine("dd-2", "Dup pinned title", ""),
		importRowLine("dd-3", "Dup wisp title", ""),
		importRowLine("dd-4", "Dup closed title", ""),
		importRowLine("dd-5", "Unique title", ""),
	)
	for _, dry := range []bool{true, false} {
		args := []string{"import", file, "--dedup", "--json"}
		if dry {
			args = append(args, "--dry-run")
		}
		lr := parseImportDedup(t, "local", mustRun(t, local, args...))
		sr := parseImportDedup(t, "served", mustRun(t, e.bd, args...))
		if lr.DedupSkipped == 0 {
			t.Fatalf("dry=%t: the local twin skipped nothing; the fixture proves nothing", dry)
		}
		if !slices.Equal(sr.IDs, lr.IDs) || sr.DedupSkipped != lr.DedupSkipped || sr.Created != lr.Created {
			t.Errorf("dry=%t: served %+v, local %+v; --dedup must skip the same rows", dry, sr, lr)
		}
	}
}

type importDedupReport struct {
	Created      int      `json:"created"`
	DedupSkipped int      `json:"dedup_skipped"`
	IDs          []string `json:"ids"`
}

func parseImportDedup(t *testing.T, what string, r bdResult) importDedupReport {
	t.Helper()
	var rep importDedupReport
	if err := json.Unmarshal([]byte(strings.TrimSpace(r.stdout)), &rep); err != nil {
		t.Fatalf("%s: parse %q: %v", what, r.stdout, err)
	}
	return rep
}

// TestE2E_ImportOverHTTPKeepsKnownStaleRowsOffTheWire: a row older than the
// stored one is filtered before the plan and never sent, and memories are
// written before the first issue chunk.
func TestE2E_ImportOverHTTPKeepsKnownStaleRowsOffTheWire(t *testing.T) {
	e := connectThroughImportProxy(t)
	newer := fmt.Sprintf(`{"id":"st-1","title":"newer","status":"open","priority":2,"issue_type":"task","created_at":%q,"updated_at":"2026-06-01T00:00:00Z"}`, importE2EAt)
	if r := e.bd("import", writeImportE2EFile(t, newer)); r.code != 0 {
		t.Fatalf("base import: %s", r.stderr)
	}
	e.proxy.set(nil, nil)
	r := e.bd("import", writeImportE2EFile(t,
		importRowLine("st-1", "older", ""),
		importRowLine("st-2", "fresh", ""),
		`{"_type":"memory","key":"st-mem","value":"saved first"}`,
	), "--json")
	if r.code != 0 {
		t.Fatalf("import: exit %d: %s", r.code, r.stderr)
	}
	firstImport, firstMemory := -1, -1
	for i, w := range e.proxy.writes() {
		if w.Path == "/v0/beads/issues:import" && !w.DryRun {
			if firstImport < 0 {
				firstImport = i
			}
			if slices.Contains(w.IDs, "st-1") {
				t.Errorf("the known-stale row st-1 was sent in %+v", w)
			}
		}
		if strings.HasPrefix(w.Path, "/v0/beads/memories") && firstMemory < 0 {
			firstMemory = i
		}
	}
	if firstImport < 0 || firstMemory < 0 || firstMemory > firstImport {
		t.Errorf("writes %+v: want the memory written before the first issue chunk", e.proxy.writes())
	}
	if !strings.Contains(r.stdout, `"st-1"`) || !strings.Contains(r.stdout, "stale_skipped_ids") {
		t.Errorf("the report does not name st-1 stale: %s", r.stdout)
	}
}

// TestE2E_ServeInAConnectedWorkspaceDoesNotRelayImports: bd serve inside a
// `bd connect` workspace withholds issues.import and refuses a direct import,
// so nothing reaches its upstream on its credential.
func TestE2E_ServeInAConnectedWorkspaceDoesNotRelayImports(t *testing.T) {
	e := connectThroughImportProxy(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := ln.Addr().String()
	_ = ln.Close()
	cmd := exec.Command(e.bin, "serve", "--addr", relay)
	cmd.Dir = e.dir
	cmd.Env = minimalBDEnv(e.dir, "BEADS_ACTOR=relay-owner")
	var serveErr bytes.Buffer
	cmd.Stderr, cmd.Stdout = &serveErr, &serveErr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start bd serve: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
		}
	})
	var caps []string
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := http.Get("http://" + relay + "/v0/beads/context")
		if err == nil {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var doc struct {
				Capabilities []string `json:"capabilities"`
			}
			if json.Unmarshal(raw, &doc) == nil && resp.StatusCode == http.StatusOK {
				caps = doc.Capabilities
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("bd serve did not come up: %v\n%s", err, serveErr.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
	if slices.Contains(caps, "issues.import") {
		t.Errorf("bd serve in a connected workspace advertises issues.import: %v", caps)
	}
	if !slices.Contains(caps, "issues.list") {
		t.Fatalf("the relay's context lists no ordinary capability; the check above proves nothing: %v", caps)
	}

	e.proxy.set(nil, nil)
	body := `{"actor":"curl-user","issues":[{"issue":` + importRowLine("rel-1", "relayed", "") + `}]}`
	resp, err := http.Post("http://"+relay+"/v0/beads/issues:import", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST to the relay: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Errorf("a direct import to the relay answered %d: %s", resp.StatusCode, raw)
	}
	for _, w := range e.proxy.writes() {
		if w.Path == "/v0/beads/issues:import" {
			t.Errorf("the relay sent an import upstream: %+v", w)
		}
	}
}
