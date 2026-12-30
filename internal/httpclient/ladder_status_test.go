package httpclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/creds"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

const statusCanary = "canary-7f3e-never-print-me"

// statusText is everything a status could put in front of a user: its JSON
// and its error text.
func statusText(t *testing.T, st LadderStatus) string {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func assertNoCanary(t *testing.T, st LadderStatus) {
	t.Helper()
	if s := statusText(t, st); strings.Contains(s, statusCanary) {
		t.Fatalf("a credential value reached the status: %s", s)
	}
}

func rungOf(t *testing.T, st LadderStatus, rung string) RungStatus {
	t.Helper()
	for _, r := range st.Rungs {
		if r.Rung == rung {
			return r
		}
	}
	t.Fatalf("no %s rung in %+v", rung, st.Rungs)
	return RungStatus{}
}

func TestLadderStatusNamesEveryRungInLadderOrder(t *testing.T) {
	clearCredentialEnvironment(t)
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com/"))
	var got []string
	for _, r := range st.Rungs {
		got = append(got, r.Rung)
	}
	if want := []string{RungEnvToken, RungEnvCommand, RungCredentialsFile}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("rungs = %v, want %v", got, want)
	}
	if st.Active != RungNone || st.Err != nil {
		t.Errorf("an empty ladder: active %q err %v, want none and no error", st.Active, st.Err)
	}
	if st.Origin != "https://api.example.com:443" {
		t.Errorf("origin = %q", st.Origin)
	}
	if r := rungOf(t, st, RungCredentialsFile); r.State != StateNotFound {
		t.Errorf("file rung state = %q, want %q", r.State, StateNotFound)
	}
}

func TestLadderStatusEnvTokenRung(t *testing.T) {
	clearCredentialEnvironment(t)
	t.Setenv(TokenEnv, "api.example.com="+statusCanary)
	t.Setenv(TokenCommandEnv, "api.example.com=echo "+statusCanary)
	writeSection(t, "[api.example.com:443]\npassword="+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	if st.Active != RungEnvToken {
		t.Fatalf("active = %q, want %q", st.Active, RungEnvToken)
	}
	r := rungOf(t, st, RungEnvToken)
	if r.State != StateConfigured || r.Variable != TokenEnv || r.HostPattern != "api.example.com" {
		t.Errorf("env rung = %+v", r)
	}
	// The rungs below are reported, but as shadowed: the ladder never
	// reaches them.
	for _, name := range []string{RungEnvCommand, RungCredentialsFile} {
		if r := rungOf(t, st, name); !r.Shadowed || r.State != StateConfigured {
			t.Errorf("%s = %+v, want configured and shadowed", name, r)
		}
	}
}

func TestLadderStatusEnvTokenForAnotherServerFallsThrough(t *testing.T) {
	clearCredentialEnvironment(t)
	t.Setenv(TokenEnv, "other.example.com="+statusCanary)
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	r := rungOf(t, st, RungEnvToken)
	if r.State != StateOtherServer || r.HostPattern != "" || len(r.Warnings) != 0 {
		t.Errorf("env rung = %+v, want other_server, no pattern shown, no warning", r)
	}
	if st.Active != RungNone {
		t.Errorf("active = %q, want none", st.Active)
	}
}

func TestLadderStatusMalformedEnvFailsClosedWithoutEcho(t *testing.T) {
	clearCredentialEnvironment(t)
	t.Setenv(TokenEnv, statusCanary) // bare: refused
	writeSection(t, "[api.example.com:443]\npassword=fine\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	if st.Active != RungEnvToken || st.Err == nil {
		t.Fatalf("active %q err %v, want the env rung to fail the ladder", st.Active, st.Err)
	}
	if r := rungOf(t, st, RungEnvToken); r.State != StateError || r.Error == "" {
		t.Errorf("env rung = %+v", r)
	}
}

func TestLadderStatusEnvCommandRungDoesNotRunTheCommand(t *testing.T) {
	clearCredentialEnvironment(t)
	marker := filepath.Join(t.TempDir(), "ran")
	t.Setenv(TokenCommandEnv, "api.example.com:443=touch "+marker+" && echo "+statusCanary)
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("status ran the token command")
	}
	if st.Active != RungEnvCommand {
		t.Fatalf("active = %q", st.Active)
	}
	r := rungOf(t, st, RungEnvCommand)
	if r.State != StateConfigured || r.HostPattern != "api.example.com:443" || r.Cache == nil || r.Cache.Mode != CacheProcess {
		t.Errorf("command rung = %+v (cache %+v)", r, r.Cache)
	}
}

func TestLadderStatusStaticPasswordSection(t *testing.T) {
	clearCredentialEnvironment(t)
	path := writeSection(t, "[api.example.com:443]\npassword = "+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	if st.Active != RungCredentialsFile {
		t.Fatalf("active = %q", st.Active)
	}
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateConfigured || r.File == nil {
		t.Fatalf("file rung = %+v", r)
	}
	f := r.File
	if f.Path != path || f.Section != "api.example.com:443" || f.Method != "" || f.Mechanism != MechanismPassword || !f.PasswordPresent {
		t.Errorf("file = %+v", f)
	}
}

func TestLadderStatusIPv6SectionNamesTheSpellingThatMatched(t *testing.T) {
	clearCredentialEnvironment(t)
	writeSection(t, "[::1:8443]\npassword="+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://[::1]:8443"))
	assertNoCanary(t, st)
	f := rungOf(t, st, RungCredentialsFile).File
	if f == nil || f.Section != "::1:8443" || strings.Join(f.Spellings, ",") != "[::1]:8443,::1:8443" {
		t.Errorf("file = %+v", f)
	}
}

func TestLadderStatusSectionWithoutPasswordIsNoCredential(t *testing.T) {
	clearCredentialEnvironment(t)
	writeSection(t, "[api.example.com:443]\nuser=bob\npassword =\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	if st.Active != RungNone {
		t.Errorf("active = %q, want none", st.Active)
	}
	if r := rungOf(t, st, RungCredentialsFile); r.State != StateNoCredential {
		t.Errorf("file rung = %+v", r)
	}
}

func TestLadderStatusUnknownMethodIsAnErrorNamingTheMethod(t *testing.T) {
	clearCredentialEnvironment(t)
	writeSection(t, "[api.example.com:443]\nmethod = x-no-such-method\nclient_id = "+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	if st.Active != RungCredentialsFile || st.Err == nil {
		t.Fatalf("active %q err %v", st.Active, st.Err)
	}
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateError || r.File == nil || r.File.Method != "x-no-such-method" || r.File.MethodSupported {
		t.Errorf("file rung = %+v file %+v", r, r.File)
	}
	if !strings.Contains(r.Error, `method "x-no-such-method" is not supported by this bd`) {
		t.Errorf("error = %q", r.Error)
	}
}

func TestLadderStatusUnknownMethodWithPasswordUsesThePasswordAndWarns(t *testing.T) {
	clearCredentialEnvironment(t)
	writeSection(t, "[api.example.com:443]\nmethod = x-no-such-method\npassword = "+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	if st.Active != RungCredentialsFile || st.Err != nil {
		t.Fatalf("active %q err %v", st.Active, st.Err)
	}
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateConfigured || r.File.Mechanism != MechanismPassword || r.File.MethodSupported {
		t.Errorf("file = %+v", r.File)
	}
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], `method "x-no-such-method" is not supported by this bd`) || !strings.Contains(r.Warnings[0], "password") {
		t.Errorf("warnings = %q", r.Warnings)
	}
}

func TestLadderStatusSplitMethodSectionIsAnError(t *testing.T) {
	clearCredentialEnvironment(t)
	writeSection(t, "[[::1]:8443]\nmethod=helper\n[::1:8443]\npassword="+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://[::1]:8443"))
	assertNoCanary(t, st)
	if st.Err == nil || rungOf(t, st, RungCredentialsFile).State != StateError {
		t.Fatalf("a split method section must be an error: %+v", st)
	}
}

// fakeMethod stands in for a built-in method (helper, client_credentials)
// to pin the seam bd auth status reads per-method detail through.
type fakeMethod struct{}

func (fakeMethod) Resolve(context.Context, SectionRequest) (creds.Credential, bool, error) {
	return creds.Credential{Value: "minted-" + statusCanary, Kind: creds.KindIdentity}, true, nil
}

func (fakeMethod) Describe(req SectionRequest) MethodStatus {
	return MethodStatus{
		Details: []MethodDetail{{Name: "client_id", Value: req.Section.Keys["client_id"]}},
		Cache:   &CacheStatus{Mode: CacheDisk, State: "miss"},
	}
}

func withSectionMethod(t *testing.T, name string, m SectionMethod) {
	t.Helper()
	prev, had := sectionMethods[name]
	sectionMethods[name] = m
	t.Cleanup(func() {
		if had {
			sectionMethods[name] = prev
		} else {
			delete(sectionMethods, name)
		}
	})
}

func TestLadderStatusKnownMethodReportsItsDetailAndIgnoresPassword(t *testing.T) {
	clearCredentialEnvironment(t)
	captureSectionWarnings(t)
	withSectionMethod(t, "fake", fakeMethod{})
	writeSection(t, "[api.example.com:443]\nmethod = fake\nclient_id = svc-7\npassword = "+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateConfigured || r.File.Mechanism != "fake" || !r.File.MethodSupported || !r.File.PasswordIgnored {
		t.Fatalf("file = %+v", r.File)
	}
	if len(r.File.Details) != 1 || r.File.Details[0] != (MethodDetail{Name: "client_id", Value: "svc-7"}) {
		t.Errorf("details = %+v", r.File.Details)
	}
	if r.Cache == nil || r.Cache.Mode != CacheDisk || r.Cache.State != "miss" {
		t.Errorf("cache = %+v", r.Cache)
	}
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "password") || !strings.Contains(r.Warnings[0], "ignored") {
		t.Errorf("warnings = %q", r.Warnings)
	}

	// And the ladder itself dispatches to the method, not the password.
	var tok string
	var err error
	p := NewBearerProvider(mustParseURL(t, "https://api.example.com"))
	tok, err = p.Token(context.Background())
	if err != nil || tok != "minted-"+statusCanary {
		t.Errorf("Token = %q, %v; want the method's credential", redact(tok), err)
	}
	// A method that leaves Source empty is named as the file's section.
	if src := p.Source(); !strings.Contains(src, "credentials file") {
		t.Errorf("Source = %q, want the credentials file's section", src)
	}
}

func TestBearerProviderTokenWalksTheLadder(t *testing.T) {
	clearCredentialEnvironment(t)
	t.Setenv(TokenEnv, "api.example.com="+statusCanary)
	p := NewBearerProvider(mustParseURL(t, "https://api.example.com"))
	tok, err := p.Token(context.Background())
	if err != nil || tok != statusCanary {
		t.Fatalf("Token = %q, %v", redact(tok), err)
	}
	if p.Source() != TokenEnv {
		t.Errorf("Source = %q", p.Source())
	}

	clearCredentialEnvironment(t)
	t.Setenv(TokenEnv, statusCanary)
	_, err = NewBearerProvider(mustParseURL(t, "https://api.example.com")).Token(context.Background())
	if err == nil || strings.Contains(err.Error(), statusCanary) {
		t.Errorf("a malformed rung: err %v", err)
	}
}

// recordingMethod records what it is handed and can fail or yield nothing.
type recordingMethod struct {
	mu          sync.Mutex
	reqs        []SectionRequest
	invalidated []string
	describeErr error
	none        bool
}

func (m *recordingMethod) Resolve(_ context.Context, req SectionRequest) (creds.Credential, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reqs = append(m.reqs, req)
	if m.none {
		return creds.Credential{}, false, nil
	}
	return creds.Credential{Value: fmt.Sprintf("tok-%d", len(m.reqs)), Kind: creds.KindIdentity}, true, nil
}

func (m *recordingMethod) Describe(SectionRequest) MethodStatus {
	return MethodStatus{Err: m.describeErr}
}

func (m *recordingMethod) InvalidateIf(_ context.Context, _ SectionRequest, refused string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.invalidated = append(m.invalidated, refused)
}

func TestLadderStatusMethodDescribeErrIsABrokenRung(t *testing.T) {
	clearCredentialEnvironment(t)
	withSectionMethod(t, "rec", &recordingMethod{describeErr: errors.New("client_secret_file is not absolute")})
	writeSection(t, "[api.example.com:443]\nmethod = rec\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateError || r.Error != "client_secret_file is not absolute" || st.Err == nil || st.Active != RungCredentialsFile {
		t.Errorf("rung = %+v, err %v", r, st.Err)
	}
}

func TestASelectedMethodThatYieldsNothingFailsClosed(t *testing.T) {
	clearCredentialEnvironment(t)
	withSectionMethod(t, "rec", &recordingMethod{none: true})
	writeSection(t, "[api.example.com:443]\nmethod = rec\n")
	_, err := NewBearerProvider(mustParseURL(t, "https://api.example.com")).Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), `method "rec" supplied no credential`) {
		t.Errorf("err = %v", err)
	}
}

func TestTheMethodIsHandedTheServerAndAfterA401ItsChallenge(t *testing.T) {
	clearCredentialEnvironment(t)
	m := &recordingMethod{}
	withSectionMethod(t, "rec", m)
	writeSection(t, "[api.example.com:443]\nmethod = rec\n")
	p := NewBearerProvider(mustParseURL(t, "https://user:pw@api.example.com/beads?x=1#frag"))
	if _, err := p.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	ch := &wire.Challenge{Scheme: "Bearer", Error: "insufficient_scope", Scope: "beads:write"}
	retry, err := p.RefreshChallenge(context.Background(), wire.RefreshInfo{Challenge: ch, Refused: "Bearer tok-1"})
	if err != nil || !retry {
		t.Fatalf("RefreshChallenge = %v, %v", retry, err)
	}
	// A 401 that carried no challenge: still a refresh, with the refused
	// token's hash.
	if _, err := p.RefreshChallenge(context.Background(), wire.RefreshInfo{Refused: "Bearer tok-2"}); err != nil {
		t.Fatal(err)
	}
	// A refresh told nothing (Refresh): a refresh, no hash.
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.reqs) != 4 {
		t.Fatalf("resolved %d times", len(m.reqs))
	}
	first, second, third, fourth := m.reqs[0], m.reqs[1], m.reqs[2], m.reqs[3]
	if first.Origin != "https://api.example.com:443" || first.Resource == nil || first.Resource.User != nil || first.Resource.Path != "/beads" || first.Challenge != nil {
		t.Errorf("first request = %+v", first)
	}
	if first.Resource.RawQuery != "" || first.Resource.Fragment != "" || first.Refresh || first.RefusedSHA256 != "" {
		t.Errorf("first request = %+v (resource %s)", first, first.Resource)
	}
	sha := func(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
	if !second.Refresh || second.RefusedSHA256 != sha("tok-1") {
		t.Errorf("second request = %+v", second)
	}
	if !third.Refresh || third.Challenge != nil || third.RefusedSHA256 != sha("tok-2") {
		t.Errorf("third request (no challenge) = %+v", third)
	}
	if !fourth.Refresh || fourth.Challenge != nil || fourth.RefusedSHA256 != "" {
		t.Errorf("fourth request (Refresh) = %+v", fourth)
	}
	for _, r := range m.reqs {
		if strings.Contains(fmt.Sprintf("%+v", r), "tok-1") || strings.Contains(fmt.Sprintf("%+v", r), "tok-2") {
			t.Errorf("a request carries a raw refused token: %+v", r)
		}
	}
	if !strings.Contains(first.Where, "[api.example.com:443]") || first.Section == nil {
		t.Errorf("first request = %+v", first)
	}
	if second.Challenge != ch {
		t.Errorf("the challenge did not reach the method: %+v", second.Challenge)
	}
	if strings.Join(m.invalidated, ",") != "tok-1,tok-2" {
		t.Errorf("InvalidateIf saw %v, want [tok-1 tok-2]", m.invalidated)
	}
}

func TestLadderStatusSectionWithKeysButNoPasswordIsThere(t *testing.T) {
	clearCredentialEnvironment(t)
	writeSection(t, "[api.example.com:443]\nuser = bob\n")
	r := rungOf(t, LadderStatusFor(mustParseURL(t, "https://api.example.com")), RungCredentialsFile)
	if r.State != StateNoCredential || r.File.Section != "api.example.com:443" {
		t.Errorf("rung = %+v file %+v", r, r.File)
	}
}

func TestLadderStatusReportsAnOpenCredentialsFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no mode bits")
	}
	clearCredentialEnvironment(t)
	path := writeSection(t, "[api.example.com:443]\npassword = x\n")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	r := rungOf(t, LadderStatusFor(mustParseURL(t, "https://api.example.com")), RungCredentialsFile)
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "permissive") {
		t.Errorf("warnings = %q", r.Warnings)
	}
}

func TestLadderStatusWarnsWhenAPatternIsNotAHost(t *testing.T) {
	clearCredentialEnvironment(t)
	t.Setenv(TokenCommandEnv, "AbCdef9=echo x")
	r := rungOf(t, LadderStatusFor(mustParseURL(t, "https://api.example.com")), RungEnvCommand)
	if r.State != StateOtherServer || len(r.Warnings) != 1 || strings.Contains(r.Warnings[0], "AbC") {
		t.Errorf("rung = %+v", r)
	}
	for _, host := range []string{"localhost", "intranet-1", "10.0.0.1", "[::1]:8443", "bd.example.com:443"} {
		if !hostnameLike(host) {
			t.Errorf("hostnameLike(%q) = false", host)
		}
	}
	for _, tok := range []string{"Zm9vYmFy", "abc_def", "x+y"} {
		if hostnameLike(tok) {
			t.Errorf("hostnameLike(%q) = true", tok)
		}
	}
}

func TestPlaintextRefused(t *testing.T) {
	t.Setenv(AllowInsecureCredentialEnv, "")
	for _, tc := range []struct {
		url   string
		allow bool
		want  bool
	}{
		{"http://bd.example.com", false, true},
		{"http://bd.example.com", true, false},
		{"https://bd.example.com", false, false},
		{"http://127.0.0.1:8080", false, false},
	} {
		if got := PlaintextRefused(Target{BaseURL: mustParseURL(t, tc.url), AllowInsecureCredential: tc.allow}); got != tc.want {
			t.Errorf("%s allow=%v: %v", tc.url, tc.allow, got)
		}
	}
	t.Setenv(AllowInsecureCredentialEnv, "1")
	if PlaintextRefused(Target{BaseURL: mustParseURL(t, "http://bd.example.com")}) {
		t.Error("BEADS_HTTP_ALLOW_INSECURE=1 still refused")
	}
}

func TestOriginIsNormalised(t *testing.T) {
	for raw, want := range map[string]string{
		"HTTPS://API.Example.COM/x?y#z": "https://api.example.com:443",
		"http://Bücher.example:8080":    "http://xn--bcher-kva.example:8080",
		"http://[::1]:9":                "http://[::1]:9",
	} {
		if got := Origin(mustParseURL(t, raw)); got != want {
			t.Errorf("Origin(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestLadderStatusWarnsAboutASectionBehindAByteOrderMark(t *testing.T) {
	clearCredentialEnvironment(t)
	writeSection(t, "\ufeff[api.example.com:443]\npassword = "+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateNoCredential || r.File == nil || !r.File.AfterBOM || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "byte-order mark") {
		t.Errorf("rung = %+v file %+v", r, r.File)
	}
}
