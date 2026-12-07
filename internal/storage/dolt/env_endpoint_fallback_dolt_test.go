package dolt

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/storage/doltutil"
)

// TestCrossProject_EnvEndpointFallback_UnprovenIdentityRefusedBeforeSchema
// runs the fallback against real servers: the environment's server (the
// suite's) holds the database name for another project, and the project's
// declared server holds a database of that name without bd's schema, so
// nothing there proves it is this project's. The retry must refuse it
// before initializing a schema in it, and the open returns the env server's
// refusal.
func TestCrossProject_EnvEndpointFallback_UnprovenIdentityRefusedBeforeSchema(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)

	doltPath, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt binary not found: %v", err)
	}
	envPort := testServerPort
	dbName := uniqueTestDBName(t)
	const ownID = "33333333-3333-3333-3333-333333333333"
	const foreignID = "44444444-4444-4444-4444-444444444444"

	// The project's declared server: a second dolt sql-server.
	serverHome := t.TempDir()
	serverBeads := filepath.Join(serverHome, ".beads")
	serverDolt := filepath.Join(serverBeads, "dolt")
	if err := os.MkdirAll(serverDolt, 0o700); err != nil {
		t.Fatal(err)
	}
	initCmd := exec.Command(doltPath, "init", "--name", "test", "--email", "test@example.com")
	initCmd.Dir = serverDolt
	initCmd.Env = append(os.Environ(), "HOME="+serverHome, "DOLT_ROOT_PATH="+serverHome)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt init: %v\n%s", err, out)
	}
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "0")
	t.Setenv("BEADS_DOLT_AUTO_START", "1")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BEADS_DOLT_PORT", "")
	state, err := doltserver.Start(serverBeads)
	if err != nil {
		t.Fatalf("start declared server: %v", err)
	}
	t.Cleanup(func() { _ = doltserver.Stop(serverBeads) })
	declaredPort := state.Port
	if declaredPort == envPort {
		t.Fatalf("declared server port %d equals env server port", declaredPort)
	}

	ctx, cancel := testContext(t)
	defer cancel()

	// The declared server holds the database name, without bd's schema.
	admin, err := sql.Open("mysql", doltutil.ServerDSN{
		Host: "127.0.0.1", Port: declaredPort, User: "root", Timeout: 10 * time.Second,
	}.String())
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	t.Cleanup(func() { admin.Close() })
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE `"+dbName+"`"); err != nil {
		t.Fatalf("create bare database on the declared server: %v", err)
	}

	// The env server holds the database name for another project.
	foreignBeads := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(foreignBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (&configfile.Config{ProjectID: foreignID}).Save(foreignBeads); err != nil {
		t.Fatalf("save foreign metadata: %v", err)
	}
	foreignStore, err := openStoreWithOwnBudget(t, &Config{
		Path: filepath.Join(foreignBeads, "dolt"), BeadsDir: foreignBeads, Database: dbName,
		ServerHost: "127.0.0.1", ServerPort: envPort, CreateIfMissing: true,
		CommitterName: "test", CommitterEmail: "test@test.com",
	})
	if err != nil {
		t.Fatalf("seed env server: %v", err)
	}
	if err := foreignStore.SetMetadata(ctx, "_project_id", foreignID); err != nil {
		t.Fatalf("seed foreign _project_id: %v", err)
	}
	foreignStore.Close()

	// The project owns ownID and declares its server in metadata.json.
	projBeads := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(projBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (&configfile.Config{
		ProjectID: ownID, DoltMode: "server",
		DoltServerHost: "127.0.0.1", DoltServerPort: declaredPort, DoltDatabase: dbName,
	}).Save(projBeads); err != nil {
		t.Fatalf("save project metadata: %v", err)
	}

	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(envPort))
	store, err := NewFromConfig(ctx, projBeads)
	if err == nil {
		store.Close()
		t.Fatal("open succeeded on a declared database with no project identity; want the env server's refusal")
	}
	if !isMismatch(err) {
		t.Fatalf("open error = %v, want the env server's PROJECT IDENTITY MISMATCH", err)
	}

	var tables int
	if err := admin.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ?", dbName).Scan(&tables); err != nil {
		t.Fatalf("count tables on the declared server: %v", err)
	}
	if tables != 0 {
		t.Fatalf("declared database has %d tables after the refused retry; want none (schema initialized before the identity check)", tables)
	}
}
