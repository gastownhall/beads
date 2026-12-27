package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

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
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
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
