//go:build cgo

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/steveyegge/beads/internal/httpclient"
)

// TestNoSavedLoginOutlivesItsCommands: every saved bearer stays reachable by
// a command that removes it. bd remote remove takes a login no other name and
// no URL default uses with it, and keeps one another name still uses. An
// unnamed login, saved for a directory's connection, is shown and removed by
// its URL from anywhere once that directory is gone.
func TestNoSavedLoginOutlivesItsCommands(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("counts the file store's files; another OS's real keychain would hold the logins")
	}
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	const token = "canary-orphan-bearer-4c1d"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"orphan-project"}`)
	}))
	defer srv.Close()
	base := srv.URL + "/team"
	home, dir := t.TempDir(), t.TempDir()
	// A session bus that is not there: the logins go to the file store, and
	// a desktop keyring on the machine running the test is never touched.
	env := append(userConfigEnv(home), "BD_NO_UPDATE=1", "BD_REMOTE=", "BEADS_DIR=", "BEADS_DB=", "BD_DB=", "BEADS_HTTP_TOKEN=", "BEADS_HTTP_TOKEN_COMMAND=", "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent-bd-test-bus")
	run := func(cwd, stdin string, success bool, want string, args ...string) {
		t.Helper()
		c := exec.CommandContext(t.Context(), bin, args...) //nolint:gosec // the bd binary under test
		c.Dir = cwd
		c.Env = append(os.Environ(), env...)
		if stdin != "" {
			c.Stdin = strings.NewReader(stdin)
		}
		out, err := c.CombinedOutput()
		if strings.Contains(string(out), token) || strings.Contains(string(out), "canary-pass") {
			t.Fatalf("%q printed a secret", args)
		}
		if (err == nil) != success || !strings.Contains(string(out), want) {
			t.Fatalf("%q: %v\n%s", args, err, out)
		}
	}
	config := filepath.Join(home, ".config", "bd")
	state := func() (secrets, accounts int) {
		t.Helper()
		entries, _ := os.ReadDir(filepath.Join(config, "secrets"))
		raw, err := os.ReadFile(filepath.Join(config, "auth.json"))
		if err != nil {
			return len(entries), 0
		}
		var book loginBook
		if err := json.Unmarshal(raw, &book); err != nil {
			t.Fatal(err)
		}
		for _, row := range book.Scopes {
			accounts += len(row.Accounts)
		}
		return len(entries), accounts
	}

	// A name removed without a logout takes its login with it.
	run(dir, "", true, "work", "remote", "add", "work", base, "--protocol", "v0")
	run(dir, token+"\n", true, "Logged in to work", "remote", "login", "work", "--with-token")
	if s, a := state(); s != 1 || a != 1 {
		t.Fatalf("after login: %d saved bearers, %d login records", s, a)
	}
	run(dir, "", true, "Removed remote work and its saved login", "remote", "remove", "work")
	if s, a := state(); s != 0 || a != 0 {
		t.Fatalf("after remove: %d saved bearers, %d login records", s, a)
	}

	// A login another name still uses stays.
	run(dir, "", true, "work", "remote", "add", "work", base, "--protocol", "v0")
	run(dir, token+"\n", true, "Logged in to work", "remote", "login", "work", "--with-token")
	registry, err := os.ReadFile(filepath.Join(config, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Remotes map[string]struct {
			Account string `yaml:"account"`
		} `yaml:"remotes"`
	}
	if err := yaml.Unmarshal(registry, &doc); err != nil || doc.Remotes["work"].Account == "" {
		t.Fatalf("no account bound to work: %v", err)
	}
	shared := strings.Replace(string(registry), "remotes:\n", "remotes:\n  alias:\n    url: "+base+"\n    account: "+doc.Remotes["work"].Account+"\n    protocol: v0\n", 1)
	if err := os.WriteFile(filepath.Join(config, "config.yaml"), []byte(shared), 0o600); err != nil {
		t.Fatal(err)
	}
	run(dir, "", true, `"loginRemoved": false`, "remote", "remove", "work", "--json")
	if s, a := state(); s != 1 || a != 1 {
		t.Fatalf("removing one of two names bound to a login dropped it: %d saved bearers, %d login records", s, a)
	}
	run(dir, "", true, "Logged out of alias", "remote", "logout", "alias")
	if s, a := state(); s != 0 || a != 0 {
		t.Fatalf("after logout: %d saved bearers, %d login records", s, a)
	}

	// An unnamed login, saved for a directory's connection, after that
	// directory is gone.
	ws := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(filepath.Join(ws, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	sidecar, err := json.Marshal(map[string]string{"url": base, "api": "v0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".beads", "http_target.json"), sidecar, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".beads", "config.yaml"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(ws, token+"\n", true, "Logged in to", "remote", "login", base, "--with-token")
	if err := os.RemoveAll(ws); err != nil {
		t.Fatal(err)
	}
	run(dir, "", true, `"loginState": "signedIn"`, "remote", "whoami", base, "--json")
	run(dir, "", true, `"url": "`+base+`"`, "remote", "whoami", base, "--json")
	run(dir, "", false, "give one URL", "remote", "logout", base, "work")
	run(dir, "", false, "without user information", "remote", "logout", strings.Replace(base, "://", "://user:canary-pass@", 1))
	run(dir, "", true, "Logged out of "+base, "remote", "logout", base)
	if s, a := state(); s != 0 || a != 0 {
		t.Fatalf("after logout by URL: %d saved bearers, %d login records", s, a)
	}
	run(dir, "", true, `"loginState": "signedOut"`, "remote", "whoami", base, "--json")
}

// TestRemoveNeverTrapsANameOnItsLogin drives the bd binary. Here the login
// book says the keychain holds the bearer of a login only `work` used, no
// keychain answers, and the file store holds no copy. bd remote remove still
// removes the name and exits 0. It keeps the login record, says why on
// stderr and names bd remote logout URL, and reports loginRemoved false with
// loginKeptReason in JSON. Logout by that URL fails closed while the
// keychain is still unreachable: removing the bearer is all it is for.
func TestRemoveNeverTrapsANameOnItsLogin(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("counts the file store's files; another OS's real keychain would hold the logins")
	}
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	const token = "canary-kept-bearer-5e2a"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"kept-project"}`)
	}))
	defer srv.Close()
	base := srv.URL + "/team"
	home, dir := t.TempDir(), t.TempDir()
	env := append(userConfigEnv(home), "BD_NO_UPDATE=1", "BD_REMOTE=", "BEADS_DIR=", "BEADS_DB=", "BD_DB=", "BEADS_HTTP_TOKEN=", "BEADS_HTTP_TOKEN_COMMAND=", "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent-bd-test-bus")
	run := func(stdin string, success bool, args ...string) (string, string) {
		t.Helper()
		c := exec.CommandContext(t.Context(), bin, args...) //nolint:gosec // the bd binary under test
		c.Dir = dir
		c.Env = append(os.Environ(), env...)
		c.Stdin = strings.NewReader(stdin)
		var stdout, stderr strings.Builder
		c.Stdout, c.Stderr = &stdout, &stderr
		err := c.Run()
		if strings.Contains(stdout.String()+stderr.String(), token) {
			t.Fatalf("%q printed the bearer", args)
		}
		if (err == nil) != success {
			t.Fatalf("%q: %v\n%s%s", args, err, stdout.String(), stderr.String())
		}
		return stdout.String(), stderr.String()
	}
	config := filepath.Join(home, ".config", "bd")
	book := func() map[string]any {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(config, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		var b map[string]any
		if err := json.Unmarshal(raw, &b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	accounts := func(b map[string]any) map[string]any {
		for _, row := range b["scopes"].(map[string]any) {
			return row.(map[string]any)["accounts"].(map[string]any)
		}
		return nil
	}

	run("", true, "remote", "add", "work", base, "--protocol", "v0")
	run(token+"\n", true, "remote", "login", "work", "--with-token")
	// As if the bearer had been saved in the keychain from a desktop session.
	b := book()
	for key, a := range accounts(b) {
		a.(map[string]any)["store"] = inKeychain
		accounts(b)[key] = a
	}
	edited, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "auth.json"), edited, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(config, "secrets")); err != nil {
		t.Fatal(err)
	}

	stdout, stderr := run("", true, "remote", "remove", "work", "--json")
	var removal map[string]any
	if err := json.Unmarshal([]byte(stdout), &removal); err != nil {
		t.Fatalf("remove --json: %v\n%s", err, stdout)
	}
	if removal["loginRemoved"] != false || !strings.Contains(fmt.Sprint(removal["loginKeptReason"]), "cannot remove the saved login") {
		t.Fatalf("remove --json = %s", stdout)
	}
	if !strings.Contains(stderr, "Note: the saved login of remote work was not removed") || !strings.Contains(stderr, "bd remote logout "+base) {
		t.Fatalf("remove stderr = %q", stderr)
	}
	if listed, _ := run("", true, "remote", "list"); strings.Contains(listed, "work") {
		t.Fatalf("work is still registered:\n%s", listed)
	}
	if len(accounts(book())) != 1 {
		t.Fatal("remove dropped the record of a login whose bearer it could not remove")
	}
	run("", false, "remote", "logout", base)
	if len(accounts(book())) != 1 {
		t.Fatal("a logout that could not remove the bearer dropped its record")
	}

	// whoami by URL points to the kept login.
	if _, stderr := run("", true, "remote", "whoami", base); !strings.Contains(stderr, "1 login at "+base+" no registered name uses; bd remote logout "+base+" removes them") {
		t.Fatalf("whoami %s stderr = %q", base, stderr)
	}
	// Once its bearer can be removed (here: a copy in the file store, as a
	// keychain that answers again would allow), logout by URL removes it and
	// says so.
	b = book()
	var handle string
	for key, a := range accounts(b) {
		handle = key
		a.(map[string]any)["store"] = inFileStore
		accounts(b)[key] = a
	}
	edited, err = json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "auth.json"), edited, 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := httpclient.LoginScope(u)
	if err != nil {
		t.Fatal(err)
	}
	files := fileStore{dir: func() (string, error) { return filepath.Join(config, "secrets"), nil }}
	if err := files.Set(keyringService(scope), handle, token); err != nil {
		t.Fatal(err)
	}
	if stdout, _ := run("", true, "remote", "logout", base); !strings.Contains(stdout, "Also removed 1 login no name used.") {
		t.Fatalf("logout %s stdout = %q", base, stdout)
	}
	if len(accounts(book())) != 0 {
		t.Fatal("logout by URL kept the login no name used")
	}
}
