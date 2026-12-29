package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

// TestLogoutLeavesTheURLSignedOut: a logout of a URL's own login (bd remote
// logout URL, or a no-NAME logout in a directory connected to the URL) leaves
// the URL signed out. Its default no longer names the removed login, and every
// request to the URL fails closed with an error that says how to log in again:
// it sends no credential, not even one the ladder holds for the URL. Logging
// out again succeeds, a default that an earlier logout left naming the removed
// login is treated the same way, and bd remote login URL brings the URL back.
// Another URL's login, default and bearer are untouched, and a name bound to a
// removed login still fails closed as before.
func TestLogoutLeavesTheURLSignedOut(t *testing.T) {
	const (
		own        = "ACCTOWNACCTOWNACCTOWNACCTO"
		named      = "ACCTNAMEDACCTNAMEDACCTNAME"
		otherOwn   = "ACCTOTHERACCTOTHERACCTOTHE"
		otherURL   = "https://other.example.org/issues"
		otherScope = "https://other.example.org:443/issues"
		ladder     = "ladder-bearer-for-the-team-host"
		fresh      = "fresh-login-bearer-after-logout"
	)
	// The team service records the Authorization header of every request it
	// receives, and answers the v0 handshake for a new login's bearer only.
	var mu sync.Mutex
	var received []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received = append(received, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+fresh {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"team-project"}`)
	}))
	defer srv.Close()
	teamURL := srv.URL + "/team"
	teamBase, err := neturl.Parse(teamURL)
	if err != nil {
		t.Fatal(err)
	}
	teamScope, err := httpclient.LoginScope(teamBase)
	if err != nil {
		t.Fatal(err)
	}
	signedOut := "signed out of " + teamURL + "; run bd remote login " + teamURL

	prevSecrets := remoteSecrets
	t.Cleanup(func() { remoteSecrets = prevSecrets })
	t.Setenv(noPersonalRemotesEnv, "")
	t.Setenv(httpclient.TokenCommandEnv, "")
	t.Setenv("BEADS_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	// The ladder holds a bearer for the team service's host: a signed-out
	// URL must not send it.
	t.Setenv(httpclient.TokenEnv, teamBase.Hostname()+"="+ladder)

	// setup is a private configuration: at the team URL its own login (the
	// URL default) and the login of the name work, at the other URL its own
	// login, every bearer in the file store.
	setup := func(t *testing.T) (string, fileStore) {
		t.Helper()
		isolateUserConfigDirs(t, t.TempDir())
		r, err := config.LoadPersonalRemotes()
		if err != nil {
			t.Fatal(err)
		}
		r.Remotes["work"] = config.NamedRemote{URL: teamURL, Account: named, Protocol: "v0", Registration: "reg"}
		if err := r.Save(); err != nil {
			t.Fatal(err)
		}
		file, err := loginFile()
		if err != nil {
			t.Fatal(err)
		}
		book := loginBook{Version: 1, Scopes: map[string]*remoteLogins{
			teamScope:  {Default: own, Accounts: map[string]remoteAccount{own: {Store: inFileStore}, named: {Store: inFileStore}}},
			otherScope: {Default: otherOwn, Accounts: map[string]remoteAccount{otherOwn: {Store: inFileStore}}},
		}}
		if err := book.save(file); err != nil {
			t.Fatal(err)
		}
		files := fileStore{dir: remoteSecretDir}
		for _, s := range []struct{ scope, account string }{{teamScope, own}, {teamScope, named}, {otherScope, otherOwn}} {
			if err := files.Set(keyringService(s.scope), s.account, "bearer-"+s.account); err != nil {
				t.Fatal(err)
			}
		}
		remoteSecrets = &layeredStore{keychain: newMapStore(), file: files, stderr: io.Discard}
		mu.Lock()
		received = nil
		mu.Unlock()
		return file, files
	}
	byURL := func(t *testing.T, raw string) *bearerReport {
		t.Helper()
		target, err := unnamedLoginTarget(raw)
		if err != nil {
			t.Fatal(err)
		}
		return &bearerReport{Name: target.String(), target: &target, byURL: true}
	}
	run := func(verb string, report *bearerReport) error {
		return runBearerAction(&cobra.Command{Use: verb}, report.Name, report)
	}
	// sent is the Authorization header a request to raw carries now, through
	// the provider every command builds, or the error that stops it.
	sent := func(t *testing.T, raw string) (string, error) {
		t.Helper()
		base, err := neturl.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodGet, raw+"/v0/beads/context", nil)
		if err != nil {
			t.Fatal(err)
		}
		err = httpclient.NewBearerProvider(base).Authorize(context.Background(), req)
		return req.Header.Get("Authorization"), err
	}
	// signedOutNow: a request to the team URL carries nothing and fails with
	// the signed-out error, and a command's dial there reaches no server.
	signedOutNow := func(t *testing.T) {
		t.Helper()
		header, err := sent(t, teamURL)
		if header != "" || err == nil || err.Error() != signedOut {
			t.Fatalf("a request to %s carries %q and fails with %v, want nothing and %q", teamURL, header, err, signedOut)
		}
		target, err := remoteEndpoint(config.NamedRemote{URL: teamURL})
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		before := len(received)
		mu.Unlock()
		conn, err := httpclient.DialWith(target, httpclient.NewBearerProvider(target.BaseURL), httpclient.DialOptions{})
		if err == nil {
			_, err = conn.ServerContext(context.Background())
		}
		if err == nil || !strings.HasSuffix(err.Error(), ": "+signedOut) {
			t.Errorf("a command against %s fails with %v, want the signed-out error", teamURL, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(received) != before {
			t.Errorf("a signed-out URL's server received %q", received[before:])
		}
	}
	rowOf := func(t *testing.T, file, scope string) remoteLogins {
		t.Helper()
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		if row := book.Scopes[scope]; row != nil {
			return *row
		}
		return remoteLogins{}
	}
	// markedSignedOut: the URL default no longer names the removed login.
	markedSignedOut := func(t *testing.T, file string) {
		t.Helper()
		row := rowOf(t, file, teamScope)
		if row.Default != signedOutDefault {
			t.Errorf("the URL default is %q, want it marked signed out", row.Default)
		}
		if _, ok := row.Accounts[own]; ok {
			t.Error("the URL's own login is still recorded")
		}
		if _, ok := row.Accounts[named]; !ok {
			t.Error("the login the name work uses was removed")
		}
	}
	// untouched: the other URL keeps its login, its default and its bearer.
	untouched := func(t *testing.T, file string, files fileStore) {
		t.Helper()
		if row := rowOf(t, file, otherScope); row.Default != otherOwn || len(row.Accounts) != 1 {
			t.Errorf("the other URL's logins changed: %+v", row)
		}
		if v, err := files.Get(keyringService(otherScope), otherOwn); err != nil || v != "bearer-"+otherOwn {
			t.Errorf("the other URL's bearer is gone: %v", err)
		}
		if got, err := sent(t, otherURL); err != nil || got != "Bearer bearer-"+otherOwn {
			t.Errorf("a request to the other URL carries %q (%v), want its own login", got, err)
		}
	}

	t.Run("logout URL of the URL's own login", func(t *testing.T) {
		file, files := setup(t)
		if got, err := sent(t, teamURL); err != nil || got != "Bearer bearer-"+own {
			t.Fatalf("before logout a request carries %q (%v), want the URL's own login", got, err)
		}
		report := byURL(t, teamURL)
		if err := run("logout", report); err != nil || report.State != "signed out" {
			t.Fatalf("logout %s: %v (%q)", teamURL, err, report.State)
		}
		markedSignedOut(t, file)
		signedOutNow(t)
		untouched(t, file, files)
		who := byURL(t, teamURL)
		if err := run("whoami", who); err != nil || who.State != "signed out" {
			t.Errorf("whoami %s: %v (%q), want signed out", teamURL, err, who.State)
		}
		// BD_NO_PERSONAL_REMOTES still sets the login book aside.
		t.Setenv(noPersonalRemotesEnv, "1")
		if got, err := sent(t, teamURL); err != nil || got != "Bearer "+ladder {
			t.Errorf("with %s a request carries %q (%v), want the ladder's bearer", noPersonalRemotesEnv, got, err)
		}
	})

	t.Run("a no-NAME logout of the directory's connection", func(t *testing.T) {
		file, files := setup(t)
		target, err := unnamedLoginTarget(teamURL)
		if err != nil {
			t.Fatal(err)
		}
		if err := run("logout", &bearerReport{Name: "(directory)", target: &target}); err != nil {
			t.Fatalf("logout of the directory's connection: %v", err)
		}
		markedSignedOut(t, file)
		signedOutNow(t)
		untouched(t, file, files)
	})

	t.Run("logout of a login that is not the URL default", func(t *testing.T) {
		file, files := setup(t)
		r, err := config.LoadPersonalRemotes()
		if err != nil {
			t.Fatal(err)
		}
		if err := run("logout", &bearerReport{Name: "work", entry: r.Remotes["work"]}); err != nil {
			t.Fatalf("logout work: %v", err)
		}
		if row := rowOf(t, file, teamScope); row.Default != own || len(row.Accounts) != 1 {
			t.Errorf("logout work changed the URL's own login: %+v", row)
		}
		if got, err := sent(t, teamURL); err != nil || got != "Bearer bearer-"+own {
			t.Errorf("after logout work a request to %s carries %q (%v), want the URL's own login", teamURL, got, err)
		}
		// The name keeps its binding, signed out: selected, it fails closed
		// as before, and never falls back to another credential.
		selectedLogin.Store(&loginSelection{scope: teamScope, account: named})
		read := personalBearer(teamBase)
		selectedLogin.Store(nil)
		if read == nil {
			t.Fatal("the signed-out name fell back to another credential")
		}
		if _, err := read(); err == nil || err.Error() != "no login for account at this endpoint, run bd remote login again" {
			t.Errorf("the signed-out name fails with %v", err)
		}
		untouched(t, file, files)
	})

	t.Run("repeated logout", func(t *testing.T) {
		file, files := setup(t)
		if err := run("logout", byURL(t, teamURL)); err != nil {
			t.Fatalf("first logout: %v", err)
		}
		before, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i := 2; i <= 3; i++ {
			report := byURL(t, teamURL)
			if err := run("logout", report); err != nil || report.State != "signed out" {
				t.Fatalf("logout %d: %v (%q), want it to succeed", i, err, report.State)
			}
		}
		if after, err := os.ReadFile(file); err != nil || string(after) != string(before) {
			t.Error("a logout of a signed-out URL changed the login book")
		}
		signedOutNow(t)
		untouched(t, file, files)
	})

	t.Run("a URL default an earlier logout left naming the removed login", func(t *testing.T) {
		// The book an earlier bd's logout wrote: the default still names the
		// login it removed.
		file, files := setup(t)
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		delete(book.Scopes[teamScope].Accounts, own)
		if err := book.save(file); err != nil {
			t.Fatal(err)
		}
		if err := files.Delete(keyringService(teamScope), own); err != nil {
			t.Fatal(err)
		}
		signedOutNow(t)
		report := byURL(t, teamURL)
		if err := run("logout", report); err != nil || report.State != "signed out" || report.Provider != "bearer" {
			t.Fatalf("logout %s: %v (%q via %q)", teamURL, err, report.State, report.Provider)
		}
		markedSignedOut(t, file)
		signedOutNow(t)
		untouched(t, file, files)
	})

	t.Run("a logout that cannot remove the bearer keeps the login", func(t *testing.T) {
		// The URL's own bearer is in a keychain that does not answer, with
		// no copy in the file store: logout refuses and changes nothing.
		file, files := setup(t)
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		book.Scopes[teamScope].Accounts[own] = remoteAccount{Store: inKeychain}
		if err := book.save(file); err != nil {
			t.Fatal(err)
		}
		if err := files.Delete(keyringService(teamScope), own); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		remoteSecrets = &layeredStore{keychain: failingStore{err: errNoSessionBus}, file: files, stderr: io.Discard}
		if err := run("logout", byURL(t, teamURL)); err == nil || !strings.Contains(err.Error(), "cannot remove the saved login") {
			t.Fatalf("logout = %v, want a refusal", err)
		}
		if after, err := os.ReadFile(file); err != nil || string(after) != string(before) {
			t.Errorf("a refused logout changed the login book:\n%s", after)
		}
		untouched(t, file, files)
	})

	t.Run("the error names the URL as written", func(t *testing.T) {
		// The suggestion renders the URL as bd's other bd remote login <url>
		// suggestions do (Target.String), not as its login scope.
		const written, scope, account = "https://Example.org/team", "https://example.org:443/team", "ACCTWRITTENACCTWRITTENACCT"
		file, files := setup(t)
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		book.Scopes[scope] = &remoteLogins{Default: account, Accounts: map[string]remoteAccount{account: {Store: inFileStore}}}
		if err := book.save(file); err != nil {
			t.Fatal(err)
		}
		if err := files.Set(keyringService(scope), account, "bearer-"+account); err != nil {
			t.Fatal(err)
		}
		if err := run("logout", byURL(t, written)); err != nil {
			t.Fatalf("logout %s: %v", written, err)
		}
		want := "signed out of " + written + "; run bd remote login " + written
		if header, err := sent(t, written); header != "" || err == nil || err.Error() != want {
			t.Errorf("a request to %s carries %q and fails with %v, want nothing and %q", written, header, err, want)
		}
		untouched(t, file, files)
	})

	// loginCommand is bd remote login, as the command tree builds it, reading
	// token from standard input (--with-token) and printing to stderr.
	loginCommand := func(t *testing.T, token string, stderr io.Writer) *cobra.Command {
		t.Helper()
		root := &cobra.Command{Use: "remote"}
		addRemoteAuthCommands(root)
		login, _, err := root.Find([]string{"login"})
		if err != nil {
			t.Fatal(err)
		}
		if err := login.Flags().Set("with-token", "true"); err != nil {
			t.Fatal(err)
		}
		login.SetIn(strings.NewReader(token + "\n"))
		login.SetErr(stderr)
		return login
	}
	// workspace is a directory connected to raw by its http_target.json.
	workspace := func(t *testing.T, raw string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{"http_target.json": `{"url":"` + raw + `","api":"v0"}`, "config.yaml": "{}\n"} {
			if err := os.WriteFile(filepath.Join(dir, ".beads", name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	// advised is the command the signed-out error names, as arguments to
	// bd remote login.
	advised := func(t *testing.T) []string {
		t.Helper()
		_, err := sent(t, teamURL)
		if err == nil {
			t.Fatal("the URL is not signed out")
		}
		_, command, ok := strings.Cut(err.Error(), "; run ")
		words := strings.Fields(command)
		if !ok || len(words) != 4 || words[0] != "bd" || words[1] != "remote" || words[2] != "login" {
			t.Fatalf("the error names no bd remote login <url>: %v", err)
		}
		return words[3:]
	}
	// requestsSucceed: a request to the team URL carries the new login, and
	// a command's handshake there is answered.
	requestsSucceed := func(t *testing.T) {
		t.Helper()
		if got, err := sent(t, teamURL); err != nil || got != "Bearer "+fresh {
			t.Fatalf("after the login a request to %s carries %q (%v), want the new login", teamURL, got, err)
		}
		target, err := remoteEndpoint(config.NamedRemote{URL: teamURL})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := httpclient.DialWith(target, httpclient.NewBearerProvider(target.BaseURL), httpclient.DialOptions{})
		if err == nil {
			_, err = conn.ServerContext(context.Background())
		}
		if err != nil {
			t.Errorf("a command against %s after the login fails: %v", teamURL, err)
		}
	}

	t.Run("the advised login works from a fresh directory", func(t *testing.T) {
		// No directory is connected to the URL any more: the one the user
		// logged out from is gone, and bd connect fails closed.
		file, files := setup(t)
		if err := run("logout", byURL(t, teamURL)); err != nil {
			t.Fatalf("logout: %v", err)
		}
		t.Chdir(t.TempDir())
		args := advised(t)
		var stderr bytes.Buffer
		login := loginCommand(t, fresh, &stderr)
		rows, err := bearerSubjects(login, args)
		if err != nil || len(rows) != 1 {
			t.Fatalf("bd remote login %s in a fresh directory: %v", strings.Join(args, " "), err)
		}
		if err := runBearerAction(login, rows[0].Name, &rows[0]); err != nil || rows[0].State != "configured" {
			t.Fatalf("login: %v (%q)", err, rows[0].State)
		}
		if want := "Logging in to " + teamURL + ", which is signed out, over plain http to loopback.\n"; stderr.String() != want {
			t.Errorf("login printed %q, want %q", stderr.String(), want)
		}
		if row := rowOf(t, file, teamScope); row.Default == "" || row.Default == signedOutDefault || row.Default == own {
			t.Errorf("after the login the URL default is %q, want the new login", row.Default)
		}
		requestsSucceed(t)
		untouched(t, file, files)
	})

	t.Run("the advised login works from a directory connected elsewhere", func(t *testing.T) {
		file, files := setup(t)
		if err := run("logout", byURL(t, teamURL)); err != nil {
			t.Fatalf("logout: %v", err)
		}
		t.Chdir(workspace(t, otherURL))
		login := loginCommand(t, fresh, io.Discard)
		rows, err := bearerSubjects(login, advised(t))
		if err != nil || len(rows) != 1 || rows[0].target == nil || rows[0].target.String() != teamURL {
			t.Fatalf("bd remote login %s connected to another URL: %v %+v", teamURL, err, rows)
		}
		if err := runBearerAction(login, rows[0].Name, &rows[0]); err != nil {
			t.Fatalf("login: %v", err)
		}
		requestsSucceed(t)
		untouched(t, file, files)
	})

	t.Run("a directory connected to the URL logs in through its connection", func(t *testing.T) {
		_, _ = setup(t)
		if err := run("logout", byURL(t, teamURL)); err != nil {
			t.Fatalf("logout: %v", err)
		}
		dir := workspace(t, teamURL)
		t.Chdir(dir)
		var stderr bytes.Buffer
		login := loginCommand(t, fresh, &stderr)
		rows, err := bearerSubjects(login, advised(t))
		if err != nil || len(rows) != 1 || rows[0].Name != "(directory)" {
			t.Fatalf("bd remote login %s in its directory: %v %+v", teamURL, err, rows)
		}
		if err := runBearerAction(login, rows[0].Name, &rows[0]); err != nil {
			t.Fatalf("login: %v", err)
		}
		if !strings.Contains(stderr.String(), "this directory's connection") {
			t.Errorf("login printed %q, want the directory's connection", stderr.String())
		}
		requestsSucceed(t)
	})

	t.Run("a fresh directory still refuses a URL that is not signed out", func(t *testing.T) {
		_, _ = setup(t)
		t.Chdir(t.TempDir())
		for _, raw := range []string{teamURL, otherURL, "https://never.example.org/issues"} {
			_, err := bearerSubjects(loginCommand(t, fresh, io.Discard), []string{raw})
			if err == nil || err.Error() != "no directory connection here to log in to by URL, register the service with bd remote add NAME URL" {
				t.Errorf("bd remote login %s in a fresh directory = %v, want the usual refusal", raw, err)
			}
		}
	})

	t.Run("a fresh directory refuses every other URL while one is signed out", func(t *testing.T) {
		// Only the signed-out URL's own login scope is admitted: not another
		// URL, nor the same host with another path, a trailing slash,
		// another port or the other scheme.
		_, _ = setup(t)
		if err := run("logout", byURL(t, teamURL)); err != nil {
			t.Fatalf("logout: %v", err)
		}
		t.Chdir(t.TempDir())
		port, err := strconv.Atoi(teamBase.Port())
		if err != nil {
			t.Fatal(err)
		}
		otherPort := port + 1
		if otherPort > 65535 {
			otherPort = port - 1
		}
		for _, raw := range []string{
			otherURL,
			"https://never.example.org/issues",
			srv.URL + "/other",
			teamURL + "/",
			"http://" + teamBase.Hostname() + ":" + strconv.Itoa(otherPort) + "/team",
			"https://" + teamBase.Host + "/team",
		} {
			_, err := bearerSubjects(loginCommand(t, fresh, io.Discard), []string{raw})
			if err == nil || err.Error() != "no directory connection here to log in to by URL, register the service with bd remote add NAME URL" {
				t.Errorf("bd remote login %s in a fresh directory = %v, want the usual refusal", raw, err)
			}
		}
		// The signed-out URL itself is admitted.
		if rows, err := bearerSubjects(loginCommand(t, fresh, io.Discard), []string{teamURL}); err != nil || len(rows) != 1 {
			t.Errorf("bd remote login %s in a fresh directory: %v", teamURL, err)
		}
	})

	t.Run("the advised login trusts no sidecar's CA", func(t *testing.T) {
		// An https URL, signed out, whose certificate only the CA a sidecar
		// names elsewhere signs. The login of the URL itself trusts the
		// system roots, or BEADS_HTTP_CA_FILE for its host, never the CA of
		// the directory it runs in.
		var tlsMu sync.Mutex
		var tlsReceived []string
		tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tlsMu.Lock()
			tlsReceived = append(tlsReceived, r.Header.Get("Authorization"))
			tlsMu.Unlock()
			if r.Header.Get("Authorization") != "Bearer "+fresh {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"tls-project"}`)
		}))
		tlsSrv.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshakes
		tlsSrv.StartTLS()
		defer tlsSrv.Close()
		tlsURL := tlsSrv.URL + "/team"
		tlsBase, err := neturl.Parse(tlsURL)
		if err != nil {
			t.Fatal(err)
		}
		tlsScope, err := httpclient.LoginScope(tlsBase)
		if err != nil {
			t.Fatal(err)
		}
		caDir := t.TempDir()
		if err := os.Chmod(caDir, 0o700); err != nil {
			t.Fatal(err)
		}
		ca := filepath.Join(caDir, "ca.pem")
		if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw}), 0o600); err != nil {
			t.Fatal(err)
		}
		file, files := setup(t)
		book, err := loadLoginBook(file)
		if err != nil {
			t.Fatal(err)
		}
		book.Scopes[tlsScope] = &remoteLogins{Default: signedOutDefault, Accounts: map[string]remoteAccount{}}
		if err := book.save(file); err != nil {
			t.Fatal(err)
		}
		// The directory is connected to another https URL, through a
		// sidecar whose ca_file is the CA that signs the signed-out URL.
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		sidecar, err := json.Marshal(map[string]string{"url": "https://elsewhere.example.org/issues", "api": "v0", "ca_file": ca})
		if err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string][]byte{"http_target.json": sidecar, "config.yaml": []byte("{}\n")} {
			if err := os.WriteFile(filepath.Join(dir, ".beads", name), body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		t.Chdir(dir)
		t.Setenv(httpclient.CAFileEnv, "")
		login := func(t *testing.T) (*bearerReport, string, error) {
			t.Helper()
			var stderr bytes.Buffer
			cmd := loginCommand(t, fresh, &stderr)
			rows, err := bearerSubjects(cmd, []string{tlsURL})
			if err != nil || len(rows) != 1 {
				t.Fatalf("bd remote login %s: %v", tlsURL, err)
			}
			err = runBearerAction(cmd, rows[0].Name, &rows[0])
			return &rows[0], stderr.String(), err
		}

		_, printed, err := login(t)
		if want := "Logging in to " + tlsURL + ", which is signed out; TLS trusts the system roots.\n"; printed != want {
			t.Errorf("login printed %q, want %q", printed, want)
		}
		if err == nil || !strings.Contains(err.Error(), "login check failed") {
			t.Fatalf("a login whose server only the sidecar's CA signs = %v, want it to fail", err)
		}
		tlsMu.Lock()
		if len(tlsReceived) != 0 {
			t.Errorf("the server received %q over TLS the login does not trust", tlsReceived)
		}
		tlsMu.Unlock()
		if row := rowOf(t, file, tlsScope); row.Default != signedOutDefault || len(row.Accounts) != 0 {
			t.Errorf("a failed login changed the signed-out URL: %+v", row)
		}

		// BEADS_HTTP_CA_FILE for the URL's host is what the login trusts.
		t.Setenv(httpclient.CAFileEnv, tlsBase.Host+"="+ca)
		report, printed, err := login(t)
		if want := "Logging in to " + tlsURL + ", which is signed out; TLS trusts only " + ca + " (" + httpclient.CAFileEnv + ").\n"; printed != want {
			t.Errorf("login printed %q, want %q", printed, want)
		}
		if err != nil || report.State != "configured" {
			t.Fatalf("login with %s: %v (%q)", httpclient.CAFileEnv, err, report.State)
		}
		if got, err := sent(t, tlsURL); err != nil || got != "Bearer "+fresh {
			t.Errorf("after the login a request to %s carries %q (%v), want the new login", tlsURL, got, err)
		}
		untouched(t, file, files)
	})

	t.Run("bd remote login URL brings the URL back", func(t *testing.T) {
		file, files := setup(t)
		if err := run("logout", byURL(t, teamURL)); err != nil {
			t.Fatalf("logout: %v", err)
		}
		signedOutNow(t)
		login := &cobra.Command{Use: "login"}
		login.Flags().Bool("with-token", true, "")
		login.SetIn(strings.NewReader(fresh + "\n"))
		target, err := remoteEndpoint(config.NamedRemote{URL: teamURL})
		if err != nil {
			t.Fatal(err)
		}
		report := &bearerReport{Name: "(directory)", target: &target}
		if err := runBearerAction(login, report.Name, report); err != nil || report.State != "configured" {
			t.Fatalf("login after logout: %v (%q)", err, report.State)
		}
		if row := rowOf(t, file, teamScope); row.Default == "" || row.Default == signedOutDefault || row.Default == own {
			t.Errorf("after the login the URL default is %q, want the new login", row.Default)
		}
		if got, err := sent(t, teamURL); err != nil || got != "Bearer "+fresh {
			t.Errorf("after the login a request to %s carries %q (%v), want the new login", teamURL, got, err)
		}
		untouched(t, file, files)
	})
}
