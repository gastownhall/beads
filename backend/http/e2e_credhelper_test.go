package bdhttp_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// credHelperFakeEnv points a Bazel test at the bd-credential-fake go_binary.
const credHelperFakeEnv = "CREDHELPER_FAKE_BIN"

var (
	fakeCredHelperOnce sync.Once
	fakeCredHelperPath string
	fakeCredHelperErr  error
)

// fakeCredHelper returns the absolute path of the beads.credential/v1 test
// double: the runfile under Bazel, else a `go build` of its source.
func fakeCredHelper(t *testing.T) string {
	t.Helper()
	fakeCredHelperOnce.Do(func() {
		if bazeltest.IsBazel() {
			fakeCredHelperPath, fakeCredHelperErr = bazeltest.RunfileEnv(credHelperFakeEnv)
			return
		}
		dir, err := os.MkdirTemp("", "credhelper-fake-e2e")
		if err != nil {
			fakeCredHelperErr = err
			return
		}
		bin := filepath.Join(dir, "bd-credential-fake")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", bin, "./internal/httpclient/credhelper/testdata/fakehelper")
		cmd.Dir = e2eRepoRoot()
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeCredHelperErr = fmt.Errorf("build fake helper: %v\n%s", err, out)
			return
		}
		fakeCredHelperPath = bin
	})
	if fakeCredHelperErr != nil {
		t.Fatal(fakeCredHelperErr)
	}
	return fakeCredHelperPath
}

// startAuthE2EServer is startE2EServer with bearer auth on: the server
// accepts exactly the tokens in tokens.
func startAuthE2EServer(t *testing.T, tokens ...string) string {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokenFile, []byte(strings.Join(tokens, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := httpapi.NewTokenFileAuth(tokenFile)
	if err != nil {
		t.Fatalf("token file auth: %v", err)
	}
	ctx := context.Background()
	reference, err := embeddeddolt.Open(ctx, t.TempDir(), e2eDatabase, "main")
	if err != nil {
		t.Fatalf("open the reference store: %v", err)
	}
	t.Cleanup(func() { _ = reference.Close() })
	if err := reference.SetConfig(ctx, "issue_prefix", "e2e"); err != nil {
		t.Fatalf("set the issue prefix: %v", err)
	}
	cfg := e2eServeConfig(t, reference, e2eProjectID, e2eDatabase)
	cfg.Auth = auth
	srv, err := httpapi.Listen(cfg)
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
	return srv.Addr()
}

// writeHelperCredentials writes a credentials file whose section for addr
// selects method = helper with the fake helper and the given helper.<key>
// entries.
func writeHelperCredentials(t *testing.T, path, addr string, keys map[string]string) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\nmethod = helper\nhelper = %s\n", addr, fakeCredHelper(t))
	for k, v := range keys {
		fmt.Fprintf(&b, "helper.%s = %s\n", k, v)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func helperCalls(t *testing.T, dir string) int {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "call-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return len(m)
}

func noTokenInOutput(t *testing.T, what string, r bdResult) {
	t.Helper()
	if strings.Contains(r.stdout, "canary-") || strings.Contains(r.stderr, "canary-") {
		t.Fatalf("%s printed a helper token: stdout=%s stderr=%s", what, r.stdout, r.stderr)
	}
}

// TestE2E_CredentialHelperAuthenticatesBDList drives the real bd against a
// served bd that requires a bearer token, with the token supplied only by a
// `method = helper` credentials-file section running bd-credential-fake.
func TestE2E_CredentialHelperAuthenticatesBDList(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)

	t.Run("token", func(t *testing.T) {
		const token = "canary-e2e-token"
		addr := startAuthE2EServer(t, token)
		workspace := t.TempDir()
		credFile := filepath.Join(t.TempDir(), "credentials")
		calls := t.TempDir()
		writeHelperCredentials(t, credFile, addr, map[string]string{"dir": calls, "token": token})
		env := []string{"BEADS_CREDENTIALS_FILE=" + credFile}

		connect := runBD(t, bin, workspace, env, e2eConnect(addr, "--expect-project-id", e2eProjectID, "--json")...)
		if connect.code != 0 {
			t.Fatalf("bd connect failed (exit %d): stdout=%s stderr=%s", connect.code, connect.stdout, connect.stderr)
		}
		noTokenInOutput(t, "bd connect", connect)
		before := helperCalls(t, calls)
		list := runBD(t, bin, workspace, env, "list", "--json")
		if list.code != 0 {
			t.Fatalf("bd list failed (exit %d): stdout=%s stderr=%s", list.code, list.stdout, list.stderr)
		}
		noTokenInOutput(t, "bd list", list)
		if n := helperCalls(t, calls) - before; n != 1 {
			t.Fatalf("bd list ran the helper %d times, want 1", n)
		}

		// Control: without the section the server refuses bd list.
		if err := os.WriteFile(credFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if refused := runBD(t, bin, workspace, env, "list", "--json"); refused.code == 0 {
			t.Fatalf("bd list succeeded with no credential; the server is not enforcing auth: %s", refused.stdout)
		}
	})

	t.Run("refresh after 401", func(t *testing.T) {
		const accepted = "canary-tok-2"
		addr := startAuthE2EServer(t, accepted)
		workspace := t.TempDir()
		credFile := filepath.Join(t.TempDir(), "credentials")
		env := []string{"BEADS_CREDENTIALS_FILE=" + credFile}

		writeHelperCredentials(t, credFile, addr, map[string]string{"dir": t.TempDir(), "token": accepted})
		connect := runBD(t, bin, workspace, env, e2eConnect(addr, "--expect-project-id", e2eProjectID, "--json")...)
		if connect.code != 0 {
			t.Fatalf("bd connect failed (exit %d): stdout=%s stderr=%s", connect.code, connect.stdout, connect.stderr)
		}

		// Counter mode: the first get answers canary-tok-1, which the server
		// refuses; the refresh get answers canary-tok-2.
		calls := t.TempDir()
		writeHelperCredentials(t, credFile, addr, map[string]string{"dir": calls, "mode": "counter"})
		list := runBD(t, bin, workspace, env, "list", "--json")
		if list.code != 0 {
			t.Fatalf("bd list failed (exit %d): stdout=%s stderr=%s", list.code, list.stdout, list.stderr)
		}
		noTokenInOutput(t, "bd list", list)
		if n := helperCalls(t, calls); n != 2 {
			t.Fatalf("bd list ran the helper %d times, want 2 (get, then one refresh)", n)
		}
	})
}

func writeHelperCatalog(t *testing.T, home, endpoint string, configs map[string]map[string]string) {
	t.Helper()
	exe, err := bazeltest.RunfileEnv("CREDHELPER_FAKE_BIN")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "bd")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	for id, cfg := range configs {
		if cfg["account"] == "" {
			cfg["account"] = id
		}
		entries = append(entries, map[string]any{"id": id, "helper": exe, "config": cfg, "resources": []string{endpoint, endpoint + "/v-bdp"}})
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "authn.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// Keep this exercise in the short lane too. Distinct replies prove which
// account authorized a read even though both names address the same mount.
func helperServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v-bdp/" {
			fmt.Fprint(w, `{"version":"0.2.3","revision":"demo"}`)
			return
		}
		account := map[string]string{"Bearer canary-writer": "writer", "Bearer canary-reader": "reader", "Bearer canary-tok-2": "fresh"}[r.Header.Get("Authorization")]
		if account == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token"`)
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == "/v-bdp/sys/capabilities":
			fmt.Fprint(w, `{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":{"show":{}}}}`)
		case r.URL.Path == "/v-bdp/a":
			fmt.Fprintf(w, `{"id":{"id":"a"},"type":"issue","body":{"answer":%q}}`, account)
		case strings.HasPrefix(r.URL.Path, "/v0/beads/issues/"):
			fmt.Fprintf(w, `{"revision":"1","id":"bd-123","title":%q,"status":"open","issue_type":"task"}`, account)
		case strings.HasPrefix(r.URL.Path, "/v0/"):
			fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"classic-project"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestE2E_CredentialHelperNamedAccounts(t *testing.T) {
	bin := buildBD(t)
	srv := helperServer(t)
	ws := t.TempDir()
	writer, reader, bad := t.TempDir(), t.TempDir(), t.TempDir()
	configs := map[string]map[string]string{
		"writer":     {"dir": writer, "mode": "stateful", "token": "canary-writer"},
		"twin":       {"account": "writer", "dir": writer, "mode": "stateful", "token": "canary-writer"},
		"different":  {"account": "writer", "dir": writer, "mode": "stateful", "token": "canary-other"},
		"reader":     {"dir": reader, "mode": "get-only", "token": "canary-reader"},
		"bad":        {"dir": bad, "mode": "session", "token": "canary-denied"},
		"v0refresh":  {"dir": t.TempDir(), "mode": "get-only", "short_refresh": "1"},
		"bdprefresh": {"dir": t.TempDir(), "mode": "get-only", "short_refresh": "1"},
	}
	writeHelperCatalog(t, ws, srv.URL, configs)
	check := func(ok bool, want string, args ...string) {
		t.Helper()
		result := runBD(t, bin, ws, nil, args...)
		noTokenInOutput(t, args[0], result)
		if (result.code == 0) != ok || !strings.Contains(result.stdout+result.stderr, want) {
			t.Fatalf("%v: exit %d, stdout=%s stderr=%s", args, result.code, result.stdout, result.stderr)
		}
	}
	check(true, "writer", "remote", "providers", "--json")
	if helperCalls(t, writer)+helperCalls(t, reader) != 0 {
		t.Fatal("offline listing launched a helper")
	}
	for _, proto := range []string{"v0", "bdp"} {
		endpoint := srv.URL
		if proto == "bdp" {
			endpoint += "/v-bdp"
		}
		read := func(id string, ok bool, want string) {
			t.Helper()
			if proto == "bdp" {
				check(ok, want, "-R", id, "bdp", "get", "a", "--json")
			} else {
				check(ok, want, "-R", id, "show", "bd-123", "--json")
			}
		}
		ini := filepath.Join(ws, ".config", "beads", "credentials")
		if err := os.MkdirAll(filepath.Dir(ini), 0700); err != nil {
			t.Fatal(err)
		}
		password := func(role string) {
			t.Helper()
			if err := os.WriteFile(ini, []byte("[remote \"ini\"]\nendpoint = "+endpoint+"\npassword = canary-"+role+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		password("reader")
		name := proto + "ini"
		check(true, name, "remote", "add", name, endpoint, "--protocol", proto)
		check(true, `"checked": false`, "remote", "status", name, "--json")
		check(false, "unavailable", "remote", "status", name, "--check", "--json")
		check(true, "ini", "remote", "login", name, "--provider", "ini", "--json")
		check(true, "password", "remote", "status", name, "--json")
		check(true, "Source: credentials file (named section)", "remote", "status", name)
		check(true, "provision", "remote", "providers", name, "--json")
		password("reader\nusername = unused")
		check(false, "invalid", "remote", "login", name, "--provider", "ini", "--json")
		password("reader")
		check(true, `"accepted": true`, "remote", "status", name, "--check", "--json")
		read(name, true, "reader")
		password("denied")
		check(false, "rejected", "remote", "login", name, "--provider", "ini", "--json")
		password("reader")
		read(name, true, "reader")
		password("writer")
		read(name, false, "")
		check(false, "unavailable", "remote", "status", name, "--check", "--json")
		check(true, "ini", "remote", "login", name, "--provider", "ini", "--json")
		read(name, true, "writer")
		check(true, name, "remote", "logout", name, "--json")
		check(false, "unavailable", "remote", "status", name, "--check", "--json")
		read(name, false, "")
		for _, account := range []string{"writer", "reader"} {
			name := proto + account
			check(true, name, "remote", "add", name, endpoint, "--protocol", proto)
			read(name, false, "")
			check(true, account, "remote", "login", name, "--provider", account, "--json")
			dir := configs[account]["dir"]
			before := helperCalls(t, dir)
			check(true, "AUTH", "remote", "list")
			check(true, "providerName", "remote", "show", name, "--json")
			check(true, "Configuration:", "remote", "show", name)
			read(name, true, account)
			if helperCalls(t, dir) != before+1 {
				t.Fatal("expected a single get per CLI read")
			}
		}
		alias := proto + "alias"
		check(true, alias, "remote", "add", alias, endpoint, "--protocol", proto)
		start := helperCalls(t, writer)
		check(false, "ambiguous", "remote", "login", alias, "--json")
		check(false, "conflict", "remote", "login", alias, "--provider", "different", "--json")
		if helperCalls(t, writer) != start {
			t.Fatal("preflight activated helper")
		}
		session := filepath.Join(writer, "session")
		if err := os.Rename(session, session+".saved"); err != nil {
			t.Fatal(err)
		}
		check(false, "remote logout "+proto+"writer", "remote", "login", alias, "--provider", "twin", "--json")
		if err := os.Rename(session+".saved", session); err != nil {
			t.Fatal(err)
		}
		start = helperCalls(t, writer)
		check(true, "twin", "remote", "login", alias, "--provider", "twin", "--json")
		check(true, "twin", "remote", "show", alias, "--json")
		check(true, "twin", "remote", "login", alias, "--json")
		if helperCalls(t, writer) != start+2 {
			t.Fatal("reuse must only get")
		}
		read(alias, true, "writer")
		snapshot := func() string {
			t.Helper()
			files := map[string]string{}
			if err := filepath.WalkDir(ws, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.Name() == "auth.json" || d.Name() == "config.yaml" {
					b, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					files[d.Name()] = string(b)
				}
				return nil
			}); err != nil || len(files) != 2 {
				t.Fatalf("snapshot: %d files, %v", len(files), err)
			}
			return files["auth.json"] + "\x00" + files["config.yaml"]
		}
		prior := snapshot()
		before := helperCalls(t, bad)
		check(false, "rejected", "remote", "login", proto+"writer", "--provider", "bad", "--json")
		if prior != snapshot() {
			t.Fatal("rejected login changed saved state")
		}
		if helperCalls(t, bad) != before+3 {
			t.Fatal("expected login, get and one refresh")
		}
		read(proto+"writer", true, "writer")
		read(alias, true, "writer")
		read(proto+"reader", true, "reader")
		fresh := proto + "refresh"
		check(true, fresh, "remote", "add", fresh, endpoint, "--protocol", proto)
		check(true, fresh, "remote", "login", fresh, "--provider", fresh, "--json")
		if helperCalls(t, configs[fresh]["dir"]) != 2 {
			t.Fatalf("%s: expected initial get and one successful refresh, got %d", proto, helperCalls(t, configs[fresh]["dir"]))
		}
		start = helperCalls(t, writer)
		check(true, alias, "remote", "logout", proto+"writer", alias, "--json")
		if helperCalls(t, writer) != start+1 {
			t.Fatal("expected one shared logout")
		}
		check(false, "unavailable", "remote", "logout", alias, "--json")
		read(alias, false, "")
		read(proto+"writer", false, "")
		read(proto+"reader", true, "reader")
		start = helperCalls(t, reader)
		configs["reader"]["token"] = "canary-changed"
		writeHelperCatalog(t, ws, srv.URL, configs)
		check(true, "signed out locally", "remote", "logout", proto+"reader")
		if helperCalls(t, reader) != start {
			t.Fatal("stale logout activated changed helper")
		}
		configs["reader"]["token"] = "canary-reader"
		writeHelperCatalog(t, ws, srv.URL, configs)
		read(proto+"reader", false, "")
		check(true, "Logged in to "+proto+"reader via ", "remote", "login", proto+"reader", "--provider", "reader")
		check(true, "local binding only", "remote", "logout", proto+"reader")
		read(proto+"reader", false, "")
	}
}

// Exercise onboarding with no preconfigured resources or accounts. Only a
// validated reply may send a credential, including on the single 401 retry.
func TestE2E_CredentialHelperNewLogin(t *testing.T) {
	bin, ws, dir := buildBD(t), t.TempDir(), t.TempDir()
	// Bazel runfiles may be group-writable or owned by the build worker.
	// Install a private copy as a user would, leaving the shared runfile alone.
	helper := fakeCredHelper(t)
	data, err := os.ReadFile(helper)
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "bd-credential-studio"+filepath.Ext(helper))
	if err := os.WriteFile(exe, data, 0700); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	reject := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if reject {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"code":"unauthorized"}`)
			return
		}
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"test-project"}`)
	}))
	defer srv.Close()
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(seen) }
	derived := func(id, mount string) string {
		return fmt.Sprintf("bd-%x", sha256.Sum256([]byte(id+"\x00"+srv.URL+mount)))
	}
	account := func(mount string) string { return derived("studio", mount) }
	config := map[string]string{"dir": dir, "mode": "onboard", "alpha": account("/a"), "beta": account("/b")}
	studio := map[string]any{"id": "studio", "helper": exe, "newLogin": true, "config": config}
	office := map[string]any{"id": "office", "helper": exe, "resources": []string{srv.URL + "/a"}, "config": map[string]string{"mode": "get-only", "token": "canary-writer", "account": "office"}}
	catalog := filepath.Join(ws, ".config", "bd")
	if err := os.MkdirAll(catalog, 0700); err != nil {
		t.Fatal(err)
	}
	entries := []any{studio, office}
	save := func() {
		t.Helper()
		b, e := json.Marshal(entries)
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(catalog, "authn.json"), b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	save()
	check := func(ok bool, want string, args ...string) {
		t.Helper()
		r := runBD(t, bin, ws, nil, append([]string{"remote"}, args...)...)
		noTokenInOutput(t, args[0], r)
		if (r.code == 0) != ok || !strings.Contains(r.stdout+r.stderr, want) {
			t.Fatalf("%v: %d %s %s", args, r.code, r.stdout, r.stderr)
		}
	}
	fault := func(s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "fault"), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"a", "b"} {
		check(true, name, "add", name, srv.URL+"/"+name, "--protocol", "v0")
	}
	check(true, "New login", "providers")
	check(true, `"newLogin": true`, "providers", "a", "--json")
	check(true, "a", "default", "a")
	check(false, "NAME", "login", "--provider", "studio")
	check(false, "--provider", "login", "a")
	check(false, "providers b", "login", "b", "--provider", "office")
	check(false, "providers b", "login", "b", "--provider", "missing")
	check(false, "exactly one name", "login", "a", "b", "--provider", "studio")
	check(false, "exactly one name", "login", "--all", "--provider", "studio")
	if count() != 0 || helperCalls(t, dir) != 0 {
		t.Fatal("implicit activation")
	}
	check(true, "office", "login", "a", "--provider", "office", "--json")
	for _, mode := range []string{"unsupported", "login-missing", "login-wrong", "get-missing", "get-wrong"} {
		fault(mode)
		before, calls := count(), helperCalls(t, dir)
		check(false, "", "login", "a", "--provider", "studio")
		if count() != before {
			t.Fatal(mode + ": unverified credential reached service")
		}
		if !strings.HasPrefix(mode, "get") && helperCalls(t, dir) != calls+1 {
			t.Fatal("get after rejected login")
		}
		check(true, "office", "status", "a", "--check", "--json")
	}
	fault("")
	for _, name := range []string{"a", "b"} {
		before := helperCalls(t, dir)
		check(true, "studio", "login", name, "--provider", "studio", "--json")
		if helperCalls(t, dir) != before+2 {
			t.Fatal("expected fresh login then get")
		}
		mu.Lock()
		ok := seen[len(seen)-1] == "Bearer canary-"+account("/"+name)
		mu.Unlock()
		if !ok {
			t.Fatal("wrong derived account")
		}
	}
	before := helperCalls(t, dir)
	check(true, "studio", "login", "a", "--provider", "studio", "--json")
	if helperCalls(t, dir) != before+1 {
		t.Fatal("bound account was mutated")
	}
	// A second new-login ID with the same helper at the same mount is a
	// separate account: its own login and binding, and logging out the
	// first leaves it signed in.
	twinDir := t.TempDir()
	twin := map[string]any{"id": "twin", "helper": exe, "newLogin": true, "config": map[string]string{"dir": twinDir, "mode": "onboard", "alpha": derived("twin", "/a"), "beta": derived("twin", "/b")}}
	entries = append(entries, twin)
	save()
	check(true, "a2", "add", "a2", srv.URL+"/a", "--protocol", "v0")
	check(true, "twin", "login", "a2", "--provider", "twin", "--json")
	if helperCalls(t, twinDir) != 2 {
		t.Fatal("a second new-login ID at the same mount did not get its own login")
	}
	mu.Lock()
	ok := seen[len(seen)-1] == "Bearer canary-"+derived("twin", "/a")
	mu.Unlock()
	if !ok {
		t.Fatal("wrong derived account for the second new-login ID")
	}
	mu.Lock()
	reject = true
	mu.Unlock()
	for _, mode := range []string{"refresh-wrong", "refresh-missing"} {
		fault(mode)
		n := count()
		calls := helperCalls(t, dir)
		check(false, "", "status", "a", "--check")
		if count() != n+1 || helperCalls(t, dir) != calls+2 {
			t.Fatal(mode + ": invalid refresh replayed or skipped")
		}
	}
	mu.Lock()
	reject = false
	mu.Unlock()
	fault("")
	twinCalls := helperCalls(t, twinDir)
	check(true, "a", "logout", "a", "--json")
	if helperCalls(t, twinDir) != twinCalls {
		t.Fatal("logging out one new-login ID ran the other's helper")
	}
	check(false, "", "status", "a", "--check")
	check(true, "accepted", "status", "a2", "--check")
	check(true, "accepted", "status", "b", "--check")
	config["changed"] = "yes"
	save()
	before = helperCalls(t, dir)
	check(false, "", "status", "b", "--check")
	if helperCalls(t, dir) != before {
		t.Fatal("changed template activated")
	}
}
