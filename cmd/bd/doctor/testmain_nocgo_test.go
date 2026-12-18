//go:build !cgo

package doctor

import (
	"fmt"
	"os"
	"testing"

	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/testutil"
)

// CGO_ENABLED=0 doctor tests compile this TestMain instead of the cgo e2e one.
// It puts the suite in test mode, as that one does, so no fixture starts a
// dolt sql-server, and it sweeps the suite's temp root afterwards in case
// one did (gastownhall/beads#5631).
func TestMain(m *testing.M) {
	os.Exit(testMainInner(m))
}

func testMainInner(m *testing.M) int {
	// A GIT_DIR/GIT_WORK_TREE leaked in from the invoking shell or a git hook
	// would route the fixture `git init`/`git config` writes in this suite
	// into that repository: the host checkout in the r880 clobber (wy-qlvlmf).
	if err := testutil.UnsetGitRepoLocationEnv(); err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		return 1
	}

	// Test mode turns the product's auto-start off (resolveAutoStart). This
	// build starts no test server of its own, so without it a fixture that
	// resolves a server-mode workspace starts a detached dolt sql-server
	// wherever a dolt binary new enough is on PATH, and ApplyLeakPolicy
	// below then fails the package after every test has passed.
	os.Setenv("BEADS_TEST_MODE", "1")
	defer os.Unsetenv("BEADS_TEST_MODE")

	// Clear out the roots of earlier runs of this suite whose process is
	// gone, before claiming one of our own. A `go test -timeout` panic skips
	// every defer here AND the post-run sweep, so the servers such a run
	// started outlive every cleanup this process installs and nothing ever
	// looks at that run's tree again (wy-j2zc8q). Roots with no owner marker,
	// and roots whose owner is still running, are left untouched.
	doltserver.SweepDeadSuiteRoots(os.TempDir(), suiteRootPrefix)

	root, err := testutil.PinSuiteTempRoot(suiteRootPrefix + "*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: suite temp root: %v\n", err)
		return 1
	}
	suiteTempRoot = root
	defer os.RemoveAll(root)

	// Claim the root for this process so the NEXT run can tell our debris
	// from a concurrent run's live tree.
	if err := doltserver.WriteSuiteOwnerMarker(root); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not claim suite temp root %s: %v\n", root, err)
	}

	code := m.Run()
	swept := doltserver.SweepSuiteTestServers(root)
	code = doltserver.ApplyLeakPolicy("cmd/bd/doctor", code, swept)
	return code
}
