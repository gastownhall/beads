package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// bd auth login and logout (AuthLogin, AuthLogout): which rung acts, and
// what each method does. Canary values only; none may reach a report or an
// error.

func noSessionCanary(t *testing.T, what string, rep AuthSessionReport, err error) {
	t.Helper()
	text := rep.Reason + rep.Subject + rep.Helper + rep.Section + rep.Variable
	if err != nil {
		text += err.Error()
	}
	for _, c := range []string{statusCanary, ccSecret, ccTokenPre, "canary-tok-"} {
		if strings.Contains(text, c) {
			t.Errorf("%s leaks %q: %+v %v", what, c, rep, err)
		}
	}
}

// client_credentials login mints exactly once, even with a token in the
// cache, keeps the token for the next request, and reports its expiry.
func TestAuthLoginClientCredentialsMintsOnce(t *testing.T) {
	f := newCCFixture(t, nil)
	base := mustParseURL(t, f.data.srv.URL)
	mustAuthorize(t, f)
	if m := f.as.mints.Load(); m != 1 {
		t.Fatalf("mints = %d before login", m)
	}
	before := ccNow()
	rep, err := AuthLogin(context.Background(), base)
	noSessionCanary(t, "login", rep, err)
	if err != nil {
		t.Fatalf("AuthLogin: %v", err)
	}
	if rep.Outcome != OutcomeLoggedIn || rep.Rung != RungCredentialsFile || rep.Method != methodClientCredentials || rep.Section != f.section {
		t.Fatalf("report %+v", rep)
	}
	if m := f.as.mints.Load(); m != 2 {
		t.Fatalf("mints = %d, want login to mint exactly once", m)
	}
	if rep.Expires.Before(before.Add(59*time.Minute)) || rep.Expires.After(ccNow().Add(time.Hour+time.Minute)) {
		t.Errorf("expires %v, want the token's expiry about an hour out", rep.Expires)
	}
	// The next request (another process: disk) reuses login's token.
	newProcess(t)
	if got := mustAuthorize(t, f); got != "Bearer "+ccTokenPre+"2" {
		t.Errorf("after login the request sent %q, want login's token", got)
	}
	if m := f.as.mints.Load(); m != 2 {
		t.Errorf("mints = %d: the request did not reuse login's token", m)
	}
}

// A failed mint is login's error, naming the section, never the secret.
func TestAuthLoginClientCredentialsRefusedMint(t *testing.T) {
	f := newCCFixture(t, nil)
	rewriteSecret(t, f, "canary-cc-secret-wrong\n", 0o600)
	f.as.respond = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		return true
	}
	rep, err := AuthLogin(context.Background(), mustParseURL(t, f.data.srv.URL))
	noSessionCanary(t, "refused login", rep, err)
	if err == nil || !strings.Contains(err.Error(), f.section) || strings.Contains(err.Error(), "canary-cc-secret") {
		t.Fatalf("err %v", err)
	}
}

// client_credentials logout removes this process's token and every disk
// entry for the section, including one a rotated secret left; it mints
// nothing.
func TestAuthLogoutClientCredentialsRemovesRotatedEntries(t *testing.T) {
	f := newCCFixture(t, nil)
	mustAuthorize(t, f)
	rewriteSecret(t, f, "canary-rotated-secret\n", 0o600)
	newProcess(t)
	mustAuthorize(t, f)
	if n := len(ccEntries(t, f)); n != 2 {
		t.Fatalf("entries = %d, want one per secret", n)
	}
	other := writeCCEntryFile(t, ccDiskDir(f), "someone-else", ccNow(), time.Hour)
	rep, err := AuthLogout(context.Background(), mustParseURL(t, f.data.srv.URL))
	noSessionCanary(t, "logout", rep, err)
	if err != nil || rep.Outcome != OutcomeLoggedOut || rep.Removed != 2 || rep.Method != methodClientCredentials {
		t.Fatalf("AuthLogout = %+v, %v", rep, err)
	}
	if names := ccEntries(t, f); len(names) != 1 || filepath.Join(ccDiskDir(f), names[0]) != other {
		t.Fatalf("entries left = %v, want only the other section's", names)
	}
	if m := f.as.mints.Load(); m != 2 {
		t.Fatalf("logout minted: %d", m)
	}
	mustAuthorize(t, f)
	if m := f.as.mints.Load(); m != 3 {
		t.Fatalf("mints = %d: logout kept the in-process token", m)
	}
}

// A helper section: login runs the helper's login, logout its logout.
func TestAuthLoginLogoutHelper(t *testing.T) {
	dir := helperSection(t, "helper.mode = login\n")
	base := mustParseURL(t, "https://api.example.com")
	rep, err := AuthLogin(context.Background(), base)
	noSessionCanary(t, "helper login", rep, err)
	if err != nil || rep.Outcome != OutcomeLoggedIn || rep.Method != MethodHelper || rep.Subject != "user@example.com" || !strings.HasPrefix(rep.Helper, "bd-credential-fake") {
		t.Fatalf("login %+v %v", rep, err)
	}
	rep, err = AuthLogout(context.Background(), base)
	noSessionCanary(t, "helper logout", rep, err)
	if err != nil || rep.Outcome != OutcomeLoggedOut || rep.Method != MethodHelper || rep.Subject != "user@example.com" {
		t.Fatalf("logout %+v %v", rep, err)
	}
	reqs := helperCalls(t, dir)
	if len(reqs) != 2 {
		t.Fatalf("calls %v", reqs)
	}
	var actions []string
	for _, r := range reqs {
		actions = append(actions, r["action"].(string))
		if r["action"] == "login" && r["interactive"] != true || r["action"] == "logout" && r["interactive"] != false {
			t.Errorf("request %v", r)
		}
	}
	if strings.Join(actions, ",") != "login,logout" && strings.Join(actions, ",") != "logout,login" {
		t.Errorf("actions %v", actions)
	}
}

// A helper failure is the verb's error; a canceled context stops a logout.
func TestAuthLogoutHelperFailureAndCancel(t *testing.T) {
	helperSection(t, "helper.mode = login\nhelper.exit = 3\nhelper.stderr = "+statusCanary+"-not-a-token\n")
	base := mustParseURL(t, "https://api.example.com")
	if _, err := AuthLogout(context.Background(), base); err == nil {
		t.Fatal("a failing helper logout succeeded")
	}
	helperSection(t, "helper.mode = login\nhelper.sleep_ms = 60000\n")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := AuthLogout(ctx, base)
	if err == nil || time.Since(start) > 20*time.Second {
		t.Fatalf("canceled logout: %v after %v", err, time.Since(start))
	}
}

// An env rung in use: nothing bd can log in to or out of. The report names
// the variable, never its value, and runs no method.
func TestAuthLoginLogoutEnvRungs(t *testing.T) {
	for _, tc := range []struct{ env, value, rung string }{
		{TokenEnv, "api.example.com=" + statusCanary, RungEnvToken},
		{TokenCommandEnv, "api.example.com=echo " + statusCanary, RungEnvCommand},
	} {
		t.Run(tc.rung, func(t *testing.T) {
			dir := helperSection(t, "helper.mode = login\n")
			t.Setenv(tc.env, tc.value)
			base := mustParseURL(t, "https://api.example.com")
			for name, verb := range map[string]func(context.Context, *url.URL) (AuthSessionReport, error){"login": AuthLogin, "logout": AuthLogout} {
				rep, err := verb(context.Background(), base)
				noSessionCanary(t, name, rep, err)
				if err != nil || rep.Outcome != OutcomeNothingToDo || rep.Rung != tc.rung || rep.Variable != tc.env || !strings.Contains(rep.Reason, tc.env) {
					t.Errorf("%s: %+v %v", name, rep, err)
				}
				if !rep.Shadowed {
					t.Errorf("%s: the shadowed helper section is not reported: %+v", name, rep)
				}
				if name == "logout" && !strings.Contains(rep.Reason, "stay until "+tc.env+" is unset and bd auth logout is run again") {
					t.Errorf("logout does not say the hidden section's tokens stay: %q", rep.Reason)
				}
			}
			if n := len(helperCalls(t, dir)); n != 0 {
				t.Errorf("the helper ran %d times under an env rung", n)
			}
		})
	}
}

// A static password: nothing to log in to.
func TestAuthLoginPasswordSection(t *testing.T) {
	clearCredentialEnvironment(t)
	captureSectionWarnings(t)
	writeSection(t, "[api.example.com:443]\npassword = "+statusCanary+"\n")
	rep, err := AuthLogin(context.Background(), mustParseURL(t, "https://api.example.com"))
	noSessionCanary(t, "password login", rep, err)
	if err != nil || rep.Outcome != OutcomeNothingToDo || rep.Method != MechanismPassword || rep.Rung != RungCredentialsFile {
		t.Fatalf("%+v %v", rep, err)
	}
}

// No section, a section that supplies nothing, and an unknown method are
// errors; the first two are ErrNoCredentialSection.
func TestAuthLoginErrors(t *testing.T) {
	base := mustParseURL(t, "https://api.example.com")
	clearCredentialEnvironment(t)
	captureSectionWarnings(t)
	path := writeSection(t, "[other.example.com:443]\npassword = x\n")
	rep, err := AuthLogin(context.Background(), base)
	if !errors.Is(err, ErrNoCredentialSection) || rep.File != path || rep.Section != "" {
		t.Fatalf("no section: %+v %v", rep, err)
	}
	if _, err := AuthLogout(context.Background(), base); !errors.Is(err, ErrNoCredentialSection) {
		t.Fatalf("logout, no section: %v", err)
	}
	writeSection(t, "[api.example.com:443]\nusername = me\n")
	if _, err := AuthLogin(context.Background(), base); !errors.Is(err, ErrNoCredentialSection) {
		t.Fatalf("empty section: %v", err)
	}
	writeSection(t, "[api.example.com:443]\nmethod = oidc\n")
	_, err = AuthLogin(context.Background(), base)
	if err == nil || errors.Is(err, ErrNoCredentialSection) || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unknown method: %v", err)
	}
	if _, err := AuthLogin(context.Background(), nil); err == nil {
		t.Fatal("nil base")
	}
}

// helperCallRecords is every call record the fake helper wrote in dir.
func helperCallRecords(t *testing.T, dir string) []map[string]any {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(dir, "call-*.json"))
	var out []map[string]any
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var rec map[string]any
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatal(err)
		}
		out = append(out, rec)
	}
	return out
}

// Logout reads no secret, so it works with the secret file gone (the usual
// state after a rotation that removed the old file) or unsafe; login fails
// on it.
func TestAuthLogoutClientCredentialsWithoutTheSecretFile(t *testing.T) {
	f := newCCFixture(t, nil)
	mustAuthorize(t, f)
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "client_secret_file = "); ok {
			if err := os.Remove(v); err != nil {
				t.Fatal(err)
			}
		}
	}
	base := mustParseURL(t, f.data.srv.URL)
	if _, err := AuthLogin(context.Background(), base); err == nil {
		t.Fatal("login without the secret file succeeded")
	}
	rep, err := AuthLogout(context.Background(), base)
	noSessionCanary(t, "logout", rep, err)
	if err != nil || rep.Outcome != OutcomeLoggedOut || rep.Removed != 1 {
		t.Fatalf("AuthLogout = %+v, %v", rep, err)
	}
	if n := len(ccEntries(t, f)); n != 0 {
		t.Fatalf("entries left = %d", n)
	}
}

// Logout on a disk cache it cannot trust is an error that says the entries
// were left, never a "logged out" with nothing removed; a cache that does
// not exist yet is not an error.
func TestAuthLogoutClientCredentialsUntrustedCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no mode bits")
	}
	f := newCCFixture(t, nil)
	base := mustParseURL(t, f.data.srv.URL)
	if rep, err := AuthLogout(context.Background(), base); err != nil || rep.Outcome != OutcomeLoggedOut || rep.Removed != 0 {
		t.Fatalf("no cache yet: %+v %v", rep, err)
	}
	mustAuthorize(t, f)
	if err := os.Chmod(ccDiskDir(f), 0o750); err != nil {
		t.Fatal(err)
	}
	rep, err := AuthLogout(context.Background(), base)
	if err == nil || !strings.Contains(err.Error(), "group or other") || !strings.Contains(err.Error(), "not removed") || rep.Outcome == OutcomeLoggedOut || !strings.Contains(rep.Reason, "this process") {
		t.Fatalf("untrusted dir: %+v %v", rep, err)
	}
	if err := os.Chmod(ccDiskDir(f), 0o700); err != nil {
		t.Fatal(err)
	}
	if n := len(ccEntries(t, f)); n != 1 {
		t.Fatalf("entries = %d, want the untrusted cache left alone", n)
	}
	// An entry bd cannot trust may be this section's: an error too.
	entry := filepath.Join(ccDiskDir(f), ccEntries(t, f)[0])
	if err := os.Chmod(entry, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := AuthLogout(context.Background(), base); err == nil || !strings.Contains(err.Error(), "could not be checked") {
		t.Fatalf("untrusted entry: %v", err)
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("the untrusted entry was removed: %v", err)
	}
}

// The login mint runs under the command's context, so an interrupted bd
// auth login stops a stalled token endpoint at once rather than after the
// mint's own 30s attempt limit.
func TestAuthLoginClientCredentialsMintFollowsTheContext(t *testing.T) {
	f := newCCFixture(t, nil)
	f.as.respond = func(_ int64, w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := AuthLogin(ctx, mustParseURL(t, f.data.srv.URL))
	if err == nil || time.Since(start) > 10*time.Second {
		t.Fatalf("login with a stalled endpoint: %v after %v", err, time.Since(start))
	}
}

// TestAuthLoginLogoutHelperWithoutTheActions: a helper that answers
// unsupported_action has no login or logout step (both actions are optional
// in beads.credential/v1): nothing to do, as for a method without the verb,
// not a failure.
func TestAuthLoginLogoutHelperWithoutTheActions(t *testing.T) {
	helperSection(t, "helper.mode = get-only\n")
	base := mustParseURL(t, "https://api.example.com")
	for name, verb := range map[string]func(context.Context, *url.URL) (AuthSessionReport, error){"login": AuthLogin, "logout": AuthLogout} {
		rep, err := verb(context.Background(), base)
		noSessionCanary(t, name, rep, err)
		if err != nil || rep.Outcome != OutcomeNothingToDo || !strings.Contains(rep.Reason, "does not support "+name) || rep.SessionResult.Helper == "" {
			t.Errorf("%s: %+v %v", name, rep, err)
		}
	}
}

// TestAuthLoginLogoutBrokenEnvRung: an env rung every command fails closed on
// (a bare, unscoped BEADS_HTTP_TOKEN) is reported as the error it is, as bd
// auth status reports it, never as nothing to do.
func TestAuthLoginLogoutBrokenEnvRung(t *testing.T) {
	dir := helperSection(t, "helper.mode = login\n")
	t.Setenv(TokenEnv, statusCanary)
	base := mustParseURL(t, "https://api.example.com")
	for name, verb := range map[string]func(context.Context, *url.URL) (AuthSessionReport, error){"login": AuthLogin, "logout": AuthLogout} {
		rep, err := verb(context.Background(), base)
		noSessionCanary(t, name, rep, err)
		if err == nil || rep.Outcome == OutcomeNothingToDo {
			t.Errorf("%s: a broken env rung reported %+v, %v; want its error", name, rep, err)
		}
	}
	if n := len(helperCalls(t, dir)); n != 0 {
		t.Errorf("the helper ran %d times under a broken env rung", n)
	}
}
