//go:build cgo

package main

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/procid"
	"github.com/steveyegge/beads/internal/storage/dbproxy/pidfile"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
)

// `bd serve` against a SERVER-MODE workspace — `bd init --server` pointed at a
// dolt sql-server this process did not start and does not own.
//
// That topology is the reason this file exists rather than another case in the
// proxied test: a server-mode workspace has no proxied-server sidecar to read a
// provider out of, so PersistentPreRunE builds a DoltStore and no unit-of-work
// provider at all. Everything the HTTP surface answers here is answered through
// a provider serve built itself, from the workspace's Dolt connection settings.

// serverModeProject is a `bd init --server` workspace pointed at the shared
// test Dolt container.
type serverModeProject struct {
	dir      string
	beadsDir string
	database string
	env      []string
}

// extraInitArgs are appended to the `bd init --server` command line.
func newServerModeProject(t *testing.T, bd, prefix string, extraInitArgs ...string) serverModeProject {
	t.Helper()
	// The shared container IS an externally-managed dolt sql-server: nothing
	// about it is proxied. The gate env var is named for the suite that
	// introduced it, not for the topology.
	port := requireSharedProxiedServer(t)

	dir := t.TempDir()
	initGitRepoAt(t, dir)
	beadsDir := filepath.Join(dir, ".beads")
	database := uniqueProxiedDatabase()
	env := bdEnv(dir)

	// serve fronts the server through a proxy child of its own; without this
	// the child outlives the test by its idle timeout.
	proxyRoot := filepath.Join(beadsDir, "dolt")
	t.Cleanup(func() {
		if err := proxy.Shutdown(proxyRoot); err != nil {
			t.Logf("proxy.Shutdown(%s): %v", proxyRoot, err)
		}
	})

	cmd := exec.Command(bd, "init", "--quiet", "--server",
		"--server-host", "127.0.0.1",
		"--server-port", strconv.Itoa(port),
		"--database", database,
		"--prefix", prefix,
		"--non-interactive", "--skip-agents", "--skip-hooks")
	cmd.Args = append(cmd.Args, extraInitArgs...)
	cmd.Dir = dir
	cmd.Env = env
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd init --server failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	return serverModeProject{dir: dir, beadsDir: beadsDir, database: database, env: env}
}

func (p serverModeProject) run(t *testing.T, bd string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bd, args...)
	cmd.Dir = p.dir
	cmd.Env = p.env
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd %s failed: %v\nstdout:\n%s\nstderr:\n%s",
			strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func TestServerModeServe(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)
	p := newServerModeProject(t, bd, "srvm")

	issue := strings.TrimSpace(p.run(t, bd, "create", "--silent", "server mode work"))
	if issue == "" {
		t.Fatal("bd create returned no issue id")
	}

	sp := startServe(t, bd, p.dir, p.env)

	startup := sp.awaitLogLine(t, "event=startup")
	// The mode label is what tells an operator which topology this process
	// attached to, and a server-mode workspace's Dolt server is external to it
	// even when Beads is what started it — serve fronts one, never spawns one.
	for _, want := range []string{`mode="server (external dolt)"`, "database=" + p.database, "beads_dir=" + p.beadsDir} {
		if !strings.Contains(startup, want) {
			t.Errorf("startup line is missing %q:\n%s", want, startup)
		}
	}

	// Pool limits are optional on the provider interface, and the server says so
	// out loud when they cannot be applied. This mode must not be the one where
	// that fires: an unbounded request burst against a SHARED dolt sql-server
	// spends somebody else's max_connections budget.
	limits := sp.awaitLogLine(t, "event=limits")
	if !strings.Contains(limits, "pool_max_open=") {
		t.Errorf("limits line is missing the pool cap:\n%s", limits)
	}
	if strings.Contains(sp.stderr.String(), "pool_limits_unavailable") {
		t.Errorf("the provider built for a server-mode workspace does not take pool limits:\n%s", sp.stderr.String())
	}

	t.Run("healthz", func(t *testing.T) {
		status, body, header := sp.get(t, "/healthz")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		if body["status"] != "ok" {
			t.Errorf("body = %v", body)
		}
		if got := header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
	})

	t.Run("context", func(t *testing.T) {
		status, body, _ := sp.get(t, "/v0/beads/context")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		if body["dolt_mode"] != "server" {
			t.Errorf("dolt_mode = %v, want server", body["dolt_mode"])
		}
		if body["database"] != p.database {
			t.Errorf("database = %v, want %q", body["database"], p.database)
		}
		if body["api_version"] != "v0" {
			t.Errorf("api_version = %v, want v0", body["api_version"])
		}
		// Same build, same handlers: what a mode changes is where the data
		// lives, never what the handshake advertises. This is LITERALLY the same
		// assertion the proxied path makes — if the two ever have to be written
		// differently, a mode has started changing the contract and that is the
		// bug.
		assertServedCapabilities(t, body)
	})

	t.Run("a read operation answers from the server-mode database", func(t *testing.T) {
		status, body, header := sp.get(t, "/v0/beads/ready")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200: %v", status, body)
		}
		if got := header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
			t.Errorf("Content-Type = %q, want json", got)
		}
		if _, ok := body["items"].([]any); !ok {
			t.Errorf("items = %#v, want an array (never null)", body["items"])
		}
	})

	// serve's proxy child is serve's own (gastownhall/beads#8985): it carries
	// serve's process identity, so it stays up through every quiet period while
	// serve lives, and a finite idle timeout, so it goes once serve does.
	// TestServerModeServeProxyGoesWithServe exercises both halves.
	assertProxyChildHeldBy(t, readProxyChild(t, filepath.Join(p.beadsDir, "dolt")), sp.cmd.Process.Pid)

	sp.shutdown(t)

	// The workspace is still the CLI's afterwards. Building a provider against a
	// server-mode workspace runs the unit-of-work schema init on a database the
	// DoltStore also manages; this is the check that the two agree.
	if out := p.run(t, bd, "list"); !strings.Contains(out, issue) {
		t.Errorf("bd list no longer shows %s after bd serve ran:\n%s", issue, out)
	}
}

// proxyChild is a running db-proxy-child as its root's pid record names it.
type proxyChild struct {
	pid   int
	birth string
	argv  []string
}

// readProxyChild reads proxyRoot's pid record and the recorded process's
// command line, skipping the test where that cannot be read (no /proc).
func readProxyChild(t *testing.T, proxyRoot string) proxyChild {
	t.Helper()
	record, err := pidfile.Read(proxyRoot, proxy.PIDFileName)
	if err != nil || record == nil {
		t.Fatalf("read the proxy pid record in %s: %v (record %+v)", proxyRoot, err, record)
	}
	cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(record.Pid), "cmdline"))
	if err != nil {
		t.Skipf("cannot read the proxy child's command line on this platform: %v", err)
	}
	return proxyChild{
		pid:   record.Pid,
		birth: record.Birth,
		argv:  strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00"),
	}
}

// flag returns the value after name on the child's command line.
func (c proxyChild) flag(name string) (string, bool) {
	for i, a := range c.argv {
		if a == name && i+1 < len(c.argv) {
			return c.argv[i+1], true
		}
	}
	return "", false
}

// alive reports whether the recorded process still runs: procid.Verify, for
// which an exited or zombie process, or a recycled PID, is gone.
func (c proxyChild) alive() bool {
	ok, err := procid.Verify(c.pid, procid.Token(c.birth))
	return err == nil && ok
}

// assertProxyChildHeldBy checks that serve's proxy child was started held by
// serve (gastownhall/beads#8985): serve's own process identity as its owner,
// and serveProxyIdleTimeout, not proxy.IdleTimeoutNever, as its idle timeout.
func assertProxyChildHeldBy(t *testing.T, child proxyChild, servePID int) {
	t.Helper()
	serveBirth, err := procid.Capture(servePID)
	if err != nil {
		t.Fatalf("capture serve's process identity: %v", err)
	}
	if pid, _ := child.flag("--owner-pid"); pid != strconv.Itoa(servePID) {
		t.Errorf("proxy child --owner-pid = %q, want serve's pid %d\nargv: %q", pid, servePID, child.argv)
	}
	if birth, _ := child.flag("--owner-birth"); birth != string(serveBirth) {
		t.Errorf("proxy child --owner-birth = %q, want serve's %q\nargv: %q", birth, serveBirth, child.argv)
	}
	if idle, _ := child.flag("--idle-timeout"); idle != serveProxyIdleTimeout.String() {
		t.Errorf("proxy child --idle-timeout = %q, want %s: a never-idle proxy outlives serve\nargv: %q",
			idle, serveProxyIdleTimeout, child.argv)
	}
}

// liveProxyChildren lists the running db-proxy-child processes whose --root
// is proxyRoot.
func liveProxyChildren(t *testing.T, proxyRoot string) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Skipf("cannot list processes on this platform: %v", err)
	}
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		// A zombie's command line reads empty, so it never matches.
		cmdline, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		c := proxyChild{argv: strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")}
		if root, ok := c.flag("--root"); ok && root == proxyRoot && slices.Contains(c.argv, "db-proxy-child") {
			pids = append(pids, pid)
		}
	}
	return pids
}

// requireProxyGone waits up to within for child to exit and for no
// db-proxy-child for proxyRoot to be left running.
func requireProxyGone(t *testing.T, proxyRoot string, child proxyChild, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		left := liveProxyChildren(t, proxyRoot)
		if !child.alive() && len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(proxyRoot, proxy.LogFileName))
			t.Fatalf("db-proxy-child for %s still running %s after serve exited (recorded pid %d alive=%v, live %v)\nproxy.log:\n%s",
				proxyRoot, within, child.pid, child.alive(), left, log)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// requireReady makes a request that goes through serve's provider and so
// through its proxy.
func requireReady(t *testing.T, sp *serveProcess) {
	t.Helper()
	if status, body, _ := sp.get(t, "/v0/beads/ready"); status != http.StatusOK {
		t.Fatalf("GET /v0/beads/ready = %d: %v\nstderr:\n%s", status, body, sp.stderr.String())
	}
}

// TestServerModeServeProxyGoesWithServe: `bd serve` on a server-mode workspace
// fronts its Dolt server through a db-proxy-child of its own, which is
// setsid-detached. Before gastownhall/beads#8985 that child had no idle
// timeout and outlived serve's SIGTERM and SIGKILL alike, and one host
// accumulated 81 of them. It now stays up exactly while serve lives: through
// a quiet period longer than serve's pool idle plus the proxy's own idle
// timeout, and not past a bound once serve exits, by SIGTERM or SIGKILL.
func TestServerModeServeProxyGoesWithServe(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)
	p := newServerModeProject(t, bd, "srvown")
	proxyRoot := filepath.Join(p.beadsDir, "dolt")
	// serveProxyIdleTimeout after serve's last connection closes, plus one
	// idle-watcher tick and the proxy's shutdown, with room to spare.
	const goneWithin = 30 * time.Second

	t.Run("SIGTERM", func(t *testing.T) {
		sp := startServe(t, bd, p.dir, p.env)
		requireReady(t, sp)
		child := readProxyChild(t, proxyRoot)
		assertProxyChildHeldBy(t, child, sp.cmd.Process.Pid)

		// A quiet period: serve's pool releases its last connection after
		// ConnMaxIdleTime (20s), and an unheld proxy would idle out
		// serveProxyIdleTimeout after that. The held proxy is still the one
		// the next request goes through.
		time.Sleep(20*time.Second + serveProxyIdleTimeout + 5*time.Second)
		if !child.alive() {
			t.Fatalf("serve's proxy (pid %d) exited during a quiet period while serve was alive", child.pid)
		}
		requireReady(t, sp)
		if again := readProxyChild(t, proxyRoot); again.pid != child.pid {
			t.Fatalf("serve's proxy was replaced during a quiet period while serve was alive: pid %d, then %d", child.pid, again.pid)
		}

		sp.shutdown(t)
		requireProxyGone(t, proxyRoot, child, goneWithin)
	})

	t.Run("SIGKILL", func(t *testing.T) {
		sp := startServe(t, bd, p.dir, p.env)
		requireReady(t, sp)
		child := readProxyChild(t, proxyRoot)
		assertProxyChildHeldBy(t, child, sp.cmd.Process.Pid)

		if err := sp.cmd.Process.Kill(); err != nil {
			t.Fatalf("SIGKILL serve: %v", err)
		}
		_ = sp.wait()
		requireProxyGone(t, proxyRoot, child, goneWithin)
	})
}

// TestProxiedServerProxyKeepsItsLifecycle pins what gastownhall/beads#8985 must
// not change. A proxied workspace's proxy is shared by every bd process on the
// workspace and held by none of them: a CLI command spawns it with the
// workspace's idle timeout and no owner, exits, and the proxy stays up for
// the next command. `bd serve` on a proxied workspace opens through the same
// topology, so the proxy it spawns carries no owner either, and it outlives
// serve.
func TestProxiedServerProxyKeepsItsLifecycle(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)
	p := newSharedProxiedProject(t, bd, "pxlife")

	requireUnheld := func(t *testing.T, child proxyChild) {
		t.Helper()
		for _, owner := range []string{"--owner-pid", "--owner-birth"} {
			if v, ok := child.flag(owner); ok {
				t.Errorf("a proxied workspace's proxy carries %s %s\nargv: %q", owner, v, child.argv)
			}
		}
		if idle, _ := child.flag("--idle-timeout"); idle != configfile.DefaultProxyIdleTimeout.String() {
			t.Errorf("proxy --idle-timeout = %q, want the workspace's %s\nargv: %q", idle, configfile.DefaultProxyIdleTimeout, child.argv)
		}
	}
	stopProxy := func(t *testing.T) {
		t.Helper()
		if err := proxy.Shutdown(p.proxyRoot); err != nil {
			t.Fatalf("proxy.Shutdown(%s): %v", p.proxyRoot, err)
		}
		if left := liveProxyChildren(t, p.proxyRoot); len(left) != 0 {
			t.Fatalf("db-proxy-child still running for %s after proxy.Shutdown: %v", p.proxyRoot, left)
		}
	}
	// Longer than serve's proxy lingers once serve is gone.
	outlives := serveProxyIdleTimeout + 3*time.Second

	t.Run("a CLI command's proxy outlives the command", func(t *testing.T) {
		stopProxy(t)
		if out, err := bdProxiedRun(t, bd, p.dir, "list"); err != nil {
			t.Fatalf("bd list: %v\n%s", err, out)
		}
		child := readProxyChild(t, p.proxyRoot)
		requireUnheld(t, child)
		time.Sleep(outlives)
		if !child.alive() {
			t.Fatalf("the proxy bd list spawned (pid %d) exited within %s of the command, before its idle timeout", child.pid, outlives)
		}
	})

	t.Run("bd serve's proxy carries no owner and outlives serve", func(t *testing.T) {
		stopProxy(t)
		sp := startServe(t, bd, p.dir, bdProxiedEnv(p.dir))
		requireReady(t, sp)
		child := readProxyChild(t, p.proxyRoot)
		requireUnheld(t, child)
		sp.shutdown(t)
		time.Sleep(outlives)
		if !child.alive() {
			t.Fatalf("a proxied workspace's proxy (pid %d) exited within %s of serve; it keeps its own idle timeout", child.pid, outlives)
		}
	})
}

// TestServerModeServeSkipsPostRunMaintenance is the behavioral half of the
// exclusion. In server mode `bd serve` takes the PersistentPostRunE branch that
// runs auto-commit, backup, export and push — so without the exclusion, SIGTERM
// would fire all of it, attributing a whole process lifetime of requests to the
// shutdown and pushing from inside a signal handler.
//
// The throttle state is deleted before each half, which makes an export
// unconditionally due: absence afterwards is a decision, not a coincidence.
func TestServerModeServeSkipsPostRunMaintenance(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)
	p := newServerModeProject(t, bd, "srvmm")

	p.run(t, bd, "config", "set", "export.auto", "true")

	jsonl := filepath.Join(p.beadsDir, "issues.jsonl")
	state := filepath.Join(p.beadsDir, "export-state.json")
	clearExportState := func() {
		if err := os.Remove(jsonl); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s: %v", jsonl, err)
		}
		if err := os.Remove(state); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s: %v", state, err)
		}
	}

	// Control: the same workspace, the same config, a command that does run the
	// maintenance net. Without this the assertion below would also pass on a
	// workspace where auto-export was simply never going to fire.
	clearExportState()
	p.run(t, bd, "create", "--silent", "export control")
	if _, err := os.Stat(jsonl); err != nil {
		t.Fatalf("auto-export did not fire for bd create (%v); the serve assertion would prove nothing", err)
	}

	clearExportState()
	sp := startServe(t, bd, p.dir, p.env)
	if status, _, _ := sp.get(t, "/healthz"); status != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", status)
	}
	sp.shutdown(t)

	if _, err := os.Stat(jsonl); err == nil {
		t.Error("bd serve ran the auto-export; a server must not export and push on the way out of a signal handler")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat %s: %v", jsonl, err)
	}
}

// SHARED-SERVER mode with --global. The flag swaps the database the provider
// opens to the shared global one, exactly as it does for the store the CLI
// opens — but GET /v0/beads/context answers from a workspace snapshot read out
// of metadata.json, which knows nothing about the flag.
//
// That one endpoint is what automation is told to trust for this server's
// identity, so it naming the project database while every operation answers
// from the global one is a lie with a straight face. Without the fix the
// handshake and the startup line both report p.database here.
//
// The workspace is set up the way an operator joins an externally-managed
// shared server: `bd init --shared-server --external`, which provisions
// beads_global on that server at the current schema, plus
// BEADS_DOLT_SERVER_PORT naming it. Both halves are load-bearing. Shared-server
// mode deliberately ignores the workspace's own dolt_server_port and resolves
// the machine-wide shared server (env, the shared port file, then 3308), and
// `--external` means bd never writes that port file. Without the env var every
// --global command here dials 127.0.0.1:3308 instead of the test server:
// unreachable on CI, and on a developer machine running a real shared server,
// that server's own beads_global. Without the init, beads_global does not exist
// on the test server at all.
func TestServerModeSharedServeGlobalReportsTheServedDatabase(t *testing.T) {
	port := requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)
	p := newServerModeProject(t, bd, "srvgl", "--shared-server", "--external")

	// Shared-server mode is server mode plus this switch (init also persisted
	// it in config.yaml); the workspace is otherwise the same one every other
	// case in this file uses. It also moves the proxy root under the shared
	// dolt directory, so the project-local cleanup newServerModeProject
	// registered does not cover the child this test leaves behind.
	p.env = append(p.env, "BEADS_DOLT_SHARED_SERVER=1", "BEADS_DOLT_SERVER_PORT="+strconv.Itoa(port))
	sharedProxyRoot := filepath.Join(p.dir, ".beads", "shared-server", "dolt")
	t.Cleanup(func() {
		if err := proxy.Shutdown(sharedProxyRoot); err != nil {
			t.Logf("proxy.Shutdown(%s): %v", sharedProxyRoot, err)
		}
	})

	// Control: the CLI reaches the global database in this workspace, so the
	// server refusing or misreporting it is about serve, not about the setup.
	p.run(t, bd, "--global", "list")

	sp := startServe(t, bd, p.dir, p.env, "--global")

	startup := sp.awaitLogLine(t, "event=startup")
	if !strings.Contains(startup, "database="+doltserver.GlobalDatabaseName) {
		t.Errorf("startup line does not name the database serve actually opened:\n%s", startup)
	}
	if strings.Contains(startup, "database="+p.database) {
		t.Errorf("startup line names the project database while --global is in effect:\n%s", startup)
	}

	status, body, _ := sp.get(t, "/v0/beads/context")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if body["database"] != doltserver.GlobalDatabaseName {
		t.Errorf("context database = %v, want %q: the handshake must name the database every operation answers from",
			body["database"], doltserver.GlobalDatabaseName)
	}

	assertProxyChildHeldBy(t, readProxyChild(t, sharedProxyRoot), sp.cmd.Process.Pid)

	sp.shutdown(t)
}
