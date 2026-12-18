package httpclient

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/creds"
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
	if r.State != StateOtherServer || r.HostPattern != "other.example.com" {
		t.Errorf("env rung = %+v, want other_server for other.example.com", r)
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
	writeSection(t, "[api.example.com:443]\nmethod = oidc\nclient_id = "+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	if st.Active != RungCredentialsFile || st.Err == nil {
		t.Fatalf("active %q err %v", st.Active, st.Err)
	}
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateError || r.File == nil || r.File.Method != "oidc" || r.File.MethodSupported {
		t.Errorf("file rung = %+v file %+v", r, r.File)
	}
	if !strings.Contains(r.Error, `method "oidc" is not supported by this bd`) {
		t.Errorf("error = %q", r.Error)
	}
}

func TestLadderStatusUnknownMethodWithPasswordUsesThePasswordAndWarns(t *testing.T) {
	clearCredentialEnvironment(t)
	writeSection(t, "[api.example.com:443]\nmethod = helper\npassword = "+statusCanary+"\n")
	st := LadderStatusFor(mustParseURL(t, "https://api.example.com"))
	assertNoCanary(t, st)
	if st.Active != RungCredentialsFile || st.Err != nil {
		t.Fatalf("active %q err %v", st.Active, st.Err)
	}
	r := rungOf(t, st, RungCredentialsFile)
	if r.State != StateConfigured || r.File.Mechanism != MechanismPassword || r.File.MethodSupported {
		t.Errorf("file = %+v", r.File)
	}
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], `method "helper" is not supported by this bd`) || !strings.Contains(r.Warnings[0], "password") {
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

func (fakeMethod) Resolve(context.Context, *configfile.CredentialsSection) (creds.Credential, bool, error) {
	return creds.Credential{Value: "minted-" + statusCanary, Kind: creds.KindIdentity}, true, nil
}

func (fakeMethod) Describe(sec *configfile.CredentialsSection) MethodStatus {
	return MethodStatus{
		Details: []MethodDetail{{Name: "client_id", Value: sec.Keys["client_id"]}},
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
	tok, err := NewBearerProvider(mustParseURL(t, "https://api.example.com")).Token(context.Background())
	if err != nil || tok != "minted-"+statusCanary {
		t.Errorf("Token = %q, %v; want the method's credential", redact(tok), err)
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
