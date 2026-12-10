// GH#8686: `bd init --server --external` against a Dolt sql-server whose user
// needs a password must present the password the credentials file holds for
// the server's [host:port], as every later command does; init used to present
// only BEADS_DOLT_PASSWORD and was refused with "Access denied".
//
// This file MUST NOT carry a cgo build tag: it drives a bd binary via
// subprocess against its own isolated Dolt server.

package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/testutil"
)

func TestInitServerReadsTheCredentialsFile_8686(t *testing.T) {
	server := testutil.StartIsolatedDoltContainerHandle(t)
	port, err := strconv.Atoi(server.Port)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	admin, err := sql.Open("mysql", doltutil.ServerDSN{Host: "127.0.0.1", Port: port, User: "root"}.String())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	for _, stmt := range []string{
		"CREATE USER 'beads8686'@'%' IDENTIFIED BY 'pw-8686'",
		"GRANT ALL PRIVILEGES ON *.* TO 'beads8686'@'%' WITH GRANT OPTION",
	} {
		if _, err := admin.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	bd := buildBDForInitTests(t)
	initArgs := []string{"init", "--server", "--external",
		"--server-host", "127.0.0.1", "--server-port", server.Port, "--server-user", "beads8686",
		"--prefix", "cr", "--quiet", "--non-interactive", "--skip-hooks", "--skip-agents"}
	newRepo := func() string {
		dir := t.TempDir()
		runGitForBootstrapTest(t, dir, "init", "-q")
		runGitForBootstrapTest(t, dir, "config", "core.hooksPath", ".git/hooks")
		return dir
	}

	// Control: with no credentials entry (and no BEADS_DOLT_PASSWORD, which
	// migrationFreezeEnv drops) the server refuses the user, so the pass below
	// is the credentials file's doing.
	bare := newRepo()
	if stdout, stderr, code := runBDMigrationFreeze(t, bd, bare, initArgs...); code == 0 || !strings.Contains(stdout+stderr, "Access denied") {
		t.Fatalf("control: bd init with no password = exit %d, want an Access denied refusal:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	// HOME is the repo (migrationFreezeEnv), so the default credentials path
	// is <repo>/.config/beads/credentials.
	dir := newRepo()
	credDir := filepath.Join(dir, ".config", "beads")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	creds := "[127.0.0.1:" + server.Port + "]\npassword=pw-8686\n"
	if err := os.WriteFile(filepath.Join(credDir, "credentials"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runBDMigrationFreeze(t, bd, dir, initArgs...)
	if code != 0 || strings.Contains(stdout+stderr, "Access denied") {
		t.Fatalf("bd init with a credentials-file password failed (exit %d):\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if stdout, stderr, code := runBDMigrationFreeze(t, bd, dir, "list", "--json"); code != 0 {
		t.Fatalf("bd list after init failed (exit %d):\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}
