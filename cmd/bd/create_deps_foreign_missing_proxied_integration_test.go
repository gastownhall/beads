//go:build cgo

package main

import (
	"strings"
	"testing"
)

// TestProxiedServerCreateDepsRefusesMissingForeignPrefixTarget pins GH#8693:
// on a proxied-server workspace, `bd create --deps=discovered-from:<id>` whose
// target does not exist and whose prefix differs from the workspace prefix
// must be refused (non-zero exit, no bead created, no dangling edge), exactly
// as the embedded/direct route refuses it ("resolving --deps target ...: no
// issue found matching ...").
func TestProxiedServerCreateDepsRefusesMissingForeignPrefixTarget(t *testing.T) {
	requireSharedProxiedServer(t)
	bd := buildEmbeddedBD(t)
	p := newSharedProxiedProject(t, bd, "fpm")

	out, err := bdProxiedRun(t, bd, p.dir, "create", "--json", "--type", "task",
		"--title", "follow-up", "--deps", "discovered-from:zz-gone")
	if err == nil {
		t.Errorf("bd create --deps=discovered-from:zz-gone (missing, foreign prefix) exited 0 on proxied-server; want a refusal like embedded mode.\noutput:\n%s", out)
	}

	for _, issue := range bdProxiedListJSON(t, bd, p, "--all") {
		if issue.Title == "follow-up" {
			t.Errorf("refused create still persisted bead %s", issue.ID)
		}
		for _, dep := range issue.Dependencies {
			if strings.TrimSpace(dep.DependsOnID) == "zz-gone" {
				t.Errorf("dangling dependency edge %s -> zz-gone persisted (type %s)", issue.ID, dep.Type)
			}
		}
	}
}
