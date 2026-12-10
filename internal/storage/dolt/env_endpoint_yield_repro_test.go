package dolt

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
)

// TestEnvInheritedServerYieldsToProjectDeclaredEndpoint reproduces bd-wwnw0a
// (PR #7561): a session whose env names another workspace's Dolt server
// (BEADS_DOLT_SERVER_PORT) opens a project whose metadata.json declares its
// own server. The env server carries the same database name owned by a
// foreign project, so the env endpoint hits the identity guard. Expected: bd
// falls back to the project's declared endpoint, where the identity matches,
// and the open succeeds.
func TestEnvInheritedServerYieldsToProjectDeclaredEndpoint(t *testing.T) {
	skipIfNoDolt(t)
	acquireTestSlot()
	t.Cleanup(releaseTestSlot)

	doltPath, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt binary not found: %v", err)
	}

	envPort := testServerPort // the suite's container stands in for the env-inherited server
	dbName := uniqueTestDBName(t)
	const ownID = "11111111-1111-1111-1111-111111111111"
	const foreignID = "22222222-2222-2222-2222-222222222222"

	// The project's own (declared) server: a second dolt sql-server.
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

	// Project .beads: owns ownID and declares its server in metadata.json.
	projDir := t.TempDir()
	projBeads := filepath.Join(projDir, ".beads")
	if err := os.MkdirAll(projBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (&configfile.Config{
		ProjectID:      ownID,
		DoltMode:       "server",
		DoltServerHost: "127.0.0.1",
		DoltServerPort: declaredPort,
		DoltDatabase:   dbName,
	}).Save(projBeads); err != nil {
		t.Fatalf("save project metadata: %v", err)
	}

	// Seed the database on the declared server with the project's identity.
	ownStore, err := openStoreWithOwnBudget(t, &Config{
		Path: filepath.Join(projBeads, "dolt"), BeadsDir: projBeads, Database: dbName,
		ServerHost: "127.0.0.1", ServerPort: declaredPort, CreateIfMissing: true,
		CommitterName: "test", CommitterEmail: "test@test.com",
	})
	if err != nil {
		t.Fatalf("seed declared server: %v", err)
	}
	if err := ownStore.SetMetadata(t.Context(), "_project_id", ownID); err != nil {
		t.Fatalf("seed own _project_id: %v", err)
	}
	ownStore.Close()

	// Seed the same database name on the env server, owned by another project.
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
	if err := foreignStore.SetMetadata(t.Context(), "_project_id", foreignID); err != nil {
		t.Fatalf("seed foreign _project_id: %v", err)
	}
	foreignStore.Close()

	// The session's env names the other workspace's server.
	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(envPort))
	ctx, cancel := testContext(t)
	defer cancel()
	store, err := NewFromConfig(ctx, projBeads)
	if err != nil {
		t.Fatalf("open with env-inherited server %d and declared endpoint %d: want success on the declared endpoint, got: %v", envPort, declaredPort, err)
	}
	defer store.Close()
	got, err := store.GetMetadata(ctx, "_project_id")
	if err != nil {
		t.Fatalf("read _project_id: %v", err)
	}
	if got != ownID {
		t.Fatalf("connected database _project_id = %q, want the project's own %q", got, ownID)
	}
	// bd serve builds its own provider from this connection; resolving the
	// endpoint again would put the env's first and front the foreign database.
	if conn, ok := store.DeclaredEndpointConnection(); !ok || conn.Port != declaredPort {
		t.Fatalf("store's declared-endpoint connection = port %d (ok=%v), want the declared %d", conn.Port, ok, declaredPort)
	}
}
