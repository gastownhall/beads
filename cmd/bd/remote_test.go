//go:build cgo

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/zalando/go-keyring"
)

func TestNamedRemoteAccounts(t *testing.T) {
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	dir, home := t.TempDir(), t.TempDir()
	var leaks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasPrefix(r.URL.Path, "/team/") {
			if r.Header.Get("Authorization") != "" {
				leaks.Add(1)
			}
			http.Error(w, "wrong scope", 401)
			return
		}
		name := ""
		switch r.Header.Get("Authorization") {
		case "Bearer test-bad-bearer", "Bearer test-denied-bearer", "Bearer test-down-bearer":
			// Public discovery must not conceal a protected read refusal.
			if r.URL.Path == "/team/" {
				fmt.Fprint(w, `{"version":"0.2.3","revision":"demo"}`)
				return
			}
			if r.URL.Path == "/team/sys/capabilities" {
				status := map[string]int{"Bearer test-bad-bearer": 401, "Bearer test-denied-bearer": 403, "Bearer test-down-bearer": 503}
				w.WriteHeader(status[r.Header.Get("Authorization")])
				return
			}
			w.WriteHeader(404)
			return
		case "Bearer test-work-bearer":
			name = "office"
		case "Bearer test-home-bearer":
			name = "home"
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(401)
			fmt.Fprint(w, `{"status":401,"code":"unauthenticated"}`)
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/team") {
		case "/":
			fmt.Fprint(w, `{"version":"0.2.3","revision":"demo"}`)
		case "/sys/capabilities":
			fmt.Fprintf(w, `{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":{"show":{},"call":{}},"scope":{"name":"%s"}}}`, name)
		case "/a", "/b":
			fmt.Fprintf(w, `{"id":{"id":"%s"},"type":"issue","body":{"answer":"%s"}}`, filepath.Base(r.URL.Path), name)
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(404)
			fmt.Fprint(w, `{"status":404,"code":"resource-not-found"}`)
		}
	}))
	defer srv.Close()
	base := srv.URL + "/team"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "BD_NO_UPDATE=1", "BD_REMOTE=", "BEADS_DIR=", "BEADS_DB=", "BD_DB=", "BEADS_HTTP_TOKEN=", "BEADS_HTTP_TOKEN_COMMAND=", "BD_TOKEN_WORK=test-work-bearer", "BD_TOKEN_HOME=test-home-bearer", "BD_TOKEN_BAD=test-bad-bearer", "BD_TOKEN_DENIED=test-denied-bearer", "BD_TOKEN_DOWN=test-down-bearer"}
	check := func(success bool, want string, args ...string) {
		t.Helper()
		c := exec.CommandContext(t.Context(), bin, args...)
		c.Dir = dir
		c.Env = append(os.Environ(), env...)
		out, err := c.CombinedOutput()
		if strings.Contains(string(out), `"placement":`) || strings.Contains(strings.ReplaceAll(string(out), "linked-bearer", ""), "-bearer") || strings.Contains(string(out), `"account":`) || strings.Contains(string(out), `"source":`) {
			t.Fatal("credential appeared in command output")
		}
		if (err == nil) != success || !strings.Contains(string(out), want) {
			t.Fatalf("%q: %v %s", args, err, out)
		}
	}
	for _, n := range []string{"work", "personal"} {
		check(true, n, "remote", "add", n, base, "--protocol", "bdp")
	}
	check(true, "BDP (forced, unverified)", "remote", "show", "work")
	check(true, "bearer", "remote", "providers", "work", "--json")
	check(false, "unknown provider", "remote", "login", "work", "--provider", "missing")
	check(false, "non-empty bearer token", "remote", "login", "work", "--provider", "bearer", "--with-token")
	check(false, "exactly one", "remote", "login", "work", "personal", "--with-token")
	for _, args := range [][]string{nil, {"--all"}, {"work", "personal"}, {"work", "work"}} {
		check(false, "exactly one", append([]string{"remote", "login", "--token-file", "missing"}, args...)...)
	}
	for _, args := range [][]string{{"--with-token"}, {"--token-env", "BD_TOKEN_WORK"}, {"--provider", "bearer"}, {"--device"}, {"--browser"}} {
		check(false, "choose only one", append([]string{"remote", "login", "work", "--token-file", "missing"}, args...)...)
	}
	check(false, "private regular", "remote", "login", "work", "--token-file=")
	check(false, "private regular", "remote", "login", "work", "--token-file", "missing", "--json")
	check(true, "Logged in to", "remote", "login", "work", "--provider", "bearer", "--token-env", "BD_TOKEN_WORK")
	check(true, "Logged in to", "remote", "login", "personal", "--token-env", "BD_TOKEN_HOME")
	check(true, "BDP (forced)", "remote", "show", "work")
	check(true, "IDENTITY", "remote", "whoami", "--all")
	for _, variable := range []string{"BD_TOKEN_BAD", "BD_TOKEN_DENIED", "BD_TOKEN_DOWN"} {
		want := "rejected"
		if variable == "BD_TOKEN_DOWN" {
			want = "unavailable"
		}
		check(false, want, "remote", "login", "work", "--token-env", variable, "--json")
		check(true, "office", "-R", "work", "bdp", "get", "a")
	}
	check(true, "Logged in to", "remote", "login", "work", "--token-env", "BD_TOKEN_HOME")
	check(true, "home", "-R", "work", "bdp", "get", "a")
	check(true, "Logged in to", "remote", "login", "work", "--token-env", "BD_TOKEN_WORK")
	check(true, "office", "-R", "work", "bdp", "get", "a")
	check(true, "personal", "remote", "default", "personal")
	check(true, "work", "connect", "work")
	if _, err := os.Stat(filepath.Join(dir, ".beads")); !os.IsNotExist(err) {
		t.Fatal("named connect created workspace")
	}
	check(false, "unknown remote", "connect", "missing")
	check(false, "only to a URL", "connect", "personal", "--allow-plaintext")
	check(false, "disconnect", "connect", base, "--force")
	check(true, "directory", "context", "--json")
	check(true, "personal", "-R", "personal", "context")
	check(true, "personal", "remote", "default")
	check(true, "work", "connect")
	check(true, "directory", "remote", "list")
	check(true, "user", "remote", "show", "personal")
	check(false, "unknown flag", "remote", "default", "--for", "directory")
	check(false, "unknown flag", "remote", "add", "obsolete", base, "--default", "user")
	parent := dir
	dir = filepath.Join(parent, "nested")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	check(true, parent, "connect")
	check(true, `"inherited": true`, "connect", "--json")
	check(true, "directory", "remote", "list")
	check(true, "directory", "remote", "show", "work")
	check(false, "inherited", "disconnect")
	check(false, parent, "connect", "--clear")
	check(true, "personal", "connect", "personal")
	check(true, "home", "bdp", "get", "a")
	check(true, "Disconnected personal", "disconnect")
	check(true, "Bearer token", "remote", "whoami")
	check(true, "office", "bdp", "get", "a")
	env = append(env, "BD_REMOTE=personal")
	check(true, "home", "bdp", "get", "b")
	check(true, "office", "--remote", "work", "bdp", "get", "a")
	check(false, "choose one", "-C", dir, "-R", "work", "bdp", "get", "a")
	env = env[:len(env)-1]
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	check(true, "home", "bdp", "get", "b")
	check(true, "not connected", "connect")
	dir = filepath.Join(parent, "inner")
	if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0700); err != nil {
		t.Fatal(err)
	}
	check(true, "not connected", "connect")
	check(true, "nothing to clear", "disconnect")
	dir = parent
	check(true, "Disconnected work", "disconnect")
	check(true, "user default", "context")
	check(true, "work", "connect", "work")
	check(true, "Disconnected work", "connect", "--clear")
	check(true, "home", "bdp", "get", "b")
	check(true, "temp", "remote", "add", "temp", base)
	check(true, "temp", "connect", "temp")
	check(false, "is a default", "remote", "remove", "temp")
	check(true, "cleared", "remote", "remove", "temp", "--force")
	check(true, "personal", "remote", "default")
	check(true, "bearer", "remote", "show", "work", "--json")
	check(true, "unknown", "remote", "whoami", "work", "--json")
	check(true, "Work", "remote", "add", "Work", base, "--protocol", "bdp")
	check(false, "unsupported", "remote", "login", "Work", "--browser")
	check(false, "unsupported", "remote", "login", "Work", "--device")
	check(false, "expected a token variable", "remote", "login", "Work", "--token-env=")
	check(true, "Logged in to", "remote", "login", "Work", "Work", "--token-env", "BD_TOKEN_HOME")
	var before []byte
	authPath := ""
	if err := filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Name() == "auth.json" {
			authPath = path
			before, err = os.ReadFile(path)
		}
		return err
	}); err != nil || len(before) == 0 {
		t.Fatalf("reading isolated login records: %v", err)
	}
	check(true, `"loginRemoved": true`, "remote", "remove", "Work", "--json")
	// Removing Work retires the login only Work used, and leaves every
	// other saved login as it was.
	after, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatal(err)
	}
	var priorBook, laterBook loginBook
	if json.Unmarshal(before, &priorBook) != nil || json.Unmarshal(after, &laterBook) != nil {
		t.Fatal("unreadable login book")
	}
	kept, dropped := 0, 0
	for scope, row := range priorBook.Scopes {
		laterRow := laterBook.Scopes[scope]
		if laterRow == nil {
			laterRow = &remoteLogins{}
		}
		for key, account := range row.Accounts {
			if later, ok := laterRow.Accounts[key]; !ok {
				dropped++
			} else if later != account {
				t.Fatal("removal changed another saved login")
			} else {
				kept++
			}
		}
	}
	if dropped != 1 || kept == 0 {
		t.Fatalf("removal dropped %d logins and kept %d, want Work's alone dropped", dropped, kept)
	}
	check(true, "office", "-R", "work", "bdp", "get", "a")
	check(false, "ambiguous", "remote", "add", "invalid", base+"%2Fother")
	check(true, "personal", "remote", "default", "--json")
	check(true, "Logged out of", "remote", "logout", "work")
	check(false, "no login for account", "-R", "work", "bdp", "get", "a")
	check(true, "home", "-R", "personal", "bdp", "get", "b")
	classic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer test-home-bearer" {
			w.WriteHeader(401)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v0/beads/issues/") {
			fmt.Fprint(w, `{"revision":"1","id":"bd-123","title":"v0-private-read","status":"open","issue_type":"task"}`)
			return
		}
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"classic-project"}`)
	}))
	defer classic.Close()
	check(true, "classic", "remote", "add", "classic", classic.URL, "--protocol", "v0")
	check(true, "classic", "remote", "default", "classic")
	check(true, "Logged in to", "remote", "login", "--token-env", "BD_TOKEN_HOME")
	check(false, "login check failed", "remote", "login", "classic", "--token-env", "BD_TOKEN_BAD")
	check(true, "v0-private-read", "-R", "classic", "show", "bd-123", "--json")
	check(false, "unsupported", "remote", "logout", "--revoke", "--json")
	check(true, "signedOut", "remote", "whoami", "--json")
	check(false, "no login for account", "-R", "classic", "show", "bd-123", "--json")
	check(true, "classic", "remote", "remove", "classic", "--force")
	check(true, "work", "connect", "work")
	check(false, "no login for account", "bdp", "get", "a")
	check(true, "personal", "connect", "personal")
	check(true, "home", "bdp", "get", "a")
	check(true, "No default remote", "remote", "default", "--clear")
	check(true, "home", "bdp", "get", "a")
	check(true, "Disconnected personal", "disconnect")
	env = append(env, "BEADS_HTTP_TOKEN="+strings.TrimPrefix(classic.URL, "http://")+"=test-home-bearer")
	check(true, "classic-project", "connect", classic.URL, "--protocol", "v0", "--expect-project-id", "classic-project")
	// An unbound alias cannot inherit the legacy host token.
	check(true, "alias", "remote", "add", "alias", classic.URL, "--protocol", "v0")
	check(false, "", "-R", "alias", "show", "bd-123")
	check(true, "v0-private-read", "show", "bd-123", "--json")
	check(false, "unsupported", "remote", "login", "--provider", "linked-bearer", "--with-token", "--json")
	catalog := filepath.Join(home, ".config", "bd", "authn.json")
	if err := os.MkdirAll(filepath.Dir(catalog), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catalog, []byte(fmt.Sprintf(`[{"id":"bearer","helper":"/opt/example/test","config":{"account":"first"},"resources":[%q]}]`, classic.URL)), 0600); err != nil {
		t.Fatal(err)
	}
	check(true, "linked-bearer", "remote", "providers", "--json")
	check(false, "use --provider linked-bearer", "remote", "login", "--provider", "bearer", "--with-token", "--json")
	check(true, "linked-bearer", "remote", "login", classic.URL, "--provider", "linked-bearer", "--token-env", "BD_TOKEN_HOME", "--json")
	if err := os.Remove(catalog); err != nil {
		t.Fatal(err)
	}
	// Token input for the directory's connection, which a repository can
	// ship, must name the connection's URL; a login prints where it goes.
	check(false, "must name its URL", "remote", "login", "--token-env", "BD_TOKEN_HOME")
	check(false, "not this directory's connection", "remote", "login", srv.URL+"/team", "--token-env", "BD_TOKEN_HOME")
	check(true, "Logging in to "+classic.URL+", this directory's connection", "remote", "login", classic.URL, "--token-env", "BD_TOKEN_HOME")
	env = env[:len(env)-1]
	check(true, "another", "remote", "add", "another", classic.URL, "--protocol", "v0")
	for _, n := range []string{"alias", "another"} {
		check(false, "", "-R", n, "show", "bd-123")
		check(true, "unknown", "remote", "whoami", n)
		check(false, "no saved login", "remote", "logout", n)
	}
	check(true, "v0-private-read", "show", "bd-123", "--json")
	check(true, "Logged in to", "remote", "login", "alias", "--token-env", "BD_TOKEN_HOME")
	check(true, "Logged out of", "remote", "logout", "alias")
	check(true, "v0-private-read", "show", "bd-123", "--json")
	check(true, "Logged out of", "remote", "logout")
	check(false, "disconnect", "connect", "work")
	check(true, "classic-project", "connect")
	check(true, "Removed", "disconnect")
	check(true, "work", "connect", "work")
	check(true, "Disconnected work", "connect", "--clear")
	if leaks.Load() != 0 {
		t.Fatal("unexpected request outside mount")
	}
}

func TestNamedRemoteKeyring(t *testing.T) {
	if os.Getenv("BD_TEST_LOGIN_CHILD") != "1" {
		home := t.TempDir()
		c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNamedRemoteKeyring$")
		c.Dir = home
		// The mock keychain is reached only with a session bus configured
		// where the keychain is the Secret Service (keychainReachable).
		c.Env = append(os.Environ(), "BD_TEST_LOGIN_CHILD=1", "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent-bd-test-bus")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("mock keyring: %v %s", err, out)
		}
		return
	}
	keyring.MockInit()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer denied-token" {
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sample-token" && r.Header.Get("Authorization") != "Bearer second-token" {
			t.Error("missing candidate bearer")
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"project-one"}`)
	}))
	defer srv.Close()
	cmd := &cobra.Command{Use: "login"}

	cmd.Flags().Bool("with-token", true, "")
	cmd.SetIn(strings.NewReader("sample-token\n"))

	target, err := remoteEndpoint(config.NamedRemote{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	report := &bearerReport{Name: "(directory)", target: &target}
	if err := runBearerAction(cmd, report.Name, report); err != nil {
		t.Fatal(err)
	}
	read := personalBearer(target.BaseURL)
	if read == nil {
		t.Fatal("missing URL login")
	}
	if value, err := read(); err != nil || value != "sample-token" {
		t.Fatal("keyring round trip failed")
	}
	scope, err := httpclient.LoginScope(target.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	file, err := loginFile()
	if err != nil {
		t.Fatal(err)
	}
	book, err := loadLoginBook(file)
	if err != nil {
		t.Fatal(err)
	}
	prior := book.Scopes[scope].Default
	registry, err := config.LoadPersonalRemotes()
	if err != nil {
		t.Fatal(err)
	}
	shared := config.NamedRemote{URL: srv.URL, Account: prior, Protocol: "v0"}
	registry.Remotes["one"], registry.Remotes["two"] = shared, shared
	if err := registry.Save(); err != nil {
		t.Fatal(err)
	}
	cmd = &cobra.Command{Use: "login"}
	tokenPath := filepath.Join(t.TempDir(), "private-canary")
	cmd.Flags().String("token-file", "", "")
	if err := cmd.Flags().Set("token-file", tokenPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenPath, []byte("second-token\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runBearerAction(cmd, "one", &bearerReport{Name: "one", entry: shared}); err != nil {
		t.Fatal(err)
	}
	latest, err := config.LoadPersonalRemotes()
	if err != nil {
		t.Fatal(err)
	}
	replacement := latest.Remotes["one"].Account
	if replacement == "" || replacement == prior || latest.Remotes["two"].Account != prior {
		t.Fatal("login overwrote a shared binding")
	}
	if v, err := keyring.Get(keyringService(scope), replacement); err != nil || v != "second-token" {
		t.Fatal("missing new credential")
	}
	if v, err := read(); err != nil || v != "sample-token" {
		t.Fatal("shared login changed")
	}
	testTokenFileRollback(t, cmd, tokenPath, file, latest.Remotes["one"], "denied-token", "login check failed")
	testLoginRollback(t, scope, prior, file)
	if err := runBearerAction(&cobra.Command{Use: "logout"}, report.Name, report); err != nil {
		t.Fatal(err)
	}
	// read belongs to a provider built before the logout, which keeps the
	// token it read (one read per provider); the keyring entry is gone, and
	// a provider built now finds no login.
	if _, err := keyring.Get(keyringService(scope), prior); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatal("keyring entry survived logout")
	}
	after := personalBearer(target.BaseURL)
	if after == nil {
		t.Fatal("logout fell back to host credentials")
	}
	if _, err := after(); err == nil {
		t.Fatal("logged out credential available")
	}
	// A keychain that fails falls back to the private file store, so a
	// rollback needs both to fail: the keychain refuses, and the file
	// store's directory cannot be resolved.
	keyring.MockInitWithError(fmt.Errorf("private-canary"))
	prevSecrets := remoteSecrets
	remoteSecrets = &layeredStore{keychain: boundedStore{inner: keychainStore{}}, file: fileStore{dir: func() (string, error) { return "", fmt.Errorf("no file store in this test") }}}
	t.Cleanup(func() { remoteSecrets = prevSecrets })
	testTokenFileRollback(t, cmd, tokenPath, file, latest.Remotes["one"], "sample-token", "cannot save the bearer")
	testRegistryConflict(t, latest)
}

func testTokenFileRollback(t *testing.T, cmd *cobra.Command, path, file string, entry config.NamedRemote, value, want string) {
	t.Helper()
	before, err := os.ReadFile(file)
	if err != nil || strings.Contains(string(before), "private-canary") || strings.Contains(string(before), "second-token") {
		t.Fatal("unsafe login book")
	}
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	err = runBearerAction(cmd, "one", &bearerReport{Name: "one", entry: entry})
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "private-canary") || strings.Contains(err.Error(), value) {
		t.Fatalf("expected redacted %s failure", want)
	}
	after, err := os.ReadFile(file)
	if err != nil || string(after) != string(before) {
		t.Fatal("failed import changed login book")
	}
	latest, err := config.LoadPersonalRemotes()
	if err != nil || latest.Remotes["one"] != entry {
		t.Fatal("failed import replaced working login")
	}
}

func TestNamedRemoteTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "private-canary")
	refuse := func(name string) {
		t.Helper()
		if value, err := readTokenFile(name); err == nil || value != "" || strings.Contains(err.Error(), "canary") {
			t.Fatal("unsafe file accepted or disclosed")
		}
	}
	for _, name := range []string{"", "-", dir, path} {
		refuse(name)
	}
	for _, value := range []string{"", "canary\n\n", "canary\r", " canary", "canary\x00", "canary\r\nnext", strings.Repeat("a", 65537), strings.Repeat("a", 65536) + "\r\nx"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		refuse(path)
	}
	for _, end := range []string{"", "\n", "\r\n"} {
		value := strings.Repeat("a", 65536)
		if err := os.WriteFile(path, []byte(value+end), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := readTokenFile(path); err != nil || got != value {
			t.Fatal("valid token file refused")
		}
	}
	link := path + ".link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	refuse(link)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	refuse(path)
	fifo := path + ".fifo"
	if err := exec.CommandContext(t.Context(), "mkfifo", "-m", "600", fifo).Run(); err != nil {
		t.Fatal(err)
	}
	refuse(fifo)
}

func TestNamedRemoteScope(t *testing.T) {
	scopes := map[string]bool{}
	for _, path := range []string{"/team", "/Team", "/team/"} {
		target, err := remoteEndpoint(config.NamedRemote{URL: "https://example.org" + path})
		if err != nil {
			t.Fatal(err)
		}
		scope, err := httpclient.LoginScope(target.BaseURL)
		if err != nil || scopes[scope] {
			t.Fatalf("scope %q: %v", scope, err)
		}
		scopes[scope] = true
	}
}

func testLoginRollback(t *testing.T, scope, prior, file string) {
	t.Helper()
	for _, failure := range []string{"book", "registry"} {
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		row := book.row(scope)
		candidate := stagedLogin{account: "staged-" + failure, scope: scope, token: "fixture"}
		saveBook := func() error {
			if failure == "book" {
				return fmt.Errorf("injected book save failure")
			}
			return book.save(file)
		}
		saveRegistry := func() error { return fmt.Errorf("injected registry save failure") }
		if err := candidate.publish(row, saveBook, saveRegistry); err == nil || !strings.Contains(err.Error(), "injected "+failure) {
			t.Fatalf("%s: %v", failure, err)
		}
		if _, err := keyring.Get(keyringService(scope), candidate.account); err != keyring.ErrNotFound {
			t.Fatalf("%s: staged key survived", failure)
		}
		after, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := after.row(scope).Accounts[candidate.account]; ok || after.row(scope).Default != prior {
			t.Fatal("failed login changed saved selection")
		}
		if v, err := keyring.Get(keyringService(scope), prior); err != nil || v != "sample-token" {
			t.Fatal("prior credential changed")
		}
	}
}

func testRegistryConflict(t *testing.T, removal *config.PersonalRemotes) {
	t.Helper()
	stale, err := config.LoadPersonalRemotes()
	if err != nil {
		t.Fatal(err)
	}
	// A session lock excludes the same account but never other accounts
	// or the registry write below, even during interactive login.
	unlock, err := removal.LockRemoteAccount([32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if release, e := stale.LockRemoteAccount([32]byte{1}); e == nil {
		release()
		t.Fatal("concurrent session admitted")
	}
	other, err := stale.LockRemoteAccount([32]byte{2})
	if err != nil {
		t.Fatal(err)
	}
	other()
	delete(removal.Remotes, "one")
	err = removal.WithRegistryLock(func(save func() error) error {
		if err := stale.Save(); err == nil || !strings.Contains(err.Error(), "cannot lock") {
			return fmt.Errorf("concurrent save: %v", err)
		}
		return save()
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stale.Save(); err == nil || !strings.Contains(err.Error(), "changed during") {
		t.Fatalf("stale save: %v", err)
	}
	fresh, err := config.LoadPersonalRemotes()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fresh.Remotes["one"]; ok {
		t.Fatal("removed registration resurrected")
	}
}

func TestRemoteContract(t *testing.T) {
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	dir, home := t.TempDir(), t.TempDir()
	var requests, reads atomic.Int32
	var changed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/native/":
			scope := "urn:fixture:one"
			if changed.Load() {
				scope = "urn:fixture:two"
			}
			fmt.Fprintf(w, `{"version":"0.2.3","scope":%q}`, scope)
		case "/native/sys/capabilities":
			fmt.Fprint(w, `{"body":{"core":{"get":{}}}}`)
		case "/native/a":
			reads.Add(1)
			fmt.Fprint(w, `{"id":{"id":"a"},"type":"issue","body":{"answer":"yes"}}`)
		default:
			project := "one"
			if changed.Load() {
				project = "two"
			}
			fmt.Fprintf(w, `{"api_version":"v0","wire_revision":2,"project_id":%q}`, project)
		}
	}))
	defer srv.Close()
	type object = map[string]any
	run := func(success bool, args ...string) any {
		t.Helper()
		c := exec.CommandContext(t.Context(), bin, append(args, "--json")...)
		c.Dir = dir
		c.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "BD_REMOTE=", "BEADS_DIR=", "BEADS_DB=", "BD_DB=", "BEADS_HTTP_TOKEN=", "BEADS_HTTP_TOKEN_COMMAND=", "BD_NO_UPDATE=1", "BD_TOKEN_FIXTURE=private-fixture")
		out, err := c.Output()
		var v any
		if strings.Contains(string(out), "private-fixture") {
			t.Fatal("private input in output")
		}
		if (err == nil) != success || json.Unmarshal(out, &v) != nil {
			t.Fatalf("%q: err=%v output=%s", args, err, out)
		}
		return v
	}
	failure := func(code string, args ...string) object {
		t.Helper()
		v := run(false, args...).(object)["error"].(object)
		if v["code"] != code || v["message"] == "" || v["message"] == nil {
			t.Fatalf("%q: %#v", args, v)
		}
		return v
	}
	row := run(true, "remote", "add", "work", srv.URL).(object)
	if _, ok := row["protocol"]; ok || row["projectId"] != nil || row["protocolPreference"] != "auto" {
		t.Fatalf("premature pin: %v", row)
	}
	row = run(true, "remote", "add", "docs", srv.URL+"/native", "--protocol", "bdp").(object)
	if row["protocolPreference"] != "bdp" || row["protocol"] != nil {
		t.Fatalf("forced pending: %v", row)
	}
	row = run(true, "remote", "add", "other", srv.URL, "--protocol", "auto").(object)
	if row["protocolPreference"] != "auto" || row["protocol"] != nil {
		t.Fatalf("auto pending: %v", row)
	}
	failure("invalid", "remote", "add", "bad", srv.URL, "--protocol", "other")
	failure("invalid", "remote", "add", "bad", srv.URL, "--protocol=")
	failure("duplicate", "remote", "add", "work", srv.URL)
	failure("missing", "remote", "whoami", "work", "absent")
	failure("invalid", "remote", "login", "work", "--with-token", "--token-env", "BD_TOKEN_FIXTURE")
	run(true, "remote", "default", "work")
	run(true, "connect", "work")
	refusal := failure("referenced", "remote", "remove", "work")
	owner, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if refusal["userDefault"] != true || !reflect.DeepEqual(refusal["directories"], []any{owner}) {
		t.Fatalf("references: %v", refusal)
	}
	run(true, "disconnect")
	run(true, "remote", "default", "--clear")
	providers := run(true, "remote", "providers", "work").([]any)
	if len(providers) != 1 || providers[0].(object)["eligible"] != true || !strings.Contains(providers[0].(object)["reason"].(string), "local") || requests.Load() != 0 {
		t.Fatalf("expected offline policy check, got %v and %d requests", providers, requests.Load())
	}
	login := func(success bool) object {
		return run(success, "remote", "login", "work", "--token-env", "BD_TOKEN_FIXTURE").([]any)[0].(object)
	}
	if login(true)["provider"] != "bearer" {
		t.Fatal("missing provider")
	}
	row = run(true, "remote", "show", "work").(object)
	if row["protocol"] != "v0" || row["protocolPreference"] != "auto" || row["projectId"] != "one" {
		t.Fatalf("login pin: %v", row)
	}
	run(true, "-R", "docs", "bdp", "get", "a")
	if run(true, "remote", "show", "docs").(object)["scope"] != "urn:fixture:one" {
		t.Fatal("missing scope pin")
	}
	changed.Store(true)
	if login(false)["error"].(object)["code"] != "conflict" {
		t.Fatal("expected project conflict")
	}
	failure("conflict", "-R", "docs", "bdp", "get", "a")
	if reads.Load() != 1 || run(true, "remote", "show", "work").(object)["projectId"] != "one" || run(true, "remote", "show", "docs").(object)["scope"] != "urn:fixture:one" {
		t.Fatal("pin changed or read reached new identity")
	}
	results := run(false, "remote", "logout", "docs", "work", "docs").([]any)
	if len(results) != 2 || results[0].(object)["name"] != "docs" || results[0].(object)["error"].(object)["code"] != "unavailable" || results[1].(object)["name"] != "work" || results[1].(object)["removed"] != true {
		t.Fatalf("partial results: %v", results)
	}
}

func TestNamedRemoteProtocolSelection(t *testing.T) {
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	var status, roots atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/":
			roots.Add(1)
			fmt.Fprint(w, `{"version":"0.2.3","scope":"urn:test:protocol"}`)
		case "/sys/capabilities":
			fmt.Fprint(w, `{"body":{"core":{"get":{}}}}`)
		default:
			if code := status.Load(); code != 0 {
				w.WriteHeader(int(code))
				fmt.Fprint(w, `{}`)
				return
			}
			fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"one"}`)
		}
	}))
	defer srv.Close()
	home := t.TempDir()
	dir := t.TempDir()
	run := func(ok bool, args ...string) string {
		t.Helper()
		c := exec.CommandContext(t.Context(), bin, args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "BEADS_DIR=", "BD_REMOTE=", "BEADS_DB=", "BD_DB=", "BEADS_HTTP_TOKEN=", "BEADS_HTTP_TOKEN_COMMAND=", "BD_NO_UPDATE=1", "BD_TOKEN_PROTOCOL=example")
		out, err := c.CombinedOutput()
		if (err == nil) != ok {
			t.Fatalf("%v: %v %s", args, err, out)
		}
		return string(out)
	}
	run(true, "remote", "add", "docs", srv.URL, "--protocol", "auto")
	table := strings.Fields(run(true, "remote", "list"))
	if !reflect.DeepEqual(table, []string{"NAME", "AUTH", "DEFAULT", "PROTOCOL", "ENDPOINT", "docs", "-", "-", "auto", srv.URL}) {
		t.Fatalf("list: %v", table)
	}
	run(false, "connect", "docs", "--protocol", "auto")
	run(false, "connect", srv.URL, "--protocol", "auto", "--v0")
	for _, code := range []int32{401, 403, 500} {
		status.Store(code)
		run(false, "connect", srv.URL, "--protocol", "auto")
	}
	tls := httptest.NewTLSServer(srv.Config.Handler)
	defer tls.Close()
	run(false, "connect", tls.URL, "--protocol", "auto")
	if roots.Load() != 0 {
		t.Fatal("discovery after denial")
	}
	status.Store(404)
	if out := run(false, "connect", srv.URL, "--protocol", "v0"); !strings.Contains(out, "connect with --protocol bdp") {
		t.Fatal(out)
	}
	status.Store(405)
	run(false, "connect", srv.URL, "--protocol", "v0")
	if roots.Load() != 0 {
		t.Fatal("forced v0 switched protocols")
	}
	for _, args := range [][]string{{"connect", srv.URL, "--protocol", "auto", "--json"}, {"connect", "--json"}} {
		roots.Store(0)
		out := run(true, args...)
		if roots.Load() != 1 {
			t.Fatalf("expected one discovery, got %d", roots.Load())
		}
		var result map[string]any
		if json.Unmarshal([]byte(out), &result) != nil || result["protocol"] != "bdp" || result["protocol_preference"] != "auto" {
			t.Fatalf("auto: %s", out)
		}
	}
	run(false, "connect", "--clear", "--protocol", "auto")
	run(true, "disconnect")
	dir = t.TempDir() // Disconnect restores the previous backend. Test v0 in a fresh workspace.
	status.Store(0)
	roots.Store(0)
	run(true, "connect", srv.URL, "--protocol", "auto")
	if roots.Load() != 0 {
		t.Fatal("v0 was not preferred")
	}
	run(true, "disconnect")
	run(true, "remote", "login", "docs", "--token-env", "BD_TOKEN_PROTOCOL")
	if out := run(true, "remote", "show", "docs"); !strings.Contains(out, "v0 (auto-detected)") {
		t.Fatal(out)
	}
	legacy := config.NamedRemote{Verified: true, Protocol: "bdp"}
	protocol, pref := publicProtocol(legacy)
	if pref != "" || protocolLabel(protocol, pref, false) != "BDP" {
		t.Fatal("fabricated legacy provenance")
	}
}

func TestRemoteCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rows := []bearerReport{{Name: "one"}, {Name: "two"}, {Name: "three"}}
	calls := 0
	failed := applyBearerRows(ctx, rows, false, func(row *bearerReport) error {
		calls++
		if calls == 1 {
			row.Provider = "bearer"
			return nil
		}
		cancel()
		return fmt.Errorf("interrupted read")
	})
	if !failed || calls != 2 || rows[0].Failure != nil || rows[0].Provider != "bearer" {
		t.Fatalf("lost success or ran after cancellation: %d", calls)
	}
	for _, row := range rows[1:] {
		if row.Failure == nil || row.Failure.Code != remoteCanceled || row.public("login", false)["provider"] != nil {
			t.Fatalf("expected canceled login for %s", row.Name)
		}
	}
}

func TestQualifiedRemoteRouting(t *testing.T) {
	isolateBeadsDirForTest(t)
	dir, home := t.TempDir(), t.TempDir()
	bin := buildBDUnderTest(t)
	var writes, gets atomic.Int32
	server := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method != "GET" {
				writes.Add(1)
				w.WriteHeader(204)
				return
			}
			switch r.URL.Path {
			case "/":
				fmt.Fprintf(w, `{"version":"0.2.3","scope":"urn:test:%s"}`, name)
			case "/sys/capabilities":
				fmt.Fprint(w, `{"body":{"core":{"get":{}}}}`)
			case "/notes/wrong":
				gets.Add(1)
				fmt.Fprint(w, `{"id":{"id":"notes/other","rev":"r1"},"body":{"title":"hidden-mismatch"}}`)
			case "/notes/a":
				gets.Add(1)
				if r.URL.Query().Get("revision") == "missing" {
					w.WriteHeader(404)
					fmt.Fprint(w, `{"status":404,"code":"resource-not-found"}`)
					return
				}
				fmt.Fprintf(w, `{"id":{"id":"notes/a","rev":"r1"},"type":"item","body":{"name":%q}}`, name)
			default:
				w.WriteHeader(404)
			}
		}))
	}
	red, blue := server("red"), server("blue")
	defer red.Close()
	defer blue.Close()
	run := func(ok bool, ambient string, args ...string) string {
		t.Helper()
		c := exec.CommandContext(t.Context(), bin, args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "BD_REMOTE="+ambient, "BD_NO_UPDATE=1", "BEADS_DIR=", "BEADS_DB=", "BD_DB=", "BEADS_HTTP_TOKEN=", "BEADS_HTTP_TOKEN_COMMAND=")
		out, err := c.CombinedOutput()
		if (err == nil) != ok {
			t.Fatalf("%q: %v %s", args, err, out)
		}
		return string(out)
	}
	run(true, "", "remote", "add", "red", red.URL, "--protocol", "bdp")
	run(true, "", "remote", "add", "blue", blue.URL, "--protocol", "bdp")
	for _, args := range [][]string{{"show", "//red/notes/a@r1", "//blue/notes/a", "//red/notes/a", "--json"}, {"show", "//red/notes/a", "notes/a", "//red/notes/a", "--json"}} {
		ambient := "missing"
		if args[2] == "notes/a" {
			ambient = "blue"
		}
		var rows []struct{ Body struct{ Name string } }
		out := run(true, ambient, args...)
		if json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 3 || rows[0].Body.Name != "red" || rows[1].Body.Name != "blue" || rows[2].Body.Name != "red" {
			t.Fatalf("read order: %s", out)
		}
	}
	run(true, "missing", "bdp", "get", "//red/notes/a@r1")
	for _, operand := range []string{"//red/notes/wrong@r1", "//red/notes/a@r2"} {
		for _, prefix := range [][]string{{"show"}, {"bdp", "get"}} {
			before := gets.Load()
			out := run(false, "missing", append(prefix, operand)...)
			if strings.Contains(out, "hidden-mismatch") || gets.Load() != before+1 {
				t.Fatal("returned or retried a mismatched read")
			}
		}
	}
	n := gets.Load()
	run(false, "missing", "show", "//red/notes/a@missing")
	if gets.Load() != n+1 {
		t.Fatal("retried missing revision")
	}
	run(false, "blue", "delete", "//red/a", "//blue/a", "--force")
	run(false, "blue", "delete", "//red/a@v2", "--force")
	run(false, "blue", "delete", "//red/notes/a", "--force")
	run(false, "blue", "update", "//red/r-1", "b-2", "--title", "x")
	run(false, "blue", "-R", "blue", "bdp", "delete", "//red/notes/a", "--force")
	run(false, "blue", "bdp", "delete", "//red/notes/a@r1", "--force")
	if writes.Load() != 0 {
		t.Fatal("write escaped preflight")
	}
	run(true, "missing", "bdp", "delete", "//red/notes/a", "--force")
	if writes.Load() != 1 {
		t.Fatal("qualified delete did not reach the service once")
	}
}

func TestQualifiedReferenceValues(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		t.Fatal(err)
	}
	r.Remotes["docs"] = config.NamedRemote{URL: "https://example.invalid/mount/", Account: "private"}
	if err := r.Save(); err != nil {
		t.Fatal(err)
	}
	s := "//docs/path/a@r2"
	single, err := asbuiltArgValue(json.RawMessage(`{"kind":"ref"}`), s)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(single)
	if err != nil || string(encoded) != `{"scope":"https://example.invalid/mount/","id":"path/a","rev":"r2"}` {
		t.Fatalf("wrong reference: %s", encoded)
	}
	many, err := asbuiltArrayValue(json.RawMessage(`{"kind":"array","element":{"kind":"ref"}}`), []string{s, "other"})
	if err != nil || reflect.ValueOf(many).Index(0).Interface() != single {
		t.Fatal("repeated references")
	}
	if literal, err := asbuiltArgValue(json.RawMessage(`{"kind":"string"}`), s); err != nil || literal != s {
		t.Fatal("expanded a string")
	}
	root := &cobra.Command{Use: "reflected"}
	var received []wire.CallArgument
	params := []reflectedParam{
		{Name: "pos", Required: true, Type: json.RawMessage(`{"kind":"ref"}`)},
		{Name: "other", Type: json.RawMessage(`{"kind":"ref"}`)},
		{Name: "many", Type: json.RawMessage(`{"kind":"array","element":{"kind":"ref"}}`)},
		{Name: "text", Type: json.RawMessage(`{"kind":"string"}`)},
	}
	addAsbuiltLeaf(root, "link", "link", nil, params, func(op string, args []wire.CallArgument) error { received = args; return nil })
	root.SetArgs([]string{"link", s, "--other", s, "--many", s, "--many", "other", "--text", s})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if len(received) != 4 || received[0].Value != single || received[1].Value != single || !reflect.DeepEqual(received[2].Value, many) || received[3].Value != s {
		t.Fatalf("wrong lowering: %v", received)
	}
	for _, bad := range []string{"//docs", "//docs/", "//docs///a", "//docs/x@a@b", "//missing/a"} {
		if _, err := typedReference(json.RawMessage(`{"kind":"ref"}`), bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if _, err := typedReference(json.RawMessage(`{"kind":"ref","localOnly":true}`), s); err == nil {
		t.Fatal("expanded local-only reference")
	}
	if _, err := typedReference(json.RawMessage(`{"kind":"ref","pinned":true}`), "//docs/a"); err == nil {
		t.Fatal("accepted unpinned reference")
	}
}

func TestQualifiedReplyIdentity(t *testing.T) {
	for _, bad := range []string{"..", "a/../b", "a//b", "a/%2e%2E", "a%2Fb", "a%40b", "a%00", "a@", "a@r%2F2"} {
		if _, _, err := splitQualified("//red/" + bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, tc := range []struct {
		raw      string
		envelope bool
		rev      string
		ok       bool
	}{
		{`{"id":"a"}`, false, "", true},
		{`{"id":"b"}`, false, "", false},
		{`{}`, false, "", false},
		{`{"id":{"id":"a","rev":"r1"}}`, true, "r1", true},
		{`{"id":{"id":"b","rev":"r1"}}`, true, "r1", false},
		{`{"id":{"id":"a","rev":"r2"}}`, true, "r1", false},
		{`{"id":{"id":"a"}}`, true, "r1", false},
	} {
		out, err := checkedRemoteReply(json.RawMessage(tc.raw), wire.Ref{ID: "a", Rev: tc.rev}, tc.envelope)
		if (err == nil) != tc.ok || (!tc.ok && out != nil) {
			t.Errorf("incorrect reply validation for %s", tc.raw)
		}
	}
}
