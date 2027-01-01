//go:build cgo

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// TestInitServerFlagAdmitsEmptyDoltRootWithoutConfig reproduces the retry shape
// with nothing on disk that records the server choice: an empty .beads/dolt and
// neither config.yaml nor metadata.json, so the --server flag is the only place
// the intent lives. The legacy guard used to refuse that init as a legacy Dolt
// workspace, so the workspace was never created and no bd command could repair
// it.
func TestInitServerFlagAdmitsEmptyDoltRootWithoutConfig(t *testing.T) {
	skipIfNoDolt(t)
	env := externalServerTestEnv(t)

	repoDir := t.TempDir()
	initGitRepo(t, repoDir)
	beadsDir := filepath.Join(repoDir, ".beads")
	if err := os.MkdirAll(filepath.Join(beadsDir, "dolt"), 0o700); err != nil {
		t.Fatal(err)
	}

	database := uniqueTestDBName(t)
	t.Cleanup(func() { dropTestDatabase(database, testDoltServerPort) })

	out, err := runExternalServerBD(t, repoDir, env, externalServerInitArgs(database)...)
	if err != nil {
		t.Fatalf("bd init --server over an empty .beads/dolt failed: %v\n%s", err, out)
	}
	assertCurrentVersionWitness(t, beadsDir)
}

// TestInitServerFlagRetryAfterFailedFirstAttempt replays the reported sequence: a
// first `bd init --server` that cannot reach a server fails, and the same
// command run again once the server is up must succeed instead of being refused
// as a legacy workspace. The failed attempt creates the local Dolt root before
// its store open and, since GH#8836, takes that empty .beads/dolt back, so it
// leaves neither a root nor a witness. The empty root an older bd's failed
// attempt left behind is TestInitServerFlagAdmitsEmptyDoltRootWithoutConfig's
// case.
func TestInitServerFlagRetryAfterFailedFirstAttempt(t *testing.T) {
	skipIfNoDolt(t)
	env := externalServerTestEnv(t)
	// The first attempt has to fail without starting a server of its own: one
	// that started and then failed would leave a populated .beads/dolt, which
	// the guard refuses by design. externalServerTestEnv pins
	// BEADS_DOLT_AUTO_START=0 for exactly that, which keeps the attempt
	// deterministic even once init's separate --external handling stops trying
	// to start a per-project server. Fail here, naming the reason, if a change to
	// that helper drops it.
	if !slices.Contains(env, "BEADS_DOLT_AUTO_START=0") {
		t.Fatal("externalServerTestEnv must set BEADS_DOLT_AUTO_START=0: the failed first attempt must not start a server of its own")
	}

	repoDir := t.TempDir()
	initGitRepo(t, repoDir)
	beadsDir := filepath.Join(repoDir, ".beads")

	database := uniqueTestDBName(t)
	t.Cleanup(func() { dropTestDatabase(database, testDoltServerPort) })

	out, err := runExternalServerBD(t, repoDir, env,
		externalServerInitArgs(database, "--server-port", strconv.Itoa(freeLoopbackPort(t)))...)
	if err == nil {
		t.Fatalf("precondition: bd init --server against an unreachable server succeeded:\n%s", out)
	}
	// The failed attempt must leave nothing of its own behind: the empty
	// .beads/dolt it created is taken back (GH#8836) and no witness is written.
	// Any leftover is a finding about init, not a reason to loosen what follows.
	if _, statErr := os.Lstat(filepath.Join(beadsDir, "dolt")); !os.IsNotExist(statErr) {
		entries, _ := os.ReadDir(filepath.Join(beadsDir, "dolt"))
		t.Fatalf("precondition: the failed first attempt should take back the .beads/dolt it created (GH#8836), found it with %d entries (stat err %v)", len(entries), statErr)
	}
	if _, statErr := os.Stat(filepath.Join(beadsDir, localVersionFile)); !os.IsNotExist(statErr) {
		t.Fatalf("precondition: the failed first attempt should leave no %s (stat err %v)", localVersionFile, statErr)
	}

	out, err = runExternalServerBD(t, repoDir, env, externalServerInitArgs(database)...)
	if err != nil {
		t.Fatalf("retrying bd init --server after the failed first attempt failed: %v\n%s", err, out)
	}
	assertCurrentVersionWitness(t, beadsDir)
}
