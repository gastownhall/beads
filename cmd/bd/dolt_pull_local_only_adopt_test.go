//go:build cgo

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestDoltPullLocalOnlyAdoptsByThePrescribedCommand runs, through the real CLI,
// the command a remote-migrate stop prescribes for adopting under
// dolt.local-only (gastownhall/beads#8974), in the state that prints it.
//
// The project sets dolt.local-only, so a plain `bd dolt pull` fetches nothing.
// The stop's first remedy for that was `bd config unset dolt.local-only`, then
// the pull, and the unset could not run here: `bd config set` and `unset` open
// the store when a database exists, and that open hits the same refusal. The
// stop now prescribes the pull that syncs anyway, schema.LocalOnlyPullCommand,
// and this test takes that command from the refusal's --json options and runs
// it as written.
//
// The fixture is the #8974 report inside the test Dolt server: a migrator
// database publishes C0, one migration below latest, to a file:// remote; a
// server-side clone of it is taken at C0; the migrator then migrates to
// latest (C1) and pushes. The clone's workspace is a server-mode workspace on
// a server bd does not manage, so its store is a shared one.
func TestDoltPullLocalOnlyAdoptsByThePrescribedCommand(t *testing.T) {
	if testDoltServerPort == 0 {
		t.Skip("Dolt test server not available, skipping")
	}
	ctx := context.Background()
	latest := schema.LatestVersion()

	dsn := func(database string) string {
		return doltutil.ServerDSN{Host: "127.0.0.1", Port: testDoltServerPort, User: "root", Database: database}.String()
	}
	mustExec := func(db *sql.DB, stage, q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
	}

	// --- the migrator publishes C0, one migration below latest. ---
	sourceDB := uniqueTestDBName(t)
	source, err := dolt.New(ctx, &dolt.Config{
		Path:            filepath.Join(t.TempDir(), "dolt"),
		ServerHost:      "127.0.0.1",
		ServerPort:      testDoltServerPort,
		Database:        sourceDB,
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("create the migrator's database: %v", err)
	}
	if err := source.Close(); err != nil {
		t.Fatalf("close the migrator's setup store: %v", err)
	}
	t.Cleanup(func() { dropTestDatabase(sourceDB, testDoltServerPort) })
	migrator, err := sql.Open("mysql", dsn(sourceDB))
	if err != nil {
		t.Fatalf("connect to the migrator's database: %v", err)
	}
	migrator.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = migrator.Close() })

	var latestHash string
	if err := migrator.QueryRowContext(ctx,
		"SELECT content_hash FROM schema_migrations WHERE version = ?", latest).Scan(&latestHash); err != nil {
		t.Fatalf("read the latest migration's content hash: %v", err)
	}
	remoteURL := "file://" + filepath.Join(t.TempDir(), "remote")
	mustExec(migrator, "regress to one below latest", "DELETE FROM schema_migrations WHERE version = ?", latest)
	mustExec(migrator, "stage C0", "CALL DOLT_ADD('-A')")
	mustExec(migrator, "commit C0", "CALL DOLT_COMMIT('--allow-empty', '-m', 'test: one migration below latest (C0)')")
	mustExec(migrator, "add the remote", "CALL DOLT_REMOTE('add', 'origin', ?)", remoteURL)
	mustExec(migrator, "push C0", "CALL DOLT_PUSH('origin', 'main')")

	// --- the clone is taken before the migration. ---
	cloneDB := uniqueTestDBName(t)
	mustExec(migrator, "clone C0", "CALL DOLT_CLONE(?, ?)", remoteURL, cloneDB)
	t.Cleanup(func() { dropTestDatabase(cloneDB, testDoltServerPort) })
	clone, err := sql.Open("mysql", dsn(cloneDB))
	if err != nil {
		t.Fatalf("connect to the clone: %v", err)
	}
	clone.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = clone.Close() })

	// --- the migrator migrates to latest (C1) and pushes. ---
	mustExec(migrator, "migrate to latest", "INSERT INTO schema_migrations (version, content_hash) VALUES (?, ?)", latest, latestHash)
	mustExec(migrator, "stage C1", "CALL DOLT_ADD('-A')")
	mustExec(migrator, "commit C1", "CALL DOLT_COMMIT('-m', 'test: migrate to latest (C1)')")
	mustExec(migrator, "push C1", "CALL DOLT_PUSH('origin', 'main')")
	head := func(db *sql.DB) string {
		t.Helper()
		var h string
		if err := db.QueryRowContext(ctx, "SELECT hash FROM dolt_branches WHERE name = 'main'").Scan(&h); err != nil {
			t.Fatalf("read main's head: %v", err)
		}
		return h
	}
	version := func(db *sql.DB) int {
		t.Helper()
		var v int
		if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&v); err != nil {
			t.Fatalf("read the schema version: %v", err)
		}
		return v
	}
	migratorHead := head(migrator)
	cloneHead := head(clone)
	if version(clone) != latest-1 {
		t.Fatalf("fixture: the clone is at v%d, want v%d", version(clone), latest-1)
	}

	// --- the clone's workspace: server mode, dolt.local-only. ---
	repo := t.TempDir()
	beadsDir := filepath.Join(repo, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatalf("create .beads: %v", err)
	}
	if err := (&configfile.Config{
		Backend:        configfile.BackendDolt,
		DoltMode:       configfile.DoltModeServer,
		DoltServerHost: "127.0.0.1",
		DoltServerPort: testDoltServerPort,
		DoltDatabase:   cloneDB,
	}).Save(beadsDir); err != nil {
		t.Fatalf("save metadata: %v", err)
	}
	configYAML := filepath.Join(beadsDir, "config.yaml")
	const localOnly = "dolt:\n  local-only: true\n"
	if err := os.WriteFile(configYAML, []byte(localOnly), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	bd := buildBDForInitTests(t)
	run := func(extraEnv []string, args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(bd, args...)
		cmd.Dir = repo
		cmd.Env = append(append(filteredEnvForContextBinding("BEADS_DIR", "BEADS_DB", "BD_DB",
			"BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_SERVER_DATABASE", "BD_DOLT_LOCAL_ONLY",
			schema.AllowRemoteMigrateEnv, schema.AllowMigrateEnv, schema.SmartGateEnv),
			"HOME="+t.TempDir(),
			"XDG_CONFIG_HOME="+t.TempDir(),
			"BEADS_TEST_MODE=1",
			"BEADS_TEST_SERVER=1",
			"BEADS_DIR="+beadsDir,
		), extraEnv...)
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		code := 0
		if err := cmd.Run(); err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("running bd %v: %v", args, err)
			}
			code = exitErr.ExitCode()
		}
		return stdout.String(), stderr.String(), code
	}

	// The plain pull refuses and moves nothing, and its refusal names the
	// command to run.
	_, stderr, code := run(nil, "dolt", "pull", "--json")
	if code == 0 {
		t.Fatalf("bd dolt pull under dolt.local-only adopted or migrated; want the refusal\nstderr:\n%s", stderr)
	}
	var refusal struct {
		Gate struct {
			Options []struct {
				ID       string   `json:"id"`
				Commands []string `json:"commands"`
			} `json:"options"`
		} `json:"remote_migrate_gate"`
	}
	// The fixture keeps the server port in metadata.json, which earns a
	// deprecation warning ahead of the document; decode from the document.
	doc := strings.Index(stderr, "{\n")
	if doc < 0 {
		t.Fatalf("no JSON refusal on stderr:\n%s", stderr)
	}
	if err := json.NewDecoder(strings.NewReader(stderr[doc:])).Decode(&refusal); err != nil {
		t.Fatalf("decode the JSON refusal: %v\n%s", err, stderr)
	}
	var prescribed []string
	for _, o := range refusal.Gate.Options {
		if o.ID == "adopt" {
			prescribed = o.Commands
		}
	}
	if len(prescribed) != 1 || prescribed[0] != schema.LocalOnlyPullCommand {
		t.Fatalf("the adopt option runs %q, want [%q]\nstderr:\n%s", prescribed, schema.LocalOnlyPullCommand, stderr)
	}
	if got := head(clone); got != cloneHead || version(clone) != latest-1 {
		t.Fatalf("the refused pull moved the clone: head %s -> %s, v%d", cloneHead, got, version(clone))
	}

	// Run the prescribed command as written: its environment assignments,
	// then `bd` and its arguments.
	for _, cmdline := range prescribed {
		fields := strings.Fields(cmdline)
		var env []string
		for len(fields) > 0 && strings.Contains(fields[0], "=") {
			env = append(env, fields[0])
			fields = fields[1:]
		}
		if len(fields) == 0 || fields[0] != "bd" {
			t.Fatalf("prescribed command %q does not run bd", cmdline)
		}
		stdout, stderr, code := run(env, fields[1:]...)
		if code != 0 {
			t.Fatalf("%s exited %d\nstdout:\n%s\nstderr:\n%s", cmdline, code, stdout, stderr)
		}
		if !strings.Contains(stderr, "fast-forwarded to remote's migrated schema") {
			t.Errorf("%s did not report the fast-forward:\nstderr:\n%s", cmdline, stderr)
		}
	}

	// Adopted, not migrated: the clone is the migrator's commit at latest.
	if got, v := head(clone), version(clone); got != migratorHead || v != latest {
		t.Fatalf("after the prescribed pull: head %s at v%d, want the migrator's head %s at v%d", got, v, migratorHead, latest)
	}
	// And the project's setting is as it was.
	if data, err := os.ReadFile(configYAML); err != nil || string(data) != localOnly {
		t.Errorf("config.yaml after the prescribed pull = %q (err %v), want it unchanged", data, err)
	}
}
