package httpclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

var (
	helperBinOnce sync.Once
	helperBin     string
	helperBinErr  error
)

// fakeHelperBin is the bd-credential-fake test double
// (internal/httpclient/credhelper/testdata/fakehelper).
func fakeHelperBin(t *testing.T) string {
	t.Helper()
	helperBinOnce.Do(func() {
		if bazeltest.IsBazel() {
			helperBin, helperBinErr = bazeltest.RunfileEnv("CREDHELPER_FAKE_BIN")
			return
		}
		dir, err := os.MkdirTemp("", "httpclient-fake-helper")
		if err != nil {
			helperBinErr = err
			return
		}
		helperBin = filepath.Join(dir, "bd-credential-fake")
		if runtime.GOOS == "windows" {
			helperBin += ".exe"
		}
		out, err := exec.Command("go", "build", "-o", helperBin, "./credhelper/testdata/fakehelper").CombinedOutput()
		if err != nil {
			helperBinErr = fmt.Errorf("build fake helper: %v\n%s", err, out)
		}
	})
	if helperBinErr != nil {
		t.Fatal(helperBinErr)
	}
	return helperBin
}

// helperSection writes a method = helper section for api.example.com:443
// running the fake helper, recording its calls into the returned directory.
func helperSection(t *testing.T, extra string) string {
	t.Helper()
	clearCredentialEnvironment(t)
	captureSectionWarnings(t)
	dir := t.TempDir()
	writeSection(t, "[api.example.com:443]\nmethod = helper\nhelper = "+fakeHelperBin(t)+"\nhelper.dir = "+dir+"\n"+extra)
	return dir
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

// TestHelperMethodStatusAndLadderAgree: bd auth status reports the helper
// without running it, the ladder then runs it, and the status shows the
// cache without ever showing the token.
func TestHelperMethodStatusAndLadderAgree(t *testing.T) {
	dir := helperSection(t, "helper.token = "+statusCanary+"\nhelper.account = ci\n")
	base := mustParseURL(t, "https://api.example.com/beads")

	st := LadderStatusFor(base)
	assertNoCanary(t, st)
	if st.Active != RungCredentialsFile || st.Err != nil {
		t.Fatalf("active %q err %v", st.Active, st.Err)
	}
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateConfigured || !r.File.MethodSupported || r.File.Mechanism != MethodHelper {
		t.Fatalf("file %+v state %s", r.File, r.State)
	}
	details := map[string][]string{}
	for _, d := range r.File.Details {
		details[d.Name] = append(details[d.Name], d.Value)
	}
	if details["path"][0] != fakeHelperBin(t) || strings.Join(details["config"], ",") != "helper.account,helper.dir,helper.token" {
		t.Fatalf("details %+v", r.File.Details)
	}
	if r.Cache == nil || r.Cache.Mode != CacheProcess || r.Cache.State != "miss" {
		t.Fatalf("cache %+v", r.Cache)
	}
	if n := len(helperCalls(t, dir)); n != 0 {
		t.Fatalf("bd auth status ran the helper %d times", n)
	}

	p := NewBearerProvider(base)
	tok, err := p.Token(context.Background())
	if err != nil || tok != statusCanary {
		t.Fatalf("token %v", err)
	}
	if src := p.Source(); !strings.Contains(src, "credentials file") {
		t.Fatalf("source %q", src)
	}
	reqs := helperCalls(t, dir)
	if len(reqs) != 1 || reqs[0]["resource"] != "https://api.example.com/beads" || reqs[0]["origin"] != "https://api.example.com:443" {
		t.Fatalf("requests %v", reqs)
	}
	st = LadderStatusFor(base)
	assertNoCanary(t, st)
	if c := rungOf(t, st, RungCredentialsFile).Cache; c == nil || c.State != "hit" || c.Expires == nil {
		t.Fatalf("cache after a get %+v", c)
	}
}

// TestHelperMethodConfigErrorsAgree: a broken section is the same error in
// bd auth status and on the ladder, and neither shows a value.
func TestHelperMethodConfigErrorsAgree(t *testing.T) {
	for name, section := range map[string]string{
		"unknown key":   "[api.example.com:443]\nmethod = helper\nhelper = x\nclient_id = " + statusCanary + "\n",
		"duplicate":     "[api.example.com:443]\nmethod = helper\nhelper = x\nhelper = y\n",
		"case variant":  "[api.example.com:443]\nmethod = helper\nhelper = x\nHelper.Account = " + statusCanary + "\n",
		"relative path": "[api.example.com:443]\nmethod = helper\nhelper = ./bin/x\n",
		"not on PATH":   "[api.example.com:443]\nmethod = helper\nhelper = nosuch-helper\n",
	} {
		t.Run(name, func(t *testing.T) {
			clearCredentialEnvironment(t)
			captureSectionWarnings(t)
			t.Setenv("PATH", t.TempDir())
			writeSection(t, section)
			base := mustParseURL(t, "https://api.example.com")
			st := LadderStatusFor(base)
			assertNoCanary(t, st)
			r := rungOf(t, st, RungCredentialsFile)
			if r.State != StateError || st.Err == nil {
				t.Fatalf("status %+v", r)
			}
			_, err := NewBearerProvider(base).Token(context.Background())
			if err == nil || !strings.HasSuffix(err.Error(), ": "+r.Error) {
				t.Fatalf("ladder %v, status %q", err, r.Error)
			}
			if strings.Contains(err.Error(), statusCanary) {
				t.Fatalf("value in error: %v", err)
			}
		})
	}
}

// TestHelperMethodToleratesPassword: a password beside method = helper is
// ignored with a warning (older bd reads it).
func TestHelperMethodToleratesPassword(t *testing.T) {
	helperSection(t, "helper.token = minted\npassword = "+statusCanary+"\n")
	base := mustParseURL(t, "https://api.example.com")
	st := LadderStatusFor(base)
	assertNoCanary(t, st)
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateConfigured || !r.File.PasswordIgnored || len(r.Warnings) != 1 {
		t.Fatalf("%+v", r)
	}
	if tok, err := NewBearerProvider(base).Token(context.Background()); err != nil || tok != "minted" {
		t.Fatalf("%q %v", tok, err)
	}
}

// TestHelperMethodRefreshBurstRunsTheHelperTwice: one get, then eight 401s
// on that token through the provider: one refresh, every request retries
// with the new token.
func TestHelperMethodRefreshBurstRunsTheHelperTwice(t *testing.T) {
	dir := helperSection(t, "helper.mode = counter\nhelper.sleep_ms = 50\n")
	base := mustParseURL(t, "https://api.example.com")
	p := NewBearerProvider(base)
	first, err := p.Token(context.Background())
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
		t.Fatalf("requests %v", reqs)
	}
	ch, _ := refresh["challenge"].(map[string]any)
	if ch["scheme"] != "Bearer" || ch["realm"] != "beads" || ch["error"] != "invalid_token" || ch["scope"] != nil {
		t.Fatalf("challenge %v", ch)
	}
	if tok, _ := p.Token(context.Background()); tok == first {
		t.Fatal("the provider kept the refused token")
	}
}

// TestHelperMethodPlainRefreshSendsNoRefresh: Refresh without the refused
// value is not a helper refresh.
func TestHelperMethodPlainRefreshSendsNoRefresh(t *testing.T) {
	dir := helperSection(t, "helper.mode = counter\n")
	p := NewBearerProvider(mustParseURL(t, "https://api.example.com"))
	if _, err := p.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if retry, err := p.Refresh(context.Background()); err != nil || retry {
		t.Fatalf("retry %v err %v", retry, err)
	}
	if n := len(helperCalls(t, dir)); n != 1 {
		t.Fatalf("ran %d times", n)
	}
}

// TestHelperLoginLogoutAPI: the internal API bd auth login/logout call.
func TestHelperLoginLogoutAPI(t *testing.T) {
	dir := helperSection(t, "helper.mode = login\n")
	base := mustParseURL(t, "https://api.example.com")
	s, err := RunHelperLogout(context.Background(), base)
	if err != nil || s.Subject != "user@example.com" || s.Helper != "bd-credential-fake" && !strings.HasPrefix(s.Helper, "bd-credential-fake") {
		t.Fatalf("%+v %v", s, err)
	}
	reqs := helperCalls(t, dir)
	if len(reqs) != 1 || reqs[0]["action"] != "logout" || reqs[0]["interactive"] != false {
		t.Fatalf("%v", reqs)
	}
	clearCredentialEnvironment(t)
	if _, err := RunHelperLogin(context.Background(), base); !errors.Is(err, ErrNoHelperSection) {
		t.Fatalf("no section: %v", err)
	}
}

// TestHelperMethodErrorsCarryNoToken: a helper failure names the helper and
// the origin, never stdout.
func TestHelperMethodErrorsCarryNoToken(t *testing.T) {
	helperSection(t, "helper.token = "+statusCanary+"\nhelper.exit = 1\n")
	_, err := NewBearerProvider(mustParseURL(t, "https://api.example.com")).Token(context.Background())
	if err == nil || strings.Contains(err.Error(), statusCanary) || !strings.Contains(err.Error(), "https://api.example.com:443") {
		t.Fatalf("got %v", err)
	}
}

// TestHelperMethodHandedBackBurstThroughProvider: a helper whose refresh
// hands the refused token back runs once for the refresh, however many
// 401s on that token follow through the provider.
func TestHelperMethodHandedBackBurstThroughProvider(t *testing.T) {
	dir := helperSection(t, "helper.token = canary-handed-back\n")
	p := NewBearerProvider(mustParseURL(t, "https://api.example.com"))
	first, err := p.Token(context.Background())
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

// The helper method says whether it holds a token (holds, the
// sectionTokenHolder side #8851's file rung consults), so once both are
// merged a 401 on an env rung's token never reads the credentials file just
// because a helper is registered. A dropped token is not held.
func TestHelperMethodHoldsOnlyItsCachedToken(t *testing.T) {
	helperSection(t, "helper.token = canary-held-token\n")
	if (helperMethod{}).holds("canary-held-token") {
		t.Fatal("holds before any get")
	}
	if _, err := NewBearerProvider(mustParseURL(t, "https://api.example.com")).Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !(helperMethod{}).holds("canary-held-token") {
		t.Error("holds is false for the cached token")
	}
	if (helperMethod{}).holds("canary-other") || (helperMethod{}).holds("") {
		t.Error("holds is true for a value no helper caches")
	}
	src := newCredentialsFileTokenSource(mustParseURL(t, "https://api.example.com"), nil)
	sec, err := configfile.ReadCredentialsSection(src.Host, src.Port)
	if err != nil || sec == nil {
		t.Fatalf("section: %v", err)
	}
	helperMethod{}.InvalidateIf(context.Background(), src.request(sec), "canary-held-token")
	if (helperMethod{}).holds("canary-held-token") {
		t.Error("holds is true for a token the 401 dropped")
	}
}

// TestHelperMethodTokenIsResolvedAgainAfterItsReuseWindow: the helper method
// hands BearerProvider the end of the token's reuse window as its Expiry, so
// a long-lived provider (an embedder's in-process client) resolves again
// then, and the helper cache runs the helper, instead of holding the token
// until a server refuses it. A window that has already ended when the token
// arrives is held for minReresolveInterval, never re-run per request.
func TestHelperMethodTokenIsResolvedAgainAfterItsReuseWindow(t *testing.T) {
	clock := fakeCCClock(t)
	// expires_in 10 s less the helper cache's 10 s skew: the window has
	// already ended when the answer arrives.
	dir := helperSection(t, "helper.mode = counter\nhelper.expires_in = 10\n")
	p := NewBearerProvider(mustParseURL(t, "https://api.example.com"))
	first, err := p.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		got, err := p.Token(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got != first {
			t.Fatalf("call %d re-ran the helper inside minReresolveInterval", i)
		}
	}
	if n := len(helperCalls(t, dir)); n != 1 {
		t.Fatalf("the helper ran %d times inside minReresolveInterval, want 1", n)
	}
	clock.Add(int64(minReresolveInterval + time.Second))
	second, err := p.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Error("the provider held the helper's token past its reuse window")
	}
	if n := len(helperCalls(t, dir)); n != 2 {
		t.Fatalf("the helper ran %d times, want 2 (once more after the window)", n)
	}

	// A token well inside its window is held: one run serves both.
	dir = helperSection(t, "helper.mode = counter\nhelper.expires_in = 3600\n")
	p = NewBearerProvider(mustParseURL(t, "https://api.example.com"))
	for i := 0; i < 2; i++ {
		if _, err := p.Token(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(helperCalls(t, dir)); n != 1 {
		t.Fatalf("the helper ran %d times for a fresh token, want 1", n)
	}
}
