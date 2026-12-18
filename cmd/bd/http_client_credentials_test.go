//go:build cgo

package main

// End to end: the real bd binary, `bd connect` and then `bd create` / `bd
// list`, against an in-process bd serve behind a gateway that admits only an
// access token minted at an httptest OAuth token endpoint, with the
// credentials file's `method = client_credentials` section as the only
// credential configured.

import (
	"encoding/base64"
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

func TestHTTPWorkspaceClientCredentialsEndToEnd(t *testing.T) {
	const (
		clientID = "e2e-client"
		// Canary values, never real credentials.
		secret   = "canary-e2e-secret-91c2"
		tokenPre = "canary-e2e-token-"
	)
	bd := buildEmbeddedBD(t)
	upstream := holderGuardServe(t)

	var mints atomic.Int64
	var mu sync.Mutex
	minted := map[string]bool{}
	var problems []string
	problem := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte(clientID+":"+secret))
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != wantBasic || r.PostForm.Get("grant_type") != "client_credentials" || r.PostForm.Get("scope") != "beads:issues.read beads:issues.create" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid_client"}`)
			return
		}
		n := mints.Add(1)
		tok := fmt.Sprintf("%s%d", tokenPre, n)
		mu.Lock()
		minted["Bearer "+tok] = true
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, tok)
	}))
	t.Cleanup(tokenSrv.Close)

	// The gateway admits only a minted bearer, and checks the secret never
	// reaches it.
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
		r.Header.Del("Authorization")
	}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if strings.Contains(auth, "Basic") || strings.Contains(auth, secret) {
			problem("the client secret reached the beads server on %s %s", r.Method, r.URL.Path)
		}
		mu.Lock()
		ok := minted[auth]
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
	section := fmt.Sprintf("[%s]\nmethod = client_credentials\ntoken_endpoint = %s/oauth2/token\nclient_id = %s\nclient_secret_file = %s\nscope = beads:issues.read beads:issues.create\n",
		gwURL.Host, tokenSrv.URL, clientID, secretFile)
	if err := os.WriteFile(credFile, []byte(section), 0o600); err != nil {
		t.Fatal(err)
	}

	c := &holderGuardClient{name: "cc", dir: dir, env: append(bdEnv(dir), "BEADS_CREDENTIALS_FILE="+credFile)}
	checkNoSecret := func(what, out string) {
		t.Helper()
		if strings.Contains(out, secret) || strings.Contains(out, tokenPre) {
			t.Errorf("%s leaks a credential:\n%s", what, out)
		}
	}

	run := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := c.run(t, bd, args...)
		checkNoSecret("bd "+strings.Join(args, " "), stdout+stderr)
		if err != nil {
			t.Fatalf("bd %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
		}
		return stdout
	}
	run("connect", gw.URL, "--json")
	if mints.Load() == 0 {
		t.Fatal("bd connect succeeded without minting a token")
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(run("create", "minted with client credentials", "--type", "task", "--json"))), &created); err != nil || created.ID == "" {
		t.Fatalf("parse create: %v", err)
	}
	id := created.ID
	out := run("list", "--json")
	if !strings.Contains(out, id) {
		t.Errorf("bd list does not show %s:\n%s", id, out)
	}

	// Without the section the same workspace is refused at the gateway.
	noCreds := &holderGuardClient{name: "nocreds", dir: dir, env: append(bdEnv(dir), "BEADS_CREDENTIALS_FILE="+filepath.Join(private, "absent"))}
	if stdout, stderr, err := noCreds.run(t, bd, "list", "--json"); err == nil {
		t.Errorf("bd list without the credentials section succeeded:\n%s", stdout)
	} else {
		checkNoSecret("the refusal", stdout+stderr)
	}

	// A wrong secret fails with the token endpoint's refusal, naming the
	// section and never the secret.
	if err := os.WriteFile(secretFile, []byte("canary-e2e-secret-wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := c.run(t, bd, "list", "--json")
	if err == nil {
		t.Errorf("bd list with a wrong client secret succeeded:\n%s", stdout)
	}
	for _, want := range []string{"client authentication failed", gwURL.Host} {
		if !strings.Contains(stderr, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stdout+stderr, "canary-e2e-secret") {
		t.Errorf("the refusal leaks the secret:\n%s", stderr)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, p := range problems {
		t.Error(p)
	}
}
