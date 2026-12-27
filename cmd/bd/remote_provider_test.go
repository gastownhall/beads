package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

func TestAuthnLoginBookPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"scopes":{"scope":{"accounts":{"alias":{"provider":"work","handle":"x"}}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadLoginBook(path); err == nil {
		t.Fatal("accepted unpinned external account")
	}
}

func TestCredentialHelperBinding(t *testing.T) {
	home := t.TempDir()
	isolateUserConfigDirs(t, home)
	dir := filepath.Join(home, ".config", "bd")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const scope = "https://example.org:443/team"
	p := providerSpec{ID: "work", Helper: "/opt/company/bin/bd-credential-work", Resources: []string{scope}, Config: map[string]string{"account": "alice"}}
	write := func(entries []providerSpec) {
		t.Helper()
		b, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "authn.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write([]providerSpec{p})
	a := p.account(scope)
	cfg, target, err := a.helper(scope)
	if err != nil || cfg.Keys["account"] != "alice" || target.Resource != "https://example.org/team" || target.Origin != "https://example.org:443" {
		t.Fatalf("binding: %v", err)
	}
	const omitted = "https://example.org/team"
	_, target, err = p.account(omitted).helper(scope)
	if err != nil || target.Resource != omitted || target.Origin != "https://example.org:443" {
		t.Fatalf("default HTTPS port: %+v %v", target, err)
	}
	p.Resources = []string{omitted}
	write([]providerSpec{p})
	if _, _, err := a.helper(scope); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.helper(scope + "/child"); err == nil {
		t.Fatal("wrong resource accepted")
	}
	p.Config["account"] = "two"
	write([]providerSpec{p})
	if p.account(scope).Handle == a.Handle {
		t.Fatal("account collision")
	}
	if _, _, err := a.helper(scope); err == nil {
		t.Fatal("config drift accepted")
	}
	write([]providerSpec{})
	if _, err := a.get(t.Context(), scope, wire.RefreshInfo{}); err == nil || classifyRemote(err).Code != "unavailable" {
		t.Fatal("missing helper")
	}
}

// TestNewLoginAccountsKeepTheirOwnHandle: two new-login provider IDs that
// share a helper (and have no config.account) get separate handles at one
// endpoint, because the onboarding account bd derives for each ID and the
// resource is part of the identity; the same ID keeps a stable handle.
func TestNewLoginAccountsKeepTheirOwnHandle(t *testing.T) {
	const resource = "https://example.org/team"
	newLogin := func(id string) providerSpec {
		return providerSpec{ID: id, Helper: "/opt/company/bin/bd-credential-onboard", NewLogin: true, Config: map[string]string{"state": "/private/onboard"}, OnboardingAccount: "bd-" + id}
	}
	first, second := newLogin("first").account(resource), newLogin("second").account(resource)
	if first.Handle == second.Handle {
		t.Fatal("two new-login IDs sharing a helper share one handle")
	}
	if again := newLogin("first").account(resource); again.Handle != first.Handle {
		t.Fatal("a new-login ID's handle is not stable")
	}
}

// TestProvidersUnavailableWithoutOwnerChecks: where bd cannot check who owns
// the provider catalog or the credentials file (ownerChecked false, as on
// Windows), bd remote ignores both, so a bearer login works whatever they
// hold; an external provider selected explicitly is refused as unsupported
// there, and so is --token-file.
func TestProvidersUnavailableWithoutOwnerChecks(t *testing.T) {
	prev := ownerChecked
	ownerChecked = false
	t.Cleanup(func() { ownerChecked = prev })
	home := t.TempDir()
	isolateUserConfigDirs(t, home)
	credentials := filepath.Join(home, "credentials")
	t.Setenv("BEADS_CREDENTIALS_FILE", credentials)
	const scope = "https://example.org:443/team"
	if providersConfigured() {
		t.Fatal("no catalog and no credentials file, yet providers are configured")
	}
	// Files anyone could have written: a build without owner checks must
	// not let them define a provider, nor fail a bearer login over them.
	if err := os.WriteFile(credentials, []byte("[remote \"ini\"]\nendpoint = https://example.org/team\npassword = canary-provider-password\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !providersConfigured() {
		t.Fatal("a [remote] section in the credentials file is not seen as configured providers")
	}
	dir := filepath.Join(home, ".config", "bd")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "authn.json"), []byte(`[{"id":"work","helper":"/opt/company/bin/bd-credential-work","resources":["https://example.org/team"],"config":{"account":"alice"}}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, linked, err := eligibleProviders(scope)
	if err != nil || len(entries) != 0 || linked != "bearer" {
		t.Fatalf("eligibleProviders = %d entries, %q, %v; want only the linked bearer provider", len(entries), linked, err)
	}
	for _, id := range []string{"work", "ini", "credentials"} {
		if _, err := installedProvider(id, scope, ""); !errors.Is(err, errProvidersUnsupported) {
			t.Errorf("installedProvider(%q) = %v, want the unsupported-platform refusal", id, err)
		}
	}
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("canary-token-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readTokenFile(token); err == nil || !strings.Contains(err.Error(), "cannot check who owns a file") || !strings.Contains(err.Error(), "--with-token") {
		t.Errorf("--token-file without owner checks = %v, want the refusal that points to --with-token", err)
	}
}

// TestNamedRemoteEndpointGrantsNoPlaintext: a named remote is HTTPS outside
// loopback, and nothing in the registry grants plaintext
// (BEADS_HTTP_ALLOW_INSECURE is the CLI's only persistent grant, #8854): an
// allow-plaintext key written by hand is ignored. A personal ca-file must be
// an absolute path in clean form, and becomes the target's CA.
func TestNamedRemoteEndpointGrantsNoPlaintext(t *testing.T) {
	_, err := remoteEndpoint(config.NamedRemote{URL: "http://beads.example.org/team"})
	if err == nil || !strings.Contains(err.Error(), "use HTTPS outside loopback") || strings.Contains(err.Error(), "allow-plaintext") {
		t.Fatalf("plain http outside loopback = %v", err)
	}
	if target, err := remoteEndpoint(config.NamedRemote{URL: "http://127.0.0.1:8080/team"}); err != nil || target.AllowInsecureCredential {
		t.Fatalf("loopback http = %+v, %v", target, err)
	}
	home := t.TempDir()
	isolateUserConfigDirs(t, home)
	dir := filepath.Join(home, ".config", "bd")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("remotes:\n  legacy:\n    url: http://beads.example.org/team\n    allow-plaintext: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remoteEndpoint(r.Remotes["legacy"]); err == nil {
		t.Fatal("an allow-plaintext key in the registry granted plain http")
	}
	for _, ca := range []string{"relative/ca.pem", "/certs/./ca.pem", "/certs//ca.pem", "/certs/../ca.pem"} {
		if _, err := remoteEndpoint(config.NamedRemote{URL: "https://beads.example.org/team", CAFile: ca}); err == nil {
			t.Errorf("ca-file %q accepted", ca)
		}
	}
	if target, err := remoteEndpoint(config.NamedRemote{URL: "https://beads.example.org/team", CAFile: "/certs/ca.pem"}); err != nil || target.CAFile != "/certs/ca.pem" {
		t.Fatalf("ca-file /certs/ca.pem = %+v, %v", target, err)
	}
}

// TestMachineGrantsKeepTheirOwnHandle: two client_credentials sections for
// one client that differ only in scope, audience or resource are different
// grants, so they never share a handle (and so never conflict or share a
// logout); identical sections do.
func TestMachineGrantsKeepTheirOwnHandle(t *testing.T) {
	const resource = "https://example.org/team"
	grant := func(key, value string) providerSpec {
		cfg := map[string]string{"token_endpoint": "https://issuer.example.org/token", "client_id": "build-agent"}
		if key != "" {
			cfg[key] = value
		}
		return providerSpec{ID: "builder", method: "client_credentials", Config: cfg}
	}
	base := grant("", "").account(resource).Handle
	for _, key := range []string{"scope", "audience", "resource"} {
		if grant(key, "other").account(resource).Handle == base {
			t.Errorf("sections differing only in %s share a handle", key)
		}
	}
	if grant("", "").account(resource).Handle != base {
		t.Error("identical sections got different handles")
	}
}

// TestSavePinAfterAConcurrentRegistryChange: a first-use pin whose save lost
// a race to another command is recorded on a fresh read when the
// registration is still the one probed, accepted when another command
// already recorded the same pin, and refused when the registration itself
// changed meanwhile.
func TestSavePinAfterAConcurrentRegistryChange(t *testing.T) {
	home := t.TempDir()
	isolateUserConfigDirs(t, home)
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		t.Fatal(err)
	}
	probed := config.NamedRemote{URL: "https://beads.example.org/team", ProtocolPreference: "auto", Registration: "registration-1"}
	r.Remotes["work"] = probed
	if err := r.Save(); err != nil {
		t.Fatal(err)
	}
	pinned := probed
	pinned.Verified, pinned.Protocol, pinned.Project = true, "v0", "project-1"
	other, err := config.LoadPersonalRemotes()
	if err != nil {
		t.Fatal(err)
	}
	other.Remotes["docs"] = config.NamedRemote{URL: "https://docs.example.org/", ProtocolPreference: "auto", Registration: "registration-2"}
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	if err := r.Save(); err == nil || !errors.Is(err, config.ErrRemoteConflict) {
		t.Fatalf("a stale save = %v, want the registry conflict", err)
	}
	if err := savePin("work", probed, pinned); err != nil {
		t.Fatalf("savePin after an unrelated change: %v", err)
	}
	fresh, err := config.LoadPersonalRemotes()
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Remotes["work"] != pinned || fresh.Remotes["docs"] == (config.NamedRemote{}) {
		t.Fatalf("registry after savePin: %+v", fresh.Remotes)
	}
	if err := savePin("work", probed, pinned); err != nil {
		t.Fatalf("savePin when the same pin is already recorded: %v", err)
	}
	moved := fresh.Remotes["work"]
	moved.URL, moved.Verified, moved.Protocol, moved.Project = "https://other.example.org/team", false, "", ""
	fresh.Remotes["work"] = moved
	if err := fresh.Save(); err != nil {
		t.Fatal(err)
	}
	if err := savePin("work", probed, pinned); err == nil || !strings.Contains(err.Error(), "changed while it was being checked") {
		t.Fatalf("savePin over a changed registration = %v", err)
	}
}

// TestAnUntrustedLoginBookNamesItself: every connection to a URL reads the
// login book, so one bd will not trust is refused with its path and the mode
// it must have, not the provider catalog's generic trust error.
func TestAnUntrustedLoginBookNamesItself(t *testing.T) {
	if !ownerChecked {
		t.Skip("this build does not check who owns a file or its mode")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"scopes":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadLoginBook(path); err != nil {
		t.Fatalf("a private login book: %v", err)
	}
	refused := func(what, file string) {
		t.Helper()
		_, err := loadLoginBook(file)
		if err == nil {
			t.Fatalf("%s was trusted", what)
		}
		if failure := classifyRemote(err); failure.Code != "untrusted" || !strings.Contains(failure.Message, file) || !strings.Contains(failure.Message, "mode 0600") {
			t.Fatalf("%s: %v", what, err)
		}
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	refused("a group-readable login book", path)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linked.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	refused("a symlinked login book", link)

	// Where bd cannot check who owns a file, the refusal names no mode.
	prev := ownerChecked
	ownerChecked = false
	t.Cleanup(func() { ownerChecked = prev })
	if _, err := loadLoginBook(link); err == nil || !strings.Contains(err.Error(), link) || strings.Contains(err.Error(), "0600") {
		t.Fatalf("without owner checks: %v", err)
	}
}

// TestUnnamedLoginTargetRefusals: a URL given to bd remote logout or whoami
// is refused for what is wrong with it, and never repeated.
func TestUnnamedLoginTargetRefusals(t *testing.T) {
	for raw, want := range map[string]string{
		"https://user:canary-pass@example.org/team": "without user information",
		"https://exa\x01mple.org/canary-ctl":        "does not parse",
		"ftp://example.org/canary-ftp":              "with a host name",
		"https:///canary-no-host":                   "with a host name",
	} {
		_, err := unnamedLoginTarget(raw)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "canary") {
			t.Errorf("unnamedLoginTarget(%q) = %v, want %q and no part of the URL", raw, err, want)
		}
		if want != "without user information" && err != nil && strings.Contains(err.Error(), "user information") {
			t.Errorf("unnamedLoginTarget(%q) blames user information: %v", raw, err)
		}
	}
}
