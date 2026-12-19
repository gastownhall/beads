//go:build cgo

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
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

// TestProxiedServerRootPasswordSecuresAStoreWithPendingMigrations: a proxied store whose schema is behind this bd (a store an older bd
// wrote, with a passwordless root and no root_password) is secured by the
// first open of this bd, whatever that open's schema outcome: gc's read-only
// `bd count` probe is told about the pending migrations, a write is refused
// for the schema, and by then the password file exists, the secured-root
// marker matches privileges.db, and the running backend refuses an empty root
// login. gc's downgrade text depends on this: once this bd has opened a
// store, bd 1.3.x and 1.4.0 get Error 1045 on it.
func TestProxiedServerRootPasswordSecuresAStoreWithPendingMigrations(t *testing.T) {
	requireProxiedServerEnv(t)
	bd := buildEmbeddedBD(t)
	p := bdProxiedInit(t, bd, "rpsch")
	bdProxiedCreate(t, bd, p.dir, "before the rewind", "--type", "task")

	db := openProxiedDB(t, p)
	// Rewind the cursor to bd 1.3.x's schema, so every migration since is
	// pending.
	if _, err := db.ExecContext(context.Background(), "DELETE FROM schema_migrations WHERE version > ?", bd13SchemaVersion); err != nil {
		t.Fatalf("rewind the schema cursor: %v", err)
	}
	_ = db.Close()
	if _, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "dolt", "stop"); err != nil {
		t.Fatalf("bd dolt stop: %v\n%s", err, stderr)
	}
	// Make the root the way an older bd leaves it: passwordless, no file.
	privFile := filepath.Join(p.proxyRoot, ".doltcfg", "privileges.db")
	if err := os.Rename(privFile, privFile+".aside"); err != nil {
		t.Fatalf("move privileges.db aside: %v", err)
	}
	for _, name := range []string{managedroot.Path(p.proxyRoot), managedroot.SecuredMarkerPath(p.proxyRoot)} {
		if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s: %v", name, err)
		}
	}

	// gc's own probe of a stopped proxied store.
	stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "count", "--json")
	if !strings.Contains(strings.ToLower(stdout+stderr), "pending schema migration") {
		t.Fatalf("bd count on a store behind this bd's schema did not report the pending migrations (err %v)\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if got, serr := storedRootPasswordForTest(p.proxyRoot); serr != nil || got == "" {
		t.Fatalf("the probe's open must have created root_password in %s: %q, %v", p.proxyRoot, got, serr)
	}
	if _, serr := os.Stat(privFile); serr != nil {
		t.Fatalf("privileges.db after the open: %v", serr)
	}
	if managedroot.OfflineSecureNeeded(privFile, managedroot.SecuredMarkerPath(p.proxyRoot)) {
		t.Fatalf("privileges.db does not match the secured-root marker after the open")
	}
	loginErr, running := proxiedBackendEmptyRootLogin(t, p)
	if !running {
		t.Fatalf("no backend running after the probe")
	}
	requireAccessDenied1045(t, loginErr)

	// A write is refused for the schema, on the secured root.
	out, werr := bdProxiedRun(t, bd, p.dir, "create", "after the rewind", "--type", "task")
	if werr == nil {
		t.Fatalf("bd create on a store behind this bd's schema succeeded; want a schema refusal:\n%s", out)
	}
	if !strings.Contains(strings.ToLower(string(out)), "schema") {
		t.Fatalf("bd create failed, but not for the schema: %v\n%s", werr, out)
	}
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
