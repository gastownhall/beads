package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// bd auth login and logout. Canary values only: the secret and every
// minted token are authCanary-derived and must never reach stdout or stderr.

const authTokenCanaryPrefix = authCanary + "-token-"

func runSession(t *testing.T, opts authSessionOptions) authRun {
	t.Helper()
	var out, errb bytes.Buffer
	code := runAuthSession(context.Background(), &out, &errb, opts)
	r := authRun{code: code, stdout: out.String(), stderr: errb.String()}
	r.mustNotLeak(t)
	return r
}

// authTokenEndpoint is an httptest OAuth token endpoint that mints
// authTokenCanaryPrefix<n>.
func authTokenEndpoint(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var mints atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		user, pass, ok := r.BasicAuth()
		if !ok || user != "svc-ci-7" || pass != authCanary || r.PostForm.Get("grant_type") != "client_credentials" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid_client"}`)
			return
		}
		n := mints.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":"%s%d","token_type":"Bearer","expires_in":3600}`, authTokenCanaryPrefix, n)
	}))
	t.Cleanup(srv.Close)
	return srv, &mints
}

// authCCSection writes a client_credentials section for api.example.com
// whose secret is authCanary, and returns the credentials file.
func authCCSection(t *testing.T, endpoint string) (path, secretFile string) {
	t.Helper()
	secretFile = filepath.Join(t.TempDir(), "client.secret")
	if err := os.WriteFile(secretFile, []byte(authCanary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path = authEnv(t, "[api.example.com:443]\nmethod = client_credentials\ntoken_endpoint = "+endpoint+"/oauth2/token\nclient_id = svc-ci-7\nclient_secret_file = "+secretFile+"\nscope = beads:read\n")
	return path, secretFile
}

var authExpiresRE = regexp.MustCompile(`"expires": "[^"]+"`)

// authSessionGolden compares got with testdata/auth_session/<name>.
// BD_UPDATE_GOLDEN=1 under `bazel run` rewrites it in the workspace.
func authSessionGolden(t *testing.T, name, got string) {
	t.Helper()
	rel := filepath.Join("testdata", "auth_session", name)
	if os.Getenv("BD_UPDATE_GOLDEN") == "1" {
		path := rel
		if ws := os.Getenv("BUILD_WORKSPACE_DIRECTORY"); ws != "" {
			path = filepath.Join(ws, "cmd", "bd", rel)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(rel)
	if err != nil {
		t.Fatalf("%v; got:\n%s", err, got)
	}
	if got != string(want) {
		t.Errorf("drifted from %s:\n--- got\n%s\n--- want\n%s", rel, got, want)
	}
}

// client_credentials: login mints exactly once (whatever is cached) and the
// next request reuses that token; logout removes every cache entry for the
// section, including one a rotated secret left; neither prints the secret or
// a token.
func TestAuthLoginLogoutClientCredentials(t *testing.T) {
	srv, mints := authTokenEndpoint(t)
	path, secretFile := authCCSection(t, srv.URL)

	r := runSession(t, authSessionOptions{Login: true, URL: "https://api.example.com", JSON: true})
	if r.code != authExitOK || mints.Load() != 1 {
		t.Fatalf("exit %d mints %d\n%s%s", r.code, mints.Load(), r.stdout, r.stderr)
	}
	norm := func(s string) string {
		s = strings.ReplaceAll(s, path, "@CREDENTIALS_FILE@")
		s = strings.ReplaceAll(s, secretFile, "@SECRET_FILE@")
		return authExpiresRE.ReplaceAllString(s, `"expires": "@EXPIRES@"`)
	}
	authSessionGolden(t, "login_client_credentials.json.golden", norm(r.stdout))

	// A second login mints again (it proves the secret now), text form.
	r = runSession(t, authSessionOptions{Login: true, URL: "https://api.example.com"})
	if r.code != authExitOK || mints.Load() != 2 || !strings.Contains(r.stdout, "Logged in to https://api.example.com:443 with method client_credentials") || !strings.Contains(r.stdout, "expires") {
		t.Fatalf("exit %d mints %d\n%s%s", r.code, mints.Load(), r.stdout, r.stderr)
	}
	// The next request reuses login's token.
	if tok, err := httpclient.NewBearerProvider(mustURL(t, "https://api.example.com")).Token(context.Background()); err != nil || tok != authTokenCanaryPrefix+"2" || mints.Load() != 2 {
		t.Fatalf("after login the ladder minted again (mints %d, err %v)", mints.Load(), err)
	}

	// An entry a rotated secret left (same configuration, another HMAC).
	cacheDir := filepath.Join(filepath.Dir(path), "auth", "cc")
	entries, _ := filepath.Glob(filepath.Join(cacheDir, "*.json"))
	if len(entries) != 1 {
		t.Fatalf("cache entries %v", entries)
	}
	raw, err := os.ReadFile(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	var e map[string]any
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	e["secret_hmac"] = strings.Repeat("ab", 32)
	rotated, _ := json.Marshal(e)
	if err := os.WriteFile(filepath.Join(cacheDir, strings.Repeat("c", 64)+".json"), rotated, 0o600); err != nil {
		t.Fatal(err)
	}
	creds, _ := os.ReadFile(path)

	r = runSession(t, authSessionOptions{URL: "https://api.example.com", JSON: true})
	if r.code != authExitOK {
		t.Fatalf("logout exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	authSessionGolden(t, "logout_client_credentials.json.golden", norm(r.stdout))
	if left, _ := filepath.Glob(filepath.Join(cacheDir, "*.json")); len(left) != 0 {
		t.Errorf("logout left %v", left)
	}
	// It touched no file it does not own.
	if after, _ := os.ReadFile(path); !bytes.Equal(after, creds) {
		t.Error("logout changed the credentials file")
	}
	if b, err := os.ReadFile(secretFile); err != nil || string(b) != authCanary+"\n" {
		t.Errorf("logout changed the secret file: %v", err)
	}
	if mints.Load() != 2 {
		t.Errorf("logout minted")
	}
	r = runSession(t, authSessionOptions{URL: "https://api.example.com"})
	if r.code != authExitOK || !strings.Contains(r.stdout, "Removed 0 cached token entries") {
		t.Errorf("second logout: %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// A mint the token endpoint refuses is login's error, exit 1.
func TestAuthLoginClientCredentialsRefused(t *testing.T) {
	srv, _ := authTokenEndpoint(t)
	_, secretFile := authCCSection(t, srv.URL)
	if err := os.WriteFile(secretFile, []byte(authCanary+"-wrong\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runSession(t, authSessionOptions{Login: true, URL: "https://api.example.com"})
	if r.code != authExitError || !strings.Contains(r.stderr, "Error: ") || !strings.Contains(r.stderr, "api.example.com") {
		t.Fatalf("exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// An env rung in use: nothing to do, exit 3, naming the variable, never
// its value; the helper section it hides never runs.
func TestAuthLoginLogoutEnvRung(t *testing.T) {
	bin := authFakeHelper(t)
	calls := t.TempDir()
	path := authEnv(t, "[api.example.com:443]\nmethod = helper\nhelper = "+bin+"\nhelper.dir = "+calls+"\nhelper.mode = login\n")
	t.Setenv(httpclient.TokenEnv, "api.example.com="+authCanary)
	r := runSession(t, authSessionOptions{Login: true, URL: "https://api.example.com", JSON: true})
	if r.code != authExitNothingToDo {
		t.Fatalf("exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	authSessionGolden(t, "login_env_token.json.golden", strings.ReplaceAll(r.stdout, path, "@CREDENTIALS_FILE@"))
	r = runSession(t, authSessionOptions{URL: "https://api.example.com"})
	if r.code != authExitNothingToDo || !strings.HasPrefix(r.stdout, "bd auth logout: nothing to do: ") || !strings.Contains(r.stdout, "BEADS_HTTP_TOKEN") || !strings.Contains(r.stdout, "cannot log out of") {
		t.Fatalf("logout exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	t.Setenv(httpclient.TokenEnv, "")
	t.Setenv(httpclient.TokenCommandEnv, "api.example.com=echo "+authCanary)
	r = runSession(t, authSessionOptions{Login: true, URL: "https://api.example.com"})
	if r.code != authExitNothingToDo || !strings.Contains(r.stdout, "BEADS_HTTP_TOKEN_COMMAND") {
		t.Fatalf("command rung exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	if got, _ := filepath.Glob(filepath.Join(calls, "call-*.json")); len(got) != 0 {
		t.Errorf("the helper ran under an env rung: %v", got)
	}
	// A static password is nothing to do too.
	authEnv(t, "[api.example.com:443]\npassword = "+authCanary+"\n")
	r = runSession(t, authSessionOptions{URL: "https://api.example.com"})
	if r.code != authExitNothingToDo || !strings.Contains(r.stdout, "static password") {
		t.Fatalf("password exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// No section: exit 1 with a section to add; an unknown method: exit 1.
func TestAuthLoginNoSectionAndUnknownMethod(t *testing.T) {
	path := authEnv(t, "")
	r := runSession(t, authSessionOptions{Login: true, URL: "https://api.example.com", JSON: true})
	if r.code != authExitError {
		t.Fatalf("exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	authSessionGolden(t, "login_no_section.json.golden", strings.ReplaceAll(r.stdout, path, "@CREDENTIALS_FILE@"))
	r = runSession(t, authSessionOptions{Login: true, URL: "https://api.example.com"})
	if r.code != authExitError || !strings.Contains(r.stderr, "[api.example.com:443]\n  method = helper") || !strings.Contains(r.stderr, "method             = client_credentials") {
		t.Fatalf("text: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	authEnv(t, "[api.example.com:443]\nmethod = oidc\n")
	r = runSession(t, authSessionOptions{URL: "https://api.example.com"})
	if r.code != authExitError || !strings.Contains(r.stderr, "not supported") || strings.Contains(r.stderr, "Add a section") {
		t.Fatalf("unknown method: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	r = runSession(t, authSessionOptions{URL: "https://user:" + authCanary + "@api.example.com"})
	if r.code != authExitError {
		t.Fatalf("userinfo: exit %d", r.code)
	}
}

// The helper: login runs its login action (interactive), logout its logout
// action; the subject is shown, never a token.
func TestAuthLoginLogoutHelper(t *testing.T) {
	bin := authFakeHelper(t)
	calls := t.TempDir()
	path := authEnv(t, "[api.example.com:443]\nmethod = helper\nhelper = "+bin+"\nhelper.dir = "+calls+"\nhelper.mode = login\nhelper.token = "+authCanary+"\n")
	r := runSession(t, authSessionOptions{Login: true, URL: "https://api.example.com", JSON: true})
	if r.code != authExitOK {
		t.Fatalf("exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	got := strings.ReplaceAll(r.stdout, path, "@CREDENTIALS_FILE@")
	got = strings.ReplaceAll(got, bin, "@HELPER@")
	authSessionGolden(t, "login_helper.json.golden", got)
	r = runSession(t, authSessionOptions{URL: "https://api.example.com", JSON: true})
	if r.code != authExitOK {
		t.Fatalf("logout exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	got = strings.ReplaceAll(r.stdout, path, "@CREDENTIALS_FILE@")
	authSessionGolden(t, "logout_helper.json.golden", strings.ReplaceAll(got, bin, "@HELPER@"))
	r = runSession(t, authSessionOptions{URL: "https://api.example.com"})
	if r.code != authExitOK || !strings.Contains(r.stdout, "Logged out of https://api.example.com:443 with helper") || !strings.Contains(r.stdout, "as user@example.com") {
		t.Fatalf("logout exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	var actions []string
	recs, _ := filepath.Glob(filepath.Join(calls, "call-*.json"))
	for _, p := range recs {
		b, _ := os.ReadFile(p)
		var rec struct {
			Request struct {
				Action      string `json:"action"`
				Interactive bool   `json:"interactive"`
			} `json:"request"`
		}
		_ = json.Unmarshal(b, &rec)
		actions = append(actions, fmt.Sprintf("%s:%v", rec.Request.Action, rec.Request.Interactive))
	}
	sort.Strings(actions)
	if j := strings.Join(actions, ","); j != "login:true,logout:false,logout:false" {
		t.Errorf("helper calls %v", actions)
	}
	// A failing helper is the verb's error, exit 1.
	authEnv(t, "[api.example.com:443]\nmethod = helper\nhelper = "+bin+"\nhelper.mode = login\nhelper.exit = 4\n")
	if r := runSession(t, authSessionOptions{URL: "https://api.example.com"}); r.code != authExitError {
		t.Errorf("failing helper: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

var (
	authHelperOnce sync.Once
	authHelperBin  string
	authHelperErr  error
)

// authFakeHelper is the bd-credential-fake test double
// (internal/httpclient/credhelper/testdata/fakehelper).
func authFakeHelper(t *testing.T) string {
	t.Helper()
	authHelperOnce.Do(func() {
		if bazeltest.IsBazel() {
			authHelperBin, authHelperErr = bazeltest.RunfileEnv("CREDHELPER_FAKE_BIN")
			return
		}
		dir, err := os.MkdirTemp("", "bd-auth-fake-helper")
		if err != nil {
			authHelperErr = err
			return
		}
		authHelperBin = filepath.Join(dir, "bd-credential-fake")
		if runtime.GOOS == "windows" {
			authHelperBin += ".exe"
		}
		out, err := exec.Command("go", "build", "-o", authHelperBin, "../../internal/httpclient/credhelper/testdata/fakehelper").CombinedOutput()
		if err != nil {
			authHelperErr = fmt.Errorf("build fake helper: %v\n%s", err, out)
		}
	})
	if authHelperErr != nil {
		t.Fatal(authHelperErr)
	}
	return authHelperBin
}

// Logout on a token cache bd cannot trust is exit 1 with a warning on
// stderr and in the JSON detail; it never claims to have removed nothing.
func TestAuthLogoutUntrustedCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no mode bits")
	}
	srv, _ := authTokenEndpoint(t)
	path, _ := authCCSection(t, srv.URL)
	if r := runSession(t, authSessionOptions{Login: true, URL: "https://api.example.com"}); r.code != authExitOK {
		t.Fatalf("login: %d %s", r.code, r.stderr)
	}
	cacheDir := filepath.Join(filepath.Dir(path), "auth", "cc")
	if err := os.Chmod(cacheDir, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cacheDir, 0o700) })
	r := runSession(t, authSessionOptions{URL: "https://api.example.com"})
	if r.code != authExitError || !strings.Contains(r.stderr, "Error: ") || !strings.Contains(r.stderr, "Warning: ") || strings.Contains(r.stdout+r.stderr, "Removed 0") || r.stdout != "" {
		t.Fatalf("text: exit %d\nstdout: %s\nstderr: %s", r.code, r.stdout, r.stderr)
	}
	r = runSession(t, authSessionOptions{URL: "https://api.example.com", JSON: true})
	var rep authSessionReport
	if err := json.Unmarshal([]byte(r.stdout), &rep); err != nil {
		t.Fatal(err)
	}
	if r.code != authExitError || rep.Outcome != "error" || !strings.Contains(rep.Error, "group or other") || !strings.Contains(rep.Detail, "not fully cleared") {
		t.Fatalf("json: exit %d %+v", r.code, rep)
	}
}
