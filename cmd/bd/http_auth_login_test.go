//go:build cgo

package main

// End to end: the real bd binary's bd auth login and logout on an http
// workspace (`bd connect`) whose credential is a client_credentials section,
// against an in-process bd serve behind a gateway that admits only a minted
// token.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestHTTPWorkspaceAuthLoginLogoutEndToEnd(t *testing.T) {
	const (
		clientID = "e2e-login-client"
		// Canary values, never real credentials.
		secret   = "canary-login-secret-5d1e"
		tokenPre = "canary-login-token-"
	)
	bd := buildEmbeddedBD(t)
	upstream := holderGuardServe(t)

	var mints atomic.Int64
	var mu sync.Mutex
	minted := map[string]bool{}
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if user, pass, ok := r.BasicAuth(); !ok || user != clientID || pass != secret {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid_client"}`)
			return
		}
		tok := fmt.Sprintf("%s%d", tokenPre, mints.Add(1))
		mu.Lock()
		minted["Bearer "+tok] = true
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, tok)
	}))
	t.Cleanup(tokenSrv.Close)

	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
		r.Header.Del("Authorization")
	}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ok := minted[r.Header.Get("Authorization")]
		mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token"`)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"status":401,"code":"unauthenticated","detail":"missing or invalid bearer token","request_id":"e2e"}`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(gw.Close)
	gwURL, err := url.Parse(gw.URL)
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepoAt(t, dir)
	private := t.TempDir()
	secretFile := filepath.Join(private, "client.secret")
	if err := os.WriteFile(secretFile, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(private, "credentials")
	if err := os.WriteFile(credFile, []byte(fmt.Sprintf("[%s]\nmethod = client_credentials\ntoken_endpoint = %s/oauth2/token\nclient_id = %s\nclient_secret_file = %s\n", gwURL.Host, tokenSrv.URL, clientID, secretFile)), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &holderGuardClient{name: "login", dir: dir, env: append(bdEnv(dir), "BEADS_CREDENTIALS_FILE="+credFile)}
	run := func(wantCode int, args ...string) string {
		t.Helper()
		stdout, stderr, err := c.run(t, bd, args...)
		if strings.Contains(stdout+stderr, secret) || strings.Contains(stdout+stderr, tokenPre) {
			t.Errorf("bd %s leaks a credential:\n%s%s", strings.Join(args, " "), stdout, stderr)
		}
		code := 0
		if ee, ok := err.(interface{ ExitCode() int }); ok && err != nil {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("bd %s: %v", strings.Join(args, " "), err)
		}
		if code != wantCode {
			t.Fatalf("bd %s: exit %d, want %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), code, wantCode, stdout, stderr)
		}
		return stdout
	}
	run(0, "connect", gw.URL, "--json")
	afterConnect := mints.Load()

	// login (the workspace's server, no <url>) mints exactly once...
	var rep authSessionReport
	if err := json.Unmarshal([]byte(run(0, "auth", "login", "--json")), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Outcome != "logged_in" || rep.Method != "client_credentials" || rep.TargetSource != "workspace" || rep.Expires == nil {
		t.Fatalf("login report %+v", rep)
	}
	if got := mints.Load(); got != afterConnect+1 {
		t.Fatalf("login minted %d times", got-afterConnect)
	}
	// ...and the next commands (other processes) reuse its token.
	run(0, "create", "after login", "--type", "task", "--json")
	run(0, "list", "--json")
	if got := mints.Load(); got != afterConnect+1 {
		t.Fatalf("commands after login minted %d more", got-afterConnect-1)
	}

	// logout deletes the shared cache entries; the next command mints.
	rep = authSessionReport{}
	if err := json.Unmarshal([]byte(run(0, "auth", "logout", gw.URL, "--json")), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Outcome != "logged_out" || rep.Removed == nil || *rep.Removed < 1 {
		t.Fatalf("logout report %+v", rep)
	}
	if left, _ := filepath.Glob(filepath.Join(private, "auth", "cc", "*.json")); len(left) != 0 {
		t.Errorf("logout left cache entries %v", left)
	}
	before := mints.Load()
	run(0, "list", "--json")
	if mints.Load() != before+1 {
		t.Errorf("after logout the next command did not mint")
	}

	// An env token: nothing to do, exit 3.
	envTok := &holderGuardClient{name: "env", dir: dir, env: append(bdEnv(dir), "BEADS_CREDENTIALS_FILE="+credFile, "BEADS_HTTP_TOKEN="+gwURL.Hostname()+"=canary-login-token-env")}
	stdout, stderr, err := envTok.run(t, bd, "auth", "logout")
	if ee, ok := err.(interface{ ExitCode() int }); !ok || ee.ExitCode() != 3 || !strings.Contains(stdout, "BEADS_HTTP_TOKEN") || strings.Contains(stdout+stderr, "canary-login-token-env") {
		t.Errorf("env rung logout: %v\n%s%s", err, stdout, stderr)
	}
}
