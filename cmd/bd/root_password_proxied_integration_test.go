//go:build cgo

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mysql "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/storage/dbproxy/pidfile"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
)

// proxiedBackendEmptyRootLogin tries root with an empty password straight at
// the backend dolt sql-server of p (proxy-child.pid), bypassing the proxy. It
// reports ok=false when no backend is running.
func proxiedBackendEmptyRootLogin(t *testing.T, p proxiedProject) (err error, ok bool) {
	t.Helper()
	pf, rerr := pidfile.Read(p.proxyRoot, server.PIDFileName)
	if rerr != nil || pf == nil {
		return nil, false
	}
	db, oerr := sql.Open("mysql", fmt.Sprintf("root:@tcp(127.0.0.1:%d)/", pf.Port))
	if oerr != nil {
		t.Fatalf("sql.Open backend: %v", oerr)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return db.PingContext(ctx), true
}

// bd13SchemaVersion is the schema version bd 1.3.x stores carry.
const bd13SchemaVersion = 66

func requireAccessDenied1045(t *testing.T, err error) {
	t.Helper()
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != 1045 {
		t.Fatalf("want MySQL Error 1045 (access denied), got %v", err)
	}
}

// makeOlderProxiedStore turns p into the store an older bd (1.4.0, 1.3.x)
// leaves: its schema cursor rewound to bd 1.3.x's, so every migration since
// is pending, the server stopped, the privileges file moved aside (the next
// server creates a passwordless root, as an older bd's did) and no
// root_password or secured marker.
func makeOlderProxiedStore(t *testing.T, bd string, p proxiedProject) {
	t.Helper()
	db := openProxiedDB(t, p)
	if _, err := db.ExecContext(context.Background(), "DELETE FROM schema_migrations WHERE version > ?", bd13SchemaVersion); err != nil {
		t.Fatalf("rewind the schema cursor: %v", err)
	}
	_ = db.Close()
	if _, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "dolt", "stop"); err != nil {
		t.Fatalf("bd dolt stop: %v\n%s", err, stderr)
	}
	privFile := filepath.Join(p.proxyRoot, ".doltcfg", "privileges.db")
	if err := os.Rename(privFile, privFile+".aside"); err != nil {
		t.Fatalf("move privileges.db aside: %v", err)
	}
	for _, name := range []string{managedroot.Path(p.proxyRoot), managedroot.SecuredMarkerPath(p.proxyRoot)} {
		if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s: %v", name, err)
		}
	}
}

// TestProxiedServerRootPasswordOptInOnAnOlderStore: a proxied store an
// older bd wrote (a passwordless root, no root_password, its schema behind)
// keeps its passwordless root across this bd's opens, adoptions and
// restarts, so bd 1.3.x and 1.4.0 keep working on it; this bd says so once,
// where advisories go (never with --json or --quiet). bd dolt secure-root
// then secures it, idempotently, after which the backend refuses an empty
// root login and the open still reports the pending migrations.
func TestProxiedServerRootPasswordOptInOnAnOlderStore(t *testing.T) {
	requireProxiedServerEnv(t)
	bd := buildEmbeddedBD(t)
	p := bdProxiedInit(t, bd, "rpopt")
	if got, err := storedRootPasswordForTest(p.proxyRoot); err != nil || got == "" {
		t.Fatalf("a new proxied workspace must get root_password: %q, %v", got, err)
	}
	bdProxiedCreate(t, bd, p.dir, "before the rewind", "--type", "task")
	makeOlderProxiedStore(t, bd, p)

	const advisory = "bd dolt secure-root"
	requireUntouched := func(when string) {
		t.Helper()
		if _, err := os.Lstat(managedroot.Path(p.proxyRoot)); !os.IsNotExist(err) {
			t.Fatalf("%s: root_password must not be created for an existing store (stat: %v)", when, err)
		}
		if loginErr, running := proxiedBackendEmptyRootLogin(t, p); running && loginErr != nil {
			t.Fatalf("%s: the backend must keep accepting root with no password, as older bd needs: %v", when, loginErr)
		}
	}
	// gc's own probe of a stopped proxied store (a fresh spawn), then an
	// open that adopts the running proxy: machine-readable, so no advisory.
	for _, when := range []string{"fresh spawn", "adopted proxy"} {
		stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "count", "--json")
		if !strings.Contains(strings.ToLower(stdout+stderr), "pending schema migration") {
			t.Fatalf("%s: bd count did not report the pending migrations (err %v)\nstdout:\n%s\nstderr:\n%s", when, err, stdout, stderr)
		}
		if strings.Contains(stdout+stderr, advisory) {
			t.Fatalf("%s: the advisory must not appear with --json:\n%s\n%s", when, stdout, stderr)
		}
		requireUntouched(when)
	}
	if _, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "--quiet", "count"); strings.Contains(stderr, advisory) {
		t.Fatalf("the advisory must not appear with --quiet (err %v):\n%s", err, stderr)
	}
	// The first open that shows advisories says it, once per workspace.
	_, first, _ := bdProxiedRunBuffers(t, bd, p.dir, "count")
	if !strings.Contains(first, advisory) || !strings.Contains(first, "1.4.1 or later") {
		t.Fatalf("the first open that shows advisories must say how to secure the root:\n%s", first)
	}
	if _, second, _ := bdProxiedRunBuffers(t, bd, p.dir, "count"); strings.Contains(second, advisory) {
		t.Fatalf("the advisory is shown once per workspace:\n%s", second)
	}
	if _, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "dolt", "stop"); err != nil {
		t.Fatalf("bd dolt stop: %v\n%s", err, stderr)
	}
	_, _, _ = bdProxiedRunBuffers(t, bd, p.dir, "count", "--json")
	requireUntouched("restart")

	// Opt in, with the server running: the command stops it.
	out, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "dolt", "secure-root", "--json")
	if err != nil {
		t.Fatalf("bd dolt secure-root: %v\nstdout:\n%s\nstderr:\n%s", err, out, stderr)
	}
	var res struct {
		Secured         bool   `json:"secured"`
		AlreadySecured  bool   `json:"already_secured"`
		CreatedPassword bool   `json:"created_password"`
		StoppedServer   bool   `json:"stopped_server"`
		Notice          string `json:"notice"`
		WayBack         string `json:"way_back"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("secure-root --json: %v\n%s", err, out)
	}
	if !res.Secured || res.AlreadySecured || !res.CreatedPassword || !res.StoppedServer {
		t.Fatalf("secure-root result = %+v", res)
	}
	if !strings.Contains(res.Notice, "1.4.1 or later") || !strings.Contains(res.Notice, "timeout waiting for proxy") || !strings.Contains(res.WayBack, "privileges.db") {
		t.Fatalf("secure-root must say what older bd does and the way back: %+v", res)
	}
	stored, serr := storedRootPasswordForTest(p.proxyRoot)
	if serr != nil || stored == "" {
		t.Fatalf("root_password after secure-root: %q, %v", stored, serr)
	}
	if strings.Contains(out+stderr, stored) {
		t.Fatalf("secure-root must not print the password")
	}
	// Secured from now on, whatever the schema outcome of the open.
	stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "count", "--json")
	if !strings.Contains(strings.ToLower(stdout+stderr), "pending schema migration") {
		t.Fatalf("bd count after secure-root did not report the pending migrations (err %v)\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	before, rerr := pidfile.Read(p.proxyRoot, server.PIDFileName)
	if rerr != nil || before == nil {
		t.Fatalf("no backend record after the open: %v", rerr)
	}
	// A second run, with the server running, changes nothing: it does not
	// even stop the server.
	again, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "dolt", "secure-root", "--json")
	if err != nil {
		t.Fatalf("a second secure-root: %v\n%s\n%s", err, again, stderr)
	}
	var res2 struct {
		AlreadySecured bool `json:"already_secured"`
		StoppedServer  bool `json:"stopped_server"`
	}
	if err := json.Unmarshal([]byte(again), &res2); err != nil || !res2.AlreadySecured || res2.StoppedServer {
		t.Fatalf("a second secure-root must report already_secured and stop nothing (%v): %s", err, again)
	}
	if after, _ := pidfile.Read(p.proxyRoot, server.PIDFileName); after == nil || after.Pid != before.Pid {
		t.Fatalf("a second secure-root stopped or replaced the running server: before %+v, after %+v", before, after)
	}
	human, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "dolt", "secure-root")
	if err != nil || !strings.Contains(human, "already has bd's root password") {
		t.Fatalf("a third secure-root must change nothing (err %v):\n%s\n%s", err, human, stderr)
	}
	if still, _ := storedRootPasswordForTest(p.proxyRoot); still != stored {
		t.Fatalf("a second secure-root replaced the password")
	}
	loginErr, running := proxiedBackendEmptyRootLogin(t, p)
	if !running {
		t.Fatalf("no backend running after the open")
	}
	requireAccessDenied1045(t, loginErr)
	privFile := filepath.Join(p.proxyRoot, ".doltcfg", "privileges.db")
	if managedroot.OfflineSecureNeeded(privFile, managedroot.SecuredMarkerPath(p.proxyRoot)) {
		t.Fatalf("privileges.db does not match the secured-root marker after the open")
	}
}

// TestProxiedServerSecureRootRefusesOtherModes: bd dolt secure-root refuses
// a workspace it does not apply to, here an embedded one, in text and in
// --json, and changes nothing.
func TestProxiedServerSecureRootRefusesOtherModes(t *testing.T) {
	requireProxiedServerEnv(t)
	bd := buildEmbeddedBD(t)
	dir := t.TempDir()
	initGitRepoAt(t, dir)
	var env []string
	for _, e := range bdProxiedEnv(dir) {
		if !strings.HasPrefix(e, "BEADS_DOLT_PROXIED_SERVER=") {
			env = append(env, e)
		}
	}
	run := func(args ...string) (string, string, error) {
		cmd := exec.Command(bd, args...)
		cmd.Dir = dir
		cmd.Env = env
		stdout, stderr, err := runCommandBuffers(t, cmd)
		return stdout.String(), stderr.String(), err
	}
	if stdout, stderr, err := run("init", "--prefix", "rpemb", "--quiet"); err != nil {
		t.Fatalf("bd init (embedded): %v\n%s\n%s", err, stdout, stderr)
	}
	stdout, stderr, err := run("dolt", "secure-root")
	if err == nil || !strings.Contains(stdout+stderr, "proxied-server workspaces only") {
		t.Fatalf("secure-root on an embedded workspace must refuse (err %v):\n%s\n%s", err, stdout, stderr)
	}
	stdout, stderr, err = run("--json", "dolt", "secure-root")
	if err == nil || !json.Valid([]byte(strings.TrimSpace(stdout))) || !strings.Contains(stdout, "proxied-server workspaces only") {
		t.Fatalf("secure-root --json on an embedded workspace must refuse in JSON (err %v):\n%s\n%s", err, stdout, stderr)
	}
	_ = filepath.Walk(filepath.Join(dir, ".beads"), func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Name() == managedroot.FileName {
			t.Errorf("a refused secure-root created %s", path)
		}
		return nil
	})
}

// TestProxiedServerRootPasswordIgnoresEnvCredentials pins that the
// managed proxied open never takes the root login from the environment, so
// a BEADS_DOLT_PASSWORD, BEADS_DOLT_SERVER_USER or credentials-file entry
// that an embedder (Gas City) leaks into bd's environment cannot turn an
// open into Error 1045. Checked on a running proxy (adopted) and on a fresh
// spawn, whose proxy child inherits that environment.
func TestProxiedServerRootPasswordIgnoresEnvCredentials(t *testing.T) {
	requireProxiedServerEnv(t)
	bd := buildEmbeddedBD(t)
	p := bdProxiedInit(t, bd, "rpenv")
	bdProxiedCreate(t, bd, p.dir, "env precedence", "--type", "task")

	creds := filepath.Join(t.TempDir(), "credentials")
	body := "[127.0.0.1:3307]\npassword=wrong-from-credentials\n[localhost:3307]\npassword=wrong-from-credentials\n"
	if err := os.WriteFile(creds, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	leaked := []string{
		"BEADS_DOLT_PASSWORD=wrong-from-env",
		"BEADS_DOLT_SERVER_USER=root",
		"BEADS_CREDENTIALS_FILE=" + creds,
		"DOLT_ROOT_PASSWORD=wrong-dolt-root-password",
	}
	open := func(when string) {
		t.Helper()
		stdout, stderr, err := bdProxiedRunBuffersWithEnv(t, bd, p.dir, leaked, "count", "--json")
		if err != nil {
			t.Fatalf("%s: bd count with leaked credentials failed: %v\nstdout:\n%s\nstderr:\n%s", when, err, stdout, stderr)
		}
	}
	open("adopted proxy")
	if _, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "dolt", "stop"); err != nil {
		t.Fatalf("bd dolt stop: %v\n%s", err, stderr)
	}
	open("fresh spawn")
	stored, err := storedRootPasswordForTest(p.proxyRoot)
	if err != nil || stored == "" {
		t.Fatalf("root_password: %q, %v", stored, err)
	}
	if loginErr, running := proxiedBackendEmptyRootLogin(t, p); running {
		requireAccessDenied1045(t, loginErr)
	}
}
