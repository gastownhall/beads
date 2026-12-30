package remotecache

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// skipIfNoDolt skips the test if the dolt CLI is not installed. Under
// GitHub Actions the test fails instead — CI must install dolt.
//
// (Duplicated inline rather than importing testutil.RequireDoltBinary to avoid
// an import cycle: testutil → doltutil → remotecache.)
func skipIfNoDolt(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("dolt"); err != nil {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("dolt binary missing under GITHUB_ACTIONS: %v — the CI workflow must install dolt", err)
		}
		t.Skipf("dolt CLI not found, skipping integration test: %v", err)
	}
}

// TestEnsureRefusesOptionShapedSSHRemote pins that Ensure refuses an ssh://
// URL whose user name ssh would read as an option before it creates the
// cache entry or runs dolt: a committed config.yaml reaches Ensure through
// routing.* (bd create) and repos.additional (bd repo sync), and Dolt's ssh
// transport would run `ssh -oProxyCommand=<command>@host ...`.
func TestEnsureRefusesOptionShapedSSHRemote(t *testing.T) {
	pwned := filepath.Join(t.TempDir(), "pwned")
	remote := "ssh://-oProxyCommand=touch%20" + strings.ReplaceAll(pwned, "/", "%2F") + "@host/path"
	cache := &Cache{Dir: t.TempDir()}

	_, err := cache.Ensure(context.Background(), remote)

	if err == nil || !strings.Contains(err.Error(), "user name in a remote URL must not start with a dash") {
		t.Fatalf("Ensure(%q) error = %v, want the option-shaped user name refused", remote, err)
	}
	if _, statErr := os.Stat(cache.entryDir(remote)); !os.IsNotExist(statErr) {
		t.Errorf("Ensure created the cache entry for a refused remote (stat err = %v)", statErr)
	}
	if _, statErr := os.Stat(pwned); statErr == nil {
		t.Fatal("the injected ssh ProxyCommand ran")
	}
}

func TestDoltCloneArgs(t *testing.T) {
	t.Setenv("DOLT_REMOTE_USER", "")
	got := doltCloneArgs("https://example.com/repo", "/tmp/clone")
	want := []string{"clone", "https://example.com/repo", "/tmp/clone"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("doltCloneArgs() = %q, want %q", got, want)
	}

	t.Setenv("DOLT_REMOTE_USER", "alice")
	got = doltCloneArgs("https://example.com/repo", "/tmp/clone")
	want = []string{"clone", "--user", "alice", "https://example.com/repo", "/tmp/clone"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("doltCloneArgs() = %q, want %q", got, want)
	}
}

// initDoltRemote creates a file:// dolt remote by initializing a dolt repo,
// adding a file:// remote, and pushing to it. Returns the file:// URL that
// can be used with dolt clone.
func initDoltRemote(t *testing.T, dir string) string {
	t.Helper()

	// Create the "source" repo that we'll push from
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		t.Fatal(err)
	}

	// dolt init
	cmd := exec.Command("dolt", "init", "--name", "test", "--email", "test@test.com")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt init failed: %v\n%s", err, out)
	}

	// Create a table so there's data to clone
	cmd = exec.Command("dolt", "sql", "-q", "CREATE TABLE test_table (id INT PRIMARY KEY, name VARCHAR(100))")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create table failed: %v\n%s", err, out)
	}

	cmd = exec.Command("dolt", "add", ".")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt add failed: %v\n%s", err, out)
	}

	cmd = exec.Command("dolt", "commit", "-m", "init")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt commit failed: %v\n%s", err, out)
	}

	// Create the remote directory and add it as a file:// remote
	remoteDir := filepath.Join(dir, "remote-storage")
	if err := os.MkdirAll(remoteDir, 0o750); err != nil {
		t.Fatal(err)
	}
	remoteURL := "file://" + remoteDir

	cmd = exec.Command("dolt", "remote", "add", "origin", remoteURL)
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt remote add failed: %v\n%s", err, out)
	}

	// Push to create the remote storage
	cmd = exec.Command("dolt", "push", "origin", "main")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt push failed: %v\n%s", err, out)
	}

	return remoteURL
}

func TestEnsureColdStart(t *testing.T) {
	skipIfNoDolt(t)
	ctx := context.Background()

	tmpDir := t.TempDir()
	remoteURL := initDoltRemote(t, filepath.Join(tmpDir, "remote"))

	cache := &Cache{Dir: filepath.Join(tmpDir, "cache")}
	entryDir, err := cache.Ensure(ctx, remoteURL)
	if err != nil {
		t.Fatalf("Ensure (cold) failed: %v", err)
	}

	// Verify the clone exists
	target := cache.cloneTarget(remoteURL)
	if !cache.doltExists(target) {
		t.Errorf("expected .dolt directory at %s", target)
	}

	// Verify metadata was written
	meta := cache.readMeta(remoteURL)
	if meta.RemoteURL != remoteURL {
		t.Errorf("meta.RemoteURL = %q, want %q", meta.RemoteURL, remoteURL)
	}
	if meta.LastPull == 0 {
		t.Error("meta.LastPull should be set after Ensure")
	}

	// Entry dir should be the parent of the clone target
	if entryDir != cache.entryDir(remoteURL) {
		t.Errorf("entryDir = %q, want %q", entryDir, cache.entryDir(remoteURL))
	}
}

func TestEnsureWarmStart(t *testing.T) {
	skipIfNoDolt(t)
	ctx := context.Background()

	tmpDir := t.TempDir()
	remoteURL := initDoltRemote(t, filepath.Join(tmpDir, "remote"))

	cache := &Cache{Dir: filepath.Join(tmpDir, "cache")}

	// Cold start
	if _, err := cache.Ensure(ctx, remoteURL); err != nil {
		t.Fatalf("Ensure (cold) failed: %v", err)
	}

	firstMeta := cache.readMeta(remoteURL)

	// Warm start (should pull, not clone)
	if _, err := cache.Ensure(ctx, remoteURL); err != nil {
		t.Fatalf("Ensure (warm) failed: %v", err)
	}

	secondMeta := cache.readMeta(remoteURL)
	if secondMeta.LastPull <= firstMeta.LastPull {
		t.Error("LastPull should update on warm start")
	}
}

func TestEvict(t *testing.T) {
	skipIfNoDolt(t)
	ctx := context.Background()

	tmpDir := t.TempDir()
	remoteURL := initDoltRemote(t, filepath.Join(tmpDir, "remote"))

	cache := &Cache{Dir: filepath.Join(tmpDir, "cache")}
	if _, err := cache.Ensure(ctx, remoteURL); err != nil {
		t.Fatalf("Ensure failed: %v", err)
	}

	// Verify cache exists
	if !cache.doltExists(cache.cloneTarget(remoteURL)) {
		t.Fatal("expected cache entry to exist before eviction")
	}

	// Evict
	if err := cache.Evict(remoteURL); err != nil {
		t.Fatalf("Evict failed: %v", err)
	}

	// Verify gone
	if cache.doltExists(cache.cloneTarget(remoteURL)) {
		t.Error("expected cache entry to be gone after eviction")
	}
}

func TestPush(t *testing.T) {
	skipIfNoDolt(t)
	ctx := context.Background()

	tmpDir := t.TempDir()
	remoteURL := initDoltRemote(t, filepath.Join(tmpDir, "remote"))

	cache := &Cache{Dir: filepath.Join(tmpDir, "cache")}

	// Clone the remote
	if _, err := cache.Ensure(ctx, remoteURL); err != nil {
		t.Fatalf("Ensure failed: %v", err)
	}

	// Make a local change in the cached clone
	target := cache.cloneTarget(remoteURL)
	cmd := exec.Command("dolt", "sql", "-q", "INSERT INTO test_table VALUES (1, 'pushed')")
	cmd.Dir = target
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("insert failed: %v\n%s", err, out)
	}

	cmd = exec.Command("dolt", "add", ".")
	cmd.Dir = target
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt add failed: %v\n%s", err, out)
	}

	cmd = exec.Command("dolt", "commit", "-m", "add row")
	cmd.Dir = target
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt commit failed: %v\n%s", err, out)
	}

	// Push back to remote
	if err := cache.Push(ctx, remoteURL); err != nil {
		t.Fatalf("Push failed: %v", err)
	}

	// Verify push timestamp was recorded
	meta := cache.readMeta(remoteURL)
	if meta.LastPush == 0 {
		t.Error("meta.LastPush should be set after Push")
	}

	// Verify the data made it to the remote by cloning into a fresh dir
	verifyDir := filepath.Join(tmpDir, "verify")
	cmd = exec.Command("dolt", "clone", remoteURL, verifyDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("verification clone failed: %v\n%s", err, out)
	}

	cmd = exec.Command("dolt", "sql", "-q", "SELECT name FROM test_table WHERE id = 1", "-r", "csv")
	cmd.Dir = verifyDir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("verification query failed: %v", err)
	}
	if !strings.Contains(string(out), "pushed") {
		t.Errorf("expected 'pushed' in verification output, got: %s", out)
	}
}

func TestEnsureFreshFor(t *testing.T) {
	skipIfNoDolt(t)
	ctx := context.Background()

	tmpDir := t.TempDir()
	remoteURL := initDoltRemote(t, filepath.Join(tmpDir, "remote"))

	cache := &Cache{
		Dir:      filepath.Join(tmpDir, "cache"),
		FreshFor: 1 * time.Hour, // very long TTL so second call skips pull
	}

	// Cold start (always clones)
	if _, err := cache.Ensure(ctx, remoteURL); err != nil {
		t.Fatalf("Ensure (cold) failed: %v", err)
	}

	firstMeta := cache.readMeta(remoteURL)

	// Second call should skip pull because of FreshFor
	if _, err := cache.Ensure(ctx, remoteURL); err != nil {
		t.Fatalf("Ensure (warm, fresh) failed: %v", err)
	}

	secondMeta := cache.readMeta(remoteURL)
	if secondMeta.LastPull != firstMeta.LastPull {
		t.Error("LastPull should NOT update when cache is still fresh")
	}

	// With FreshFor=0, should always pull
	cache.FreshFor = 0
	if _, err := cache.Ensure(ctx, remoteURL); err != nil {
		t.Fatalf("Ensure (warm, FreshFor=0) failed: %v", err)
	}

	thirdMeta := cache.readMeta(remoteURL)
	if thirdMeta.LastPull <= firstMeta.LastPull {
		t.Error("LastPull should update when FreshFor=0")
	}
}

func TestDefaultCache(t *testing.T) {
	cache, err := DefaultCache()
	if err != nil {
		t.Fatalf("DefaultCache failed: %v", err)
	}
	if cache.Dir == "" {
		t.Error("cache.Dir should not be empty")
	}
	// Should end with beads/remotes
	if filepath.Base(filepath.Dir(cache.Dir)) != "beads" || filepath.Base(cache.Dir) != "remotes" {
		t.Errorf("unexpected cache dir: %s", cache.Dir)
	}
}

// TestCacheErrorsNameTheRemoteWithoutCredentials pins that the cache's errors
// name the remote as doltremote.Redact spells it: the error for a URL with
// credentials is exactly the error for the same URL without them.
func TestCacheErrorsNameTheRemoteWithoutCredentials(t *testing.T) {
	const credential = "cred-4b1e-not-real"
	const with = "https://x-access-token:" + credential + "@example.com/org/repo"
	const without = "https://example.com/org/repo"
	cache := &Cache{Dir: t.TempDir()}
	for name, op := range map[string]func(url string) error{
		"Push": func(url string) error { return cache.Push(context.Background(), url) },
		"OpenStore": func(url string) error {
			_, err := cache.OpenStore(context.Background(), url, nil)
			return err
		},
	} {
		errWith, errWithout := op(with), op(without)
		if errWith == nil || errWithout == nil {
			t.Fatalf("%s with no cached clone = %v, %v; want errors", name, errWith, errWithout)
		}
		if strings.Contains(errWith.Error(), credential) || errWith.Error() != errWithout.Error() {
			t.Errorf("%s error for a URL with credentials = %q, want %q", name, errWith, errWithout)
		}
	}
}
