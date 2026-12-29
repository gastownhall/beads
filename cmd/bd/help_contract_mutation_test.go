//go:build cgo

// cgo only: see help_contract_test.go.

package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// helpContractFixture is a small command tree shaped like bd's and rendered
// by bd's help function: a runnable root with persistent flags and a command
// group, a grouped command with an alias and flags of several kinds, an
// ungrouped command with a nested subcommand, a hidden deprecated copy of
// that subcommand (as bd keeps migrate-issues), a reflect command carrying the
// one named flag-name exception, and cobra's help and completion commands. It
// passes every help contract check; each case of
// TestHelpContractChecksCatchViolations breaks one thing.
type helpContractFixture struct {
	root, list, mol, pour, reflect *cobra.Command
}

func helpContractNoop(*cobra.Command, []string) {}

func newHelpContractFixture() helpContractFixture {
	root := &cobra.Command{Use: "bd", Short: "Fixture tracker", Long: "A fixture tree for the help contract checks.", Run: helpContractNoop}
	root.PersistentFlags().Bool("json", false, "Output in JSON format")
	root.PersistentFlags().BoolP("quiet", "q", false, "Suppress non-essential output")
	root.PersistentFlags().String("actor", "", "Actor name for the audit trail")
	root.AddGroup(&cobra.Group{ID: "issues", Title: "Working With Issues:"})

	// "Notes:" reads as a header, but not as one of cobra's sections: below
	// the root, text before Usage is the command's own.
	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, GroupID: "issues", Short: "List issues",
		Long: "List issues.\n\nNotes:\n  Filters combine with AND.", Run: helpContractNoop,
	}
	registerHelpContractListFlags(list, true)

	mol := &cobra.Command{Use: "mol", Short: "Molecule commands"}
	pour := &cobra.Command{Use: "pour <proto-id>", Short: "Pour a molecule", Run: helpContractNoop}
	pour.Flags().StringArray("var", nil, "Variable `key=value` (repeatable)")
	pour.Flags().Duration("timeout", 0, "Give up after this long")
	mol.AddCommand(pour)
	// A hidden, deprecated copy at the root, as bd keeps migrate-issues: the
	// copy shares pour's flag set.
	pourCopy := *pour
	pourCopy.Use = "mol-pour <proto-id>"
	pourCopy.Hidden = true
	pourCopy.Deprecated = "use 'bd mol pour' instead"

	// bd reflect's --memberType is the contract's one flag-name exception
	// (helpContractFlagNameExceptions); the fixture's reflect has the same path.
	reflect := &cobra.Command{Use: "reflect", Short: "List members", Run: helpContractNoop}
	registerHelpContractReflectFlags(reflect, "memberType")

	root.AddCommand(list, mol, &pourCopy, reflect)
	root.SetHelpFunc(colorizedHelpFunc)
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	return helpContractFixture{root: root, list: list, mol: mol, pour: pour, reflect: reflect}
}

func registerHelpContractReflectFlags(reflect *cobra.Command, memberType string) {
	reflect.Flags().String(memberType, "", "Only members of this kind")
	reflect.Flags().String("authority", "", "Only members of this package")
}

func registerHelpContractListFlags(list *cobra.Command, withAll bool) {
	list.Flags().StringP("status", "s", "", "Filter by status")
	list.Flags().Int("limit", 50, "Show at most `n` issues")
	if withAll {
		list.Flags().Bool("all", false, "Include closed issues")
	}
	list.Flags().StringSlice("label", nil, "Filter by label (repeatable)")
}

// helpContractNamelessValue is a flag value whose type has no name.
type helpContractNamelessValue struct{ s string }

func (v *helpContractNamelessValue) String() string     { return v.s }
func (v *helpContractNamelessValue) Set(s string) error { v.s = s; return nil }
func (v *helpContractNamelessValue) Type() string       { return "" }

// helpContractUsageTemplate is cobra's default usage template, for cases
// that render through a template of their own.
func helpContractUsageTemplate() string { return (&cobra.Command{}).UsageTemplate() }

type helpContractCase struct {
	name string
	// rule is the helpContractRules entry that must report the break,
	// BaselineHasNoStaleEntries (a baseline entry or flag-name exception that
	// no longer applies), or "VisibleFlags" (helpContractPinProblems against
	// the clean fixture's pins).
	rule   string
	want   string
	mutate func(f helpContractFixture)
	// pins changes the pinned list a VisibleFlags case checks.
	pins func([]helpContractPin) []helpContractPin
	// plain collects with the output treated as a pipe without forced color.
	plain bool
	// baseline is the existing-text baseline the case runs with.
	baseline []helpContractBaselineEntry
}

func helpContractCases() []helpContractCase {
	var cases []helpContractCase
	add := func(c helpContractCase) { cases = append(cases, c) }
	appendLong := func(line string) func(helpContractFixture) {
		return func(f helpContractFixture) { f.list.Long += "\n" + line }
	}

	// (9) Help text stays structural.
	for _, h := range helpContractSectionHeaders {
		add(helpContractCase{name: "Long line " + h, rule: helpContractRuleLongHeaders, want: fmt.Sprintf("reads as the %q section header", h), mutate: appendLong(h)})
	}
	add(helpContractCase{name: "Long header with trailing blanks", rule: helpContractRuleLongHeaders, want: `reads as the "Usage:" section header`, mutate: appendLong("Usage:   ")})
	add(helpContractCase{name: "Long header indented", rule: helpContractRuleLongHeaders, want: `reads as the "Global Flags:" section header`, mutate: appendLong("    Global Flags:")})
	add(helpContractCase{name: "Long line starting a flag table", rule: helpContractRuleLongHeaders, want: `reads as the "Flags:" section header`, mutate: appendLong("Flags: see the table below")})
	add(helpContractCase{name: "Long flag entry with shorthand", rule: helpContractRuleLongFlagEntries, want: "shaped like a flag entry", mutate: appendLong("  -x, --example   an example")})
	add(helpContractCase{name: "Long flag entry without shorthand", rule: helpContractRuleLongFlagEntries, want: "shaped like a flag entry", mutate: appendLong("      --example   an example")})
	add(helpContractCase{name: "Long flag entry tab-indented", rule: helpContractRuleLongFlagEntries, want: "shaped like a flag entry", mutate: appendLong("\t--example an example")})
	add(helpContractCase{name: "Example field", rule: "NoExampleField", want: "Example field", mutate: func(f helpContractFixture) { f.list.Example = "  bd list --all" }})
	for _, title := range []string{"Flags:", "Global Flags:", "usage:", "Additional help topics:"} {
		add(helpContractCase{name: "group title " + title, rule: "GroupTitlesArePlainHeaders", want: "the name of a help section", mutate: func(f helpContractFixture) {
			f.root.AddGroup(&cobra.Group{ID: "extra", Title: title})
		}})
	}
	for _, title := range []string{"Working With Things", "Sync: Data:", "  Indented:", "Line\nBreak:", "Trailing: ", "1 Numbered:"} {
		add(helpContractCase{name: fmt.Sprintf("group title %q", title), rule: "GroupTitlesArePlainHeaders", want: `not a plain "Title:" line`, mutate: func(f helpContractFixture) {
			f.root.AddGroup(&cobra.Group{ID: "extra", Title: title})
		}})
	}

	// (10) cobra's -h, --help stays cobra's own.
	add(helpContractCase{name: "help flag hidden", rule: "HelpFlagIsCobras", want: "--help is hidden", mutate: func(f helpContractFixture) {
		f.list.InitDefaultHelpFlag()
		_ = f.list.Flags().MarkHidden("help")
	}})
	add(helpContractCase{name: "help flag deprecated", rule: "HelpFlagIsCobras", want: "--help is deprecated", mutate: func(f helpContractFixture) {
		f.list.InitDefaultHelpFlag()
		_ = f.list.Flags().MarkDeprecated("help", "use the docs")
	}})
	add(helpContractCase{name: "help flag redefined", rule: "HelpFlagIsCobras", want: "not cobra's own flag", mutate: func(f helpContractFixture) {
		f.list.Flags().Bool("help", false, "help for list")
	}})
	add(helpContractCase{name: "help flag redefined with -h", rule: "HelpFlagIsCobras", want: "not cobra's own flag", mutate: func(f helpContractFixture) {
		f.list.Flags().BoolP("help", "h", false, "help for list")
	}})
	add(helpContractCase{name: "help flag with another shorthand", rule: "HelpFlagIsCobras", want: `the shorthand "H"`, mutate: func(f helpContractFixture) {
		f.list.Flags().BoolP("help", "H", false, "help for list")
	}})
	add(helpContractCase{name: "-h taken by another flag", rule: "HelpFlagIsCobras", want: "could not add its -h, --help flag", mutate: func(f helpContractFixture) {
		f.list.Flags().BoolP("hold", "h", false, "Hold the list")
	}})
	add(helpContractCase{name: "help flag persistent on a parent", rule: "HelpFlagIsCobras", want: "a persistent --help flag is defined", mutate: func(f helpContractFixture) {
		f.mol.PersistentFlags().Bool("help", false, "help for mol")
	}})
	add(helpContractCase{name: "help flag usage changed", rule: "HelpFlagIsCobras", want: `has the usage "Show help"`, mutate: func(f helpContractFixture) {
		f.list.InitDefaultHelpFlag()
		f.list.Flags().Lookup("help").Usage = "Show help"
	}})
	add(helpContractCase{name: "help flag usage changed on a shared flag set", rule: "HelpFlagIsCobras", want: `bd mol-pour: --help has the usage "Show help"`, mutate: func(f helpContractFixture) {
		f.pour.InitDefaultHelpFlag()
		f.pour.Flags().Lookup("help").Usage = "Show help"
	}})

	// (12) Flag names and value names.
	add(helpContractCase{name: "--memberType on another command", rule: helpContractRuleFlagNames, want: "bd list: flag --memberType: the name uses characters outside [a-z0-9-]", mutate: func(f helpContractFixture) {
		f.list.Flags().String("memberType", "", "Member kind")
	}})
	add(helpContractCase{name: "another camelCase flag on bd reflect", rule: helpContractRuleFlagNames, want: "bd reflect: flag --authorityURL: the name uses characters outside [a-z0-9-]", mutate: func(f helpContractFixture) {
		f.reflect.Flags().String("authorityURL", "", "Only this authority")
	}})
	add(helpContractCase{name: "flag-name exception no longer applies", rule: helpContractRuleStale, want: "bd reflect: the flag-name exception for --memberType no longer applies", mutate: func(f helpContractFixture) {
		f.reflect.ResetFlags()
		registerHelpContractReflectFlags(f.reflect, "member-type")
	}})
	add(helpContractCase{name: "flag name underscore", rule: helpContractRuleFlagNames, want: "--dry_run: the name uses characters outside [a-z0-9-]", mutate: func(f helpContractFixture) {
		f.pour.Flags().Bool("dry_run", false, "Preview")
	}})
	add(helpContractCase{name: "persistent flag name uppercase", rule: helpContractRuleFlagNames, want: "--Verbose: the name uses characters outside [a-z0-9-]", mutate: func(f helpContractFixture) {
		f.root.PersistentFlags().Bool("Verbose", false, "Say more")
	}})
	add(helpContractCase{name: "value name empty (empty backticks)", rule: helpContractRuleFlagNames, want: "--format (string) takes a value but its help names none", mutate: func(f helpContractFixture) {
		f.list.Flags().String("format", "", "Output format ``")
	}})
	add(helpContractCase{name: "value name empty (unnamed type)", rule: helpContractRuleFlagNames, want: "--mode () takes a value but its help names none", mutate: func(f helpContractFixture) {
		f.list.Flags().Var(&helpContractNamelessValue{}, "mode", "Output mode")
	}})
	add(helpContractCase{name: "boolean with a value name", rule: helpContractRuleFlagNames, want: `boolean flag --force renders the value name "files"`, mutate: func(f helpContractFixture) {
		f.list.Flags().Bool("force", false, "Overwrite `files`")
	}})
	add(helpContractCase{name: "value name that cuts the head short", rule: helpContractRuleFlagNames, want: "breaks the flag's head", mutate: func(f helpContractFixture) {
		f.list.Flags().String("query", "", "Match `a  b`")
	}})

	// The rendered help reads as its command.
	add(helpContractCase{name: "help func prints a flag table before Usage", rule: helpContractRuleRendered, want: `the "Flags" section appears before Usage`, mutate: func(f helpContractFixture) {
		f.root.SetHelpFunc(func(c *cobra.Command, args []string) {
			fmt.Print("Flags:\n      --extra   an extra flag\n\n")
			colorizedHelpFunc(c, args)
		})
	}})
	add(helpContractCase{name: "usage template prints an annotation after Usage", rule: helpContractRuleRendered, want: `a line of the "Notes" listing is not a command line`, mutate: func(f helpContractFixture) {
		f.list.Annotations = map[string]string{"note": "Notes:\n  --extra   an extra flag"}
		f.list.SetUsageTemplate(helpContractUsageTemplate() + "\n{{index .Annotations \"note\"}}\n")
	}})
	add(helpContractCase{name: "usage template adds a flag head", rule: helpContractRuleRendered, want: "lists --extra, which is not a visible flag", mutate: func(f helpContractFixture) {
		tmpl := helpContractUsageTemplate()
		local := "{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}"
		if !strings.Contains(tmpl, local) {
			panic("cobra's usage template no longer renders the local flag block as " + local)
		}
		f.list.SetUsageTemplate(strings.Replace(tmpl, local, local+"\n      --extra   an extra flag", 1))
	}})
	add(helpContractCase{name: "Short with a line break", rule: helpContractRuleRendered, want: `the line "Flags: more" is neither a section header nor cobra's footer`, mutate: func(f helpContractFixture) {
		f.list.Short = "List issues\nFlags: more"
	}})
	add(helpContractCase{name: "Examples section after Usage", rule: helpContractRuleRendered, want: "an Examples section follows Usage", mutate: func(f helpContractFixture) {
		f.list.Example = "  bd list --all"
	}})
	add(helpContractCase{name: "flag usage line starting with a dash", rule: helpContractRuleRendered, want: "continuation line", mutate: func(f helpContractFixture) {
		f.list.Flags().String("mode", "", "Output mode, one of:\n- text\n- json")
	}})
	add(helpContractCase{name: "wrapped flag description reads as a header", rule: helpContractRuleRendered, want: `the Flags block's continuation line reads as the "Usage:" section header`, mutate: func(f helpContractFixture) {
		f.list.Flags().String("mode", "", "Output mode, text or json\nUsage:")
	}})
	add(helpContractCase{name: "wrapped flag description starts a flag table", rule: helpContractRuleRendered, want: `the Flags block's continuation line reads as the "Flags:" section header`, mutate: func(f helpContractFixture) {
		f.list.Flags().String("mode", "", "Output mode\nFlags: text or json")
	}})
	add(helpContractCase{name: "wrapped persistent flag description reads as a header", rule: helpContractRuleRendered, want: `bd list: the Global Flags block's continuation line reads as the "Global Flags:" section header`, mutate: func(f helpContractFixture) {
		f.root.PersistentFlags().String("profile", "", "Profile to use\n  Global Flags:")
	}})
	add(helpContractCase{name: "escape sequences in piped help", rule: helpContractRuleRendered, want: "terminal escape sequences", plain: true, mutate: func(f helpContractFixture) {
		f.root.SetHelpFunc(func(c *cobra.Command, args []string) {
			fmt.Print("\x1b[1m")
			colorizedHelpFunc(c, args)
			fmt.Print("\x1b[0m")
		})
	}})

	// Every route reaches its command.
	add(helpContractCase{name: "a new command takes a name as its alias", rule: "EveryRouteReachesItsCommand", want: `typing "bd list" reaches bd aaa`, mutate: func(f helpContractFixture) {
		f.root.AddCommand(&cobra.Command{Use: "aaa", Aliases: []string{"list"}, Short: "Another", Run: helpContractNoop})
	}})
	add(helpContractCase{name: "a new command named like an alias", rule: "EveryRouteReachesItsCommand", want: `typing "bd ls" reaches bd list`, mutate: func(f helpContractFixture) {
		f.root.AddCommand(&cobra.Command{Use: "ls", Short: "Another", Run: helpContractNoop})
	}})
	add(helpContractCase{name: "an alias taken by an earlier command", rule: "EveryRouteReachesItsCommand", want: `the alias "ls" reaches bd aab`, mutate: func(f helpContractFixture) {
		f.root.AddCommand(&cobra.Command{Use: "aab", Aliases: []string{"ls"}, Short: "Another", Run: helpContractNoop})
	}})

	// Existing text kept as is: the baseline covers listed lines only.
	listed := []helpContractBaselineEntry{{Path: "bd list", Line: "Examples:"}}
	add(helpContractCase{name: "new header next to a listed one", rule: helpContractRuleLongHeaders, want: `reads as the "Usage:" section header`, baseline: listed, mutate: appendLong("Examples:\nUsage:")})
	add(helpContractCase{name: "second copy of a listed line", rule: helpContractRuleLongHeaders, want: `bd list: Long line 6 reads as the "Examples:" section header`, baseline: listed, mutate: appendLong("Examples:\nExamples:")})
	add(helpContractCase{name: "listed line in another command", rule: helpContractRuleLongHeaders, want: `bd mol pour: Long line 1 reads as the "Examples:" section header`, baseline: listed, mutate: func(f helpContractFixture) {
		f.list.Long += "\nExamples:"
		f.pour.Long = "Examples:"
	}})
	add(helpContractCase{name: "new header before Usage in the rendered help", rule: helpContractRuleRendered, want: `bd list: the text before Usage, line 6 reads as the "Flags:" section header`, baseline: listed, mutate: appendLong("Examples:\nFlags:")})
	add(helpContractCase{name: "listed line no longer occurs", rule: helpContractRuleStale, want: `bd list: ` + helpContractBaselinePath + ` lists the line "Examples:"`, baseline: listed})

	// (11) A visible flag stays visible.
	add(helpContractCase{name: "pinned flag hidden", rule: "VisibleFlags", want: "bd list: --status is hidden (listed under Flags)", mutate: func(f helpContractFixture) {
		_ = f.list.Flags().MarkHidden("status")
	}})
	add(helpContractCase{name: "pinned flag deprecated", rule: "VisibleFlags", want: "bd list: --limit is hidden (listed under Flags)", mutate: func(f helpContractFixture) {
		_ = f.list.Flags().MarkDeprecated("limit", "use --max")
	}})
	add(helpContractCase{name: "pinned persistent flag hidden", rule: "VisibleFlags", want: "bd mol pour: --actor is hidden (listed under Global Flags)", mutate: func(f helpContractFixture) {
		_ = f.root.PersistentFlags().MarkHidden("actor")
	}})
	add(helpContractCase{name: "pinned flag removed", rule: "VisibleFlags", want: "bd list: --all is gone (listed under Flags)", mutate: func(f helpContractFixture) {
		f.list.ResetFlags()
		registerHelpContractListFlags(f.list, false)
	}})
	add(helpContractCase{name: "inherited flag shadowed by a local one", rule: "VisibleFlags", want: "bd list: --json moved from Global Flags to Flags", mutate: func(f helpContractFixture) {
		f.list.Flags().Bool("json", false, "List as JSON")
	}})
	add(helpContractCase{name: "inherited flag shadowed by a hidden local one", rule: "VisibleFlags", want: "bd list: --json moved from Global Flags to Flags and is hidden", mutate: func(f helpContractFixture) {
		f.list.Flags().Bool("json", false, "List as JSON")
		_ = f.list.Flags().MarkHidden("json")
	}})
	add(helpContractCase{name: "pinned command removed", rule: "VisibleFlags", want: "bd mol pour: the command is gone", mutate: func(f helpContractFixture) {
		f.root.RemoveCommand(f.mol)
	}})
	add(helpContractCase{name: "pinned command stops parsing flags", rule: "VisibleFlags", want: "bd mol pour: the command no longer parses flags", mutate: func(f helpContractFixture) {
		f.pour.DisableFlagParsing = true
	}})
	add(helpContractCase{name: "pinned path reaches another command", rule: "VisibleFlags", want: "bd list: typing the path reaches bd aaa", mutate: func(f helpContractFixture) {
		f.root.AddCommand(&cobra.Command{Use: "aaa", Aliases: []string{"list"}, Short: "Another", Run: helpContractNoop})
	}})
	add(helpContractCase{name: "pin in the other section", rule: "VisibleFlags", want: "bd list: --status moved from Global Flags to Flags", pins: func(p []helpContractPin) []helpContractPin {
		return append(p, helpContractPin{"bd list", "Global Flags", "status"})
	}})
	return cases
}

// helpContractFixturePolicy is the policy the fixtures run with: no baseline,
// and the contract's own flag-name exceptions.
func helpContractFixturePolicy(baseline []helpContractBaselineEntry) helpContractPolicy {
	return helpContractPolicy{Baseline: baseline, FlagNameExceptions: helpContractFlagNameExceptions}
}

// helpContractProblemsOf applies policy to tree and renders every problem by
// rule, stale baseline entries and exceptions under BaselineHasNoStaleEntries.
func helpContractProblemsOf(tree helpContractTree, policy helpContractPolicy) map[string][]string {
	report := helpContractCheck(tree, policy)
	out := map[string][]string{}
	for rule, fs := range report.ByRule {
		for _, f := range fs {
			out[rule] = append(out[rule], f.String())
		}
	}
	out[helpContractRuleStale] = append(slices.Clone(report.StaleEntries), report.StaleExceptions...)
	return out
}

// TestHelpContractChecksCatchViolations runs every help contract check on the
// clean fixture, which passes all of them, and on one broken copy per case:
// the case's rule must report the break. It fails as well for a rule that no
// case breaks.
func TestHelpContractChecksCatchViolations(t *testing.T) {
	clean := collectHelpContractTree(t, newHelpContractFixture().root, false)
	for rule, ps := range helpContractProblemsOf(clean, helpContractFixturePolicy(nil)) {
		for _, p := range ps {
			t.Errorf("the clean fixture fails %s: %s", rule, p)
		}
	}
	// The clean fixture passes only through the named exception: without it,
	// bd reflect's --memberType is the one problem.
	without := helpContractProblemsOf(clean, helpContractPolicy{})
	if got := without[helpContractRuleFlagNames]; len(got) != 1 || got[0] != "bd reflect: flag --memberType: the name uses characters outside [a-z0-9-]" {
		t.Errorf("without the flag-name exception, %s reports %q; want bd reflect's --memberType alone", helpContractRuleFlagNames, got)
	}
	pins := helpContractVisiblePins(clean)
	if len(pins) == 0 {
		t.Fatal("the clean fixture pins no visible flags")
	}
	for _, p := range helpContractPinProblems(pins, clean) {
		t.Errorf("the clean fixture fails its own pins: %s", p)
	}

	covered := map[string]bool{}
	for _, tc := range helpContractCases() {
		covered[tc.rule] = true
		t.Run(tc.name, func(t *testing.T) {
			f := newHelpContractFixture()
			if tc.mutate != nil {
				tc.mutate(f)
			}
			tree := collectHelpContractTree(t, f.root, tc.plain)
			problems := helpContractProblemsOf(tree, helpContractFixturePolicy(tc.baseline))
			casePins := pins
			if tc.pins != nil {
				casePins = tc.pins(slices.Clone(pins))
			}
			problems["VisibleFlags"] = helpContractPinProblems(casePins, tree)
			var fired []string
			for _, rule := range slices.Sorted(maps.Keys(problems)) {
				if len(problems[rule]) > 0 {
					fired = append(fired, rule)
				}
			}
			got := problems[tc.rule]
			i := slices.IndexFunc(got, func(p string) bool { return strings.Contains(p, tc.want) })
			if i < 0 {
				t.Fatalf("%s did not report %q; it reported %q (rules that fired: %q)", tc.rule, tc.want, got, fired)
			}
			t.Logf("%s reports: %s (rules that fired: %s)", tc.rule, got[i], strings.Join(fired, ", "))
		})
	}
	for _, rule := range helpContractRules {
		if !covered[rule.name] {
			t.Errorf("no case breaks %s", rule.name)
		}
	}
	for _, rule := range []string{helpContractRuleStale, "VisibleFlags"} {
		if !covered[rule] {
			t.Errorf("no case breaks %s", rule)
		}
	}
}

// TestHelpContractBaselineOnlyShrinks pins the existing-text baseline's
// semantics on the fixture: listed lines pass every rule, the rendered-help
// rule included; any other offending line fails, a second copy of a listed
// line and the same line in another command included; a listed line that no
// longer occurs fails, and the shrink-only rewrite drops it and adds nothing;
// a reworded line is one stale entry and one new offender.
func TestHelpContractBaselineOnlyShrinks(t *testing.T) {
	const flagLine = "  --all   Include closed issues"
	existing := []helpContractBaselineEntry{{Path: "bd list", Line: "Examples:"}, {Path: "bd list", Line: flagLine}}
	report := func(long string, more ...func(helpContractFixture)) helpContractReport {
		f := newHelpContractFixture()
		f.list.Long += long
		for _, m := range more {
			m(f)
		}
		return helpContractCheck(collectHelpContractTree(t, f.root, false), helpContractFixturePolicy(existing))
	}
	texts := func(fs []helpContractFinding) []string {
		var out []string
		for _, f := range fs {
			out = append(out, f.Path+" "+strconv.Quote(f.Text))
		}
		return out
	}
	withExisting := "\n\nExamples:\n  bd list --all\n\n" + flagLine

	r := report(withExisting)
	for rule, fs := range r.ByRule {
		for _, f := range fs {
			t.Errorf("listed lines: %s reports %s", rule, f)
		}
	}
	if !slices.Equal(r.Kept, existing) || len(r.StaleEntries) > 0 {
		t.Errorf("listed lines: kept %q, stale %q; want every entry kept", r.Kept, r.StaleEntries)
	}

	r = report(withExisting+"\nExamples:", func(f helpContractFixture) { f.pour.Long = "Examples:" })
	want := []string{`bd list "Examples:"`, `bd mol pour "Examples:"`}
	for _, rule := range []string{helpContractRuleLongHeaders, helpContractRuleRendered} {
		if got := texts(r.ByRule[rule]); !slices.Equal(got, want) {
			t.Errorf("new copies: %s reports %q, want %q", rule, got, want)
		}
	}

	r = report("\n\nExamples:\n  bd list --all")
	if len(r.StaleEntries) != 1 || !strings.Contains(r.StaleEntries[0], strconv.Quote(flagLine)) || !slices.Equal(r.Kept, existing[:1]) {
		t.Errorf("removed line: stale %q, kept %q; want the flag line stale and Examples: kept", r.StaleEntries, r.Kept)
	}
	shrunk, err := helpContractParseBaseline(helpContractFormatBaseline(r.Kept))
	if err != nil || !slices.Equal(shrunk, existing[:1]) {
		t.Errorf("the shrink-only rewrite reads back as %q (%v), want %q", shrunk, err, existing[:1])
	}

	reworded := "  --all   Include closed and deferred issues"
	r = report("\n\nExamples:\n  bd list --all\n\n" + reworded)
	if len(r.StaleEntries) != 1 || !strings.Contains(r.StaleEntries[0], strconv.Quote(flagLine)) {
		t.Errorf("reworded line: stale %q, want the old line", r.StaleEntries)
	}
	if got := texts(r.ByRule[helpContractRuleLongFlagEntries]); !slices.Equal(got, []string{"bd list " + strconv.Quote(reworded)}) {
		t.Errorf("reworded line: %s reports %q, want the new line", helpContractRuleLongFlagEntries, got)
	}
	if rewritten := helpContractFormatBaseline(r.Kept); strings.Contains(string(rewritten), "deferred") {
		t.Error("the shrink-only rewrite added the reworded line")
	}

	for _, bad := range []string{"bd list\tExamples:\n", "bd list \"Examples:\"\n", "\t\"Examples:\"\n"} {
		if _, err := helpContractParseBaseline([]byte(bad)); err == nil {
			t.Errorf("the malformed baseline %q parsed", bad)
		}
	}
}

// TestHelpContractPinsOnlyGrow pins the visible-flags list's file format and
// that regenerating it only adds: a pin whose flag is gone stays in the list
// (and keeps failing), and new flags and commands pass until they are added.
func TestHelpContractPinsOnlyGrow(t *testing.T) {
	f := newHelpContractFixture()
	pins := helpContractVisiblePins(collectHelpContractTree(t, f.root, false))

	g := newHelpContractFixture()
	g.list.ResetFlags()
	registerHelpContractListFlags(g.list, false)                                                   // --all removed
	g.list.Flags().Bool("new-flag", false, "A new flag")                                           // a flag added
	g.root.AddCommand(&cobra.Command{Use: "fresh", Short: "A new command", Run: helpContractNoop}) // a command added
	tree := collectHelpContractTree(t, g.root, false)

	if got := helpContractPinProblems(pins, tree); !slices.Equal(got, []string{"bd list: --all is gone (listed under Flags)"}) {
		t.Errorf("problems = %q, want only the removed --all", got)
	}
	merged, err := helpContractParsePins(helpContractFormatPins(helpContractMergePins(pins, helpContractVisiblePins(tree))))
	if err != nil {
		t.Fatal(err)
	}
	has := func(p helpContractPin) bool { return slices.Contains(merged, p) }
	for _, p := range pins {
		if !has(p) {
			t.Errorf("regeneration dropped the pin %q", p.String())
		}
	}
	for _, p := range []helpContractPin{{"bd list", "Flags", "new-flag"}, {"bd fresh", "Global Flags", "json"}} {
		if !has(p) {
			t.Errorf("regeneration did not add %q", p.String())
		}
	}
	if got := helpContractPinProblems(merged, tree); !slices.Equal(got, []string{"bd list: --all is gone (listed under Flags)"}) {
		t.Errorf("after regeneration, problems = %q, want the removed --all still reported", got)
	}
	if _, err := helpContractParsePins([]byte("bd list\tFlags\tall\n")); err == nil {
		t.Error("a pin without the -- prefix parsed")
	}
}

// TestHelpContractModulePinsCatchBumps runs the go.mod check on a clean
// go.mod and on one changed copy per way a different cobra or pflag could
// reach the build.
func TestHelpContractModulePinsCatchBumps(t *testing.T) {
	const clean = `module example.com/bd

go 1.27.3

require (
	github.com/spf13/cobra v1.10.2
	github.com/spf13/pflag v1.0.10
)
`
	if got := helpContractModulePinProblems([]byte(clean)); len(got) > 0 {
		t.Fatalf("clean go.mod: %q", got)
	}
	for _, tc := range []struct{ name, gomod, want string }{
		{"cobra bumped", strings.Replace(clean, "cobra v1.10.2", "cobra v1.11.0", 1), "go.mod requires github.com/spf13/cobra v1.11.0; bd pins v1.10.2"},
		{"pflag bumped", strings.Replace(clean, "pflag v1.0.10", "pflag v1.0.11", 1), "go.mod requires github.com/spf13/pflag v1.0.11; bd pins v1.0.10"},
		{"pflag dropped", strings.Replace(clean, "\tgithub.com/spf13/pflag v1.0.10\n", "", 1), "go.mod does not require github.com/spf13/pflag v1.0.10"},
		{"cobra replaced", clean + "\nreplace github.com/spf13/cobra => github.com/example/cobra v1.10.2\n", "go.mod replaces github.com/spf13/cobra with github.com/example/cobra v1.10.2"},
		{"pflag excluded", clean + "\nexclude github.com/spf13/pflag v1.0.10\n", "go.mod excludes github.com/spf13/pflag v1.0.10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := helpContractModulePinProblems([]byte(tc.gomod))
			if len(got) != 1 || !strings.Contains(got[0], tc.want) || !strings.Contains(got[0], "breaks downstream help-tree compatibility checks and needs a coordinated release") {
				t.Fatalf("problems = %q, want one naming %q and the coordinated release", got, tc.want)
			}
			t.Logf("reports: %s", got[0])
		})
	}
}

// TestHelpContractModuleOverridesCaught runs the MODULE.bazel and
// gazelle.go.work checks on the real files, which pass, and on copies with one
// entry added in the repo's own syntax that pins, overrides, replaces or
// patches cobra or pflag: each must fail, naming the entry and its line.
func TestHelpContractModuleOverridesCaught(t *testing.T) {
	root := bazeltest.RepoRoot(t)
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	moduleBazel, gowork := read("MODULE.bazel"), read("gazelle.go.work")
	if got := helpContractModuleBazelProblems(moduleBazel); len(got) > 0 {
		t.Fatalf("the real MODULE.bazel: %q", got)
	}
	if got := helpContractWorkProblems([]byte(gowork)); len(got) > 0 {
		t.Fatalf("the real gazelle.go.work: %q", got)
	}
	// The entry is added after a blank line, below the real file's last line.
	line := strings.Count(moduleBazel, "\n") + 2
	at := fmt.Sprintf("MODULE.bazel line %d: ", line)
	for _, tc := range []struct{ name, entry, want string }{
		{"go_deps.module_override patching cobra", `go_deps.module_override(
    patch_strip = 1,
    patches = ["//third_party/patches:cobra_usage.patch"],
    path = "github.com/spf13/cobra",
)`, at + `go_deps.module_override names ["cobra"]`},
		{"a patch named after pflag on another module", `go_deps.module_override(
    patch_strip = 1,
    patches = ["//third_party/patches:dolt_pflag_usage.patch"],
    path = "github.com/dolthub/dolt/go",
)`, at + `go_deps.module_override names ["pflag"]`},
		{"go_deps.gazelle_override of pflag", `go_deps.gazelle_override(
    directives = ["gazelle:exclude flag.go"],
    path = "github.com/spf13/pflag",
)`, at + `go_deps.gazelle_override names ["pflag"]`},
		{"go_deps.archive_override of cobra", `go_deps.archive_override(
    path = "github.com/spf13/cobra",
    strip_prefix = "cobra-1.11.0",
    urls = ["https://example.com/cobra-1.11.0.zip"],
)`, at + `go_deps.archive_override names ["cobra"]`},
		{"go_deps.module pinning pflag", `go_deps.module(
    path = "github.com/spf13/pflag",
    sum = "h1:AAAA",
    version = "v1.0.11",
)`, at + `go_deps.module names ["pflag"]`},
		{"single_version_override of a cobra module", `single_version_override(
    module_name = "cobra",
    patch_strip = 1,
    patches = ["//third_party/patches:cobra.patch"],
    version = "1.11.0",
)`, at + `single_version_override names ["cobra"]`},
		{"archive_override of a pflag module", `archive_override(
    module_name = "pflag",
    urls = ["https://example.com/pflag.zip"],
)`, at + `archive_override names ["pflag"]`},
		{"override_repo replacing go_deps' cobra", `override_repo(
    go_deps,
    com_github_spf13_cobra = "cobra_fork",
)`, at + `override_repo names ["cobra"]`},
		{"another extension's use_repo of cobra", `use_repo(forks, "com_github_spf13_cobra")`, at + `use_repo names ["cobra"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := helpContractModuleBazelProblems(moduleBazel + "\n" + tc.entry + "\n")
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.want) || !strings.Contains(got[0], "breaks downstream help-tree compatibility checks and needs a coordinated release") {
				t.Fatalf("problems = %q, want one starting %q and naming the coordinated release", got, tc.want)
			}
			t.Logf("reports: %s", got[0])
		})
	}
	// Comments, and brackets or "#" inside strings, are not statements.
	quiet := moduleBazel + `
go_deps.module_override(
    # cobra and pflag are not touched here
    patch_strip = 1,
    patches = ["//third_party/patches:x_tools_#2)].patch"],
    path = "golang.org/x/tools",
)
`
	if got := helpContractModuleBazelProblems(quiet); len(got) > 0 {
		t.Errorf("a comment naming cobra was read as part of a statement: %q", got)
	}

	for _, tc := range []struct{ name, gowork, want string }{
		{"replace cobra with a local copy", gowork + "\nreplace github.com/spf13/cobra => ../cobra\n", "gazelle.go.work replaces github.com/spf13/cobra with ../cobra"},
		{"replace pflag with a fork", gowork + "\nreplace github.com/spf13/pflag v1.0.10 => github.com/example/pflag v1.0.10\n", "gazelle.go.work replaces github.com/spf13/pflag with github.com/example/pflag v1.0.10"},
		{"a third module joins the graph", strings.Replace(gowork, "./tools/nogo", "./tools/nogo\n\t./tools/other", 1), `gazelle.go.work joins ["." "./tools/nogo" "./tools/other"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := helpContractWorkProblems([]byte(tc.gowork))
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.want) {
				t.Fatalf("problems = %q, want one starting %q", got, tc.want)
			}
			t.Logf("reports: %s", got[0])
		})
	}
}

// TestHelpContractHelperDeadline holds the helper process to its deadline: a
// helper that hangs is killed when its context ends, and the error says so.
// helpContractHelperDeadlineAt leaves the test helpContractHelperMargin to
// report it, or half of what is left when less remains.
func TestHelpContractHelperDeadline(t *testing.T) {
	const timeout = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	_, err := runHelpContractHelper(ctx, helpContractHelperHangEnv+"=1")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "helper process killed at its deadline") {
		t.Fatalf("a hanging helper returned %v after %v; want it killed at its deadline", err, elapsed)
	}
	if limit := timeout + helpContractHelperWaitDelay + 10*time.Second; elapsed > limit {
		t.Fatalf("killing the hanging helper took %v, more than %v", elapsed, limit)
	}
	t.Logf("reports after %v: %s", elapsed.Round(time.Millisecond), strings.SplitN(err.Error(), "\n", 2)[0])

	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		deadline time.Time
		ok       bool
		want     time.Time
	}{
		{"no test deadline", time.Time{}, false, now.Add(helpContractHelperLimit)},
		{"time to spare", now.Add(10 * time.Minute), true, now.Add(10*time.Minute - helpContractHelperMargin)},
		{"little time left", now.Add(40 * time.Second), true, now.Add(20 * time.Second)},
	} {
		if got := helpContractHelperDeadlineAt(now, tc.deadline, tc.ok); !got.Equal(tc.want) {
			t.Errorf("%s: the helper's deadline is %v, want %v", tc.name, got, tc.want)
		}
	}
}
