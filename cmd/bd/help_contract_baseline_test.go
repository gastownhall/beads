//go:build cgo

// cgo only: see help_contract_test.go.

package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Existing help text kept as is.
//
// When the help contract was added, 150 lines of bd's Long text read as a
// section header ("Examples:") and 61 were shaped like flag entries (option
// tables written into the text). Those lines stay as they are, listed by
// command path and exact text in testdata/help_contract/long_text_baseline.txt;
// new text must not add section headers or flag-shaped lines. The list only
// shrinks: an offending line it does not list fails, and so does a listed
// line that no longer occurs.
//
// One flag keeps a name outside [a-z0-9-]: bd reflect's --memberType, which
// predates the rule (helpContractFlagNameExceptions).

const (
	helpContractBaselinePath   = "testdata/help_contract/long_text_baseline.txt"
	helpContractBaselineShrink = "BD_UPDATE_GOLDEN=1 CGO_ENABLED=1 go test -tags gms_pure_go ./cmd/bd -run '^TestHelpContract$'"
)

const helpContractBaselineHeader = `# Existing help text kept as is.
#
# Each entry is a line of a bd command's Long text that predates the help
# contract (cmd/bd/help_contract_test.go) and that the contract does not
# accept in new text: it reads as one of cobra's section headers, such as
# "Examples:", or is shaped like a pflag flag entry ("  --name   what it
# does"). These lines stay as they are. New text must not add section
# headers or flag-shaped lines, and this list takes no new entries.
#
# Entries may only be removed. TestHelpContract fails on an offending line
# this list does not have, and on a listed line that no longer occurs; delete
# that entry by hand or with
#   ` + helpContractBaselineShrink + `
# which only removes entries. Entries are keyed by command path and exact
# text, so a reworded line is one entry that no longer occurs and one new
# offending line.
#
# command path<TAB>the line, Go-quoted
`

// helpContractBaselineRules are the rules whose findings about one line of a
// command's own text the baseline can cover.
var helpContractBaselineRules = map[string]bool{
	helpContractRuleLongHeaders:     true,
	helpContractRuleLongFlagEntries: true,
	helpContractRuleRendered:        true,
}

// helpContractFlagNameExceptions are the flags that keep a name outside
// [a-z0-9-], by command path. Each predates the rule and no flag joins them;
// an exception that no longer applies fails (BaselineHasNoStaleEntries).
var helpContractFlagNameExceptions = map[string][]string{
	// --memberType predates the rule: it is named after the memberType
	// argument of the reflect call it passes on (reflect.go).
	"bd reflect": {"memberType"},
}

// helpContractBaselineEntry is one entry of the baseline: a command and one
// line of its Long text, exactly.
type helpContractBaselineEntry struct {
	Path, Line string
}

func (e helpContractBaselineEntry) String() string { return e.Path + "\t" + strconv.Quote(e.Line) }

func helpContractParseBaseline(data []byte) ([]helpContractBaselineEntry, error) {
	var out []helpContractBaselineEntry
	for i, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		path, quoted, ok := strings.Cut(line, "\t")
		text, err := strconv.Unquote(quoted)
		if !ok || path == "" || err != nil {
			return nil, fmt.Errorf("line %d is not <command path><TAB><Go-quoted line>: %q", i+1, line)
		}
		out = append(out, helpContractBaselineEntry{Path: path, Line: text})
	}
	return out, nil
}

func helpContractFormatBaseline(entries []helpContractBaselineEntry) []byte {
	var b strings.Builder
	b.WriteString(helpContractBaselineHeader)
	for _, e := range entries {
		b.WriteString(e.String())
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// helpContractPolicy is what the contract lets a tree keep: the existing
// Long-text lines the baseline lists, and the flag-name exceptions.
type helpContractPolicy struct {
	Baseline           []helpContractBaselineEntry
	FlagNameExceptions map[string][]string
}

// helpContractReport is a tree's findings once the policy is applied.
type helpContractReport struct {
	// ByRule are the findings the policy does not cover, by rule.
	ByRule map[string][]helpContractFinding
	// Kept are the baseline entries that still occur, in baseline order:
	// what the baseline shrinks to.
	Kept []helpContractBaselineEntry
	// StaleEntries are the baseline entries that no longer occur, and
	// StaleExceptions the flag-name exceptions that no longer apply.
	StaleEntries, StaleExceptions []string
}

// helpContractCheck runs every rule on tree and applies policy.
//
// The baseline is a multiset: an entry covers one occurrence of its line in
// its command's text, so a second copy of a listed line is a new offender.
// The Long-text rules and the rendered-help rule, which reads the same text
// where the help prints it before Usage, each take their own pass over the
// entries. An entry is stale when the Long-text rules no longer find its
// line: they read every command, the rendered rule only the commands whose
// help is cobra's.
func helpContractCheck(tree helpContractTree, policy helpContractPolicy) helpContractReport {
	report := helpContractReport{ByRule: map[string][]helpContractFinding{}}
	usedByLong := make([]bool, len(policy.Baseline))
	usedByRendered := make([]bool, len(policy.Baseline))
	take := func(used []bool, f helpContractFinding) bool {
		for i, e := range policy.Baseline {
			if !used[i] && e.Path == f.Path && e.Line == f.Text {
				used[i] = true
				return true
			}
		}
		return false
	}
	usedExceptions := map[[2]string]bool{}
	for _, f := range helpContractFindings(tree) {
		switch {
		case f.HasText && (f.Rule == helpContractRuleLongHeaders || f.Rule == helpContractRuleLongFlagEntries):
			if take(usedByLong, f) {
				continue
			}
		case f.HasText && f.Rule == helpContractRuleRendered:
			if take(usedByRendered, f) {
				continue
			}
		case f.Flag != "" && f.Rule == helpContractRuleFlagNames:
			if slices.Contains(policy.FlagNameExceptions[f.Path], f.Flag) {
				usedExceptions[[2]string{f.Path, f.Flag}] = true
				continue
			}
		}
		report.ByRule[f.Rule] = append(report.ByRule[f.Rule], f)
	}
	for i, e := range policy.Baseline {
		if usedByLong[i] {
			report.Kept = append(report.Kept, e)
			continue
		}
		report.StaleEntries = append(report.StaleEntries, fmt.Sprintf("%s: %s lists the line %q, which the command's Long text no longer has as an offending line; delete the entry (by hand, or with %s)", e.Path, helpContractBaselinePath, e.Line, helpContractBaselineShrink))
	}
	for _, path := range slices.Sorted(maps.Keys(policy.FlagNameExceptions)) {
		for _, flag := range policy.FlagNameExceptions[path] {
			if !usedExceptions[[2]string{path, flag}] {
				report.StaleExceptions = append(report.StaleExceptions, fmt.Sprintf("%s: the flag-name exception for --%s no longer applies (the command has no such flag, or its name is within [a-z0-9-]); remove it from helpContractFlagNameExceptions", path, flag))
			}
		}
	}
	return report
}

// helpContractPackageDir is the package directory, where the contract's
// testdata lives: the directory a test starts in.
func helpContractPackageDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// helpContractUpdating reports the package's shared golden switch. For the
// contract's lists it only ever removes entries from the baseline and adds
// entries to the visible-flags list.
func helpContractUpdating() bool { return os.Getenv("BD_UPDATE_GOLDEN") == "1" }

func readHelpContractBaseline(t *testing.T, pkgDir string) []helpContractBaselineEntry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pkgDir, helpContractBaselinePath))
	if err != nil {
		t.Fatalf("read %s: %v", helpContractBaselinePath, err)
	}
	entries, err := helpContractParseBaseline(data)
	if err != nil {
		t.Fatalf("%s: %v", helpContractBaselinePath, err)
	}
	return entries
}

func writeHelpContractBaseline(t *testing.T, pkgDir string, entries []helpContractBaselineEntry) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(pkgDir, helpContractBaselinePath), helpContractFormatBaseline(entries), 0o644); err != nil {
		t.Fatal(err)
	}
}
