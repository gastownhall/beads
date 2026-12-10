// GH#8686: `bd init --server --external` must authenticate with the password
// the credentials file holds for [host:port], exactly as every command after
// init does. Init built its store config by hand and never filled
// ServerPassword from the credentials file, so only BEADS_DOLT_PASSWORD
// worked and init failed with Error 1045 against a passworded server.
//
// Dolt-backed: like init_transaction_commit_server_test.go, this file drives
// a bd binary via subprocess against its own isolated Dolt server, and MUST
// NOT carry a cgo build tag.

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/testutil"
)

func TestInitServerReadsTheCredentialsFile_8686(t *testing.T) {
	// Its own server: the password requirement is server-wide.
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
		"CREATE USER IF NOT EXISTS 'beads8686'@'%' IDENTIFIED BY 'pw-8686'",
		"GRANT ALL PRIVILEGES ON *.* TO 'beads8686'@'%'",
	} {
		if _, err := admin.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	// The credentials file at its default path under its own HOME, holding
	// the [host:port] entry every later command presents.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".config", "beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	credentials := filepath.Join(home, ".config", "beads", "credentials")
	cred := fmt.Sprintf("[127.0.0.1:%s]\npassword=pw-8686\n", server.Port)
	if err := os.WriteFile(credentials, []byte(cred), 0o600); err != nil {
		t.Fatalf("write credentials: %v", err)
	}

	bd := buildBDForInitTests(t)
	initArgs := []string{"init", "--server", "--external",
		"--server-host", "127.0.0.1", "--server-port", server.Port,
		"--server-user", "beads8686", "--prefix", "cr",
		"--quiet", "--non-interactive", "--skip-hooks", "--skip-agents"}
	// Each run starts in a fresh git repo: a control init that fails at the
	// store open must not leave state the real init would trip over.
	run := func(dir, homeDir string, args ...string) (stdout, stderr string, exitCode int) {
		t.Helper()
		runGitForBootstrapTest(t, dir, "init", "-q")
		runGitForBootstrapTest(t, dir, "config", "core.hooksPath", ".git/hooks")
		cmd := exec.CommandContext(ctx, bd, args...)
		cmd.Dir = dir
		cmd.Env = append(removedBackendTestEnv(filepath.Join(dir, ".beads")),
			"HOME="+homeDir,
			"BD_DISABLE_METRICS=1", "DO_NOT_TRACK=1", "BD_NON_INTERACTIVE=1")
		var outBuf, errBuf strings.Builder
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("bd %v did not run: %v", args, err)
			}
			return outBuf.String(), errBuf.String(), ee.ExitCode()
		}
		return outBuf.String(), errBuf.String(), 0
	}

	// Control: with an empty HOME there is no credentials file, so init is
	// refused with 1045 — proving the server requires the password, and the
	// pass below is not vacuous.
	stdout, stderr, code := run(t.TempDir(), t.TempDir(), initArgs...)
	if code == 0 || !strings.Contains(stderr, "Access denied") {
		t.Fatalf("control init without a credentials file exited %d, want refusal with Access denied:\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	// With the credentials file at the default path under HOME and no
	// BEADS_DOLT_PASSWORD, init authenticates and creates the database.
	workspace := t.TempDir()
	stdout, stderr, code = run(workspace, home, initArgs...)
	if code != 0 || strings.Contains(stderr, "Access denied") {
		t.Fatalf("bd init with the credentials file failed (exit %d):\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	// A follow-up command in that workspace authenticates the same way.
	stdout, stderr, code = run(workspace, home, "list")
	if code != 0 {
		t.Fatalf("bd list after init failed (exit %d):\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}
