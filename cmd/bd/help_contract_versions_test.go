//go:build cgo

// cgo only: see help_contract_test.go.

package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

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
			out = append(out, fmt.Sprintf("go.mod replaces %s with %s; bd pins %s %s. %s.", r.Old.Path, helpContractModuleVersion(r.New), r.Old.Path, want, helpContractModulePinWhy))
		}
	}
	for _, e := range f.Exclude {
		if want, ok := helpContractModulePins[e.Mod.Path]; ok {
			out = append(out, fmt.Sprintf("go.mod excludes %s %s; bd pins %s. %s.", e.Mod.Path, e.Mod.Version, want, helpContractModulePinWhy))
		}
	}
	return out
}

// helpContractModuleVersion renders a replacement's target: a module path
// and version, or a directory.
func helpContractModuleVersion(m module.Version) string {
	if m.Version == "" {
		return m.Path
	}
	return m.Path + " " + m.Version
}

// helpContractWorkModules are the modules gazelle.go.work joins into Bazel's
// dependency graph, where the highest version any of them requires wins: go.mod,
// which helpContractModulePinProblems checks, and tools/nogo/go.mod, whose
// requirements //tools/nogo:nogo_test holds to go.mod's versions
// (TestModuleRequirementsAgreeWithRoot).
var helpContractWorkModules = []string{".", "./tools/nogo"}

// helpContractWorkProblems checks gazelle.go.work: it joins exactly
// helpContractWorkModules, and replaces neither pinned module.
func helpContractWorkProblems(gowork []byte) []string {
	f, err := modfile.ParseWork("gazelle.go.work", gowork, nil)
	if err != nil {
		return []string{fmt.Sprintf("parse gazelle.go.work: %v", err)}
	}
	var out []string
	var used []string
	for _, u := range f.Use {
		used = append(used, u.Path)
	}
	if !slices.Equal(slices.Sorted(slices.Values(used)), slices.Sorted(slices.Values(helpContractWorkModules))) {
		out = append(out, fmt.Sprintf("gazelle.go.work joins %q into Bazel's dependency graph, not %q: a module's requirements can raise cobra or pflag there, so check its go.mod against the pins before adding it here", used, helpContractWorkModules))
	}
	for _, r := range f.Replace {
		if want, ok := helpContractModulePins[r.Old.Path]; ok {
			out = append(out, fmt.Sprintf("gazelle.go.work replaces %s with %s; bd pins %s %s. %s.", r.Old.Path, helpContractModuleVersion(r.New), r.Old.Path, want, helpContractModulePinWhy))
		}
	}
	return out
}

// helpContractPinnedNameRE matches a pinned module named in MODULE.bazel in
// any spelling: its module path, its go_deps repository
// (com_github_spf13_cobra), a Bazel module or a patch file named after it.
var helpContractPinnedNameRE = regexp.MustCompile(`(?i)cobra|pflag`)

// helpContractUseRepoRE is the one MODULE.bazel statement that may name a
// pinned module: go_deps' use_repo, which makes the repositories go_deps
// builds from go.mod's versions visible.
var helpContractUseRepoRE = regexp.MustCompile(`^use_repo\(\s*go_deps\s*,`)

// helpContractModuleBazelProblems checks MODULE.bazel: no statement but
// go_deps' use_repo names cobra or pflag. Any other one would pin, override,
// replace or patch the module Bazel builds bd with: a go_deps.module,
// go_deps.module_override, go_deps.archive_override or
// go_deps.gazelle_override, a Bazel single_version_override, archive_override
// or override_repo, or a patch named after it in any override.
func helpContractModuleBazelProblems(src string) []string {
	var out []string
	for _, st := range helpContractStarlarkStatements(src) {
		names := helpContractPinnedNameRE.FindAllString(st.Text, -1)
		if len(names) == 0 || helpContractUseRepoRE.MatchString(st.Text) {
			continue
		}
		what := "a statement"
		if st.Callee != "" {
			what = st.Callee
		}
		out = append(out, fmt.Sprintf("MODULE.bazel line %d: %s names %q, so Bazel would not build bd with go.mod's github.com/spf13/cobra %s and github.com/spf13/pflag %s. %s.", st.Line, what, slices.Compact(slices.Sorted(slices.Values(names))), helpContractModulePins["github.com/spf13/cobra"], helpContractModulePins["github.com/spf13/pflag"], helpContractModulePinWhy))
	}
	return out
}

// helpContractStarlarkStatement is one top-level statement of a Starlark file.
type helpContractStarlarkStatement struct {
	// Line is the line the statement starts on.
	Line int
	// Callee is the function the statement calls ("go_deps.module_override"),
	// after any "name = ", or "" for a statement that is not a call.
	Callee string
	// Text is the statement, comments dropped.
	Text string
}

var helpContractCalleeRE = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*\s*=\s*)?([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*)\s*\(`)

// helpContractStarlarkStatements splits Starlark source into its top-level
// statements, dropping comments: a statement ends at a newline outside every
// bracket. Strings are read as Starlark reads them (quoted with ' or ",
// tripled or not, with backslash escapes), so a bracket or a "#" inside one is
// text.
func helpContractStarlarkStatements(src string) []helpContractStarlarkStatement {
	var out []helpContractStarlarkStatement
	var cur strings.Builder
	depth, line, start := 0, 1, 0
	// write appends text that begins on line at; the first text that is not
	// blank starts the statement.
	write := func(text string, at int) {
		if start == 0 && strings.TrimSpace(text) != "" {
			start = at
		}
		cur.WriteString(text)
	}
	flush := func() {
		if text := strings.TrimSpace(cur.String()); text != "" {
			st := helpContractStarlarkStatement{Line: start, Text: text}
			if m := helpContractCalleeRE.FindStringSubmatch(text); m != nil {
				st.Callee = m[1]
			}
			out = append(out, st)
		}
		cur.Reset()
		start = 0
	}
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '#':
			for i+1 < len(src) && src[i+1] != '\n' {
				i++
			}
		case '"', '\'':
			quote := src[i : i+1]
			if strings.HasPrefix(src[i:], strings.Repeat(quote, 3)) {
				quote = strings.Repeat(quote, 3)
			}
			at := line
			j := i + len(quote)
			for j < len(src) && !strings.HasPrefix(src[j:], quote) {
				if src[j] == '\\' && j+1 < len(src) {
					j++
				}
				if src[j] == '\n' {
					line++
				}
				j++
			}
			j = min(j+len(quote), len(src))
			write(src[i:j], at)
			i = j - 1
		case '\n':
			line++
			if depth <= 0 {
				flush()
			} else {
				write("\n", line)
			}
		default:
			switch src[i] {
			case '(', '[', '{':
				depth++
			case ')', ']', '}':
				depth--
			}
			write(src[i:i+1], line)
		}
	}
	flush()
	return out
}

// TestHelpContractModulePins holds the build to the cobra and pflag versions
// bd's help is rendered with. `go build` takes them from go.mod. Bazel's
// go_deps resolves gazelle.go.work, which joins go.mod and tools/nogo/go.mod
// into one graph, and applies MODULE.bazel's overrides. So the test checks
// that go.mod requires exactly the pinned versions and neither replaces nor
// excludes them, that gazelle.go.work joins no module beyond those two and
// replaces neither, and that MODULE.bazel pins, overrides, replaces and
// patches neither. tools/nogo/go.mod's requirements are held to go.mod's by
// //tools/nogo:nogo_test (TestModuleRequirementsAgreeWithRoot).
func TestHelpContractModulePins(t *testing.T) {
	root := bazeltest.RepoRoot(t)
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	problems := helpContractModulePinProblems(read("go.mod"))
	problems = append(problems, helpContractWorkProblems(read("gazelle.go.work"))...)
	problems = append(problems, helpContractModuleBazelProblems(string(read("MODULE.bazel")))...)
	for _, p := range problems {
		t.Error(p)
	}
}
