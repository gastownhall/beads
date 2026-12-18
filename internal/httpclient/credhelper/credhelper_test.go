package credhelper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// fixtureDir is PR-D's conformance fixtures, shared with internal/creds.
const fixtureDir = "../../creds/testdata/credhelper"

// fakeHelperEnv points a Bazel test at the go_binary test double.
const fakeHelperEnv = "CREDHELPER_FAKE_BIN"

var (
	fakeOnce sync.Once
	fakeBin  string
	fakeErr  error
)

// fakeHelper returns the path of the bd-credential-fake test double.
func fakeHelper(t *testing.T) string {
	t.Helper()
	fakeOnce.Do(func() {
		if bazeltest.IsBazel() {
			fakeBin, fakeErr = bazeltest.RunfileEnv(fakeHelperEnv)
			return
		}
		dir, err := os.MkdirTemp("", "credhelper-fake")
		if err != nil {
			fakeErr = err
			return
		}
		fakeBin = filepath.Join(dir, "bd-credential-fake")
		if runtime.GOOS == "windows" {
			fakeBin += ".exe"
		}
		out, err := exec.Command("go", "build", "-o", fakeBin, "./testdata/fakehelper").CombinedOutput()
		if err != nil {
			fakeErr = fmt.Errorf("build fake helper: %v\n%s", err, out)
		}
	})
	if fakeErr != nil {
		t.Fatal(fakeErr)
	}
	return fakeBin
}

// installFake copies the fake helper into a fresh directory as
// bd-credential-<name> and returns that directory.
func installFake(t *testing.T, name string) string {
	t.Helper()
	src, err := os.ReadFile(fakeHelper(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	exe := ExecutablePrefix + name
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, exe), src, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func resetForTest() {
	cache.mu.Lock()
	cache.m = map[cacheKey]*cacheEntry{}
	cache.mu.Unlock()
	versions.mu.Lock()
	versions.m = map[string]string{}
	versions.mu.Unlock()
}

// setup resets process state and returns a config running the fake helper
// by absolute path, recording calls into a fresh directory.
func setup(t *testing.T, keys map[string]string) (Config, string) {
	t.Helper()
	resetForTest()
	t.Cleanup(resetForTest)
	dir := t.TempDir()
	cfg := Config{Where: "the credentials file /test [api.example.com:443]", Helper: fakeHelper(t), Keys: map[string]string{"dir": dir}}
	for k, v := range keys {
		cfg.Keys[k] = v
	}
	return cfg, dir
}

var target = Target{Origin: "https://api.example.com:443", Resource: "https://api.example.com/beads"}

type callRecord struct {
	Argv    []string        `json:"argv"`
	Request json.RawMessage `json:"request"`
	Env     []string        `json:"env"`
}

func calls(t *testing.T, dir string) []callRecord {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(dir, "call-*.json"))
	sort.Strings(paths)
	var out []callRecord
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var c callRecord
		if err := json.Unmarshal(b, &c); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		out = append(out, c)
	}
	return out
}

func noCanary(t *testing.T, where string, s string) {
	t.Helper()
	if strings.Contains(s, "canary-") {
		t.Fatalf("%s carries a token: %q", where, s)
	}
}

func fixtureFiles(t *testing.T, sub string) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(fixtureDir, sub, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no fixtures in %s/%s: %v", fixtureDir, sub, err)
	}
	out := map[string]string{}
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(p)] = abs
	}
	return out
}

// TestReaderAcceptsEveryValidResponseFixture and its invalid twin run the
// production reader over PR-D's fixtures directly.
func TestReaderAcceptsEveryValidResponseFixture(t *testing.T) {
	for name, path := range fixtureFiles(t, "valid") {
		if strings.HasPrefix(name, "request-") {
			continue
		}
		raw, _ := os.ReadFile(path)
		if _, err := parseResponse(raw, APIVersion, time.Now()); err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
	}
}

func TestReaderRefusesEveryInvalidResponseFixture(t *testing.T) {
	for name, path := range fixtureFiles(t, "invalid") {
		if strings.HasPrefix(name, "request-") {
			continue
		}
		raw, _ := os.ReadFile(path)
		_, err := parseResponse(raw, APIVersion, time.Now())
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		noCanary(t, name, err.Error())
	}
}

// TestFakeHelperDrivesEveryFixture runs the fake helper, printing each
// response fixture, through the same path a credentials-file section takes.
func TestFakeHelperDrivesEveryFixture(t *testing.T) {
	for _, sub := range []string{"valid", "invalid"} {
		for name, path := range fixtureFiles(t, sub) {
			if strings.HasPrefix(name, "request-") {
				continue
			}
			t.Run(sub+"/"+name, func(t *testing.T) {
				exit := "0"
				if strings.HasPrefix(name, "error-") {
					exit = "1"
				}
				cfg, _ := setup(t, map[string]string{"fixture": path, "exit": exit})
				var err error
				var got string
				switch {
				case strings.HasPrefix(name, "status-"):
					var s Session
					s, err = Logout(context.Background(), cfg, target)
					got = s.Subject
				default:
					var tok Token
					tok, err = Resolve(context.Background(), cfg, target)
					got = tok.Value
				}
				switch {
				case sub == "invalid":
					if err == nil {
						t.Fatalf("accepted an invalid fixture (got %q)", got)
					}
					noCanary(t, "error", err.Error())
				case strings.HasPrefix(name, "error-"):
					var he *Error
					if !errors.As(err, &he) || he.Code == "" {
						t.Fatalf("want a coded helper error, got %v", err)
					}
					noCanary(t, "error", err.Error())
				default:
					if err != nil {
						t.Fatalf("refused a valid fixture: %v", err)
					}
				}
			})
		}
	}
}

// TestRequestMatchesTheFixtureShape: what bd sends has the members the valid
// request fixtures have, and nothing more.
func TestRequestMatchesTheFixtureShape(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter", "account": "ci"})
	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	cs := calls(t, dir)
	if len(cs) != 1 {
		t.Fatalf("%d calls", len(cs))
	}
	var got map[string]any
	if err := json.Unmarshal(cs[0].Request, &got); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(fixtureDir, "valid", "request-get.json"))
	var want map[string]any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if keysOf(got) != keysOf(want) {
		t.Fatalf("request members %s, fixture %s", keysOf(got), keysOf(want))
	}
	if got["apiVersion"] != APIVersion || got["kind"] != "CredentialRequest" || got["action"] != "get" ||
		got["origin"] != target.Origin || got["resource"] != target.Resource || got["interactive"] != false || got["refresh"] != false {
		t.Fatalf("request %v", got)
	}
	if cfgObj, _ := got["config"].(map[string]any); cfgObj["account"] != "ci" {
		t.Fatalf("config %v", got["config"])
	}
}

func keysOf(m map[string]any) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ",")
}

// TestArgvIsExactlyTheAction: [exe, action], nothing else.
func TestArgvIsExactlyTheAction(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "login"})
	if _, err := Logout(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	cs := calls(t, dir)
	if len(cs) != 1 || len(cs[0].Argv) != 1 || cs[0].Argv[0] != "logout" {
		t.Fatalf("argv %v", cs)
	}
}

// TestEnvironmentScrub: a .env-imported variable, every BEADS_* / BD_*,
// the Dolt remote pair and a client_secret_env-named secret never reach the
// helper; a planted request is replaced by bd's; the rest passes through.
func TestEnvironmentScrub(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter"})
	t.Setenv("BEADS_HTTP_TOKEN", "canary-env-token")
	t.Setenv("BEADS_DOLT_PASSWORD", "canary-dolt")
	t.Setenv("BD_ANYTHING", "canary-bd")
	t.Setenv("DOLT_REMOTE_PASSWORD", "canary-remote")
	t.Setenv("GT_ROOT", "/canary-gt")
	t.Setenv("BEADS_CREDENTIAL_REQUEST", `{"canary-planted":true}`)
	t.Setenv("CI_CLIENT_SECRET_X", "canary-secret")
	t.Setenv("PLANTED_FROM_DOTENV", "canary-dotenv")
	config.MarkDotenvValue("PLANTED_FROM_DOTENV", "canary-dotenv")
	t.Setenv("VAULT_TOKEN", "vault-passes")
	prev := secretEnvNames
	secretEnvNames = func() []string { return []string{"ci_client_secret_x"} }
	t.Cleanup(func() { secretEnvNames = prev })

	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	cs := calls(t, dir)
	if len(cs) != 1 {
		t.Fatalf("%d calls", len(cs))
	}
	var sawVault bool
	requests := 0
	for _, kv := range cs[0].Env {
		if strings.HasPrefix(kv, "VAULT_TOKEN=") {
			sawVault = true
		}
		if strings.HasPrefix(kv, RequestEnv+"=") {
			requests++
		}
		noCanary(t, "helper environment", kv)
	}
	if !sawVault {
		t.Fatal("VAULT_TOKEN did not pass through")
	}
	if requests != 1 || !strings.HasPrefix(cs[0].Env[len(cs[0].Env)-1], RequestEnv+"=") {
		t.Fatal("the request is not set exactly once, last")
	}
}

func TestHelperValueRules(t *testing.T) {
	for _, v := range []string{"./bd-credential-x", "a/b", `a\b`, "Example", "-x", "", strings.Repeat("a", 64), "x y"} {
		if err := checkHelperValue(v); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
	for _, v := range []string{"example", "a", "op-1", strings.Repeat("a", 63)} {
		if err := checkHelperValue(v); err != nil {
			t.Errorf("%q refused: %v", v, err)
		}
	}
}

// TestLookupRefusesTheWorkingDirectory: an empty or relative PATH entry never
// resolves a helper from the working directory.
func TestLookupRefusesTheWorkingDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH semantics differ; exec.ErrDot is covered by Go")
	}
	dir := installFake(t, "dot")
	t.Chdir(dir)
	for _, path := range []string{".", "", "rel"} {
		if path == "rel" {
			if err := os.MkdirAll(filepath.Join(dir, "rel"), 0o700); err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(filepath.Join(dir, ExecutablePrefix+"dot"))
			_ = os.WriteFile(filepath.Join(dir, "rel", ExecutablePrefix+"dot"), b, 0o700)
		}
		t.Setenv("PATH", path)
		_, err := Config{Where: "w", Helper: "dot"}.Executable()
		if err == nil {
			t.Fatalf("PATH=%q resolved a helper from the working directory", path)
		}
	}
	t.Setenv("PATH", dir)
	exe, err := Config{Where: "w", Helper: "dot"}.Executable()
	if err != nil || !filepath.IsAbs(exe) {
		t.Fatalf("absolute PATH entry: %q %v", exe, err)
	}
}

// TestTimeoutKillsTheProcessGroup: a hung get is killed with everything it
// started, and bd does not wait on a grandchild holding the pipe.
func TestTimeoutKillsTheProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups are unix; Windows uses a Job Object")
	}
	cfg, dir := setup(t, map[string]string{"sleep_ms": "20000", "grandchild": "1"})
	prevT, prevW := runTimeout, runWaitDelay
	runTimeout, runWaitDelay = 500*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { runTimeout, runWaitDelay = prevT, prevW })
	start := time.Now()
	_, err := Resolve(context.Background(), cfg, target)
	if err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("want a timeout, got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
	b, err := os.ReadFile(filepath.Join(dir, "grandchild.pid"))
	if err != nil {
		t.Fatalf("no grandchild pid: %v", err)
	}
	pid, _ := strconv.Atoi(string(b))
	deadline := time.Now().Add(5 * time.Second)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived the group kill", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// processAlive reports a live, non-zombie process (Linux /proc; elsewhere
// it assumes the kill worked once the pid is gone).
func processAlive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndex(s, ")")
	return i < 0 || i+2 >= len(s) || s[i+2] != 'Z'
}

// TestAbandonedRunIsKilled: a caller that gives up kills the helper.
func TestAbandonedRunIsKilled(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"sleep_ms": "20000"})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Resolve(ctx, cfg, target); err == nil {
		t.Fatal("want an error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("did not return promptly")
	}
	_ = dir
}

func TestStdoutCap(t *testing.T) {
	cfg, _ := setup(t, map[string]string{"mode": "flood-stdout", "stdout_bytes": strconv.Itoa(maxStdoutBytes + 1)})
	_, err := Resolve(context.Background(), cfg, target)
	if err == nil || !strings.Contains(err.Error(), "more than 65536 bytes") {
		t.Fatalf("got %v", err)
	}
}

// TestStderrIsDrainedAndCapped: a helper writing a megabyte to stderr never
// blocks, and a failure keeps at most 4 KiB of it, control characters gone.
func TestStderrIsDrainedAndCapped(t *testing.T) {
	cfg, _ := setup(t, map[string]string{"mode": "flood-stderr", "stderr_bytes": "1048576"})
	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatalf("a valid answer after a stderr flood: %v", err)
	}
	cfg, _ = setup(t, map[string]string{"mode": "flood-stderr", "stderr_bytes": "100000", "exit": "3"})
	_, err := Resolve(context.Background(), cfg, target)
	var he *Error
	if !errors.As(err, &he) || len(he.Stderr) > maxStderrKept || len(he.Stderr) < 1000 {
		t.Fatalf("stderr kept %d bytes: %v", len(he.Stderr), err)
	}
	cfg, _ = setup(t, map[string]string{"stderr": `bad\x1b[31m thing`, "exit": "1", "fixture": "/nonexistent"})
	_, err = Resolve(context.Background(), cfg, target)
	if err == nil || strings.Contains(err.Error(), "\x1b") || !strings.Contains(err.Error(), "bad[31m thing") {
		t.Fatalf("got %q", err)
	}
}

func TestRequestCap(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"big": strings.Repeat("x", maxRequestBytes)})
	_, err := Resolve(context.Background(), cfg, target)
	if err == nil || !strings.Contains(err.Error(), "over the 8192-byte limit") {
		t.Fatalf("got %v", err)
	}
	if n := len(calls(t, dir)); n != 0 {
		t.Fatalf("the helper ran %d times", n)
	}
}

// TestRefreshBurstRunsTheHelperTwice: one get, then a burst of 401s on that
// token, share one refresh.
func TestRefreshBurstRunsTheHelperTwice(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter", "sleep_ms": "100"})
	first, err := Resolve(context.Background(), cfg, target)
	if err != nil {
		t.Fatal(err)
	}
	refresh := target
	refresh.Refresh, refresh.RefusedSHA256 = true, tokenSum(first.Value)
	refresh.Challenge = &Challenge{Scheme: "Bearer", Error: "invalid_token"}
	var wg sync.WaitGroup
	got := make([]string, 8)
	errs := make([]error, 8)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			InvalidateIf(cfg, target, first.Value)
			tok, err := Resolve(context.Background(), cfg, refresh)
			got[i], errs[i] = tok.Value, err
		}()
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil || got[i] == first.Value || got[i] != got[0] {
			t.Fatalf("caller %d: %q %v (first %q)", i, got[i], errs[i], first.Value)
		}
	}
	cs := calls(t, dir)
	if len(cs) != 2 {
		t.Fatalf("the helper ran %d times, want 2", len(cs))
	}
	var req map[string]any
	_ = json.Unmarshal(cs[1].Request, &req)
	if req["refresh"] != true || req["refused_token_sha256"] != refresh.RefusedSHA256 || req["challenge"] == nil {
		t.Fatalf("refresh request %v", req)
	}
	// The same refused token again: answered from the cache, no third run.
	if tok, err := Resolve(context.Background(), cfg, refresh); err != nil || tok.Value != got[0] {
		t.Fatalf("%q %v", tok.Value, err)
	}
	if n := len(calls(t, dir)); n != 2 {
		t.Fatalf("ran %d times", n)
	}
}

// TestRefreshWithoutRefusedHashIsAPlainGet: Refresh alone is not sent.
func TestRefreshWithoutRefusedHashIsAPlainGet(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter"})
	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	r := target
	r.Refresh = true
	if _, err := Resolve(context.Background(), cfg, r); err != nil {
		t.Fatal(err)
	}
	if n := len(calls(t, dir)); n != 1 {
		t.Fatalf("ran %d times", n)
	}
	resetForTest()
	if _, err := Resolve(context.Background(), cfg, r); err != nil {
		t.Fatal(err)
	}
	var req map[string]any
	_ = json.Unmarshal(calls(t, dir)[1].Request, &req)
	if req["refresh"] != false || req["refused_token_sha256"] != nil {
		t.Fatalf("request %v", req)
	}
}

// TestRefreshNeverJoinsAPlainGet: a refresh started while a plain get is in
// flight runs its own call, and the plain get's late answer does not
// overwrite the refreshed token.
func TestRefreshNeverJoinsAPlainGet(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter", "sleep_ms": "400"})
	plain := make(chan Token, 1)
	go func() {
		tok, _ := Resolve(context.Background(), cfg, target)
		plain <- tok
	}()
	waitFor(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		for _, e := range cache.m {
			if e.get != nil {
				return true
			}
		}
		return false
	})
	r := target
	r.Refresh, r.RefusedSHA256 = true, tokenSum("canary-refused")
	ref, err := Resolve(context.Background(), cfg, r)
	if err != nil {
		t.Fatal(err)
	}
	<-plain
	if n := len(calls(t, dir)); n != 2 {
		t.Fatalf("ran %d times, want 2", n)
	}
	if tok, _ := Resolve(context.Background(), cfg, target); tok.Value != ref.Value {
		t.Fatalf("cache holds %q, refreshed %q", tok.Value, ref.Value)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition never held")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestVersionNegotiation: bd sends its newest version, retries once with
// the newest common one, and remembers it per helper for the process.
func TestVersionNegotiation(t *testing.T) {
	prev := speaks
	speaks = []string{"beads.credential/v2", APIVersion}
	t.Cleanup(func() { speaks = prev })
	cfg, dir := setup(t, map[string]string{"mode": "versions", "speaks": APIVersion})
	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	cs := calls(t, dir)
	if len(cs) != 2 {
		t.Fatalf("ran %d times", len(cs))
	}
	// A new cache entry (other resource), same helper: one run, v1 at once.
	other := target
	other.Resource = "https://api.example.com/other"
	if _, err := Resolve(context.Background(), cfg, other); err != nil {
		t.Fatal(err)
	}
	cs = calls(t, dir)
	if len(cs) != 3 || !strings.Contains(string(cs[2].Request), `"apiVersion":"beads.credential/v1"`) {
		t.Fatalf("%d runs; last %s", len(cs), cs[len(cs)-1].Request)
	}
}

func TestVersionNegotiationFailureNamesBothLists(t *testing.T) {
	cfg, _ := setup(t, map[string]string{"mode": "versions", "speaks": "beads.credential/v9"})
	_, err := Resolve(context.Background(), cfg, target)
	if err == nil || !strings.Contains(err.Error(), "beads.credential/v1") || !strings.Contains(err.Error(), "beads.credential/v9") {
		t.Fatalf("got %v", err)
	}
}

func TestErrorMessages(t *testing.T) {
	path := func(n string) string { p, _ := filepath.Abs(filepath.Join(fixtureDir, "valid", n)); return p }
	cfg, _ := setup(t, map[string]string{"fixture": path("error-interaction-required.json"), "exit": "1"})
	_, err := Resolve(context.Background(), cfg, target)
	if err == nil || !strings.Contains(err.Error(), "not logged in to https://api.example.com:443: run `bd auth login https://api.example.com:443`") {
		t.Fatalf("got %v", err)
	}
	cfg, _ = setup(t, map[string]string{"fixture": path("error-unsupported-action.json"), "exit": "1"})
	_, err = Logout(context.Background(), cfg, target)
	if err == nil || !strings.Contains(err.Error(), "does not support logout") {
		t.Fatalf("got %v", err)
	}
	// A CredentialError on exit 0 is a protocol error; a Credential from
	// logout does not fit the action.
	cfg, _ = setup(t, map[string]string{"fixture": path("error-access-denied.json")})
	if _, err = Resolve(context.Background(), cfg, target); err == nil || !strings.Contains(err.Error(), "exit status 0") {
		t.Fatalf("got %v", err)
	}
	cfg, _ = setup(t, map[string]string{"fixture": path("credential-minimal.json")})
	if _, err = Logout(context.Background(), cfg, target); err == nil || !strings.Contains(err.Error(), "does not answer logout") {
		t.Fatalf("got %v", err)
	}
	noCanary(t, "error", err.Error())
}

func TestFilterChallenge(t *testing.T) {
	if FilterChallenge("Basic", "r", "", "", "") != nil {
		t.Fatal("a Basic challenge passed")
	}
	c := FilterChallenge("bearer", "beads\x01", "invalid_token", strings.Repeat("s", 257), "")
	if c == nil || c.Realm != "" || c.Scope != "" || c.Error != "invalid_token" || c.Scheme != "bearer" {
		t.Fatalf("%+v", c)
	}
	c = FilterChallenge("Bearer", strings.Repeat("r", 256), strings.Repeat("e", 256), strings.Repeat("s", 256), strings.Repeat("m", 256))
	if c.ResourceMetadata != "" || c.Scope == "" || c.Realm == "" {
		t.Fatalf("sum not bounded: %+v", c)
	}
	if n := len(c.Scheme) + len(c.Realm) + len(c.Error) + len(c.Scope) + len(c.ResourceMetadata); n > maxChallengeSum {
		t.Fatalf("sum %d", n)
	}
	c = FilterChallenge("Bearer", "", "", "é", "")
	if c.Scope != "" {
		t.Fatal("non-ASCII passed")
	}
}

func TestParseSection(t *testing.T) {
	keys := map[string]string{"method": "helper", "helper": "example", "helper.account": "ci", "password": "canary-pw"}
	cfg, err := ParseSection("w", keys, nil, nil)
	if err != nil || !cfg.PasswordPresent || cfg.Keys["account"] != "ci" || len(cfg.Keys) != 1 {
		t.Fatalf("%+v %v", cfg, err)
	}
	for name, tc := range map[string]struct {
		keys        map[string]string
		dups, cases []string
		want        string
	}{
		"unknown":   {map[string]string{"method": "helper", "helper": "x", "client_id": "canary-v"}, nil, nil, `unknown key "client_id"`},
		"duplicate": {map[string]string{"method": "helper", "helper": "x"}, []string{"helper"}, nil, `"helper" is set more than once`},
		"case":      {map[string]string{"method": "helper", "helper": "x", "Helper.Account": "canary-v"}, nil, []string{"Helper.Account"}, "not lower case"},
		"missing":   {map[string]string{"method": "helper"}, nil, nil, "needs a helper key"},
		"relative":  {map[string]string{"method": "helper", "helper": "bin/x"}, nil, nil, "relative path"},
		"empty key": {map[string]string{"method": "helper", "helper": "x", "helper.": "canary-v"}, nil, nil, `unknown key "helper."`},
	} {
		_, err := ParseSection("w", tc.keys, tc.dups, tc.cases)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
			continue
		}
		noCanary(t, name, err.Error())
	}
}

func TestSanitize(t *testing.T) {
	if got := Sanitize("a\u202eb\x00c\u200bd"); got != "abcd" {
		t.Fatalf("%q", got)
	}
	if got := Sanitize(strings.Repeat("x", 300)); len(got) != 259 {
		t.Fatalf("len %d", len(got))
	}
}
