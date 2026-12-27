package creds

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/testutil/credentialcmd"
)

func TestParseCredential(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantTok  string
		wantUser string
		wantExp  bool // expect a non-zero expiry
		wantErr  bool
	}{
		{"bare token (JWT-shaped)", "eyJhbGciOiJSUzI1NiJ9.eyJvIjoib18xIn0.sig\n", "eyJhbGciOiJSUzI1NiJ9.eyJvIjoib18xIn0.sig", "", false, false},
		{"execcredential token+exp", `{"token":"abc","expirationTimestamp":"2099-01-02T15:04:05Z"}`, "abc", "", true, false},
		{"OAuth access_token+expires_in", `{"access_token":"xyz","expires_in":90,"token_type":"Bearer"}`, "xyz", "", true, false},
		{"expires_in too large for a Duration", `{"access_token":"xyz","expires_in":9223372036854775807}`, "xyz", "", false, false},
		{"expires_in just past the Duration limit", `{"access_token":"xyz","expires_in":9223372037}`, "xyz", "", false, false},
		{"expires_in at the Duration limit", `{"access_token":"xyz","expires_in":9223372036}`, "xyz", "", true, false},
		{"vault dynamic user+pass pair", `{"username":"v-app-beads-xyz","password":"s3cr3t","expires_in":3600}`, "", "", true, true}, // token/access_token absent -> error
		{"pair via access_token+username", `{"access_token":"pw","username":"dynuser","expires_in":900}`, "pw", "dynuser", true, false},
		{"json without token", `{"foo":"bar"}`, "", "", false, true},
		{"unparseable json", `{not json`, "", "", false, true},
		{"empty output", "   \n", "", "", false, true},
		{"bare with whitespace (error message)", "access denied: nope", "", "", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tok, user, exp, err := parseCredential([]byte(c.in))
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got token=%q", tok)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tok != c.wantTok {
				t.Fatalf("token = %q, want %q", tok, c.wantTok)
			}
			if user != c.wantUser {
				t.Fatalf("username = %q, want %q", user, c.wantUser)
			}
			if c.wantExp && exp.IsZero() {
				t.Fatal("expected a non-zero expiry")
			}
			if !c.wantExp && !exp.IsZero() {
				t.Fatalf("expected zero expiry, got %v", exp)
			}
		})
	}
}

// resetCache isolates the process-level command cache and runner for a test.
func resetCache(t *testing.T) {
	t.Helper()
	credCacheMu.Lock()
	credCache = map[string]cachedCred{}
	credCacheMu.Unlock()
	orig := credRunner
	t.Cleanup(func() {
		// A run still in flight would read credRunner after it is restored:
		// wait for every run to leave the in-flight table first.
		deadline := time.Now().Add(10 * time.Second)
		for {
			credCacheMu.Lock()
			n := len(credInflight)
			credCacheMu.Unlock()
			if n == 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		credRunner = orig
	})
}

// resolveCredentialToken caches by command until near expiry, then re-runs the helper.
func TestResolveCredentialTokenCachesUntilExpiry(t *testing.T) {
	resetCache(t)

	var calls int
	credRunner = func(_ context.Context, _ string) ([]byte, error) {
		calls++
		// Long-lived expiry so the cache holds across the second call.
		return []byte(fmt.Sprintf(`{"token":"tok-%d","expirationTimestamp":%q}`, calls,
			time.Now().Add(time.Hour).Format(time.RFC3339))), nil
	}

	tok1, _, _, err := resolveCredentialToken(context.Background(), "helper --x")
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	tok2, _, _, err := resolveCredentialToken(context.Background(), "helper --x")
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if tok1 != tok2 || calls != 1 {
		t.Fatalf("expected one cached helper call, got calls=%d tok1=%q tok2=%q", calls, tok1, tok2)
	}

	// A different command is a different cache key -> a fresh run.
	if _, _, _, err := resolveCredentialToken(context.Background(), "helper --y"); err != nil {
		t.Fatalf("third resolve: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected a fresh run for a new command, got calls=%d", calls)
	}
}

func TestResolveCredentialTokenPropagatesHelperError(t *testing.T) {
	resetCache(t)
	credRunner = func(_ context.Context, _ string) ([]byte, error) {
		return nil, fmt.Errorf("boom")
	}
	if _, _, _, err := resolveCredentialToken(context.Background(), "broken-helper"); err == nil {
		t.Fatal("expected an error when the helper fails")
	}
}

// A real shell command flows end-to-end through CommandSource (no stub), proving the
// platform shell runner and the bare-token path work together.
func TestCommandSourceRealShell(t *testing.T) {
	resetCache(t)

	// Capture the helper's stdout as the shell actually produced it. The whole
	// reason Emit exists rather than an echo-style emitter is byte-exact stdout
	// across sh and the Windows .cmd trampoline — but parseCredential runs
	// bytes.TrimSpace before every comparison (command.go), so every assertion
	// on cred.Value is blind to a trailing "\r\n". Without the capture below,
	// a trampoline changed to `echo %OUT%` would keep this test green while
	// silently breaking the property the fixture was built for. Wrapping the
	// existing package seam keeps the real shell in the loop instead of
	// replacing it, so this stays an end-to-end assertion.
	var rawStdout []byte
	origRunner := credRunner
	t.Cleanup(func() { credRunner = origRunner })
	credRunner = func(ctx context.Context, command string) ([]byte, error) {
		out, err := origRunner(ctx, command)
		rawStdout = append([]byte(nil), out...)
		return out, err
	}

	src := CommandSource{Command: credentialcmd.Emit(t, "s3cr3t"), Kind: KindSecret, Label: "TEST_CMD"}
	cred, ok, err := src.Resolve(context.Background())
	if err != nil || !ok {
		t.Fatalf("resolve: ok=%v err=%v", ok, err)
	}
	if string(rawStdout) != "s3cr3t" {
		t.Fatalf("helper raw stdout = %q, want exactly %q: the fixture must emit the payload with no "+
			"trailing newline on either shell, and parseCredential's TrimSpace hides any that appears", rawStdout, "s3cr3t")
	}
	if cred.Value != "s3cr3t" {
		t.Fatalf("value = %q, want s3cr3t", cred.Value)
	}
	if cred.Kind != KindSecret {
		t.Fatalf("kind = %v, want KindSecret", cred.Kind)
	}
	if cred.Source != "TEST_CMD" {
		t.Fatalf("source = %q, want TEST_CMD", cred.Source)
	}
}

func TestCredentialCommandFixtureProtocol(t *testing.T) {
	resetCache(t)
	marker := filepath.Join(t.TempDir(), "marker path with spaces")
	src := CommandSource{Command: credentialcmd.Marker(t, marker), Kind: KindSecret, Label: "TEST_MARKER"}
	_, ok, err := src.Resolve(context.Background())
	if !ok || err == nil || !strings.Contains(err.Error(), "credential command produced no output") {
		t.Fatalf("marker resolve: ok=%v err=%v, want configured empty-output error", ok, err)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read credential command marker: %v", err)
	}
	if string(got) != "invoked" {
		t.Fatalf("credential command marker = %q, want invoked", got)
	}
}

// TestAllowedProjectEnvKeyRefusesExecutableAndBearerSettings pins what a
// project .beads/.env must never supply beyond the exact command list: a
// setting whose name marks it as executable (a *_COMMAND, *_BIN or *_BINARY
// key, matched by suffix so a command setting added later is refused without
// anyone extending CommandEnvKeys); the http backend's bearer token, which
// outranks every credential source the caller configured; the plaintext grant
// that lets that bearer cross the network in the clear; and the token file
// that decides which bearers bd serve accepts. The documented per-project Dolt
// passwords (GH#2520) and ordinary BEADS_*/BD_* settings, including ones that
// merely contain COMMAND or TOKEN, stay admitted.
func TestAllowedProjectEnvKeyRefusesExecutableAndBearerSettings(t *testing.T) {
	const (
		commandReason    = "command settings must come from your shell environment or user config"
		credentialReason = "credential settings must come from your shell environment or user config"
		targetReason     = "credential target settings must come from your shell environment or user config"
	)
	for _, tc := range []struct {
		key    string
		ok     bool
		reason string
	}{
		{key: "BEADS_DOLT_PASSWORD_COMMAND", reason: commandReason},
		{key: "BEADS_EXAMPLE_HELPER_COMMAND", reason: commandReason},
		{key: "BD_EXAMPLE_COMMAND", reason: commandReason},
		{key: "beads_example_command", reason: commandReason},
		{key: " Bd_Example_Command ", reason: commandReason},
		{key: "BEADS_EXAMPLE_BIN", reason: commandReason},
		{key: "BD_EXAMPLE_BINARY", reason: commandReason},
		{key: "BEADS_HTTP_TOKEN", reason: credentialReason},
		{key: "beads_http_token", reason: credentialReason},
		{key: "BEADS_HTTP_ALLOW_INSECURE", reason: targetReason},
		{key: "BEADS_SERVE_TOKEN_FILE", reason: targetReason},
		{key: "BEADS_DOLT_SERVER_PROXY_ROOT", reason: targetReason},
		// The helper protocol's request transport, and any variable a
		// credentials-file client_secret_env could name.
		{key: "BEADS_CREDENTIAL_REQUEST", reason: credentialReason},
		{key: "beads_credential_anything", reason: credentialReason},
		{key: "BEADS_CLOUD_SECRET", reason: credentialReason},
		{key: "BD_CI_CLIENT_SECRET", reason: credentialReason},
		{key: " bd_example_secret ", reason: credentialReason},
		{key: "BEADS_DOLT_PASSWORD", ok: true},
		{key: "DOLT_REMOTE_PASSWORD", ok: true},
		{key: "GT_ROOT", ok: true},
		{key: "BEADS_ACTOR", ok: true},
		{key: "BEADS_HTTP_RESPONSE_HEADER_TIMEOUT", ok: true},
		{key: "BEADS_COMMAND_TIMEOUT", ok: true},
		// A named remote's selection and its BD_TOKEN_* bearers come from
		// the caller's environment alone; a name merely holding TOKEN or
		// REMOTE is admitted.
		{key: "BD_REMOTE", reason: targetReason},
		{key: " bd_remote ", reason: targetReason},
		{key: "BD_NO_PERSONAL_REMOTES", reason: targetReason},
		{key: "bd_no_personal_remotes", reason: targetReason},
		{key: "BD_TOKEN_BUDGET", reason: credentialReason},
		{key: "bd_token_work", reason: credentialReason},
		{key: "BEADS_TOKEN_BUDGET", ok: true},
		{key: "BD_TOKENS", ok: true},
		{key: "BD_REMOTES", ok: true},
		{key: "BEADS_DOLT_SECURE_FILE_PRIV", reason: "security opt-outs must come from your shell environment"},
		{key: "BEADS_SHARED_SERVER_DIR", reason: "server data directories must come from your shell environment"},
		{key: "BEADS_PROXIED_SERVER_ROOT_PATH", reason: "server data directories must come from your shell environment"},
		{key: "beads_dolt_data_dir", reason: "server data directories must come from your shell environment"},
		{key: "beads_dolt_secure_file_priv", reason: "security opt-outs must come from your shell environment"},
		{key: "BEADS_SECRETS_DIR", ok: true},
		// An existing documented key, admitted by owner decision; a
		// client_secret_env may still never name it (it is .env-admissible).
		{key: "BD_LINEAR_OAUTH_CLIENT_SECRET", ok: true},
		{key: "bd_linear_oauth_client_secret", ok: true},
		{key: "BEADS_LINEAR_OAUTH_CLIENT_SECRET", reason: credentialReason},
		{key: "BEADS_CREDENTIALSX", ok: true},
	} {
		t.Run(tc.key, func(t *testing.T) {
			ok, reason := AllowedProjectEnvKey(tc.key)
			if ok != tc.ok || reason != tc.reason {
				t.Errorf("AllowedProjectEnvKey(%q) = (%v, %q), want (%v, %q)", tc.key, ok, reason, tc.ok, tc.reason)
			}
		})
	}
}

// TestAllowedProjectEnvKeyRefusesOutputFileSettings pins that a project
// .beads/.env cannot name a file bd creates, truncates or appends to: the heap
// profile and MemStats destinations bd writes on exit, and the log the proxied
// Dolt server appends to. A committed value would choose a file on the
// caller's machine for bd to overwrite. The profiling switch that names no
// path stays admitted; the server data directories are refused for their own
// reason.
func TestAllowedProjectEnvKeyRefusesOutputFileSettings(t *testing.T) {
	const outputReason = "output file settings must come from your shell environment"
	for _, tc := range []struct {
		key    string
		ok     bool
		reason string
	}{
		{key: "BEADS_MEM_PROFILE", reason: outputReason},
		{key: "beads_mem_profile", reason: outputReason},
		{key: " Beads_Mem_Stats ", reason: outputReason},
		{key: "BEADS_MEM_STATS", reason: outputReason},
		{key: "BEADS_PROXIED_SERVER_LOG", reason: outputReason},
		{key: "BEADS_MEM_PROFILE_NOGC", ok: true},
		{key: "BEADS_DOLT_DATA_DIR", reason: "server data directories must come from your shell environment"},
		{key: "BEADS_SHARED_SERVER_DIR", reason: "server data directories must come from your shell environment"},
		{key: "BEADS_PROXIED_SERVER_ROOT_PATH", reason: "server data directories must come from your shell environment"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			ok, reason := AllowedProjectEnvKey(tc.key)
			if ok != tc.ok || reason != tc.reason {
				t.Errorf("AllowedProjectEnvKey(%q) = (%v, %q), want (%v, %q)", tc.key, ok, reason, tc.ok, tc.reason)
			}
		})
	}
}

// Invalidate drops a cached result only while it still holds the refused token,
// so the next Resolve re-runs the helper; a cache entry another caller already
// replaced is kept.
func TestCommandSourceInvalidateEvictsOnlyTheRefusedToken(t *testing.T) {
	resetCache(t)

	var calls int
	credRunner = func(_ context.Context, _ string) ([]byte, error) {
		calls++
		return []byte(fmt.Sprintf(`{"token":"tok-%d","expires_in":3600}`, calls)), nil
	}
	src := CommandSource{Command: "helper --invalidate", Kind: KindIdentity}
	resolve := func() string {
		t.Helper()
		cred, ok, err := src.Resolve(context.Background())
		if err != nil || !ok {
			t.Fatalf("Resolve: ok=%v err=%v", ok, err)
		}
		return cred.Value
	}

	if got := resolve(); got != "tok-1" {
		t.Fatalf("first resolve = %q, want tok-1", got)
	}
	src.InvalidateIf("some-other-token")
	if got := resolve(); got != "tok-1" || calls != 1 {
		t.Fatalf("after invalidating a token not cached: got %q calls=%d, want the cached tok-1 and no helper run", got, calls)
	}
	src.InvalidateIf("tok-1")
	if got := resolve(); got != "tok-2" || calls != 2 {
		t.Fatalf("after invalidating the cached token: got %q calls=%d, want a fresh helper run", got, calls)
	}
}

func TestCredentialNeedsRefresh(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		expiry time.Time
		want   bool
	}{
		{"static credential", time.Time{}, false},
		{"well before expiry", now.Add(ExpirySkew + time.Minute), false},
		{"inside the skew", now.Add(ExpirySkew / 2), true},
		{"already expired", now.Add(-time.Second), true},
	}
	for _, c := range cases {
		if got := (Credential{Expiry: c.expiry}).NeedsRefresh(now); got != c.want {
			t.Errorf("%s: NeedsRefresh = %v, want %v", c.name, got, c.want)
		}
	}
}

// A helper that reports no expiry is cached for the default window, but the
// expiry handed back stays zero: the default is the cache's, not a lifetime the
// helper reported, so a holder must not schedule a refresh from it.
func TestResolveCredentialTokenReportsOnlyTheHelpersExpiry(t *testing.T) {
	resetCache(t)

	var calls int
	credRunner = func(_ context.Context, _ string) ([]byte, error) {
		calls++
		return []byte(fmt.Sprintf("bare-%d", calls)), nil
	}
	for i := 0; i < 2; i++ {
		tok, _, exp, err := resolveCredentialToken(context.Background(), "helper --bare")
		if err != nil {
			t.Fatalf("resolve %d: %v", i, err)
		}
		if tok != "bare-1" || !exp.IsZero() {
			t.Fatalf("resolve %d = %q, expiry %v; want the cached bare-1 with no expiry", i, tok, exp)
		}
	}
	if calls != 1 {
		t.Fatalf("helper ran %d times, want 1 (cached for the default window)", calls)
	}

	reported := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	credRunner = func(_ context.Context, _ string) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"token":"t","expirationTimestamp":%q}`, reported.Format(time.RFC3339))), nil
	}
	for i := 0; i < 2; i++ {
		_, _, exp, err := resolveCredentialToken(context.Background(), "helper --exp")
		if err != nil {
			t.Fatalf("resolve with expiry %d: %v", i, err)
		}
		if !exp.Equal(reported) {
			t.Fatalf("resolve with expiry %d: expiry %v, want the reported %v", i, exp, reported)
		}
	}
}

// TestParseCredentialEnvelopeReadsTheTokenType: the envelope parser reports a
// JSON token_type verbatim, and the legacy parseCredential (the Dolt path)
// ignores it, so a DPoP-typed envelope still parses there exactly as before.
func TestParseCredentialEnvelopeReadsTheTokenType(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"absent", `{"token":"canary-a"}`, ""},
		{"bearer", `{"access_token":"canary-a","token_type":"bearer"}`, "bearer"},
		{"Bearer", `{"access_token":"canary-a","token_type":"Bearer"}`, "Bearer"},
		{"N_A", `{"access_token":"canary-a","token_type":"N_A"}`, "N_A"},
		{"DPoP", `{"access_token":"canary-a","token_type":"DPoP"}`, "DPoP"},
		{"bare token", "canary-a", ""},
		// A non-string token_type is not a type at all: it is ignored, and
		// neither the Dolt nor the HTTP path loses the token over it.
		{"number", `{"access_token":"canary-a","token_type":7}`, ""},
		{"bool", `{"access_token":"canary-a","token_type":true}`, ""},
		{"object", `{"access_token":"canary-a","token_type":{"x":"DPoP"}}`, ""},
		{"array", `{"access_token":"canary-a","token_type":["DPoP"]}`, ""},
		{"null", `{"access_token":"canary-a","token_type":null}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, err := parseCredentialEnvelope([]byte(tc.in))
			if err != nil {
				t.Fatalf("parseCredentialEnvelope: %v", err)
			}
			if env.token != "canary-a" || env.tokenType != tc.want {
				t.Errorf("envelope = token %q type %q, want canary-a / %q", env.token, env.tokenType, tc.want)
			}
			tok, _, _, err := parseCredential([]byte(tc.in))
			if err != nil || tok != "canary-a" {
				t.Errorf("parseCredential = %q, %v; the legacy parser must be unchanged", tok, err)
			}
		})
	}
}

// TestCommandSourceCarriesTheTokenTypeThroughTheCache: Resolve fills
// Credential.TokenType, on the run and on a cache hit alike.
func TestCommandSourceCarriesTheTokenTypeThroughTheCache(t *testing.T) {
	resetCache(t)
	var calls int
	credRunner = func(context.Context, string) ([]byte, error) {
		calls++
		return []byte(`{"access_token":"canary-dpop","token_type":"DPoP","expires_in":3600}`), nil
	}
	src := CommandSource{Command: "helper --dpop", Kind: KindIdentity}
	for i := range 2 {
		cred, ok, err := src.Resolve(context.Background())
		if err != nil || !ok || cred.TokenType != "DPoP" {
			t.Fatalf("resolve %d = type %q ok=%v err=%v, want DPoP", i, cred.TokenType, ok, err)
		}
	}
	if calls != 1 {
		t.Errorf("helper ran %d times, want 1 (the second resolve is a cache hit)", calls)
	}
}

// TestAWaiterSeesTheTokenType: a resolve that joined another's run gets the
// run's token type, not only its token.
func TestAWaiterSeesTheTokenType(t *testing.T) {
	resetCache(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	credRunner = func(context.Context, string) ([]byte, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return []byte(`{"access_token":"canary-wt","token_type":"DPoP","expires_in":3600}`), nil
	}
	const cmd = "helper --waiter-type"
	type result struct {
		cred Credential
		err  error
	}
	first := make(chan result, 1)
	go func() {
		c, _, err := CommandSource{Command: cmd}.Resolve(context.Background())
		first <- result{c, err}
	}()
	<-started
	waiter := make(chan result, 1)
	go func() {
		c, _, err := CommandSource{Command: cmd}.Resolve(context.Background())
		waiter <- result{c, err}
	}()
	waitForWaiters(t, cmd, 1)
	close(release)
	for name, ch := range map[string]chan result{"first": first, "waiter": waiter} {
		r := <-ch
		if r.err != nil || r.cred.Value != "canary-wt" || r.cred.TokenType != "DPoP" {
			t.Errorf("%s = %q type %q, %v; want the token with type DPoP", name, r.cred.Value, r.cred.TokenType, r.err)
		}
	}
}
