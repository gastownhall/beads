//go:build cgo

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestProxiedServerGCDecayKeepsProtectedLabels is
// TestEmbeddedGCDecayKeepsProtectedLabels on the proxied route, whose `bd gc`
// decay reads labels.protected through its own unit of work rather than the
// store: with gt:merge-request named in the setting, the decay keeps a closed
// labeled bead and reports it as protected_label_skipped under --json
// (PR #8747).
func TestProxiedServerGCDecayKeepsProtectedLabels(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()

	bd := buildEmbeddedBD(t)
	p := newSharedProxiedProject(t, bd, "plp")
	if out, err := bdProxiedRun(t, bd, p.dir, "config", "set", "labels.protected", `["gt:merge-request"]`); err != nil {
		t.Fatalf("bd config set labels.protected: %v\n%s", err, out)
	}
	labeled := bdProxiedCreate(t, bd, p.dir, "merge mirror", "--id", "plp-gc1", "--type", "task", "--labels", "gt:merge-request").ID
	if out, err := bdProxiedRun(t, bd, p.dir, "close", labeled); err != nil {
		t.Fatalf("bd close %s: %v\n%s", labeled, err, out)
	}
	decayJSON := func(args ...string) map[string]any {
		t.Helper()
		stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, append(args, "--json")...)
		if err != nil {
			t.Fatalf("bd %s --json: %v\n%s\n%s", strings.Join(args, " "), err, stdout, stderr)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(stdout[strings.Index(stdout, "{"):]), &payload); err != nil {
			t.Fatalf("bd %s --json output is not JSON: %v\n%s", strings.Join(args, " "), err, stdout)
		}
		return payload
	}
	// --older-than 0 selects closed_at before now cut to the second, and a
	// close stamp is stored rounded half-up to the second, so a bead closed
	// in the last 1.5 s can still read as not closed before the cutoff.
	time.Sleep(2 * time.Second)
	report := decayJSON("gc", "--older-than", "0", "--force", "--skip-dolt")
	if report["protected_label_skipped"] != float64(1) {
		t.Errorf("bd gc --json = %v, want protected_label_skipped 1", report)
	}
	if out, err := bdProxiedRun(t, bd, p.dir, "show", labeled, "--json"); err != nil {
		t.Errorf("bd show %s after gc: %v\n%s; a protected bead was deleted", labeled, err, out)
	}
}
