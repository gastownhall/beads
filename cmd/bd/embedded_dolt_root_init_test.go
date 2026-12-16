//go:build cgo && unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestEmbeddedUnusableDoltRootInitFailsWithoutPanic covers the fresh-store
// half of GH#8819: `bd init` in an empty git repository under the unusable-
// HOME environment used to reach Dolt's InitRepo with the nil config from
// the failed global-config load and panic (exit 2, "panic:" on stderr). It
// must instead exit non-zero with an error naming HOME, and leave no
// database directory under .beads/embeddeddolt/.
func TestEmbeddedUnusableDoltRootInitFailsWithoutPanic(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt tests")
	}
	bd := buildEmbeddedBD(t)
	dir := t.TempDir()
	initGitRepoAt(t, dir)

	missingHome := doltRootBlockerHome(t)
	cmd := exec.Command(bd, "init", "--prefix", "dri", "--skip-hooks", "--skip-agents", "--quiet", "--non-interactive")
	cmd.Dir = dir
	cmd.Env = doltRootBrokenHomeEnv(dir, missingHome)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("bd init with an unusable HOME must refuse:\n%s", out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("error = %v (%T), want *exec.ExitError\n%s", err, err, out)
	}
	if exitErr.ExitCode() == 2 || strings.Contains(string(out), "panic:") {
		t.Fatalf("bd init panicked instead of refusing:\n%s", out)
	}
	if !strings.Contains(string(out), "HOME") || !strings.Contains(string(out), missingHome) {
		t.Errorf("refusal does not name HOME and the path:\n%s", out)
	}

	// The open was refused before the engine started: no database
	// directory may exist under .beads/embeddeddolt/. The CLI's own .lock
	// file — the flock acquireEmbeddedLock takes before any open — is not
	// a database; the storage tier pins the strict empty-data-dir version
	// (TestEmbeddedFreshOpenUnusableDoltRootDoesNotPanic).
	embedded := filepath.Join(dir, ".beads", "embeddeddolt")
	entries, statErr := os.ReadDir(embedded)
	if statErr != nil && !os.IsNotExist(statErr) {
		t.Fatalf("stat %s: %v", embedded, statErr)
	}
	var names []string
	for _, e := range entries {
		if e.Name() == ".lock" {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) > 0 {
		t.Fatalf("database directories exist under %s: %v", embedded, names)
	}
}
