//go:build integration && !windows

package dolt

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/testutil"
	"github.com/steveyegge/beads/internal/testutil/integration"
)

// TestServerModeMigrationDeniedDDLLeavesWorkingSetClean reproduces
// gastownhall/beads#8818: a server-mode migration run by a SQL account that
// lacks ALTER must report the denied statement, must not leave the
// half-applied step's new tables behind in the working set, and must not
// block a later migration by an account that has the rights.
func TestServerModeMigrationDeniedDDLLeavesWorkingSetClean(t *testing.T) {
	integration.RequireDolt(t)
	port, err := testutil.FindFreePort()
	if err != nil {
		t.Fatalf("find free port: %v", err)
	}
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "0")
	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(port))
	t.Setenv("BEADS_DOLT_PORT", "")
	t.Setenv("BEADS_DOLT_PASSWORD", "")

	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatalf("mkdir beads dir: %v", err)
	}
	state, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("start local Dolt server: %v", err)
	}
	t.Cleanup(func() {
		if current, stateErr := doltserver.IsRunning(beadsDir); stateErr == nil && current != nil && current.Running {
			_ = doltserver.Stop(beadsDir)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	const database = "denied_ddl"
	rootDSN := doltutil.ServerDSN{Host: "127.0.0.1", Port: state.Port, User: "root"}.String()
	root, err := sql.Open("mysql", rootDSN)
	if err != nil {
		t.Fatalf("open root connection: %v", err)
	}
	defer root.Close()
	if _, err := root.ExecContext(ctx, "CREATE DATABASE `"+database+"`"); err != nil {
		t.Fatalf("create database: %v", err)
	}

	dbDSN := doltutil.ServerDSN{Host: "127.0.0.1", Port: state.Port, User: "root", Database: database}.String()
	admin, err := sql.Open("mysql", dbDSN)
	if err != nil {
		t.Fatalf("open %s: %v", database, err)
	}
	defer admin.Close()
	conn, err := admin.Conn(ctx)
	if err != nil {
		t.Fatalf("pin %s: %v", database, err)
	}
	if _, err := schema.MigrateUpTo(ctx, conn, 66); err != nil {
		t.Fatalf("migrate to v66: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		"CALL DOLT_COMMIT('-Am', 'test: v66 baseline', '--author', 'Beads Test <beads@example.com>')",
	); err != nil {
		t.Fatalf("commit v66 baseline: %v", err)
	}
	conn.Close()
	if got := lenientOpenDirtyCount(t, ctx, admin); got != 0 {
		t.Fatalf("baseline dolt_status rows = %d, want 0", got)
	}

	for _, stmt := range []string{
		"CREATE USER 'app'@'%' IDENTIFIED BY 'p'",
		"GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, REFERENCES, INDEX, EXECUTE ON `" + database + "`.* TO 'app'@'%'",
	} {
		if _, err := root.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	appCfg := lenientOpenConfig(beadsDir, state.Port, database)
	appCfg.ServerUser = "app"
	appCfg.ServerPassword = "p"
	store, openErr := New(ctx, appCfg)
	if openErr == nil {
		store.Close()
		t.Fatal("New as an account without ALTER = nil, want the migration to fail")
	}
	t.Logf("open error as app: %v", openErr)

	var problems []string
	var dirtyErr *schema.DirtyTablesError
	if errors.As(openErr, &dirtyErr) || strings.Contains(openErr.Error(), "pre-existing dirty tables") {
		problems = append(problems, "the error blames pre-existing dirty tables instead of the denied statement: "+openErr.Error())
	}
	if !strings.Contains(strings.ToLower(openErr.Error()), "denied") {
		problems = append(problems, "the error does not report the permission denial: "+openErr.Error())
	}
	rows, err := admin.QueryContext(ctx, "SELECT table_name, status FROM dolt_status")
	if err != nil {
		t.Fatalf("read dolt_status: %v", err)
	}
	var leftovers []string
	for rows.Next() {
		var name, status string
		if err := rows.Scan(&name, &status); err != nil {
			t.Fatalf("scan dolt_status: %v", err)
		}
		leftovers = append(leftovers, name+" ("+status+")")
	}
	rows.Close()
	if len(leftovers) > 0 {
		problems = append(problems, "the failed migration left the working set dirty: "+strings.Join(leftovers, ", "))
	}

	full, err := New(ctx, lenientOpenConfig(beadsDir, state.Port, database))
	if err != nil {
		problems = append(problems, "a later open by root (full rights) is refused: "+err.Error())
	} else {
		if got := lenientOpenSchemaVersion(t, ctx, full.db); got != schema.LatestVersion() {
			problems = append(problems, "root open did not migrate to latest: version "+strconv.Itoa(got))
		}
		full.Close()
	}

	for _, p := range problems {
		t.Error(p)
	}
}
