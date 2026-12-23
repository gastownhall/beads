// Adapted from Julian Knutsen's gastownhall/beads#8862 helper_method_test.go.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/credhelper"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

const helperScope = "https://api.example.com:443/team"

func namedHelper(t *testing.T, token string, extra ...map[string]string) (*httpclient.BearerProvider, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	dir := filepath.Join(home, ".config", "bd")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := bazeltest.RunfileEnv("CREDHELPER_FAKE_BIN")
	if err != nil {
		t.Fatal(err)
	}
	cfg := providerSpec{ID: "work", Helper: exe, Config: map[string]string{"account": "sample", "dir": dir, "mode": "counter", "sleep_ms": "50", "token": token}, Resources: []string{helperScope}}
	for _, options := range extra {
		for k, v := range options {
			cfg.Config[k] = v
		}
	}
	data, err := json.Marshal([]providerSpec{cfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "authn.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	account := cfg.account(helperScope)
	prior := selectedLogin.Swap(&loginSelection{scope: helperScope, external: &account})
	t.Cleanup(func() { selectedLogin.Store(prior) })
	req, err := http.NewRequestWithContext(t.Context(), "GET", helperScope, nil)
	if err != nil {
		t.Fatal(err)
	}
	return httpclient.NewBearerProvider(req.URL), dir
}

func helperToken(t *testing.T, p *httpclient.BearerProvider) (string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", helperScope+"/issues", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Authorize(t.Context(), req); err != nil {
		return "", err
	}
	return strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), nil
}

func TestHelperMethodHoldsOnlyItsCachedToken(t *testing.T) {
	p, dir := namedHelper(t, "canary-held-token")
	if len(helperCalls(t, dir)) != 0 || credhelper.Holds("canary-held-token") {
		t.Fatal("activated before authorization")
	}
	tok, err := helperToken(t, p)
	if err != nil || !credhelper.Holds(tok) || credhelper.Holds("") || credhelper.Holds("other") {
		t.Fatal("unexpected cache state")
	}
	cfg, target, err := selectedLogin.Load().external.helper(helperScope)
	if err != nil {
		t.Fatal(err)
	}
	credhelper.InvalidateIf(cfg, target, tok)
	if credhelper.Holds(tok) {
		t.Fatal("still held after invalidation")
	}
}

func helperCalls(t *testing.T, dir string) []map[string]any {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(dir, "call-*.json"))
	var out []map[string]any
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var rec struct {
			Request map[string]any `json:"request"`
		}
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatal(err)
		}
		out = append(out, rec.Request)
	}
	return out
}

// TestHelperMethodRefreshBurstRunsTheHelperTwice: one get, then eight 401s
// on that token through the provider: one refresh, every request retries
// with the new token.
func TestHelperMethodRefreshBurstRunsTheHelperTwice(t *testing.T) {
	p, dir := namedHelper(t, "")
	first, err := helperToken(t, p)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	retries := make([]bool, 8)
	errs := make([]error, 8)
	for i := range retries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			retries[i], errs[i] = p.RefreshChallenge(context.Background(), wire.RefreshInfo{
				Refused:   "Bearer " + first,
				Challenge: &wire.Challenge{Scheme: "Bearer", Realm: "beads", Error: "invalid_token", Scope: "a\x01b"},
			})
		}()
	}
	wg.Wait()
	for i := range retries {
		if errs[i] != nil || !retries[i] {
			t.Fatalf("request %d: retry %v err %v", i, retries[i], errs[i])
		}
	}
	reqs := helperCalls(t, dir)
	if len(reqs) != 2 {
		t.Fatalf("the helper ran %d times, want 2", len(reqs))
	}
	var refresh map[string]any
	for _, r := range reqs {
		if r["refresh"] == true {
			refresh = r
		}
	}
	sum := sha256.Sum256([]byte(first))
	if refresh == nil || refresh["refused_token_sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatal("missing refresh or wrong refused digest")
	}
	ch, _ := refresh["challenge"].(map[string]any)
	if ch["scheme"] != "Bearer" || ch["realm"] != "beads" || ch["error"] != "invalid_token" || ch["scope"] != nil {
		t.Fatalf("challenge %v", ch)
	}
	if tok, _ := helperToken(t, p); tok == first {
		t.Fatal("the provider kept the refused token")
	}
}

// TestHelperMethodPlainRefreshSendsNoRefresh: Refresh without the refused
// value is not a helper refresh.
func TestHelperMethodPlainRefreshSendsNoRefresh(t *testing.T) {
	p, dir := namedHelper(t, "")
	if _, err := helperToken(t, p); err != nil {
		t.Fatal(err)
	}
	if retry, err := p.Refresh(context.Background()); err != nil || retry {
		t.Fatalf("retry %v err %v", retry, err)
	}
	if n := len(helperCalls(t, dir)); n != 1 {
		t.Fatalf("ran %d times", n)
	}
}

func TestHelperMethodHandedBackBurstThroughProvider(t *testing.T) {
	p, dir := namedHelper(t, "canary-handed-back")
	first, err := helperToken(t, p)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			retry, err := p.RefreshChallenge(context.Background(), wire.RefreshInfo{Refused: "Bearer " + first})
			if err != nil || retry {
				t.Errorf("retry %v err %v (the same token is not worth a retry)", retry, err)
			}
		}()
	}
	wg.Wait()
	for range 3 {
		if _, err := p.RefreshChallenge(context.Background(), wire.RefreshInfo{Refused: "Bearer " + first}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(helperCalls(t, dir)); n != 2 {
		t.Fatalf("the helper ran %d times, want 2 (one get, one refresh)", n)
	}
}

// The named CLI lists installed methods offline. Only the selected helper
// may acquire a token, even with a legacy token on the same origin.
func TestHelperMethodStatusAndLadderAgree(t *testing.T) {
	t.Setenv("BEADS_HTTP_TOKEN", "api.example.com:443=canary-legacy")
	p, dir := namedHelper(t, "canary-selected")
	spec, err := installedProvider("work", helperScope, "")
	if err != nil || spec.ID != "work" || len(helperCalls(t, dir)) != 0 {
		t.Fatal("offline selection failed")
	}
	tok, err := helperToken(t, p)
	if err != nil || tok != "canary-selected" || len(helperCalls(t, dir)) != 1 {
		t.Fatal("selected login was not used")
	}
}

func TestHelperMethodConfigErrorsAgree(t *testing.T) {
	p, dir := namedHelper(t, "canary-secret")
	for _, raw := range []string{
		`[{"id":"work","helper":"./relative","resources":["https://api.example.com/team"],"config":{"account":"one"}}]`,
		`[{"id":"work","helper":"/absolute","resources":["https://api.example.com/team"],"password":"canary-secret"}]`,
		`[{"id":"work","helper":"/absolute","resources":["https://api.example.com/team"],"config":{}}]`,
	} {
		if err := os.WriteFile(filepath.Join(dir, "authn.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		_, listErr := providerCatalog()
		tok, err := helperToken(t, p)
		if listErr == nil || err == nil || tok != "" || strings.Contains(err.Error(), "canary-") || strings.Contains(listErr.Error(), "canary-") {
			t.Fatal("invalid configuration accepted or exposed")
		}
	}
	if len(helperCalls(t, dir)) != 0 {
		t.Fatal("invalid configuration activated helper")
	}
}

func TestHelperLoginLogoutAPI(t *testing.T) {
	_, dir := namedHelper(t, "", map[string]string{"mode": "session"})
	account := selectedLogin.Load().external
	for _, login := range []bool{true, false} {
		supported, err := account.session(t.Context(), helperScope, login, nil)
		if err != nil || !supported {
			t.Fatalf("optional action: %v", err)
		}
	}
	reqs := helperCalls(t, dir)
	if len(reqs) != 2 || reqs[0]["action"] != "login" || reqs[0]["interactive"] != true || reqs[1]["action"] != "logout" || reqs[1]["interactive"] != false {
		t.Fatal("login/logout interaction flags")
	}
}

func TestHelperMethodErrorsCarryNoToken(t *testing.T) {
	p, _ := namedHelper(t, "canary-secret", map[string]string{"exit": "1", "stderr": "canary-stderr"})
	tok, err := helperToken(t, p)
	if err == nil || tok != "" || strings.Contains(err.Error(), "canary-") {
		t.Fatal("failed get returned or disclosed credential")
	}
}

func TestHelperMethodCanonicalResource(t *testing.T) {
	p, dir := namedHelper(t, "canary-held-token")
	if _, err := helperToken(t, p); err != nil {
		t.Fatal(err)
	}
	calls := helperCalls(t, dir)
	if len(calls) != 1 || calls[0]["resource"] != "https://api.example.com/team" || calls[0]["origin"] != "https://api.example.com:443" {
		t.Fatal("wrong helper target")
	}
}

func TestHelperMethodMalformedOptionalActions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reply")
	if err := os.WriteFile(path, []byte(`{"apiVersion":"beads.credential/v1","kind":"CredentialError","error":"unsupported_action","error_description":null}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, dir := namedHelper(t, "", map[string]string{"fixture": path, "exit": "1"})
	a := selectedLogin.Load().external
	for _, login := range []bool{true, false} {
		if supported, err := a.session(t.Context(), helperScope, login, nil); err == nil || supported {
			t.Fatalf("login=%t allowed fallback", login)
		}
	}
	if len(helperCalls(t, dir)) != 2 {
		t.Fatal("unexpected fallback")
	}
}

func TestHelperMethodIDNAReuse(t *testing.T) {
	_, dir := namedHelper(t, "canary-held-token", map[string]string{"mode": "session"})
	entries, err := providerCatalog()
	if err != nil || len(entries) != 1 {
		t.Fatal("catalog setup")
	}
	entries[0].Resources = []string{"https://café.example/M/"}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "authn.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	book := loginBook{Scopes: map[string]*remoteLogins{}}
	for i, resource := range []string{"https://café.example/M/", "https://xn--caf-dma.example:443/M/"} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", resource, nil)
		if err != nil {
			t.Fatal(err)
		}
		scope, err := httpclient.LoginScope(req.URL)
		if err != nil {
			t.Fatal(err)
		}
		p, err := installedProvider("work", scope, "")
		if err != nil {
			t.Fatal(err)
		}
		row := book.row(scope)
		candidate := stagedLogin{account: "new"}
		reuse, err := row.prepareHelper(t.Context(), scope, resource, &candidate, &bearerReport{provider: &p})
		if err != nil || reuse != (i == 1) {
			t.Fatalf("reuse %v: %v", reuse, err)
		}
		row.Accounts[candidate.account] = candidate.source
		if _, err := candidate.source.get(t.Context(), scope, wire.RefreshInfo{}); err != nil {
			t.Fatal(err)
		}
	}
	calls := helperCalls(t, dir)
	if len(calls) != 2 || calls[0]["action"] != "login" || calls[1]["action"] != "get" || calls[1]["resource"] != "https://xn--caf-dma.example/M/" {
		t.Fatal("expected one session for equivalent IDNA spellings")
	}
}

func (a remoteAccount) helper(scope string) (credhelper.Config, credhelper.Target, error) {
	p, err := a.installed(scope)
	if err != nil {
		return credhelper.Config{}, credhelper.Target{}, err
	}
	return p.helper(scope)
}
