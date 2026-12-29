//go:build cgo

// cgo only: see help_contract_test.go.

package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/mod/modfile"

	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// The cobra and pflag versions that render bd's help.

// helpContractModulePins are the versions bd's --help is rendered with. bd
// 1.5.x keeps them, and main keeps the same pin until a release moves both
// sides together: tools that parse bd's help compare it with help trees
// recorded from these versions' rendering.
var helpContractModulePins = map[string]string{
	"github.com/spf13/cobra": "v1.10.2",
	"github.com/spf13/pflag": "v1.0.10",
}

const helpContractModulePinWhy = "cobra and pflag render bd's --help, which downstream tools parse and compare with help trees recorded from the pinned versions: a bump breaks downstream help-tree compatibility checks and needs a coordinated release, not a routine dependency update"

// helpContractModulePinProblems checks a go.mod against helpContractModulePins:
// each module required at exactly its version, and none replaced or excluded.
func helpContractModulePinProblems(gomod []byte) []string {
	f, err := modfile.Parse("go.mod", gomod, nil)
	if err != nil {
		return []string{fmt.Sprintf("parse go.mod: %v", err)}
	}
	var out []string
	found := map[string]bool{}
	for _, r := range f.Require {
		want, ok := helpContractModulePins[r.Mod.Path]
		if !ok {
			continue
		}
		found[r.Mod.Path] = true
		if r.Mod.Version != want {
			out = append(out, fmt.Sprintf("go.mod requires %s %s; bd pins %s. %s.", r.Mod.Path, r.Mod.Version, want, helpContractModulePinWhy))
		}
	}
	for _, path := range slices.Sorted(maps.Keys(helpContractModulePins)) {
		if !found[path] {
			out = append(out, fmt.Sprintf("go.mod does not require %s %s, which bd pins. %s.", path, helpContractModulePins[path], helpContractModulePinWhy))
		}
	}
	for _, r := range f.Replace {
		if want, ok := helpContractModulePins[r.Old.Path]; ok {
			out = append(out, fmt.Sprintf("go.mod replaces %s with %s %s; bd pins %s %s. %s.", r.Old.Path, r.New.Path, r.New.Version, r.Old.Path, want, helpContractModulePinWhy))
		}
	}
	for _, e := range f.Exclude {
		if want, ok := helpContractModulePins[e.Mod.Path]; ok {
			out = append(out, fmt.Sprintf("go.mod excludes %s %s; bd pins %s. %s.", e.Mod.Path, e.Mod.Version, want, helpContractModulePinWhy))
		}
	}
	return out
}

// TestHelpContractModulePins holds go.mod to the cobra and pflag versions
// bd's help is rendered with. go.mod is the version source for both builds:
// `go build` reads it, and Bazel's go_deps resolves gazelle.go.work, whose
// other module //tools/nogo:nogo_test holds to go.mod's versions
// (TestModuleRequirementsAgreeWithRoot).
func TestHelpContractModulePins(t *testing.T) {
	path := filepath.Join(bazeltest.RepoRoot(t), "go.mod")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range helpContractModulePinProblems(data) {
		t.Error(p)
	}
}
