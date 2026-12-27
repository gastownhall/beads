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
	Pid     int             `json:"pid"`
	Pgid    int             `json:"pgid"`
	Stdin   string          `json:"stdin"`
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
		resp, err := parseResponse(raw, APIVersion, time.Now())
		if err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
		if (name == "credential-full.json" || name == "status-login.json") && (resp.provider.ID != "com.example.sso" || resp.provider.Name != "Example SSO") {
			t.Errorf("%s lost display metadata", name)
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
	t.Setenv("AWS_PROFILE", "fixture-profile")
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
	var sawVault, sawProfile bool
	requests := 0
	for _, kv := range cs[0].Env {
		if kv == "AWS_PROFILE=fixture-profile" {
			sawProfile = true
		}
		if strings.HasPrefix(kv, "VAULT_TOKEN=") {
			sawVault = true
		}
		if strings.HasPrefix(kv, RequestEnv+"=") {
			requests++
		}
		noCanary(t, "helper environment", kv)
	}
	if !sawProfile {
		t.Fatal("profile dropped")
	}
	if !sawVault {
		t.Fatal("VAULT_TOKEN did not pass through")
	}
	if requests != 1 {
		t.Fatalf("the request is set %d times, want exactly once", requests)
	}
	// bd appends the request last, so it overrides anything before it. The
	// order a Windows child sees is not bd's (os/exec appends SYSTEMROOT when
	// the environment lacks it, and the block is not kept in order), so the
	// position is checked off Windows only; once and uncanaried holds everywhere.
	if runtime.GOOS != "windows" && !strings.HasPrefix(cs[0].Env[len(cs[0].Env)-1], RequestEnv+"=") {
		t.Fatal("the request is not set last")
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

// processAlive reports a live process: on Linux a non-zombie one (/proc),
// elsewhere one the platform still knows (processAlivePlatform), so the kill
// tests check something on macOS and Windows too instead of passing because
// /proc is missing.
func processAlive(pid int) bool {
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		s := string(b)
		i := strings.LastIndex(s, ")")
		return i < 0 || i+2 >= len(s) || s[i+2] != 'Z'
	}
	if runtime.GOOS == "linux" {
		return false
	}
	return processAlivePlatform(pid)
}

// TestAbandonedRunIsKilled: when the last caller gives up, the helper's
// process is killed, not left to run out its 30 s.
func TestAbandonedRunIsKilled(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"sleep_ms": "20000"})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Resolve(ctx, cfg, target)
	if err == nil {
		t.Fatal("want an error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("did not return promptly")
	}
	pid := onlyPid(t, dir)
	waitFor(t, func() bool { return !processAlive(pid) })
	waitFor(t, func() bool { return liveCount() == 0 })
}

// onlyPid waits for exactly one recorded run and returns its pid.
func onlyPid(t *testing.T, dir string) int {
	t.Helper()
	var cs []callRecord
	waitFor(t, func() bool { cs = calls(t, dir); return len(cs) == 1 })
	return cs[0].Pid
}

// TestSecondWaiterKeepsTheRun: the first caller leaving does not abandon a
// run another caller still waits on.
func TestSecondWaiterKeepsTheRun(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter", "sleep_ms": "1000"})
	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	firstErr := make(chan error, 1)
	go func() {
		_, err := Resolve(short, cfg, target)
		firstErr <- err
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
	tok, err := Resolve(context.Background(), cfg, target)
	if err != nil || tok.Value != "canary-tok-1" {
		t.Fatalf("the remaining waiter got %q %v", tok.Value, err)
	}
	if <-firstErr == nil {
		t.Fatal("the caller that gave up got no error")
	}
	if n := len(calls(t, dir)); n != 1 {
		t.Fatalf("ran %d times", n)
	}
}

// TestProcessGroupsAndStdin: get and logout run in a process group of their
// own with stdin on the null device; login stays in bd's group with bd's
// stdin.
func TestProcessGroupsAndStdin(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	ownPgrp := testPgrp()
	// bd's stdin is a file of the test's own, so a helper given it is told
	// apart from one given the null device.
	tty, err := os.Create(filepath.Join(t.TempDir(), "fake-tty"))
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	prevStdin := os.Stdin
	os.Stdin = tty
	t.Cleanup(func() { os.Stdin = prevStdin })
	ownStdin := tty.Name()
	for _, action := range []string{ActionGet, ActionLogout, ActionLogin} {
		mode := "login"
		if action == ActionGet {
			mode = "counter"
		}
		cfg, dir := setup(t, map[string]string{"mode": mode})
		var err error
		switch action {
		case ActionGet:
			_, err = Resolve(context.Background(), cfg, target)
		case ActionLogout:
			_, err = Logout(context.Background(), cfg, target)
		default:
			_, err = Login(context.Background(), cfg, target)
		}
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		c := calls(t, dir)[0]
		if action == ActionLogin {
			if c.Pgid != ownPgrp || c.Stdin != ownStdin {
				t.Errorf("login: pgid %d stdin %q, want bd's %d %q", c.Pgid, c.Stdin, ownPgrp, ownStdin)
			}
			continue
		}
		if c.Pgid != c.Pid || c.Pgid == ownPgrp {
			t.Errorf("%s: pgid %d pid %d, want a group of its own", action, c.Pgid, c.Pid)
		}
		if c.Stdin != os.DevNull {
			t.Errorf("%s: stdin %q, want %s", action, c.Stdin, os.DevNull)
		}
	}
}

// TestKillAllKillsTheGroup: bd's interrupt path kills a running helper and
// what it started, and a helper that starts after it is killed at once.
func TestKillAllKillsTheGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups are unix")
	}
	t.Cleanup(func() {
		live.mu.Lock()
		live.killed = false
		live.mu.Unlock()
	})
	cfg, dir := setup(t, map[string]string{"sleep_ms": "20000", "grandchild": "1"})
	done := make(chan error, 1)
	go func() {
		_, err := Resolve(context.Background(), cfg, target)
		done <- err
	}()
	var gc int
	waitFor(t, func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "grandchild.pid"))
		if err != nil {
			return false
		}
		gc, _ = strconv.Atoi(string(b))
		return gc > 0
	})
	pid := onlyPid(t, dir)
	KillAll()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a killed helper answered")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Resolve did not return after KillAll")
	}
	waitFor(t, func() bool { return !processAlive(pid) && !processAlive(gc) })

	waitFor(t, func() bool { return liveCount() == 0 })

	// After KillAll, no helper starts at all.
	cfg2, dir2 := setup(t, map[string]string{"sleep_ms": "20000"})
	if _, err := Resolve(context.Background(), cfg2, target); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("a helper started after KillAll: %v", err)
	}
	if n := len(calls(t, dir2)); n != 0 {
		t.Fatalf("the helper ran %d times after KillAll", n)
	}
}

// TestWaitDelayBoundsALeftoverChild: a helper that answers and exits while
// a child it started still holds stdout is a success, and bd waits at most
// runWaitDelay for the pipe.
func TestWaitDelayBoundsALeftoverChild(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter", "grandchild": "1"})
	prev := runWaitDelay
	runWaitDelay = 300 * time.Millisecond
	t.Cleanup(func() { runWaitDelay = prev })
	start := time.Now()
	tok, err := Resolve(context.Background(), cfg, target)
	if err != nil || tok.Value != "canary-tok-1" {
		t.Fatalf("%q %v", tok.Value, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("waited %s on a leftover child", d)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "grandchild.pid")); err == nil {
		if pid, _ := strconv.Atoi(string(b)); pid > 0 {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	}
}

// TestCallerDeadlineIsReportedAsTheCaller: a caller deadline shorter than
// bd's 30 s is not reported as bd's limit.
func TestCallerDeadlineIsReportedAsTheCaller(t *testing.T) {
	cfg, _ := setup(t, map[string]string{"sleep_ms": "20000"})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := Logout(ctx, cfg, target)
	if err == nil || strings.Contains(err.Error(), "within 30s") || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("got %v", err)
	}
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
// flight runs its own call, and the plain get's answer, early or late, never
// overwrites the refreshed token (the generation fence).
func TestRefreshNeverJoinsAPlainGet(t *testing.T) {
	for name, sleeps := range map[string][2]string{
		"plain answers last":  {"800", "0"},
		"plain answers first": {"300", "900"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, dir := setup(t, map[string]string{"mode": "counter", "sleep_plain_ms": sleeps[0], "sleep_refresh_ms": sleeps[1]})
			plain := make(chan Token, 1)
			go func() {
				tok, _ := Resolve(context.Background(), cfg, target)
				plain <- tok
			}()
			waitFor(t, func() bool { return len(calls(t, dir)) == 1 })
			r := target
			r.Refresh, r.RefusedSHA256 = true, tokenSum("canary-tok-1")
			ref, err := Resolve(context.Background(), cfg, r)
			if err != nil || ref.Value != "canary-tok-2" {
				t.Fatalf("refresh %q %v", ref.Value, err)
			}
			if p := <-plain; p.Value != "canary-tok-1" {
				t.Fatalf("plain got %q", p.Value)
			}
			if n := len(calls(t, dir)); n != 2 {
				t.Fatalf("ran %d times, want 2", n)
			}
			if tok, _ := Resolve(context.Background(), cfg, target); tok.Value != "canary-tok-2" {
				t.Fatalf("cache holds %q after a refresh to canary-tok-2", tok.Value)
			}
		})
	}
}

// TestPlainGetDuringRefreshJoinsIt: a plain get that starts while a refresh
// is minting waits for that refresh instead of asking the helper for the
// token that was just refused.
func TestPlainGetDuringRefreshJoinsIt(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter", "sleep_refresh_ms": "600"})
	r := target
	r.Refresh, r.RefusedSHA256 = true, tokenSum("canary-old")
	refreshed := make(chan Token, 1)
	go func() {
		tok, _ := Resolve(context.Background(), cfg, r)
		refreshed <- tok
	}()
	waitFor(t, func() bool { return len(calls(t, dir)) == 1 })
	tok, err := Resolve(context.Background(), cfg, target)
	if err != nil {
		t.Fatal(err)
	}
	if ref := <-refreshed; tok.Value != ref.Value {
		t.Fatalf("plain %q, refresh %q", tok.Value, ref.Value)
	}
	if n := len(calls(t, dir)); n != 1 {
		t.Fatalf("ran %d times, want 1", n)
	}
}

// TestRefreshUsesANewerCachedToken: a 401 on a token the cache no longer
// holds is answered from the cache without running the helper.
func TestRefreshUsesANewerCachedToken(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter"})
	first, err := Resolve(context.Background(), cfg, target)
	if err != nil {
		t.Fatal(err)
	}
	r := target
	r.Refresh, r.RefusedSHA256 = true, tokenSum("canary-older")
	tok, err := Resolve(context.Background(), cfg, r)
	if err != nil || tok.Value != first.Value {
		t.Fatalf("%q %v", tok.Value, err)
	}
	if n := len(calls(t, dir)); n != 1 {
		t.Fatalf("ran %d times", n)
	}
}

// TestFailedRefreshIsNotRemembered: after a failed refresh, the next 401 on
// the same token asks the helper again.
func TestFailedRefreshIsNotRemembered(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter", "fail_calls": "2"})
	first, err := Resolve(context.Background(), cfg, target)
	if err != nil {
		t.Fatal(err)
	}
	r := target
	r.Refresh, r.RefusedSHA256 = true, tokenSum(first.Value)
	if _, err := Resolve(context.Background(), cfg, r); err == nil {
		t.Fatal("the failing refresh succeeded")
	}
	tok, err := Resolve(context.Background(), cfg, r)
	if err != nil || tok.Value != "canary-tok-3" {
		t.Fatalf("%q %v", tok.Value, err)
	}
	if n := len(calls(t, dir)); n != 3 {
		t.Fatalf("ran %d times", n)
	}
	// Bounded: nothing is kept for a completed refresh.
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for _, e := range cache.m {
		if len(e.refreshes) != 0 || e.latest != nil {
			t.Fatalf("completed refreshes kept: %d", len(e.refreshes))
		}
	}
}

// TestCacheLifetime: a token is reused until its expiry minus 10 s, and for
// 60 s when the helper gives none.
func TestCacheLifetime(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter", "expires_in": "5"})
	for range 2 {
		if _, err := Resolve(context.Background(), cfg, target); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(calls(t, dir)); n != 2 {
		t.Fatalf("a token 5 s from expiry was cached: %d runs", n)
	}

	cfg, dir = setup(t, map[string]string{"mode": "counter", "expires_in": "none"})
	base := time.Now()
	prev := now
	t.Cleanup(func() { now = prev })
	now = func() time.Time { return base }
	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	now = func() time.Time { return base.Add(59 * time.Second) }
	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	if n := len(calls(t, dir)); n != 1 {
		t.Fatalf("within 60 s: %d runs", n)
	}
	now = func() time.Time { return base.Add(61 * time.Second) }
	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	if n := len(calls(t, dir)); n != 2 {
		t.Fatalf("after 60 s: %d runs", n)
	}
}

// TestLookupRequiresAnAbsoluteResult: even if LookPath hands back a relative
// path without exec.ErrDot (GODEBUG=execerrdot=0), it is refused.
func TestLookupRequiresAnAbsoluteResult(t *testing.T) {
	prev := lookPath
	lookPath = func(string) (string, error) { return filepath.Join("rel", "bd-credential-x"), nil }
	t.Cleanup(func() { lookPath = prev })
	if _, err := (Config{Where: "w", Helper: "x"}).Executable(); err == nil || !strings.Contains(err.Error(), "relative path") {
		t.Fatalf("got %v", err)
	}
}

// TestSecretEnvNamesComeFromTheCredentialsFile: the scrub reads every
// client_secret_env in the real credentials file.
func TestSecretEnvNamesComeFromTheCredentialsFile(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter"})
	file := filepath.Join(t.TempDir(), "credentials")
	body := "[other.example.com:443]\nmethod = client_credentials\nclient_secret_env = OTHER_SERVER_SECRET\n"
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_CREDENTIALS_FILE", file)
	t.Setenv("OTHER_SERVER_SECRET", "canary-other-secret")
	t.Setenv("UNRELATED_VAR", "passes")
	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	var unrelated bool
	for _, kv := range calls(t, dir)[0].Env {
		noCanary(t, "helper environment", kv)
		unrelated = unrelated || kv == "UNRELATED_VAR=passes"
	}
	if !unrelated {
		t.Fatal("an unrelated variable was scrubbed")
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
	if err == nil || !strings.Contains(err.Error(), "not logged in to https://api.example.com:443: run `bd auth login https://api.example.com:443`") || strings.Contains(err.Error(), "own login") {
		// bd auth login exists now: the hint names only it.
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

// TestDecodeErrorsNeverEchoAValue: a type error names the member and the
// JSON kind, never the literal.
func TestDecodeErrorsNeverEchoAValue(t *testing.T) {
	for _, raw := range []string{
		`{"apiVersion":"beads.credential/v1","kind":"Credential","access_token":"canary-x","expires_in":1.987654321}`,
		`{"apiVersion":"beads.credential/v1","kind":"Credential","access_token":"canary-x","expires_in":"1987654321"}`,
		`{"apiVersion":"beads.credential/v1","kind":"Credential","access_token":"canary-x","expires_in":-1987654321e300}`,
	} {
		_, err := parseResponse([]byte(raw), APIVersion, time.Now())
		if err == nil || strings.Contains(err.Error(), "1987654321") || strings.Contains(err.Error(), "987654321") {
			t.Fatalf("%s: %v", raw, err)
		}
		noCanary(t, "error", err.Error())
	}
}

// TestRefreshThatReturnsTheSameTokenRunsOnce: when the helper hands the
// refused token back, further 401s on it do not run the helper again.
func TestRefreshThatReturnsTheSameTokenRunsOnce(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"token": "canary-same"})
	if _, err := Resolve(context.Background(), cfg, target); err != nil {
		t.Fatal(err)
	}
	r := target
	r.Refresh, r.RefusedSHA256 = true, tokenSum("canary-same")
	for range 3 {
		// As the provider does: invalidate, then refresh.
		InvalidateIf(cfg, target, "canary-same")
		tok, err := Resolve(context.Background(), cfg, r)
		if err != nil || tok.Value != "canary-same" {
			t.Fatalf("%q %v", tok.Value, err)
		}
	}
	if n := len(calls(t, dir)); n != 2 {
		t.Fatalf("ran %d times, want 2 (one get, one refresh)", n)
	}
	if n := liveCount(); n != 0 {
		t.Fatalf("%d helpers still registered after every run ended", n)
	}
}

// liveCount is how many helpers the KillAll registry holds.
func liveCount() int {
	live.mu.Lock()
	defer live.mu.Unlock()
	return len(live.m)
}

// TestKillAllDoesNotWaitOnAHungStart: a helper whose fork/exec hangs never
// blocks KillAll past its bound, and is killed once its start completes.
func TestKillAllDoesNotWaitOnAHungStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups are unix")
	}
	t.Cleanup(func() {
		live.mu.Lock()
		live.killed = false
		live.mu.Unlock()
	})
	release := make(chan struct{})
	pids := make(chan int, 1)
	prevStart, prevWait := startCmd, killAllStartWait
	startCmd = func(c *exec.Cmd) error {
		<-release
		err := c.Start()
		if err == nil {
			pids <- c.Process.Pid
		}
		return err
	}
	killAllStartWait = 300 * time.Millisecond
	t.Cleanup(func() { startCmd, killAllStartWait = prevStart, prevWait })

	cfg, _ := setup(t, map[string]string{"sleep_ms": "20000"})
	done := make(chan error, 1)
	go func() {
		_, err := Resolve(context.Background(), cfg, target)
		done <- err
	}()
	waitFor(t, func() bool {
		live.mu.Lock()
		defer live.mu.Unlock()
		return live.starting == 1
	})
	start := time.Now()
	KillAll()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("KillAll waited %s behind a hung start", d)
	}
	close(release)
	pid := <-pids
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a helper started during KillAll answered")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the late starter was not killed")
	}
	waitFor(t, func() bool { return !processAlive(pid) })
	waitFor(t, func() bool { return liveCount() == 0 })
}

func TestCacheSeparatesAccountsAndMounts(t *testing.T) {
	cfg, dir := setup(t, map[string]string{"mode": "counter"})
	seen := map[string]string{}
	for pass := 0; pass < 2; pass++ {
		for _, mount := range []string{"/one", "/two"} {
			for _, account := range []string{"alice", "bob"} {
				cfg.Keys["account"] = account
				resource := target
				resource.Resource = resource.Origin + mount
				tok, err := Resolve(t.Context(), cfg, resource)
				if err != nil {
					t.Fatal(err)
				}
				key := mount + account
				if pass == 0 {
					for _, prior := range seen {
						if prior == tok.Value {
							t.Fatal("shared cache entry")
						}
					}
					seen[key] = tok.Value
				} else if tok.Value != seen[key] {
					t.Fatal("lost account or resource isolation")
				}
			}
		}
	}
	if len(calls(t, dir)) != 4 {
		t.Fatal("expected one get per account and mount")
	}
}

func TestMalformedHelperErrors(t *testing.T) {
	for _, fields := range []string{
		`"error":"unsupported_action","supported":null`,
		`"error":"unsupported_action","error_description":null`,
		`"error":"unsupported_version","supported":["beads.credential/v1"],"error_description":null`,
		`"error":"unsupported_action","access_token":"x"`,
		`"error":"unsupported_version"`,
		`"error":"unsupported_version","supported":null`,
		`"error":"unsupported_version","supported":[]`,
		`"error":"unsupported_version","supported":["bad"]`,
		`"error":"unsupported_version","supported":["beads.credential/v2"]`,
	} {
		if _, err := parseResponse([]byte(`{"apiVersion":"beads.credential/v1","kind":"CredentialError",`+fields+"}"), APIVersion, time.Now()); err == nil {
			t.Errorf("accepted %s", fields)
		}
	}
}

func TestProviderDisplayRejectsSecrets(t *testing.T) {
	for _, provider := range []string{`null`, `42`, `{"id":"../bad","name":"Demo"}`, `{"id":"canary","name":"Demo"}`, `{"id":"good","name":"a canary"}`, `{"id":"good","name":"a can\u200bary"}`} {
		for _, subject := range []string{"canary", `can\u200bary`, `name: can\nary`} {
			raw := []byte(`{"apiVersion":"beads.credential/v1","kind":"Credential","access_token":"canary","subject":"` + subject + `","provider":` + provider + `}`)
			r, err := parseResponse(raw, APIVersion, time.Now())
			if err != nil || r.token != "canary" || r.subject != "" || r.provider != (ProviderInfo{}) {
				t.Fatal("unsafe metadata was accepted or changed authentication")
			}
		}
	}
}

// TestOnboardingExtension: a request with Config.Onboarding carries the
// onboarding member and nothing of bd's in config, and every success reply
// to it, logout's included, must echo the request's resource and onboarding
// account exactly. A reply that does not, or a resource echo alone (which a
// helper may send to any request), is refused before bd uses it.
func TestOnboardingExtension(t *testing.T) {
	account := "bd-" + strings.Repeat("ab", 32)
	run := func(t *testing.T, fault string, call func(Config) error) ([]callRecord, error) {
		t.Helper()
		cfg, dir := setup(t, map[string]string{"mode": "onboard", "alpha": account})
		cfg.Onboarding = &Onboarding{Account: account}
		if fault != "" {
			if err := os.WriteFile(filepath.Join(dir, "fault"), []byte(fault), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		err := call(cfg)
		return calls(t, dir), err
	}
	resolve := func(cfg Config) error { _, err := Resolve(context.Background(), cfg, target); return err }
	login := func(cfg Config) error { _, err := Login(context.Background(), cfg, target); return err }
	logout := func(cfg Config) error { _, err := Logout(context.Background(), cfg, target); return err }

	cs, err := run(t, "", resolve)
	if err != nil {
		t.Fatalf("an acknowledged get: %v", err)
	}
	var req map[string]any
	if err := json.Unmarshal(cs[0].Request, &req); err != nil {
		t.Fatal(err)
	}
	if onboarding, _ := req["onboarding"].(map[string]any); len(onboarding) != 1 || onboarding["account"] != account {
		t.Fatalf("request onboarding = %v, want exactly {account: %s}", req["onboarding"], account)
	}
	if config, _ := req["config"].(map[string]any); config["account"] != nil || config["onboarding"] != nil || config["newLogin"] != nil {
		t.Fatalf("bd put its own keys in config: %v", req["config"])
	}
	for _, call := range []func(Config) error{login, logout} {
		if _, err := run(t, "", call); err != nil {
			t.Fatalf("an acknowledged login or logout: %v", err)
		}
	}
	for _, c := range []struct {
		fault string
		call  func(Config) error
	}{
		{"get-missing", resolve}, {"get-wrong", resolve}, {"get-noack", resolve}, {"get-wrongack", resolve},
		{"login-missing", login}, {"login-noack", login}, {"login-wrongack", login},
		{"logout-missing", logout}, {"logout-wrong", logout}, {"logout-noack", logout}, {"logout-wrongack", logout},
	} {
		t.Run(c.fault, func(t *testing.T) {
			_, err := run(t, c.fault, c.call)
			if err == nil || !errors.Is(err, errProtocol) || !strings.Contains(err.Error(), "onboarding acknowledgement") {
				t.Fatalf("a reply without the acknowledgement = %v, want the protocol refusal", err)
			}
			noCanary(t, "the refusal", err.Error())
		})
	}
}
