package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
)

// The in-process login tests, on every OS: they use go-keyring's mock and
// bd's file store, and never a real keychain.

// TestNamedRemoteKeyring: logins saved through go-keyring (its mock) for a
// URL default and for names sharing an account, a replaced login that keeps
// the shared one, rollbacks that leave the saved selection, and logout. On a
// build without owner checks (Windows) the second login reads standard input,
// as --token-file is refused there.
func TestNamedRemoteKeyring(t *testing.T) {
	if os.Getenv("BD_TEST_LOGIN_CHILD") != "1" {
		home := t.TempDir()
		c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNamedRemoteKeyring$") //nolint:gosec // re-runs this test binary
		c.Dir = home
		// The mock keychain is reached only with a session bus configured
		// where the keychain is the Secret Service (keychainReachable).
		c.Env = append(append(os.Environ(), userConfigEnv(home)...), "BD_TEST_LOGIN_CHILD=1", "DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent-bd-test-bus")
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
	cmd, feed := importLogin(t)
	feed("second-token\r\n")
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
	testImportRollback(t, cmd, feed, file, latest.Remotes["one"], "denied-token", "login check failed")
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
	testImportRollback(t, cmd, feed, file, latest.Remotes["one"], "sample-token", "cannot save the bearer")
	testRegistryConflict(t, latest)
}

// importLogin is a login command that imports one token, and feed sets the
// token it imports: from a private token file, or, on a build without owner
// checks (Windows), where --token-file is refused, from standard input.
func importLogin(t *testing.T) (*cobra.Command, func(string)) {
	t.Helper()
	cmd := &cobra.Command{Use: "login"}
	if !ownerChecked {
		cmd.Flags().Bool("with-token", true, "")
		return cmd, func(value string) { cmd.SetIn(strings.NewReader(value)) }
	}
	tokenPath := filepath.Join(t.TempDir(), "private-canary")
	cmd.Flags().String("token-file", "", "")
	if err := cmd.Flags().Set("token-file", tokenPath); err != nil {
		t.Fatal(err)
	}
	return cmd, func(value string) {
		t.Helper()
		if err := os.WriteFile(tokenPath, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func testImportRollback(t *testing.T, cmd *cobra.Command, feed func(string), file string, entry config.NamedRemote, value, want string) {
	t.Helper()
	before, err := os.ReadFile(file)
	if err != nil || strings.Contains(string(before), "private-canary") || strings.Contains(string(before), "second-token") {
		t.Fatal("unsafe login book")
	}
	feed(value)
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

// TestNamedRemoteTokenFile: --token-file reads one bearer from a private
// regular file and refuses anything else without disclosing it. A build that
// cannot check who owns a file (Windows) refuses every token file.
func TestNamedRemoteTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "private-canary")
	refuse := func(name string) {
		t.Helper()
		if value, err := readTokenFile(name); err == nil || value != "" || strings.Contains(err.Error(), "canary") {
			t.Fatal("unsafe file accepted or disclosed")
		}
	}
	if !ownerChecked {
		if err := os.WriteFile(path, []byte("canary-token\n"), 0600); err != nil {
			t.Fatal(err)
		}
		refuse(path)
		return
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

// TestRemoveKeepsALoginItCannotOrMustNotRetire: bd remote remove always
// removes the name, and retires the login only that name used, even when
// the registration's URL no longer makes a valid endpoint (it finds the
// login by its handle). It keeps a login the URL's own login shares, with
// its bearer, and says nothing. It keeps the record of a login whose saved
// bearer it cannot remove (the keychain holding it is unreachable, and the
// file store holds no copy), and a note gives the reason and the bd remote
// logout URL that removes it later. That login then belongs to no name, and
// bd remote logout URL removes it once the keychain answers.
func TestRemoveKeepsALoginItCannotOrMustNotRetire(t *testing.T) {
	const (
		url     = "https://example.org/team"
		scope   = "https://example.org:443/team"
		account = "ACCTRETIREACCTRETIREACCTRE"
	)
	prevSecrets := remoteSecrets
	t.Cleanup(func() { remoteSecrets = prevSecrets })
	setup := func(t *testing.T, login remoteAccount, urlDefault bool, registered ...string) string {
		t.Helper()
		isolateUserConfigDirs(t, t.TempDir())
		r, err := config.LoadPersonalRemotes()
		if err != nil {
			t.Fatal(err)
		}
		entry := config.NamedRemote{URL: url, Account: account, Protocol: "v0", Registration: "reg"}
		if len(registered) > 0 {
			entry.URL = registered[0]
		}
		r.Remotes["work"] = entry
		if err := r.Save(); err != nil {
			t.Fatal(err)
		}
		file, err := loginFile()
		if err != nil {
			t.Fatal(err)
		}
		row := &remoteLogins{Accounts: map[string]remoteAccount{account: login}}
		if urlDefault {
			row.Default = account
		}
		if err := (loginBook{Version: 1, Scopes: map[string]*remoteLogins{scope: row}}).save(file); err != nil {
			t.Fatal(err)
		}
		return file
	}
	remove := func(t *testing.T) string {
		t.Helper()
		cmd := &cobra.Command{Use: "remove"}
		cmd.Flags().Bool("force", false, "")
		var stderr bytes.Buffer
		cmd.SetErr(&stderr)
		if err := runRemoteManagement(cmd, []string{"work"}); err != nil {
			t.Fatalf("remove: %v", err)
		}
		r, err := config.LoadPersonalRemotes()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := r.Remotes["work"]; ok {
			t.Fatal("remove kept the name")
		}
		return stderr.String()
	}
	recorded := func(t *testing.T, file string) bool {
		t.Helper()
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		_, ok := book.row(scope).Accounts[account]
		return ok
	}

	t.Run("registration no longer a valid endpoint", func(t *testing.T) {
		// A registry edited by hand: a query makes the URL no endpoint.
		file := setup(t, remoteAccount{Store: inFileStore}, false, url+"?edited=1")
		files := fileStore{dir: remoteSecretDir}
		if err := files.Set(keyringService(scope), account, secretCanary); err != nil {
			t.Fatal(err)
		}
		remoteSecrets = &layeredStore{keychain: newMapStore(), file: files, stderr: io.Discard}
		if note := remove(t); note != "" {
			t.Fatalf("remove printed %q", note)
		}
		if recorded(t, file) {
			t.Fatal("remove kept a login only the removed name used")
		}
		if _, err := files.Get(keyringService(scope), account); !errors.Is(err, errSecretNotFound) {
			t.Fatalf("remove left the bearer at rest: %v", err)
		}
	})

	t.Run("logout by URL keeps the logins names use", func(t *testing.T) {
		// At one URL: a login the registered name keep uses, one no name
		// uses, and the URL's own. whoami URL counts the one no name uses;
		// logout URL removes it and the URL's own, and keeps keep's, with its
		// bearer.
		const kept, orphan, own = "ACCTKEPTACCTKEPTACCTKEPTAC", "ACCTSTRAYACCTSTRAYACCTSTRA", "ACCTOWNACCTOWNACCTOWNACCTO"
		isolateUserConfigDirs(t, t.TempDir())
		r, err := config.LoadPersonalRemotes()
		if err != nil {
			t.Fatal(err)
		}
		r.Remotes["keep"] = config.NamedRemote{URL: url, Account: kept, Protocol: "v0", Registration: "reg"}
		if err := r.Save(); err != nil {
			t.Fatal(err)
		}
		file, err := loginFile()
		if err != nil {
			t.Fatal(err)
		}
		row := &remoteLogins{Default: own, Accounts: map[string]remoteAccount{kept: {Store: inFileStore}, orphan: {Store: inFileStore}, own: {Store: inFileStore}}}
		if err := (loginBook{Version: 1, Scopes: map[string]*remoteLogins{scope: row}}).save(file); err != nil {
			t.Fatal(err)
		}
		files := fileStore{dir: remoteSecretDir}
		for _, a := range []string{kept, orphan, own} {
			if err := files.Set(keyringService(scope), a, secretCanary+a); err != nil {
				t.Fatal(err)
			}
		}
		remoteSecrets = &layeredStore{keychain: newMapStore(), file: files, stderr: io.Discard}
		target, err := unnamedLoginTarget(url)
		if err != nil {
			t.Fatal(err)
		}
		who := &bearerReport{Name: url, target: &target, byURL: true}
		if err := runBearerAction(&cobra.Command{Use: "whoami"}, url, who); err != nil {
			t.Fatalf("whoami %s: %v", url, err)
		}
		if who.Unbound != 1 || who.public("whoami", false)["unboundLogins"] != 1 {
			t.Fatalf("whoami %s counted %d logins no name uses, want 1", url, who.Unbound)
		}
		out := &bearerReport{Name: url, target: &target, byURL: true}
		if err := runBearerAction(&cobra.Command{Use: "logout"}, url, out); err != nil {
			t.Fatalf("logout %s: %v", url, err)
		}
		if out.AlsoRemoved != 1 || out.public("logout", false)["alsoRemoved"] != 1 {
			t.Fatalf("logout %s reported %d other logins removed, want 1", url, out.AlsoRemoved)
		}
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		accounts := book.row(scope).Accounts
		if _, ok := accounts[kept]; !ok {
			t.Fatal("logout by URL removed the login the name keep uses")
		}
		if v, err := files.Get(keyringService(scope), kept); err != nil || v != secretCanary+kept {
			t.Fatalf("logout by URL removed keep's bearer: %v", err)
		}
		for _, a := range []string{orphan, own} {
			if _, ok := accounts[a]; ok {
				t.Fatalf("logout by URL kept %s", a)
			}
			if _, err := files.Get(keyringService(scope), a); !errors.Is(err, errSecretNotFound) {
				t.Fatalf("logout by URL left %s's bearer: %v", a, err)
			}
		}
	})

	t.Run("a no-NAME logout leaves the logins no name uses", func(t *testing.T) {
		// Only the URL form sweeps: a logout of a directory's connection
		// removes the URL's own login and nothing else.
		const orphan, own = "ACCTSTRAYACCTSTRAYACCTSTRA", "ACCTOWNACCTOWNACCTOWNACCTO"
		isolateUserConfigDirs(t, t.TempDir())
		file, err := loginFile()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		row := &remoteLogins{Default: own, Accounts: map[string]remoteAccount{orphan: {Store: inFileStore}, own: {Store: inFileStore}}}
		if err := (loginBook{Version: 1, Scopes: map[string]*remoteLogins{scope: row}}).save(file); err != nil {
			t.Fatal(err)
		}
		files := fileStore{dir: remoteSecretDir}
		for _, a := range []string{orphan, own} {
			if err := files.Set(keyringService(scope), a, secretCanary); err != nil {
				t.Fatal(err)
			}
		}
		remoteSecrets = &layeredStore{keychain: newMapStore(), file: files, stderr: io.Discard}
		target, err := unnamedLoginTarget(url)
		if err != nil {
			t.Fatal(err)
		}
		report := &bearerReport{Name: "(directory)", target: &target}
		if err := runBearerAction(&cobra.Command{Use: "logout"}, report.Name, report); err != nil {
			t.Fatalf("logout of the directory's connection: %v", err)
		}
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := book.row(scope).Accounts[own]; ok || report.AlsoRemoved != 0 {
			t.Fatalf("own login kept: %t, also removed: %d", ok, report.AlsoRemoved)
		}
		if _, ok := book.row(scope).Accounts[orphan]; !ok {
			t.Fatal("a no-NAME logout swept a login no name uses")
		}
	})

	t.Run("partial logout by URL says what is gone", func(t *testing.T) {
		// The URL's own login is in the file store; the one no name uses is
		// in a keychain that does not answer, with no file copy.
		const orphan, own = "ACCTSTRAYACCTSTRAYACCTSTRA", "ACCTOWNACCTOWNACCTOWNACCTO"
		isolateUserConfigDirs(t, t.TempDir())
		file, err := loginFile()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		row := &remoteLogins{Default: own, Accounts: map[string]remoteAccount{orphan: {Store: inKeychain}, own: {Store: inFileStore}}}
		if err := (loginBook{Version: 1, Scopes: map[string]*remoteLogins{scope: row}}).save(file); err != nil {
			t.Fatal(err)
		}
		files := fileStore{dir: remoteSecretDir}
		if err := files.Set(keyringService(scope), own, secretCanary); err != nil {
			t.Fatal(err)
		}
		remoteSecrets = &layeredStore{keychain: failingStore{err: errNoSessionBus}, file: files, stderr: io.Discard}
		target, err := unnamedLoginTarget(url)
		if err != nil {
			t.Fatal(err)
		}
		err = runBearerAction(&cobra.Command{Use: "logout"}, url, &bearerReport{Name: url, target: &target, byURL: true})
		if err == nil || !strings.Contains(err.Error(), "the URL's own login is removed, but a login no name used is not") {
			t.Fatalf("partial logout = %v", err)
		}
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := book.row(scope).Accounts[own]; ok {
			t.Fatal("the URL's own login is still recorded")
		}
		if _, ok := book.row(scope).Accounts[orphan]; !ok {
			t.Fatal("the login whose bearer could not be removed lost its record")
		}
	})

	t.Run("shared with the URL's own login", func(t *testing.T) {
		file := setup(t, remoteAccount{Store: inFileStore}, true)
		files := fileStore{dir: remoteSecretDir}
		if err := files.Set(keyringService(scope), account, secretCanary); err != nil {
			t.Fatal(err)
		}
		remoteSecrets = &layeredStore{keychain: newMapStore(), file: files, stderr: io.Discard}
		if note := remove(t); note != "" {
			t.Fatalf("remove printed %q for a login it must keep", note)
		}
		if !recorded(t, file) {
			t.Fatal("remove retired the URL's own login")
		}
		if v, err := files.Get(keyringService(scope), account); err != nil || v != secretCanary {
			t.Fatalf("remove removed the URL's own bearer: %v", err)
		}
	})

	t.Run("bearer cannot be removed", func(t *testing.T) {
		file := setup(t, remoteAccount{Store: inKeychain}, false)
		remoteSecrets = &layeredStore{keychain: failingStore{err: errNoSessionBus}, file: fileStore{dir: remoteSecretDir}, stderr: io.Discard}
		note := remove(t)
		if !strings.Contains(note, "the saved login of remote work was not removed: cannot remove the saved login") || !strings.Contains(note, "bd remote logout "+url) {
			t.Fatalf("note = %q", note)
		}
		if !recorded(t, file) {
			t.Fatal("remove dropped the record of a login whose bearer it could not remove")
		}

		// The keychain answers now, and holds the bearer.
		keychain := newMapStore()
		if err := keychain.Set(keyringService(scope), account, secretCanary); err != nil {
			t.Fatal(err)
		}
		remoteSecrets = &layeredStore{keychain: keychain, file: fileStore{dir: remoteSecretDir}, stderr: io.Discard}
		target, err := unnamedLoginTarget(url)
		if err != nil {
			t.Fatal(err)
		}
		if err := runBearerAction(&cobra.Command{Use: "logout"}, url, &bearerReport{Name: url, target: &target, byURL: true}); err != nil {
			t.Fatalf("logout %s: %v", url, err)
		}
		if recorded(t, file) {
			t.Fatal("logout by URL left the login no name uses")
		}
		if _, err := keychain.Get(keyringService(scope), account); !errors.Is(err, errSecretNotFound) {
			t.Fatalf("logout by URL left the bearer in the keychain: %v", err)
		}
	})
}
