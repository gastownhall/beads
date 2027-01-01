package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/testutil"
)

func TestInitGuardServerMessage(t *testing.T) {
	tests := map[string]struct {
		dbName         string
		host           string
		port           int
		prefix         string
		syncRemote     string
		wantContains   []string
		wantNotContain []string
	}{
		"DB missing, no sync.remote configured (FR-010, FR-011)": {
			dbName:     "acf_beads",
			host:       "127.0.0.1",
			port:       3309,
			prefix:     "acf",
			syncRemote: "",
			wantContains: []string{
				`"acf_beads"`,
				"127.0.0.1:3309",
				"not found on server",
				"bd doctor",
				"bd dolt status",
				"bd bootstrap",
				"set sync.remote",
				".beads/config.yaml",
				"Aborting",
				"--force destroys ALL existing issues",
			},
			wantNotContain: []string{
				"sync.remote is configured",
				// GH#2363: must NOT suggest --force as the primary action
				"bd init --force --prefix",
			},
		},
		"DB missing, sync.remote IS configured (FR-010, FR-011)": {
			dbName:     "beads_kc",
			host:       "192.168.1.50",
			port:       3307,
			prefix:     "kc",
			syncRemote: "https://doltremoteapi.dolthub.com/myorg/beads",
			wantContains: []string{
				`"beads_kc"`,
				"192.168.1.50:3307",
				"not found on server",
				"bd doctor",
				"bd dolt status",
				"bd bootstrap",
				"sync.remote is configured",
				"https://doltremoteapi.dolthub.com/myorg/beads",
				"--force destroys ALL existing issues",
			},
			wantNotContain: []string{
				"set sync.remote",
				// GH#2363: must NOT suggest --force as the primary action
				"bd init --force --prefix",
				"bd init --force to bootstrap",
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := initGuardServerMessage(tt.dbName, tt.host, tt.port, tt.prefix, tt.syncRemote)
			if err == nil {
				t.Fatal("expected non-nil error")
			}

			msg := err.Error()

			for _, want := range tt.wantContains {
				if !strings.Contains(msg, want) {
					t.Errorf("expected message to contain %q, got:\n%s", want, msg)
				}
			}

			for _, notWant := range tt.wantNotContain {
				if strings.Contains(msg, notWant) {
					t.Errorf("expected message NOT to contain %q, got:\n%s", notWant, msg)
				}
			}
		})
	}
}

func TestInitGuardDBCheck_ExistsPath(t *testing.T) {
	// FR-012: When checkDatabaseOnServer returns Exists=true, the init guard
	// should fall through to existing "already initialized" message.
	// We verify the guard's branching logic: only Reachable=true AND Exists=false
	// triggers the new message; Exists=true must NOT trigger it.

	t.Run("exists=true skips refined message", func(t *testing.T) {
		// Simulate the guard's decision logic directly.
		// When DB exists, the guard should NOT call initGuardServerMessage.
		result := initGuardDBCheck{Exists: true, Reachable: true}
		if result.Reachable && !result.Exists && result.Err == nil {
			t.Fatal("guard would incorrectly show refined message for existing DB")
		}
		// Pass: the condition is false, so the guard falls through to "already initialized".
	})

	t.Run("exists=false triggers refined message", func(t *testing.T) {
		result := initGuardDBCheck{Exists: false, Reachable: true}
		if !(result.Reachable && !result.Exists && result.Err == nil) {
			t.Fatal("guard would NOT show refined message for missing DB")
		}
		// Verify the message content matches FR-010.
		err := initGuardServerMessage("test_db", "127.0.0.1", 3309, "test", "")
		if err == nil {
			t.Fatal("expected non-nil error")
		}
		if !strings.Contains(err.Error(), "not found on server") {
			t.Errorf("expected 'not found on server' in message, got:\n%s", err.Error())
		}
		if !strings.Contains(err.Error(), "bd bootstrap") {
			t.Errorf("expected bootstrap-first recovery guidance, got:\n%s", err.Error())
		}
	})
}

func TestInitGuardDBCheck_ServerUnreachable(t *testing.T) {
	// FR-030: When server is unreachable, should return Reachable=false
	// so caller falls through to existing error path without panic.

	result := checkDatabaseOnServer("127.0.0.1", 1, "root", "", "nonexistent_db", false)
	if result.Reachable {
		t.Fatal("expected Reachable=false for connection refused")
	}
	if result.Err == nil {
		t.Fatal("expected non-nil error for connection refused")
	}
	// Key assertion: no panic occurred — FR-030 satisfied.
}

func TestInitGuard_FreshCloneWithMetadataJSON(t *testing.T) {
	// GH#2433: On a fresh clone, metadata.json is committed (tracked by git)
	// but dolt/ directory is gitignored. The init guard should recognize this
	// as a fresh clone and allow init to proceed.

	t.Run("server_mode_metadata_no_dolt_dir_allows_init", func(t *testing.T) {
		// Switch to server mode for this subtest
		oldServerMode := serverMode
		serverMode = true
		defer func() { serverMode = oldServerMode }()

		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}

		// Write metadata.json as it would be on a fresh clone:
		// DoltMode=server, DoltDatabase set, but no dolt/ directory.
		metadata := map[string]interface{}{
			"database":      "dolt",
			"backend":       "dolt",
			"dolt_mode":     "server",
			"dolt_database": "myproject",
		}
		data, _ := json.Marshal(metadata)
		metadataPath := filepath.Join(beadsDir, "metadata.json")
		if err := os.WriteFile(metadataPath, data, 0644); err != nil {
			t.Fatal(err)
		}

		// No dolt/ directory — simulates fresh clone with gitignored dolt/.
		// No server running — simulates machine B with no local server.
		err := checkExistingBeadsDataAt(beadsDir, "myproject")
		if err != nil {
			t.Errorf("fresh clone with metadata.json should allow init, got: %v", err)
		}
	})

	t.Run("server_mode_with_dolt_dir_blocks_init", func(t *testing.T) {
		// Switch to server mode for this subtest
		oldServerMode := serverMode
		serverMode = true
		defer func() { serverMode = oldServerMode }()

		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}

		// Write metadata.json with server mode
		metadata := map[string]interface{}{
			"database":      "dolt",
			"backend":       "dolt",
			"dolt_mode":     "server",
			"dolt_database": "myproject",
		}
		data, _ := json.Marshal(metadata)
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
			t.Fatal(err)
		}

		// Create dolt/ directory — this is NOT a fresh clone
		doltDir := filepath.Join(beadsDir, "dolt")
		if err := os.MkdirAll(doltDir, 0755); err != nil {
			t.Fatal(err)
		}

		err := checkExistingBeadsDataAt(beadsDir, "myproject")
		if err == nil {
			t.Error("existing dolt directory should block init")
		}
		if err != nil && !strings.Contains(err.Error(), "already initialized") {
			t.Errorf("expected 'already initialized' message, got: %v", err)
		}
		// GH#3684: must suggest --reinit-local, not deprecated --force
		if err != nil && strings.Contains(err.Error(), "init --force") {
			t.Errorf("message must NOT suggest deprecated --force, got:\n%s", err)
		}
	})

	t.Run("embedded_mode_no_embeddeddolt_dir_allows_init", func(t *testing.T) {
		// Embedded mode is the default — no need to set serverMode
		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}

		// Write metadata.json with embedded mode
		metadata := map[string]interface{}{
			"database":  "dolt",
			"backend":   "dolt",
			"dolt_mode": "embedded",
		}
		data, _ := json.Marshal(metadata)
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
			t.Fatal(err)
		}

		// No embeddeddolt/ directory — simulates fresh clone
		err := checkExistingBeadsDataAt(beadsDir, "test")
		if err != nil {
			t.Errorf("fresh clone with embedded metadata should allow init, got: %v", err)
		}
	})

	t.Run("embedded_mode_with_existing_db_blocks_init", func(t *testing.T) {
		// Embedded mode is the default — no need to set serverMode
		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}

		// Write metadata.json with embedded mode
		metadata := map[string]interface{}{
			"database":  "dolt",
			"backend":   "dolt",
			"dolt_mode": "embedded",
		}
		data, _ := json.Marshal(metadata)
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
			t.Fatal(err)
		}

		// Create embeddeddolt/<db>/.dolt/ to simulate an existing embedded database
		dbDir := filepath.Join(beadsDir, "embeddeddolt", "beads", ".dolt")
		if err := os.MkdirAll(dbDir, 0755); err != nil {
			t.Fatal(err)
		}

		err := checkExistingBeadsDataAt(beadsDir, "test")
		if err == nil {
			t.Error("existing embedded database should block init")
		}
		if err != nil && !strings.Contains(err.Error(), "already initialized") {
			t.Errorf("expected 'already initialized' message, got: %v", err)
		}
		// GH#3684: must suggest --reinit-local, not deprecated --force
		if err != nil && strings.Contains(err.Error(), "init --force") {
			t.Errorf("message must NOT suggest deprecated --force, got:\n%s", err)
		}
	})

	t.Run("embedded_metadata_ignores_ambient_shared_server_mode", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")

		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}

		metadata := map[string]interface{}{
			"database":  "dolt",
			"backend":   "dolt",
			"dolt_mode": "embedded",
		}
		data, _ := json.Marshal(metadata)
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
			t.Fatal(err)
		}

		dbDir := filepath.Join(beadsDir, "embeddeddolt", "beads", ".dolt")
		if err := os.MkdirAll(dbDir, 0755); err != nil {
			t.Fatal(err)
		}

		err := checkExistingBeadsDataAt(beadsDir, "test")
		if err == nil {
			t.Error("existing embedded database should still block init when shared server mode is enabled elsewhere")
		}
		if err != nil && !strings.Contains(err.Error(), "already initialized") {
			t.Errorf("expected 'already initialized' message, got: %v", err)
		}
		// GH#3684: must suggest --reinit-local, not deprecated --force
		if err != nil && strings.Contains(err.Error(), "init --force") {
			t.Errorf("message must NOT suggest deprecated --force, got:\n%s", err)
		}
	})

	t.Run("no_metadata_json_allows_init", func(t *testing.T) {
		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}

		// No metadata.json, no dolt/ — fresh project, never initialized
		err := checkExistingBeadsDataAt(beadsDir, "test")
		if err != nil {
			t.Errorf("empty beads dir should allow init, got: %v", err)
		}
	})
}

// GH#2363: Regression — AI agent followed "bd init --force" suggestion and wiped DB.
// Ensure the message never suggests --force as an actionable command.
func TestInitGuardServerMessage_NoForceAsAction(t *testing.T) {
	err := initGuardServerMessage("test_beads", "127.0.0.1", 3307, "test", "")
	msg := err.Error()

	// The message should mention --force only in the caution/warning section,
	// never as a suggested command to run.
	if strings.Contains(msg, "bd init --force --prefix") {
		t.Errorf("message must NOT suggest 'bd init --force --prefix' as an action:\n%s", msg)
	}
	if strings.Contains(msg, "bd init --force to") {
		t.Errorf("message must NOT suggest 'bd init --force to ...' as an action:\n%s", msg)
	}
}

// GH#3684: Regression — init "already initialized" messages must suggest
// --reinit-local (not the deprecated --force) for the reinit path.
func TestCheckExistingBeadsData_SuggestsReinitLocal(t *testing.T) {
	t.Run("embedded_dolt", func(t *testing.T) {
		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")

		// Write metadata.json with embedded dolt mode
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}
		metadata := map[string]interface{}{
			"database": "dolt", "backend": "dolt", "dolt_mode": "embedded",
		}
		data, _ := json.Marshal(metadata)
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
			t.Fatal(err)
		}

		// Create embeddeddolt/<db>/.dolt/ to simulate existing DB
		if err := os.MkdirAll(filepath.Join(beadsDir, "embeddeddolt", "beads", ".dolt"), 0755); err != nil {
			t.Fatal(err)
		}

		err := checkExistingBeadsDataAt(beadsDir, "test")
		if err == nil {
			t.Fatal("expected error for existing database")
		}
		msg := err.Error()
		if !strings.Contains(msg, "--reinit-local") {
			t.Errorf("message must suggest --reinit-local, got:\n%s", msg)
		}
		if strings.Contains(msg, "init --force") {
			t.Errorf("message must NOT suggest deprecated --force, got:\n%s", msg)
		}
	})

	t.Run("sqlite_db_file", func(t *testing.T) {
		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}

		// Create a fake beads.db file (no metadata.json → falls through to SQLite check)
		if err := os.WriteFile(filepath.Join(beadsDir, "beads.db"), []byte("fake"), 0644); err != nil {
			t.Fatal(err)
		}

		err := checkExistingBeadsDataAt(beadsDir, "test")
		if err == nil {
			t.Fatal("expected error for existing database file")
		}
		msg := err.Error()
		if !strings.Contains(msg, "--reinit-local") {
			t.Errorf("message must suggest --reinit-local, got:\n%s", msg)
		}
		if strings.Contains(msg, "init --force") {
			t.Errorf("message must NOT suggest deprecated --force, got:\n%s", msg)
		}
	})
}

// GH#2338, GH#2327: Regression — error messages must always include enough
// context to identify the active target (host, port, DB name).
func TestInitGuardServerMessage_IncludesTargetIdentity(t *testing.T) {
	err := initGuardServerMessage("custom_db", "10.0.0.5", 3309, "custom", "")
	msg := err.Error()

	for _, want := range []string{"custom_db", "10.0.0.5", "3309"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message must include target identity %q, got:\n%s", want, msg)
		}
	}

	// An IPv6 host, configured bare or bracketed, is named as [host]:port, the
	// address bd dials, not ::1:3309 or [[::1]]:3309.
	for _, host := range []string{"::1", "[::1]"} {
		for name, msg := range map[string]string{
			"initGuardServerMessage":          initGuardServerMessage("custom_db", host, 3309, "custom", "").Error(),
			"initGuardMissingServerDBMessage": initGuardMissingServerDBMessage("custom_db", host, 3309, "", true).Error(),
			"bootstrapMissingServerDBRefusal": bootstrapMissingServerDBRefusal("custom_db", bootstrapServerProbeConfig{host: host, port: 3309}.serverLocation(), nil).Error(),
			"bootstrapMissingServerDBSummary": bootstrapMissingServerDBSummary("custom_db", serverDBProbe{Host: host, Port: 3309}.serverLocation(), errors.New("probe failed")),
		} {
			if !strings.Contains(msg, "[::1]:3309") || strings.Contains(msg, "[[::1]]") || strings.Contains(msg, " ::1:3309") {
				t.Errorf("%s(host %q) must name the server as [::1]:3309, got:\n%s", name, host, msg)
			}
		}
	}
}

// GH#1111: Regression — safe recovery paths must be suggested before destructive ones.
// Verify that diagnostic commands appear before any mention of --force.
func TestInitGuardServerMessage_DiagnosticsBeforeForce(t *testing.T) {
	err := initGuardServerMessage("test_beads", "127.0.0.1", 3307, "test", "")
	msg := err.Error()

	doctorIdx := strings.Index(msg, "bd doctor")
	forceIdx := strings.Index(msg, "--force")

	if doctorIdx == -1 {
		t.Fatal("message must contain 'bd doctor'")
	}
	if forceIdx == -1 {
		t.Fatal("message must contain '--force' (in caution section)")
	}
	if doctorIdx > forceIdx {
		t.Errorf("'bd doctor' (at %d) must appear before '--force' (at %d) in message:\n%s",
			doctorIdx, forceIdx, msg)
	}
}

// TestInitGuardMissingServerDBMessage_RefusalTextNoEcho extends ADR 0002
// Invariant 4 (error-text-no-echo) to the missing-database refusal, which the
// TestCheckRemoteSafety_*NoEcho family does not reach. The refusal must name
// --recreate-missing, since that opt-in is the documented way out, but must not
// spell out a runnable invocation of it: it also fires when the server merely
// could not be reached, and a one-liner copied from the error skips the
// diagnosis the message asks for. Both evidence arms are covered, with an empty
// prefix too, because the guard runs before --prefix is resolved and so sees
// the raw flag value, which may be "".
func TestInitGuardMissingServerDBMessage_RefusalTextNoEcho(t *testing.T) {
	for _, haveProjectID := range []bool{true, false} {
		for _, prefix := range []string{"myproject", ""} {
			msg := initGuardMissingServerDBMessage("myproject", "127.0.0.1", 3307, prefix, haveProjectID).Error()
			for _, line := range strings.Split(msg, "\n") {
				if strings.Contains(line, "--recreate-missing") &&
					(strings.Contains(line, "bd init") || strings.Contains(line, "--prefix")) {
					t.Errorf("haveProjectID=%v prefix=%q: refusal spells out a runnable --recreate-missing invocation %q:\n%s",
						haveProjectID, prefix, line, msg)
				}
			}
			if !strings.Contains(msg, "--recreate-missing") {
				t.Errorf("haveProjectID=%v prefix=%q: refusal must still name the --recreate-missing opt-in:\n%s",
					haveProjectID, prefix, msg)
			}
			if !strings.Contains(msg, "bd help init-safety") {
				t.Errorf("haveProjectID=%v prefix=%q: refusal does not point to 'bd help init-safety':\n%s",
					haveProjectID, prefix, msg)
			}
		}
	}
}

// be-5up5: 2026-08-11 fleet-wide data loss. With no local Dolt storage for
// this project, the filesystem cannot tell a genuine fresh clone from an
// existing project whose server-side database was lost — doltDirExists==false
// (GH#2433's signal) is true of both. A non-empty project_id in metadata.json
// is taken as evidence of a prior init, so this is treated as an existing
// project recovering from a missing database, not GH#2433's fresh-clone case
// (whose fixture carries no project_id — see
// TestInitGuard_FreshCloneWithMetadataJSON above; ADR 0004 records why that
// signal is kept despite clones inheriting it). init must refuse and name a
// restore path rather than bd bootstrap, and must not silently recreate an
// empty database on the server (the state that reproduced the 2026-08-11
// loss).
func TestInitGuard_ExistingProjectMissingServerDB_Refuses(t *testing.T) {
	testutil.RequireDoltBinary(t)

	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()

	dataDir := t.TempDir()
	port := testutil.StartDoltSQLServer(t, dataDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(port))

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}

	// The server above has no "myproject" database — simulating server-side
	// data loss on an existing project, not a never-initialized clone.
	metadata := map[string]interface{}{
		"database":      "dolt",
		"backend":       "dolt",
		"dolt_mode":     "server",
		"dolt_database": "myproject",
		"project_id":    "existing-0000-1111-2222-333344445555",
	}
	data, _ := json.Marshal(metadata)
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
		t.Fatal(err)
	}

	err := checkExistingBeadsDataAt(beadsDir, "myproject")
	if err == nil {
		t.Fatal("existing project (non-empty project_id) with missing server-side database must refuse init, got nil error")
	}
	if !strings.Contains(err.Error(), "not found on server") {
		t.Errorf("expected refusal message about missing database, got: %v", err)
	}
	if strings.Contains(err.Error(), "init --force") {
		t.Errorf("message must NOT suggest deprecated --force, got:\n%s", err)
	}
	if strings.Contains(err.Error(), "bd bootstrap") {
		t.Errorf("message must NOT recommend bd bootstrap for a server-mode workspace (bootstrap has its own related mode-blind create bug — be-cy41), got:\n%s", err)
	}
	if !strings.Contains(err.Error(), "bd backup restore") {
		t.Errorf("message must name a recovery path, got:\n%s", err)
	}
	// Positive half of the evidence pin; the negative half is in
	// TestInitGuard_ReinitLocal_NoProjectID_DataDirPresent_StillBlocks. This
	// cell HAS a project_id, so citing metadata.json is accurate here and the
	// operator should be told exactly which artifact proves prior init.
	if !strings.Contains(err.Error(), "metadata.json has a project_id") {
		t.Errorf("with a project_id present the refusal should cite that evidence, got:\n%s", err)
	}
}

// be-ab3b: TestInitGuard_ExistingProjectMissingServerDB_Refuses above proves
// initAllowRecreateMissing is REQUIRED (refuses without it); this proves it is
// SUFFICIENT (permits init to proceed with it), covering both guard sites the
// flag gates inside checkExistingBeadsDataAt — "server reachable, database
// confirmed missing" and "server unreachable, or errored, while checking".
// Cited by branch rather than by line: this campaign keeps editing the
// enclosing function, so line numbers here go stale by construction.
//
// Without this, a wiring bug could silently strand the documented
// --recreate-missing recovery path (asymmetric risk: fails safe by blocking a
// legitimate recreate, but untested is untested).
func TestInitGuard_ExistingProjectMissingServerDB_RecreateMissingAllows(t *testing.T) {
	oldAllow := initAllowRecreateMissing
	initAllowRecreateMissing = true
	defer func() { initAllowRecreateMissing = oldAllow }()

	newExistingProjectMetadata := func() []byte {
		metadata := map[string]interface{}{
			"database":      "dolt",
			"backend":       "dolt",
			"dolt_mode":     "server",
			"dolt_database": "myproject",
			"project_id":    "existing-0000-1111-2222-333344445555",
		}
		data, _ := json.Marshal(metadata)
		return data
	}

	t.Run("server_reachable_db_missing", func(t *testing.T) {
		testutil.RequireDoltBinary(t)

		oldServerMode := serverMode
		serverMode = true
		defer func() { serverMode = oldServerMode }()

		dataDir := t.TempDir()
		port := testutil.StartDoltSQLServer(t, dataDir)
		t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(port))

		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}

		// Same fixture as TestInitGuard_ExistingProjectMissingServerDB_Refuses
		// (existing project, server up, "myproject" DB absent) — only
		// initAllowRecreateMissing differs.
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), newExistingProjectMetadata(), 0644); err != nil {
			t.Fatal(err)
		}

		if err := checkExistingBeadsDataAt(beadsDir, "myproject"); err != nil {
			t.Fatalf("existing project with --recreate-missing must permit init to proceed when the server-side database is missing, got refusal: %v", err)
		}
	})

	t.Run("server_unreachable", func(t *testing.T) {
		oldServerMode := serverMode
		serverMode = true
		defer func() { serverMode = oldServerMode }()

		// Port 1 is a privileged port nothing listens on in test environments —
		// same deterministic-unreachable technique as
		// TestInitGuardDBCheck_ServerUnreachable. No real dolt server needed:
		// this exercises the "server unreachable or error during check" branch,
		// not the "confirmed missing" branch above.
		t.Setenv("BEADS_DOLT_SERVER_PORT", "1")

		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), newExistingProjectMetadata(), 0644); err != nil {
			t.Fatal(err)
		}

		if err := checkExistingBeadsDataAt(beadsDir, "myproject"); err != nil {
			t.Fatalf("existing project with --recreate-missing must permit init to proceed even when the server is unreachable, got refusal: %v", err)
		}
	})
}

// TestInitGuard_UnreachableServerRefuses covers the second guard site — server
// unreachable, or errored while checking — on the REFUSE side.
//
// Review of PR #5791, item 2: the PR claimed
// TestInitGuard_ExistingProjectMissingServerDB_Refuses covered both the
// reachable-but-missing and the server-unreachable cases, but that test starts
// a live server, so it only ever exercises the first. The unreachable site had
// coverage only on the permit side (the BEADS_DOLT_SERVER_PORT=1 subtest of
// _RecreateMissingAllows), which would not notice if the refusal there were
// dropped. Needs no Dolt binary: port 1 is unreachable by construction.
func TestInitGuard_UnreachableServerRefuses(t *testing.T) {
	oldAllow := initAllowRecreateMissing
	initAllowRecreateMissing = false
	defer func() { initAllowRecreateMissing = oldAllow }()

	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()

	t.Setenv("BEADS_DOLT_SERVER_PORT", "1")

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}

	metadata := map[string]interface{}{
		"database":      "dolt",
		"backend":       "dolt",
		"dolt_mode":     "server",
		"dolt_database": "myproject",
		"project_id":    "existing-0000-1111-2222-333344445555",
	}
	data, _ := json.Marshal(metadata)
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
		t.Fatal(err)
	}

	err := checkExistingBeadsDataAt(beadsDir, "myproject")
	if err == nil {
		t.Fatal("existing project whose server could not be reached must refuse init, got nil error")
	}
	if !strings.Contains(err.Error(), "not found on server") {
		t.Errorf("expected the missing-database refusal, got: %v", err)
	}
	if !strings.Contains(err.Error(), "bd backup restore") {
		t.Errorf("message must name a recovery path, got:\n%s", err)
	}
}

// TestInitGuard_ReinitLocalDoesNotBypassMissingServerDB is the review's item 1.
//
// --force is a deprecated alias for --reinit-local, and --reinit-local skips
// checkExistingBeadsData entirely. The reinit path's own typed confirmation
// keys on countExistingIssues, which returns 0 or an error in exactly the case
// where the server-side database is missing — so before this fix,
// `bd init --force` against a lost database created a fresh empty one with no
// prompt and no destroy token. That is the 2026-08-11 fleet-wide data-loss
// reflex, reached through the flag an operator in a panic is most likely to
// reach for, and it is what makes --recreate-missing's "never implied by
// --force" help text an honest guarantee rather than an aspiration.
//
// guardMissingServerDatabaseAt is the narrow guard the reinit path now runs.
// The subtests pin both halves: it must refuse without --recreate-missing, and
// must still permit with it (otherwise the documented recovery path is dead).
func TestInitGuard_ReinitLocalDoesNotBypassMissingServerDB(t *testing.T) {
	newExistingProjectWorkspace := func(t *testing.T) string {
		t.Helper()
		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}
		metadata := map[string]interface{}{
			"database":      "dolt",
			"backend":       "dolt",
			"dolt_mode":     "server",
			"dolt_database": "myproject",
			"project_id":    "existing-0000-1111-2222-333344445555",
		}
		data, _ := json.Marshal(metadata)
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
			t.Fatal(err)
		}
		return beadsDir
	}

	t.Run("refuses without --recreate-missing", func(t *testing.T) {
		oldAllow := initAllowRecreateMissing
		initAllowRecreateMissing = false
		defer func() { initAllowRecreateMissing = oldAllow }()
		oldServerMode := serverMode
		serverMode = true
		defer func() { serverMode = oldServerMode }()
		t.Setenv("BEADS_DOLT_SERVER_PORT", "1")

		err := guardMissingServerDatabaseAt(newExistingProjectWorkspace(t), "myproject")
		if err == nil {
			t.Fatal("bd init --force/--reinit-local against a missing server-side database must refuse, got nil error")
		}
		if !strings.Contains(err.Error(), "not found on server") {
			t.Errorf("expected the missing-database refusal, got: %v", err)
		}
	})

	t.Run("permits with --recreate-missing", func(t *testing.T) {
		oldAllow := initAllowRecreateMissing
		initAllowRecreateMissing = true
		defer func() { initAllowRecreateMissing = oldAllow }()
		oldServerMode := serverMode
		serverMode = true
		defer func() { serverMode = oldServerMode }()
		t.Setenv("BEADS_DOLT_SERVER_PORT", "1")

		if err := guardMissingServerDatabaseAt(newExistingProjectWorkspace(t), "myproject"); err != nil {
			t.Fatalf("--recreate-missing must still authorize the reinit path, got: %v", err)
		}
	})

	t.Run("stays silent on a fresh clone with no project_id", func(t *testing.T) {
		oldAllow := initAllowRecreateMissing
		initAllowRecreateMissing = false
		defer func() { initAllowRecreateMissing = oldAllow }()
		oldServerMode := serverMode
		serverMode = true
		defer func() { serverMode = oldServerMode }()
		t.Setenv("BEADS_DOLT_SERVER_PORT", "1")

		tmpDir := t.TempDir()
		beadsDir := filepath.Join(tmpDir, ".beads")
		if err := os.MkdirAll(beadsDir, 0755); err != nil {
			t.Fatal(err)
		}
		metadata := map[string]interface{}{
			"database":      "dolt",
			"backend":       "dolt",
			"dolt_mode":     "server",
			"dolt_database": "myproject",
			// no project_id: a genuine fresh clone, which --reinit-local must
			// still be able to initialize.
		}
		data, _ := json.Marshal(metadata)
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
			t.Fatal(err)
		}

		if err := guardMissingServerDatabaseAt(beadsDir, "myproject"); err != nil {
			t.Fatalf("a fresh clone (no project_id) must not be blocked by this guard, got: %v", err)
		}
	})
}

// TestInitGuard_SharedServerMode_MissingServerDB_Refuses pins the shared-server
// case, which the per-project tests above cannot reach.
//
// guardMissingServerDatabaseAt used to stat doltserver.ResolveDoltDir(beadsDir)
// and return early when it was a directory, treating that as "there is local
// data to protect". In shared-server mode ResolveDoltDir returns the
// machine-global ~/.beads/shared-server/dolt, and SharedDoltDir() MkdirAlls it
// — so the stat always succeeded and checkDatabaseOnServer was never reached.
// The guard was a no-op in exactly the topology the 2026-08-11 loss happened
// in, while passing every per-project test.
//
// Here the server is REACHABLE and simply does not have this project's
// database — the actual loss shape, not an unreachable-host stand-in.
func TestInitGuard_SharedServerMode_MissingServerDB_Refuses(t *testing.T) {
	testutil.RequireDoltBinary(t)

	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()

	// Shared-server mode, redirected so SharedDoltDir() resolves (and
	// MkdirAlls) inside the test's own tree rather than the developer's.
	//
	// Set BEADS_SHARED_SERVER_DIR, not HOME: SharedServerPath() reads that
	// variable FIRST and only falls back to os.UserHomeDir(). Redirecting HOME
	// alone left an ambient BEADS_SHARED_SERVER_DIR winning -- the pair then
	// wrote into, and asserted against, the developer's real
	// ~/.beads/shared-server/dolt, and _Refuses failed spuriously if a real
	// "myproject" lived there. HOME is also a no-op on Windows, where
	// os.UserHomeDir() reads %USERPROFILE%.
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "shared-server"))
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	if !doltserver.IsSharedServerMode() {
		t.Fatal("precondition: BEADS_DOLT_SHARED_SERVER=1 did not enable shared-server mode")
	}

	dataDir := t.TempDir()
	port := testutil.StartDoltSQLServer(t, dataDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(port))

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	metadata := map[string]interface{}{
		"database":      "dolt",
		"backend":       "dolt",
		"dolt_mode":     "server",
		"dolt_database": "myproject",
		"project_id":    "shared-0000-1111-2222-333344445555",
	}
	data, _ := json.Marshal(metadata)
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
		t.Fatal(err)
	}

	// The regression this pins: the shared dolt dir exists (MkdirAll'd on
	// resolve) but holds no database for this project.
	sharedDolt, err := doltserver.SharedDoltDir()
	if err != nil {
		t.Fatalf("SharedDoltDir: %v", err)
	}
	if _, statErr := os.Stat(sharedDolt); statErr != nil {
		t.Fatalf("precondition: shared dolt dir %q should exist after resolve: %v", sharedDolt, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(sharedDolt, "myproject")); statErr == nil {
		t.Fatalf("precondition: shared dolt dir must NOT hold a myproject database")
	}

	err = guardMissingServerDatabaseAt(beadsDir, "myproject")
	if err == nil {
		t.Fatal("shared-server mode with a reachable server and no myproject database must refuse init, got nil error " +
			"(the guard returned early on the machine-global shared dolt dir instead of checking the server)")
	}
	if !strings.Contains(err.Error(), "not found on server") {
		t.Errorf("expected refusal message about missing database, got: %v", err)
	}
}

// TestInitGuard_SharedServerMode_PresentServerDB_Allows is the positive control
// for the test above: with this project's database actually present on the
// shared server, the guard must stay out of the way so --reinit-local and
// ordinary reinit keep working. Without this, tightening the guard could
// silently start refusing healthy shared-server workspaces.
func TestInitGuard_SharedServerMode_PresentServerDB_Allows(t *testing.T) {
	testutil.RequireDoltBinary(t)

	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()

	// BEADS_SHARED_SERVER_DIR, not HOME -- see _MissingServerDB_Refuses above.
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "shared-server"))
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")

	dataDir := t.TempDir()
	port := testutil.StartDoltSQLServer(t, dataDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(port))

	sharedDB, err := testutil.SetupSharedTestDB(port, "myproject")
	if err != nil {
		t.Fatalf("create myproject database on server: %v", err)
	}
	_ = sharedDB.Close()

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	metadata := map[string]interface{}{
		"database":      "dolt",
		"backend":       "dolt",
		"dolt_mode":     "server",
		"dolt_database": "myproject",
		"project_id":    "shared-0000-1111-2222-333344445555",
	}
	data, _ := json.Marshal(metadata)
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
		t.Fatal(err)
	}

	// Give this project a database directory under the shared data dir, the
	// way a real shared-mode install has one. Without it this test returned
	// nil via the server check alone, so nothing pinned the local-database
	// early return -- reverting that early return left this test green.
	sharedDolt, err := doltserver.SharedDoltDir()
	if err != nil {
		t.Fatalf("SharedDoltDir: %v", err)
	}
	localDB := filepath.Join(sharedDolt, "myproject", ".dolt")
	if err := os.MkdirAll(localDB, 0755); err != nil {
		t.Fatal(err)
	}
	if info, statErr := os.Stat(localDB); statErr != nil || !info.IsDir() {
		t.Fatalf("precondition: %q must exist: %v", localDB, statErr)
	}

	if err := guardMissingServerDatabaseAt(beadsDir, "myproject"); err != nil {
		t.Fatalf("database present on the shared server must NOT be refused, got: %v", err)
	}

	// Pin the early return specifically: with the server gone entirely, the
	// local database directory alone must still keep the guard out of the way.
	// This is the assertion that goes red if the early return is removed.
	t.Setenv("BEADS_DOLT_SERVER_PORT", "1")
	if err := guardMissingServerDatabaseAt(beadsDir, "myproject"); err != nil {
		t.Fatalf("this project's local database directory must satisfy the guard without reaching the server, got: %v", err)
	}
}

// startProjectServerModeGuardFixture builds the state a real server-mode
// workspace is in after its server-side database is lost: a Dolt data
// directory that exists (ensureDoltInit MkdirAlls it and runs `dolt init`
// there at first init, and DROP DATABASE does not remove it), holding NO
// subdirectory for this project's database, against a live server that does
// not have the database either.
//
// The pre-existing _Refuses/_RecreateMissingAllows fixtures omit the data
// directory entirely, which is why they passed while the guard was probing it:
// their `!localDatabaseExists` was true for the wrong reason. Round-3 MAJOR-1 /
// round-4 finding 1 is exactly the gap between those fixtures and this one.
func startProjectServerModeGuardFixture(t *testing.T, dbName string) string {
	t.Helper()
	testutil.RequireDoltBinary(t)

	// Per-project server mode, pinned rather than inherited: an ambient
	// BEADS_DOLT_SHARED_SERVER or BEADS_DOLT_DATA_DIR would otherwise
	// redirect ResolveDoltDir out of this test's tree (round-3 MINOR-2 is the
	// same class of ambient-env leak, one variable over).
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "0")
	t.Setenv("BEADS_DOLT_DATA_DIR", "")
	if doltserver.IsSharedServerMode() {
		t.Fatal("precondition: this test requires per-project server mode")
	}

	dataDir := t.TempDir()
	port := testutil.StartDoltSQLServer(t, dataDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", strconv.Itoa(port))

	tmpDir := t.TempDir()
	beadsDir := filepath.Join(tmpDir, ".beads")
	if err := os.MkdirAll(beadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	metadata := map[string]interface{}{
		"database":      "dolt",
		"backend":       "dolt",
		"dolt_mode":     "server",
		"dolt_database": dbName,
		"project_id":    "existing-0000-1111-2222-333344445555",
	}
	data, _ := json.Marshal(metadata)
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), data, 0644); err != nil {
		t.Fatal(err)
	}

	// The regression this pins: the DATA directory is present, the way it is
	// on every initialized workspace...
	doltDir := doltserver.ResolveDoltDir(beadsDir)
	if err := os.MkdirAll(filepath.Join(doltDir, ".dolt"), 0755); err != nil {
		t.Fatal(err)
	}
	if info, statErr := os.Stat(doltDir); statErr != nil || !info.IsDir() {
		t.Fatalf("precondition: dolt data dir %q must exist: %v", doltDir, statErr)
	}
	// ...while this project's own database directory is NOT.
	if _, statErr := os.Stat(filepath.Join(doltDir, dbName, ".dolt")); statErr == nil {
		t.Fatalf("precondition: data dir must NOT hold a %q database", dbName)
	}
	return beadsDir
}

// TestInitGuard_ExistingProjectMissingServerDB_DataDirPresent_Refuses is the
// negative half of round-3 MAJOR-1. With the data directory present — the real
// state of every initialized workspace — the guard must still reach the FR-010
// missing-database branch and refuse, rather than falling through to the false
// "already initialized" message.
func TestInitGuard_ExistingProjectMissingServerDB_DataDirPresent_Refuses(t *testing.T) {
	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()
	oldAllow := initAllowRecreateMissing
	initAllowRecreateMissing = false
	defer func() { initAllowRecreateMissing = oldAllow }()

	beadsDir := startProjectServerModeGuardFixture(t, "myproject")

	err := checkExistingBeadsDataAt(beadsDir, "myproject")
	if err == nil {
		t.Fatal("existing project whose server-side database is gone must refuse init, got nil error")
	}
	if !strings.Contains(err.Error(), "not found on server") {
		t.Errorf("guard fell through to the wrong branch: expected the missing-database refusal, got:\n%v", err)
	}
	// The false message this replaces: alreadyInitialized() announces a
	// database that is NOT there and routes the operator at --reinit-local,
	// which recreates it empty. Match on its own distinguishing line -- the
	// correct refusal above legitimately says "was already initialized",
	// meaning the WORKSPACE was, which is the whole basis for refusing.
	if strings.Contains(err.Error(), "Found existing Dolt database") {
		t.Errorf("refusal must not announce a database that is gone, got:\n%v", err)
	}
}

// TestInitGuard_RecreateMissing_ReachesOptIn_DataDirPresent is the blocker
// itself: four surfaces (the --recreate-missing flag help, `bd help
// init-safety`, docs/recovery/init-safety.md and the guard's own refusal text)
// told the operator to run `bd init --recreate-missing --prefix <p>`. With the
// data directory present, that command could not reach its own opt-in and
// exited 1 with the false "already initialized" message — so the documented
// recovery was a dead end, and the only thing that worked (--reinit-local
// --recreate-missing) was named nowhere. The refusal text has since stopped
// spelling the command out (it names the flag and routes to `bd help
// init-safety`; see TestInitGuardMissingServerDBMessage_RefusalTextNoEcho),
// but the other three surfaces still document it.
func TestInitGuard_RecreateMissing_ReachesOptIn_DataDirPresent(t *testing.T) {
	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()
	oldAllow := initAllowRecreateMissing
	initAllowRecreateMissing = true
	defer func() { initAllowRecreateMissing = oldAllow }()

	beadsDir := startProjectServerModeGuardFixture(t, "myproject")

	if err := checkExistingBeadsDataAt(beadsDir, "myproject"); err != nil {
		t.Fatalf("bd init --recreate-missing must reach its opt-in and permit init when the configured database is gone; got:\n%v", err)
	}
}

// TestInitGuard_NoProjectID_DataDirPresent_StillBlocks pins the narrowing that
// keeps the finding-1 fix from widening what fails OPEN.
//
// A pre-GH#2372 workspace carries no project_id, so `existingProject` is false
// and the FR-010 branch would otherwise permit init. Before the fix that branch
// was simply never reached in this state — the data-dir stat sent every such
// workspace to the "already initialized" refusal — so permitting it now would
// be a NEW silent-empty-recreate path on exactly the installed base this guard
// exists to protect. It stays blocked. Only an explicit --recreate-missing
// opens it, which the companion test below asserts.
func TestInitGuard_NoProjectID_DataDirPresent_StillBlocks(t *testing.T) {
	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()
	oldAllow := initAllowRecreateMissing
	initAllowRecreateMissing = false
	defer func() { initAllowRecreateMissing = oldAllow }()

	beadsDir := startProjectServerModeGuardFixture(t, "myproject")
	stripProjectID(t, beadsDir)

	err := checkExistingBeadsDataAt(beadsDir, "myproject")
	if err == nil {
		t.Fatal("a workspace with a local Dolt data directory must not be permitted to " +
			"silently recreate its missing database just because it predates project_id")
	}
}

// TestInitGuard_NoProjectID_DataDirPresent_RecreateMissingAllows is the
// positive control for the test above: the explicit per-invocation opt-in is
// the one thing that opens that state, so the operator still has a documented
// way forward rather than a dead end.
func TestInitGuard_NoProjectID_DataDirPresent_RecreateMissingAllows(t *testing.T) {
	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()
	oldAllow := initAllowRecreateMissing
	initAllowRecreateMissing = true
	defer func() { initAllowRecreateMissing = oldAllow }()

	beadsDir := startProjectServerModeGuardFixture(t, "myproject")
	stripProjectID(t, beadsDir)

	if err := checkExistingBeadsDataAt(beadsDir, "myproject"); err != nil {
		t.Fatalf("--recreate-missing must still permit init for a pre-project_id workspace; got:\n%v", err)
	}
}

// stripProjectID rewrites the fixture's metadata.json without project_id,
// reproducing a workspace initialized before GH#2372 minted the field.
func stripProjectID(t *testing.T, beadsDir string) {
	t.Helper()
	path := filepath.Join(beadsDir, "metadata.json")
	raw, err := os.ReadFile(path) // #nosec G304 -- test fixture path
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]interface{}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	delete(meta, "project_id")
	out, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0600); err != nil {
		t.Fatal(err)
	}
}

// TestInitGuard_ReinitLocal_NoProjectID_DataDirPresent_StillBlocks is the
// --reinit-local/--force mirror of
// TestInitGuard_NoProjectID_DataDirPresent_StillBlocks, and closes ADR-0004
// follow-up 1: the two guards must agree about a pre-GH#2372 workspace whose
// local database was lost.
//
// guardMissingServerDatabaseAt used to return nil on an empty project_id
// BEFORE it ever reached its per-database probe, so such a workspace was
// protected under plain `bd init` (which probes first) and waved straight
// through under --reinit-local/--force — the one guard whose entire purpose is
// to be that flag pair's safety net. The flags an operator reaches for in a
// panic were the weaker path.
func TestInitGuard_ReinitLocal_NoProjectID_DataDirPresent_StillBlocks(t *testing.T) {
	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()
	oldAllow := initAllowRecreateMissing
	initAllowRecreateMissing = false
	defer func() { initAllowRecreateMissing = oldAllow }()

	beadsDir := startProjectServerModeGuardFixture(t, "myproject")
	stripProjectID(t, beadsDir)

	err := guardMissingServerDatabaseAt(beadsDir, "myproject")
	if err == nil {
		t.Fatal("--reinit-local/--force must not wave through a workspace with local Dolt storage " +
			"whose database is gone, just because it predates project_id")
	}
	if !strings.Contains(err.Error(), "not found on server") {
		t.Errorf("expected the missing-database refusal, got:\n%v", err)
	}
	// Negative half of the evidence pin (twin of the assertion in
	// TestInitGuard_ExistingProjectMissingServerDB_Refuses): this cell is
	// reached precisely BECAUSE metadata.json carries no project_id — only the
	// local Dolt storage proves prior use. A refusal that cites project_id
	// evidence here sends an operator auditing metadata.json mid-recovery
	// looking for something that was never there. Asserting the absence of the
	// false claim rather than the presence of particular prose, so rewording
	// the message cannot make this stale.
	if strings.Contains(err.Error(), "metadata.json has a project_id") {
		t.Errorf("refusal must not assert project_id evidence in the no-project_id cell, got:\n%s", err)
	}
}

// TestInitGuard_ReinitLocal_NoProjectID_NoDataDir_Allows is the positive
// control: with nothing local at all, this really is a fresh clone and
// --reinit-local must still work. It pins the coarse-directory permit
// condition, so the fix above cannot be over-applied into refusing every
// pre-GH#2372 workspace.
func TestInitGuard_ReinitLocal_NoProjectID_NoDataDir_Allows(t *testing.T) {
	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()
	oldAllow := initAllowRecreateMissing
	initAllowRecreateMissing = false
	defer func() { initAllowRecreateMissing = oldAllow }()

	beadsDir := startProjectServerModeGuardFixture(t, "myproject")
	stripProjectID(t, beadsDir)

	// Remove the local Dolt data directory the fixture created, leaving the
	// genuine fresh-clone shape: tracked metadata.json and nothing else.
	if err := os.RemoveAll(doltserver.ResolveDoltDir(beadsDir)); err != nil {
		t.Fatal(err)
	}

	if err := guardMissingServerDatabaseAt(beadsDir, "myproject"); err != nil {
		t.Fatalf("a fresh clone with no local Dolt storage and no project_id must not be refused; got:\n%v", err)
	}
}

// TestInitGuard_ReinitLocal_NoProjectID_RecreateMissingAllows pins that the
// documented resolution path still opens the state the first test refuses.
func TestInitGuard_ReinitLocal_NoProjectID_RecreateMissingAllows(t *testing.T) {
	oldServerMode := serverMode
	serverMode = true
	defer func() { serverMode = oldServerMode }()
	oldAllow := initAllowRecreateMissing
	initAllowRecreateMissing = true
	defer func() { initAllowRecreateMissing = oldAllow }()

	beadsDir := startProjectServerModeGuardFixture(t, "myproject")
	stripProjectID(t, beadsDir)

	if err := guardMissingServerDatabaseAt(beadsDir, "myproject"); err != nil {
		t.Fatalf("--recreate-missing must still permit --reinit-local for a pre-project_id workspace; got:\n%v", err)
	}
}

// initServerModeUnreachableWorkspace writes the GH#8836 fixture: a fresh
// clone whose committed metadata.json declares server mode at 127.0.0.1:1
// (dolt_database myproject) with no project_id and no local dolt/ directory.
// It returns the workspace's .beads directory. Port 1 refuses connections at
// once — the deterministic-unreachable technique
// TestInitGuard_UnreachableServerRefuses uses — so no Dolt binary is needed.
func initServerModeUnreachableWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	beadsDir := filepath.Join(ws, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := `{"database":"dolt","backend":"dolt","dolt_mode":"server","dolt_server_host":"127.0.0.1","dolt_server_port":1,"dolt_database":"myproject"}`
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	return beadsDir
}

// initServerModeUnreachableEnv isolates an in-process `bd init` against the
// unreachable server: it chdirs into the workspace's project, exports
// BEADS_DIR and the port-1 endpoint, keeps bd from starting a server of its
// own, and snapshots the globals plus cobra flags an init RunE mutates.
// resetInitFlagsForServerInit lives in a cgo-tagged file, so this file
// resets through resetCommandFlags directly.
func initServerModeUnreachableEnv(t *testing.T, beadsDir string) {
	t.Helper()
	saveAndRestoreGlobals(t)
	saveStorageMode(t)
	// saveStorageMode exports BEADS_DOLT_SHARED_SERVER=0, but
	// initModeExplicitlyRequested treats any non-empty value as an explicit
	// mode choice, which would stop init from inheriting server mode from
	// metadata.json — the same trap initGuardE2EEnv documents for the child
	// environment. An empty value keeps shared mode off the same way.
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	oldAllow := initAllowRecreateMissing
	t.Cleanup(func() { initAllowRecreateMissing = oldAllow })
	beads.ResetCaches()
	git.ResetCaches()
	t.Cleanup(func() {
		beads.ResetCaches()
		git.ResetCaches()
	})
	t.Chdir(filepath.Dir(beadsDir))
	t.Setenv("BEADS_DIR", beadsDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", "1")
	t.Setenv("BEADS_DOLT_AUTO_START", "0")
	t.Cleanup(func() { resetCommandFlags(rootCmd) })
}

// TestInitServerModeFailedOpenLeavesNoDataDir pins GH#8836 AC-1: a
// server-mode `bd init` that fails before its store opens (the external
// server is unreachable) must not leave the empty .beads/dolt marker
// directory behind. bd creates that directory before the store open, and a
// retry's guard reads it as local evidence of an earlier initialization —
// refusing a workspace where no database exists and the server was never
// reached.
func TestInitServerModeFailedOpenLeavesNoDataDir(t *testing.T) {
	beadsDir := initServerModeUnreachableWorkspace(t)
	initServerModeUnreachableEnv(t, beadsDir)

	resetCommandFlags(rootCmd)
	rootCmd.SetArgs([]string{"init", "--prefix", "demo", "--non-interactive"})
	var runErr error
	stderr := captureStderr(t, func() { runErr = rootCmd.Execute() })
	if runErr == nil {
		t.Fatalf("init against an unreachable server must fail, got success:\n%s", stderr)
	}
	if !strings.Contains(stderr, "failed to open Dolt store") {
		t.Fatalf("init must fail at the store open, got error %v and output:\n%s", runErr, stderr)
	}
	if _, err := os.Lstat(filepath.Join(beadsDir, "dolt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed server-mode init must not leave the empty data-dir marker behind (GH#8836), stat err = %v", err)
	}
	// The guard's own answer for the workspace afterwards: nothing was
	// initialized, so a plain init must be permitted again, not refused as
	// already initialized.
	if err := checkExistingBeadsDataAt(beadsDir, "demo"); err != nil {
		t.Errorf("checkExistingBeadsDataAt after a failed init must permit a retry, got refusal:\n%v", err)
	}
}

// TestInitServerModeFailedOpenRetrySameError pins GH#8836 AC-2: after that
// failed first init, a retry with the server still unreachable fails the
// same way — the store-open error naming the unreachable endpoint — and
// never claims an existing database, an already-initialized workspace, or
// offers --reinit-local.
func TestInitServerModeFailedOpenRetrySameError(t *testing.T) {
	beadsDir := initServerModeUnreachableWorkspace(t)
	initServerModeUnreachableEnv(t, beadsDir)

	args := []string{"init", "--prefix", "demo", "--non-interactive"}
	resetCommandFlags(rootCmd)
	rootCmd.SetArgs(args)
	var first error
	firstStderr := captureStderr(t, func() { first = rootCmd.Execute() })
	if first == nil || !strings.Contains(firstStderr, "failed to open Dolt store") {
		t.Fatalf("precondition: the first init must fail at the store open, got %v:\n%s", first, firstStderr)
	}

	resetCommandFlags(rootCmd)
	rootCmd.SetArgs(args)
	var second error
	secondStderr := captureStderr(t, func() { second = rootCmd.Execute() })
	if second == nil {
		t.Fatalf("the retry must still fail: the server is still unreachable, got success:\n%s", secondStderr)
	}
	if !strings.Contains(secondStderr, "failed to open Dolt store") || !strings.Contains(secondStderr, "unreachable at 127.0.0.1:1") {
		t.Errorf("the retry must fail the same way the first run did, got error %v and output:\n%s", second, secondStderr)
	}
	for _, bad := range []string{"Found existing Dolt database", "already initialized", "--reinit-local"} {
		if strings.Contains(secondStderr, bad) || strings.Contains(second.Error(), bad) {
			t.Errorf("the retry after a failed init must not claim prior initialization (%q); no database exists and the server was never reached.\nfirst run:\n%s\nsecond run:\n%s", bad, firstStderr, secondStderr)
		}
	}
}

// TestInitServerModeFailedOpenInitIfMissingFails pins GH#8836 AC-3: after
// that failed first init, `bd init --init-if-missing` with the server still
// unreachable fails instead of reporting "Skipping init: workspace already
// initialized." — nothing was initialized, so there is nothing to skip over.
func TestInitServerModeFailedOpenInitIfMissingFails(t *testing.T) {
	beadsDir := initServerModeUnreachableWorkspace(t)
	initServerModeUnreachableEnv(t, beadsDir)

	resetCommandFlags(rootCmd)
	rootCmd.SetArgs([]string{"init", "--prefix", "demo", "--non-interactive"})
	var first error
	firstStderr := captureStderr(t, func() { first = rootCmd.Execute() })
	if first == nil || !strings.Contains(firstStderr, "failed to open Dolt store") {
		t.Fatalf("precondition: the first init must fail at the store open, got %v:\n%s", first, firstStderr)
	}

	resetCommandFlags(rootCmd)
	rootCmd.SetArgs([]string{"init", "--init-if-missing", "--non-interactive"})
	var second error
	secondStderr := captureStderr(t, func() { second = rootCmd.Execute() })
	if second == nil {
		t.Fatalf("--init-if-missing must fail when nothing could be initialized, got success:\n%s", secondStderr)
	}
	if strings.Contains(secondStderr, "Skipping init: workspace already initialized.") {
		t.Errorf("--init-if-missing must not report a skip after a failed init (GH#8836):\n%s", secondStderr)
	}
}

// TestInitServerModeFailedOpenKeepsPreexistingDataDir pins GH#8836 AC-4: a
// .beads/dolt directory that existed before the run — even empty — survives
// a server-mode init that passes the guard (--recreate-missing) and then
// fails at the store open. The failure cleanup only ever takes back a
// directory the failing run created itself; a pre-existing one is evidence
// this fix must not destroy (it is the same shape a successful
// external-server init leaves). Passes before the fix too: it pins the
// ownership check against a cleanup that forgets it.
func TestInitServerModeFailedOpenKeepsPreexistingDataDir(t *testing.T) {
	beadsDir := initServerModeUnreachableWorkspace(t)
	doltDir := filepath.Join(beadsDir, "dolt")
	if err := os.MkdirAll(doltDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initServerModeUnreachableEnv(t, beadsDir)

	resetCommandFlags(rootCmd)
	rootCmd.SetArgs([]string{"init", "--prefix", "demo", "--non-interactive", "--recreate-missing"})
	var runErr error
	stderr := captureStderr(t, func() { runErr = rootCmd.Execute() })
	if runErr == nil || !strings.Contains(stderr, "failed to open Dolt store") {
		t.Fatalf("precondition: the init must pass the guard and fail at the store open, got %v:\n%s", runErr, stderr)
	}
	if _, err := os.Lstat(doltDir); err != nil {
		t.Errorf("a data dir that existed before the run must survive a failed init (GH#8836): %v", err)
	}
}

// TestInitServerMarkerRemoveIfFailed pins GH#8836 AC-5: the marker's
// remove-if-failed contract. A directory the failing run created is removed
// only while it is still empty and still armed; an entry inside it, a keep()
// after the clone or store open succeeded, a successful run, a pre-existing
// directory and a symlink all leave the directory (and its contents) alone.
func TestInitServerMarkerRemoveIfFailed(t *testing.T) {
	failure := errors.New("failed to open Dolt store")

	t.Run("created_this_run_failed_empty_removed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dolt")
		m, err := createInitServerMarker(path)
		if err != nil {
			t.Fatalf("createInitServerMarker: %v", err)
		}
		m.removeIfFailed(failure)
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("the empty marker a failed run created must be removed, stat err = %v", statErr)
		}
	})

	t.Run("created_this_run_failed_holds_entry_kept", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dolt")
		m, err := createInitServerMarker(path)
		if err != nil {
			t.Fatalf("createInitServerMarker: %v", err)
		}
		entry := filepath.Join(path, "clone")
		if err := os.WriteFile(entry, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		m.removeIfFailed(failure)
		if _, statErr := os.Lstat(entry); statErr != nil {
			t.Errorf("a marker holding an entry must be kept with its contents: %v", statErr)
		}
	})

	t.Run("created_this_run_kept_then_failed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dolt")
		m, err := createInitServerMarker(path)
		if err != nil {
			t.Fatalf("createInitServerMarker: %v", err)
		}
		m.keep()
		m.removeIfFailed(failure)
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Errorf("a disarmed marker (clone or store open succeeded) must be kept: %v", statErr)
		}
	})

	t.Run("created_this_run_succeeded", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dolt")
		m, err := createInitServerMarker(path)
		if err != nil {
			t.Fatalf("createInitServerMarker: %v", err)
		}
		m.removeIfFailed(nil)
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Errorf("a successful run keeps its marker: %v", statErr)
		}
	})

	t.Run("preexisting_dir_failed_kept", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dolt")
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		m, err := createInitServerMarker(path)
		if err != nil {
			t.Fatalf("createInitServerMarker: %v", err)
		}
		m.removeIfFailed(failure)
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Errorf("a directory that existed before the run must be kept: %v", statErr)
		}
	})

	t.Run("symlink_to_dir_kept_with_target", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink: %v", err)
		}
		m, err := createInitServerMarker(link)
		if err != nil {
			t.Fatalf("createInitServerMarker: %v", err)
		}
		m.removeIfFailed(failure)
		if _, statErr := os.Lstat(link); statErr != nil {
			t.Errorf("a symlink marker must be kept: %v", statErr)
		}
		if _, statErr := os.Lstat(target); statErr != nil {
			t.Errorf("a symlink marker's target must be kept: %v", statErr)
		}
	})

	t.Run("nil_marker_no_op", func(t *testing.T) {
		var m *initServerMarker
		m.keep()
		m.removeIfFailed(failure) // must not panic
	})
}
