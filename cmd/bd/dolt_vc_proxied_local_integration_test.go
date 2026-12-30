//go:build cgo && unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/uow"
)

// Managed-local lane tests for Dolt sync over the proxied provider: `bd dolt
// push|pull`, `bd dolt remote add|list`, `bd sync` and auto-push on a
// workspace whose Dolt server bd runs itself (gastownhall/beads#7913). Every
// workspace pushes to a bare git repository on the local filesystem
// (file://<dir>/remote.git, which Dolt treats as a git remote), and every
// proxy root is shut down in cleanup.

// newProxiedGitRemote is a bare git repository with one commit on main, the
// shape of a project's git remote before any Dolt data lands on it, as a
// file:// URL.
func newProxiedGitRemote(t *testing.T) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "remote.git")
	runGitForBootstrapTest(t, "", "init", "--bare", "-b", "main", bare)
	seed := t.TempDir()
	initGitRepoAt(t, seed)
	runGitForBootstrapTest(t, seed, "branch", "-M", "main")
	runGitForBootstrapTest(t, seed, "commit", "--allow-empty", "-m", "init")
	runGitForBootstrapTest(t, seed, "push", "file://"+bare, "main")
	return "file://" + bare
}

// joinManagedLocalClone makes workspace B, a second clone of workspace a's
// project that syncs with remoteURL: a git clone of a's repository (its tracked
// .beads/metadata.json and config.yaml) plus a Dolt clone of the remote into
// the proxied root under the database name metadata.json names. It also
// carries the two machine-local files a joined workspace has and a git clone
// does not: the proxied sidecar (managed-local, so it names no server) and
// the version witness (.local_version, without which the legacy-workspace
// guard refuses a .beads/dolt that holds data).
//
// It sets B up by hand rather than with `bd bootstrap`, so these tests
// exercise sync alone; TestManagedLocalProxiedBootstrapJoiningClone covers
// bootstrap.
func joinManagedLocalClone(t *testing.T, a proxiedProject, remoteURL string) proxiedProject {
	t.Helper()
	dir := t.TempDir()
	runGitForBootstrapTest(t, "", "clone", "-q", a.dir, dir)
	for _, kv := range [][2]string{{"user.email", "test@test.com"}, {"user.name", "Test"}, {"core.hooksPath", ".git/hooks"}} {
		runGitForBootstrapTest(t, dir, "config", kv[0], kv[1])
	}
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.Chmod(beadsDir, 0o700); err != nil {
		t.Fatalf("chmod %s: %v", beadsDir, err)
	}
	root := filepath.Join(beadsDir, "dolt")
	t.Cleanup(func() {
		if err := proxy.Shutdown(root); err != nil {
			t.Logf("proxy.Shutdown(%s): %v", root, err)
		}
	})
	shutdownProxyOnInterrupt(t, root)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", root, err)
	}
	clone := exec.Command("dolt", "clone", remoteURL, a.database)
	clone.Dir = root
	clone.Env = bdProxiedEnv(dir)
	if out, err := clone.CombinedOutput(); err != nil {
		t.Fatalf("dolt clone %s: %v\n%s", remoteURL, err, out)
	}
	for _, name := range []string{configfile.ProxiedServerClientInfoFileName, localVersionFile} {
		body, err := os.ReadFile(filepath.Join(a.beadsDir, name))
		if err != nil {
			t.Fatalf("read %s of the source workspace: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(beadsDir, name), body, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return proxiedProject{dir: dir, beadsDir: beadsDir, proxyRoot: root, database: a.database, prefix: a.prefix}
}

// bdManagedLocalRun runs bd in p and returns stdout, stderr and the exit code,
// failing the test only when bd could not be run at all.
func bdManagedLocalRun(t *testing.T, bd string, p proxiedProject, args ...string) (string, string, int) {
	t.Helper()
	stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, args...)
	if err == nil {
		return stdout, stderr, 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("bd %s could not run: %v", strings.Join(args, " "), err)
	}
	return stdout, stderr, exitErr.ExitCode()
}

// bdManagedLocalOK runs bd in p and fails the test unless it exits 0.
func bdManagedLocalOK(t *testing.T, bd string, p proxiedProject, args ...string) string {
	t.Helper()
	stdout, stderr, code := bdManagedLocalRun(t, bd, p, args...)
	if code != 0 {
		t.Fatalf("bd %s exited %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), code, stdout, stderr)
	}
	return stdout
}

// proxiedQuery runs one single-value query against p's database through its
// proxy, starting the proxy first when it has idled out, and returns the
// value as text.
func proxiedQuery(t *testing.T, bd string, p proxiedProject, query string, args ...any) string {
	t.Helper()
	if pf := readManagedProxyPidFile(t, p); pf == nil || !processAlive(pf.Pid) {
		bdManagedLocalOK(t, bd, p, "list", "--json")
	}
	db := openProxiedDB(t, p)
	defer func() { _ = db.Close() }()
	var v string
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&v); err != nil {
		t.Fatalf("%s in %s: %v", query, p.dir, err)
	}
	return v
}

func proxiedIsBlocked(t *testing.T, bd string, p proxiedProject, id string) string {
	t.Helper()
	return proxiedQuery(t, bd, p, "SELECT is_blocked FROM issues WHERE id = ?", id)
}

func proxiedHead(t *testing.T, bd string, p proxiedProject) string {
	t.Helper()
	return proxiedQuery(t, bd, p, "SELECT DOLT_HASHOF('HEAD')")
}

// proxiedReadyIDs is what `bd ready --json` lists in p.
func proxiedReadyIDs(t *testing.T, bd string, p proxiedProject) []string {
	t.Helper()
	out := bdManagedLocalOK(t, bd, p, "ready", "--json", "--limit", "0")
	var issues []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(out), &issues); err != nil {
		t.Fatalf("bd ready --json: %v\n%s", err, out)
	}
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	return ids
}

// settleGitRemote waits out Dolt's git-remote read TTL. A git-backed remote's
// blobstore skips its git fetch within about a second of its last sync
// (GitBlobstore's defaultSyncForReadTTL, the blind spot VerifyPullLanded
// documents), so a fetch that follows the other clone's push that closely can
// read the remote as it was. Users meet that window as "pull again"; a test
// that asserts what one pull merges has to step past it.
func settleGitRemote() { time.Sleep(1200 * time.Millisecond) }

// TestManagedLocalProxiedDoltSync is the two-clone family on one pair of
// workspaces, A and B, syncing through one bare git remote. Its subtests run
// in order and build on each other's state, so the pair is set up once.
func TestManagedLocalProxiedDoltSync(t *testing.T) {
	requireManagedLocalProxiedEnv(t)
	bd := buildEmbeddedBD(t)
	ctx := context.Background()
	remoteURL := newProxiedGitRemote(t)
	a := bdManagedLocalInit(t, bd, "dsa", 5*time.Minute)

	// The honored no-remote answers (exit 0 and the guidance), then the
	// remote add and list on the server.
	t.Run("no remote, then remote add and list", func(t *testing.T) {
		if out := bdManagedLocalOK(t, bd, a, "dolt", "push"); !strings.Contains(out, "No remote is configured") {
			t.Fatalf("bd dolt push with no remote:\n%s", out)
		}
		if out := bdManagedLocalOK(t, bd, a, "--json", "sync"); !strings.Contains(out, `"status": "no-remote"`) {
			t.Fatalf("bd sync --json with no remote:\n%s", out)
		}
		if out := strings.TrimSpace(bdManagedLocalOK(t, bd, a, "--json", "dolt", "remote", "list")); out != "[]" {
			t.Fatalf("bd dolt remote list --json with no remote = %s", out)
		}
		if out := bdManagedLocalOK(t, bd, a, "dolt", "remote", "add", "origin", remoteURL); !strings.Contains(out, `Added remote "origin"`) {
			t.Fatalf("bd dolt remote add:\n%s", out)
		}
		var remotes []doltRemoteListJSON
		out := bdManagedLocalOK(t, bd, a, "--json", "dolt", "remote", "list")
		if err := json.Unmarshal([]byte(out), &remotes); err != nil || len(remotes) != 1 || remotes[0].Name != "origin" ||
			!strings.HasSuffix(remotes[0].URL, strings.TrimPrefix(remoteURL, "file://")) {
			t.Fatalf("bd dolt remote list --json after the add = %s (%v)", out, err)
		}
		if yaml, err := os.ReadFile(filepath.Join(a.beadsDir, "config.yaml")); err != nil || !strings.Contains(string(yaml), remoteURL) {
			t.Fatalf("remote add origin did not record sync.remote: %v\n%s", err, yaml)
		}
	})

	// Three blocker/blocked pairs, one per merge case below. X2 starts closed.
	x1 := bdProxiedCreateSilent(t, bd, a.dir, "X1 blocker")
	y1 := bdProxiedCreateSilent(t, bd, a.dir, "Y1 blocked")
	x2 := bdProxiedCreateSilent(t, bd, a.dir, "X2 blocker")
	y2 := bdProxiedCreateSilent(t, bd, a.dir, "Y2 blocked")
	x3 := bdProxiedCreateSilent(t, bd, a.dir, "X3 blocker")
	y3 := bdProxiedCreateSilent(t, bd, a.dir, "Y3 blocked")
	bdManagedLocalOK(t, bd, a, "close", x2)
	if out := bdManagedLocalOK(t, bd, a, "dolt", "push"); !strings.Contains(out, "Push complete.") {
		t.Fatalf("first push:\n%s", out)
	}
	b := joinManagedLocalClone(t, a, remoteURL)
	if got := proxiedQuery(t, bd, b, "SELECT title FROM issues WHERE id = ?", y1); got != "Y1 blocked" {
		t.Fatalf("B's clone does not hold A's issues: %q", got)
	}

	// Blocking changes ONLY through the merge: each side writes
	// is_blocked against the blocker as it saw it, and only the post-merge
	// recompute makes the merged graph's answer true.
	t.Run("pull recomputes a blocker closed on the other side", func(t *testing.T) {
		bdManagedLocalOK(t, bd, a, "close", x1)
		bdManagedLocalOK(t, bd, a, "dolt", "push")
		bdManagedLocalOK(t, bd, b, "dep", "add", y1, x1)
		if got := proxiedIsBlocked(t, bd, b, y1); got != "1" {
			t.Fatalf("B wrote Y1.is_blocked = %s against the X1 it saw open, want 1", got)
		}
		settleGitRemote()
		if out := bdManagedLocalOK(t, bd, b, "dolt", "pull"); !strings.Contains(out, "Pull complete.") {
			t.Fatalf("bd dolt pull:\n%s", out)
		}
		if got := proxiedIsBlocked(t, bd, b, y1); got != "0" {
			t.Fatalf("after the merge Y1.is_blocked = %s, want 0 (X1 is closed)", got)
		}
		if ids := proxiedReadyIDs(t, bd, b); !slices.Contains(ids, y1) {
			t.Fatalf("bd ready does not list %s after the merge: %v", y1, ids)
		}
	})

	t.Run("pull recomputes a blocker reopened on the other side", func(t *testing.T) {
		bdManagedLocalOK(t, bd, b, "reopen", x2)
		bdManagedLocalOK(t, bd, b, "dolt", "push")
		bdManagedLocalOK(t, bd, a, "dep", "add", y2, x2)
		if got := proxiedIsBlocked(t, bd, a, y2); got != "0" {
			t.Fatalf("A wrote Y2.is_blocked = %s against the X2 it saw closed, want 0", got)
		}
		settleGitRemote()
		bdManagedLocalOK(t, bd, a, "dolt", "pull")
		if got := proxiedIsBlocked(t, bd, a, y2); got != "1" {
			t.Fatalf("after the merge Y2.is_blocked = %s, want 1 (X2 is open again)", got)
		}
		if ids := proxiedReadyIDs(t, bd, a); slices.Contains(ids, y2) {
			t.Fatalf("bd ready lists the blocked %s after the merge: %v", y2, ids)
		}
	})

	t.Run("sync merges, recomputes and pushes", func(t *testing.T) {
		bdManagedLocalOK(t, bd, a, "close", x3)
		settleGitRemote()
		if out := bdManagedLocalOK(t, bd, a, "--json", "sync"); !strings.Contains(out, `"status": "ok"`) {
			t.Fatalf("A's bd sync:\n%s", out)
		}
		bdManagedLocalOK(t, bd, b, "dep", "add", y3, x3)
		settleGitRemote()
		var out syncOutcome
		raw := bdManagedLocalOK(t, bd, b, "--json", "sync")
		if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Status != syncStatusOK || !out.Pushed {
			t.Fatalf("B's bd sync --json = %s (%v), want status ok and pushed", raw, err)
		}
		if got := proxiedIsBlocked(t, bd, b, y3); got != "0" {
			t.Fatalf("after sync Y3.is_blocked = %s, want 0 (X3 is closed)", got)
		}
		if ids := proxiedReadyIDs(t, bd, b); !slices.Contains(ids, y3) {
			t.Fatalf("bd ready does not list %s after sync: %v", y3, ids)
		}
		settleGitRemote()
		bdManagedLocalOK(t, bd, a, "dolt", "pull")
	})

	t.Run("push race", func(t *testing.T) {
		bdProxiedCreateSilent(t, bd, b.dir, "B unpushed")
		bdProxiedCreateSilent(t, bd, a.dir, "A wins the race")
		bdManagedLocalOK(t, bd, a, "dolt", "push")
		settleGitRemote()
		_, stderr, code := bdManagedLocalRun(t, bd, b, "dolt", "push")
		if code != 1 {
			t.Fatalf("B's push after A's exited %d, want 1\n%s", code, stderr)
		}
		if !isPushRaceErr(errors.New(stderr)) {
			t.Fatalf("B's push failure is not classified as a push race:\n%s", stderr)
		}
		if strings.Contains(stderr, "Note: the transfer ran") {
			t.Fatalf("a push race got the credentials note:\n%s", stderr)
		}
	})

	// The real proxied loop for B, in-process, with A pushing just before
	// B's first push: the loop must re-pull, recompute and push.
	t.Run("sync loop retries a push race", func(t *testing.T) {
		t.Setenv("HOME", b.dir)
		proxiedQuery(t, bd, b, "SELECT 1") // the proxy is up
		provider, err := newProxiedServerUOWProvider(ctx, b.beadsDir, "")
		if err != nil {
			t.Fatalf("open B's provider in-process: %v", err)
		}
		t.Cleanup(func() { _ = provider.Close(ctx) })
		mp, ok := provider.(uow.MaintenanceProvider)
		if !ok {
			t.Fatalf("provider %T has no maintenance seam", provider)
		}
		st := newProxiedRemoteStore(mp, b.beadsDir)
		racedBy := func(ops syncOps, title string) syncOps {
			push, raced := ops.push, false
			ops.push = func(ctx context.Context) error {
				if !raced {
					raced = true
					bdProxiedCreateSilent(t, bd, a.dir, title)
					settleGitRemote()
					bdManagedLocalOK(t, bd, a, "dolt", "push")
					settleGitRemote()
				}
				return push(ctx)
			}
			return ops
		}

		out, err := runSyncLoop(ctx, racedBy(proxiedSyncOps(st, "", false), "A races attempt 1"), 3)
		if err != nil || out.Status != syncStatusOK || out.Attempts != 2 || !out.Pushed {
			t.Fatalf("runSyncLoop = %+v, %v; want status ok after 2 attempts", out, err)
		}
		if len(out.Transients) != 1 || out.Transients[0].Kind != syncTransientPushRace {
			t.Fatalf("transients = %+v, want one push-race", out.Transients)
		}

		settleGitRemote()
		bdManagedLocalOK(t, bd, a, "dolt", "pull")
		bdProxiedCreateSilent(t, bd, b.dir, "B unpushed again")
		out, err = runSyncLoop(ctx, racedBy(proxiedSyncOps(st, "", false), "A races the only attempt"), 1)
		if err != nil || out.Status != syncStatusRetriesExhausted || out.Pushed {
			t.Fatalf("runSyncLoop with one attempt = %+v, %v; want retries-exhausted", out, err)
		}
	})

	// A conflict the auto-resolver declines (a non-memory config key edited
	// differently on both sides) rolls the pull back.
	t.Run("declined conflict rolls back", func(t *testing.T) {
		settleGitRemote()
		bdManagedLocalOK(t, bd, b, "dolt", "pull")
		bdManagedLocalOK(t, bd, b, "dolt", "push")
		settleGitRemote()
		bdManagedLocalOK(t, bd, a, "dolt", "pull")
		bdManagedLocalOK(t, bd, a, "sql", "INSERT INTO config (`key`, value) VALUES ('test.conflict', 'base')")
		bdManagedLocalOK(t, bd, a, "dolt", "push")
		settleGitRemote()
		bdManagedLocalOK(t, bd, b, "dolt", "pull")
		bdManagedLocalOK(t, bd, a, "sql", "UPDATE config SET value = 'from-a' WHERE `key` = 'test.conflict'")
		bdManagedLocalOK(t, bd, a, "dolt", "push")
		bdManagedLocalOK(t, bd, b, "sql", "UPDATE config SET value = 'from-b' WHERE `key` = 'test.conflict'")
		settleGitRemote()

		head := proxiedHead(t, bd, b)
		stdout, stderr, code := bdManagedLocalRun(t, bd, b, "dolt", "pull")
		if code != 1 {
			t.Fatalf("conflicted bd dolt pull exited %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		for _, want := range []string{"merge conflicts in config", "bd dolt stop", "dolt conflicts resolve"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("conflicted pull's stderr is missing %q:\n%s", want, stderr)
			}
		}
		if got := proxiedHead(t, bd, b); got != head {
			t.Errorf("HEAD moved from %s to %s across a rolled-back pull", head, got)
		}
		if got := proxiedQuery(t, bd, b, "SELECT COUNT(*) FROM dolt_conflicts"); got != "0" {
			t.Errorf("dolt_conflicts holds %s rows after the rollback, want 0", got)
		}
		if got := proxiedQuery(t, bd, b, "SELECT value FROM config WHERE `key` = 'test.conflict'"); got != "from-b" {
			t.Errorf("B's own value = %q after the rollback, want from-b", got)
		}
		if _, _, code := bdManagedLocalRun(t, bd, b, "sync"); code != ExitSyncConflict {
			t.Errorf("bd sync on the conflict exited %d, want %d", code, ExitSyncConflict)
		}
		// Converge, so the schema case below starts from a clean merge.
		bdManagedLocalOK(t, bd, b, "sql", "UPDATE config SET value = 'from-a' WHERE `key` = 'test.conflict'")
		bdManagedLocalOK(t, bd, b, "dolt", "pull")
	})

	// A remote another clone migrated past this database (here: a newer bd's
	// migration row) is refused before the merge, and nothing changes. A is
	// the migrator; it is not opened again afterwards.
	t.Run("schema guard refuses a migrated remote", func(t *testing.T) {
		local, err := strconv.Atoi(proxiedQuery(t, bd, b, "SELECT MAX(version) FROM schema_migrations"))
		if err != nil {
			t.Fatal(err)
		}
		bdManagedLocalOK(t, bd, a, "dolt", "stop")
		dbDir := filepath.Join(a.proxyRoot, a.database)
		for _, args := range [][]string{
			{"sql", "-q", fmt.Sprintf("INSERT INTO schema_migrations (version, content_hash) VALUES (%d, REPEAT('a', 64))", local+1)},
			{"commit", "-am", "a newer bd's migration", "--author", "Test <test@test.com>"},
			{"push", "origin", "main"},
		} {
			cmd := exec.Command("dolt", args...)
			cmd.Dir = dbDir
			cmd.Env = bdProxiedEnv(a.dir)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("dolt %s in %s: %v\n%s", strings.Join(args, " "), dbDir, err, out)
			}
		}

		head := proxiedHead(t, bd, b)
		settleGitRemote()
		_, stderr, code := bdManagedLocalRun(t, bd, b, "dolt", "pull")
		if code != 1 {
			t.Fatalf("pull of a migrated remote exited %d, want 1\n%s", code, stderr)
		}
		want := fmt.Sprintf("pull refused, nothing was merged: the remote was migrated by a newer bd (v%d", local+1)
		if !strings.Contains(stderr, want) {
			t.Fatalf("refusal is missing %q:\n%s", want, stderr)
		}
		if got := proxiedHead(t, bd, b); got != head {
			t.Errorf("HEAD moved from %s to %s across the refused pull", head, got)
		}
		if got := proxiedQuery(t, bd, b, "SELECT MAX(version) FROM schema_migrations"); got != strconv.Itoa(local) {
			t.Errorf("B's schema_migrations is at v%s after the refused pull, want v%d", got, local)
		}
	})
}

// TestManagedLocalProxiedDoltAutoPush: dolt.auto-push=true in config.yaml makes
// a managed-local workspace's write publish to its remote, through the proxied
// post-run; without it nothing is pushed (the opt-in default).
func TestManagedLocalProxiedDoltAutoPush(t *testing.T) {
	requireManagedLocalProxiedEnv(t)
	bd := buildEmbeddedBD(t)
	remoteURL := newProxiedGitRemote(t)
	p := bdManagedLocalInit(t, bd, "dap", 5*time.Minute)
	bdManagedLocalOK(t, bd, p, "dolt", "remote", "add", "origin", remoteURL)
	bdManagedLocalOK(t, bd, p, "dolt", "push")

	dataRef := func() string {
		t.Helper()
		out, err := gitCommand("ls-remote", remoteURL, "refs/dolt/data").CombinedOutput()
		if err != nil {
			t.Fatalf("git ls-remote %s: %v\n%s", remoteURL, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	pushed := dataRef()
	if pushed == "" {
		t.Fatal("bd dolt push did not publish refs/dolt/data")
	}

	bdProxiedCreateSilent(t, bd, p.dir, "not auto-pushed")
	if got := dataRef(); got != pushed {
		t.Fatalf("a write without dolt.auto-push moved refs/dolt/data: %s -> %s", pushed, got)
	}

	f, err := os.OpenFile(filepath.Join(p.beadsDir, "config.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\ndolt:\n  auto-push: true\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	bdProxiedCreateSilent(t, bd, p.dir, "auto-pushed")
	if got := dataRef(); got == pushed {
		t.Fatalf("a write with dolt.auto-push=true left refs/dolt/data at %s", got)
	}
}
