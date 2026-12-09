//go:build cgo

package main

import (
	"os"
	"strings"
	"testing"
)

// TestEmbeddedSquashNoticesNameRebootstrapRule pins AC-8 of GH#8733
// (bd-f72aet): after bd dolt remote reset-data completes, and after bd
// flatten --force completes on a store with a configured remote, the output
// says that other clones must re-bootstrap, that bd refuses to pull or push
// from a clone still holding the old history, and that clones running an
// older bd are not protected.
func TestEmbeddedSquashNoticesNameRebootstrapRule(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "snr")

	remoteDir := setupBareGitRemote(t)
	if _, stderr, err := bdDoltSeparate(t, bd, dir, "remote", "add", "origin", "git+file://"+remoteDir); err != nil {
		t.Fatalf("bd dolt remote add failed: %v\nstderr:\n%s", err, stderr)
	}
	bdCreate(t, bd, dir, "one", "--type", "task")
	if stdout, stderr, err := bdDoltSeparate(t, bd, dir, "push"); err != nil {
		t.Fatalf("bd dolt push failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	resetOut := bdDolt(t, bd, dir, "remote", "reset-data", "origin", "--yes")
	assertSquashNotice(t, "bd dolt remote reset-data", resetOut)

	flattenOut := bdFlatten(t, bd, dir, "--force")
	assertSquashNotice(t, "bd flatten --force (remote configured)", flattenOut)
}

func assertSquashNotice(t *testing.T, op, out string) {
	t.Helper()
	for _, want := range []string{
		"re-bootstrap",            // other clones must re-bootstrap
		"refuses to pull or push", // bd's refusal is what protects the squash
		"older bd",                // mixed-version fleets are not protected
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%s output missing %q:\n%s", op, want, out)
		}
	}
}
