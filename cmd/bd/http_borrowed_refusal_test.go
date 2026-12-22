//go:build cgo

package main

// A refusal bd makes from a capability's absence is confirmed against the
// server when the context it read was borrowed from the cross-process cache:
// a copy cached before the server was upgraded must not refuse an operation
// the server now advertises.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// capabilityStripper is a reverse proxy to a bd serve that, while strip is
// set, removes token from the context's capabilities: the server as it was
// before an upgrade added the token.
type capabilityStripper struct {
	token    string
	mu       sync.Mutex
	strip    bool
	contexts int
}

func newCapabilityStripper(t *testing.T, upstream *url.URL, token string) (*capabilityStripper, *url.URL) {
	t.Helper()
	p := &capabilityStripper{token: token}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
		r.Header.Del("Accept-Encoding")
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.Method != http.MethodGet || !strings.HasSuffix(resp.Request.URL.Path, "/v0/beads/context") {
			return nil
		}
		p.mu.Lock()
		p.contexts++
		strip := p.strip
		p.mu.Unlock()
		if !strip {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			return err
		}
		caps, _ := doc["capabilities"].([]any)
		kept := caps[:0:0]
		for _, c := range caps {
			if c != p.token {
				kept = append(kept, c)
			}
		}
		doc["capabilities"] = kept
		if body, err = json.Marshal(doc); err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return p, u
}

// set turns stripping on or off (off: the server has been upgraded) and resets
// the context-read count.
func (p *capabilityStripper) set(strip bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.strip = strip
	p.contexts = 0
}

func (p *capabilityStripper) reads() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.contexts
}

var borrowedRefusalCases = []struct {
	name  string
	extra []string
}{
	{"cache on (default TTL)", nil},
	{"control: cache off", []string{"BEADS_HTTP_CONTEXT_CACHE_TTL=off"}},
}

// `bd close --continue` refuses when the server does not advertise
// issues.advanceMolecule; a borrowed copy predating the token is confirmed
// live first, and the close goes through.
func TestHTTPCloseContinueConfirmsABorrowedAbsenceLive(t *testing.T) {
	bd := buildEmbeddedBD(t)
	for _, tc := range borrowedRefusalCases {
		t.Run(tc.name, func(t *testing.T) {
			p, stripped := newCapabilityStripper(t, holderGuardServe(t), "issues.advanceMolecule")
			p.set(true)
			c := newContextCountClient(t, bd, stripped.String(), tc.extra...)
			id := c.create(t, bd, "step")
			c.mustRun(t, bd, "update", id, "--notes", "n", "--json")
			p.set(false)
			stdout, stderr, err := c.run(bd, "close", id, "--continue", "--reason", "done", "--json")
			if err != nil || strings.Contains(stdout+stderr, "does not advertise") {
				t.Fatalf("close --continue after the upgrade: err=%v\n%s%s", err, stdout, stderr)
			}
			if tc.extra == nil && p.reads() != 1 {
				t.Errorf("context reads = %d, want exactly 1 (the borrowed absence confirmed live)", p.reads())
			}
		})
	}
}

// The holder's own close behind a stamping gateway (#7425) needs the server
// to enforce the assignee guard (issues.close.autoCloseMolecule); a borrowed
// copy predating the token is confirmed live before bd falls back to its
// local assignee check, and the close reaches the server.
func TestHTTPHolderCloseConfirmsABorrowedAbsenceLive(t *testing.T) {
	bd := buildEmbeddedBD(t)
	for _, tc := range borrowedRefusalCases {
		t.Run(tc.name, func(t *testing.T) {
			p, stripped := newCapabilityStripper(t, holderGuardServe(t), "issues.close.autoCloseMolecule")
			p.set(true)
			alice := newHolderGuardClient(t, bd, stripped, "alice", "sp_alice-0001", "local-alice")
			alice.env = append(alice.env, tc.extra...)
			id := alice.create(t, bd, "held")
			alice.mustRun(t, bd, "update", id, "--claim", "--json")
			p.set(false)
			mark := alice.gateway.mark()
			stdout, stderr, err := alice.run(t, bd, "close", id, "--reason", "done")
			reached := alice.gateway.sawWrite(mark, ":batchClose") || alice.gateway.sawWrite(mark, ":close")
			if err != nil || !reached {
				t.Fatalf("holder close after the upgrade: err=%v reached-server=%v\nstdout: %s\nstderr: %s", err, reached, stdout, stderr)
			}
			if tc.extra == nil && p.reads() != 1 {
				t.Errorf("context reads = %d, want exactly 1 (the borrowed absence confirmed live)", p.reads())
			}
		})
	}
}
