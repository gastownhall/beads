package doctor

import (
	"os"
	"testing"

	"github.com/steveyegge/beads/internal/testutil"
)

// suiteTempRoot is the TestMain-owned temp directory that t.TempDir must
// land under so SweepSuiteTestServers can reap leaked sql-servers.
var suiteTempRoot string

// suiteRootPrefix is this suite's PinSuiteTempRoot pattern without its
// random tail. SweepDeadSuiteRoots globs for it, so the two must not drift.
const suiteRootPrefix = "beads-doctor-tests-"

func TestTempDirLandsUnderSuiteSweepRoot(t *testing.T) {
	if suiteTempRoot == "" {
		t.Fatal("TestMain did not pin suiteTempRoot; leaked dolt sql-server processes cannot be swept")
	}
	tmp := t.TempDir()
	if !testutil.PathUnderSuiteRoot(tmp, suiteTempRoot) {
		t.Fatalf("t.TempDir() %q is not under suiteTempRoot %q", tmp, suiteTempRoot)
	}
}

// TestSuiteRunsInTestMode pins that the TestMain this build compiled, cgo
// or not, put the suite in test mode. Outside it the product's auto-start
// is live, and a fixture that resolves a server-mode workspace starts a
// detached dolt sql-server on any box with a dolt binary on PATH.
func TestSuiteRunsInTestMode(t *testing.T) {
	if got := os.Getenv("BEADS_TEST_MODE"); got != "1" {
		t.Fatalf("BEADS_TEST_MODE = %q in this suite, want \"1\": TestMain must set it so no fixture auto-starts a dolt sql-server", got)
	}
}
