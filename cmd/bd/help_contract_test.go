//go:build cgo

// cgo only, like command_tree_golden_test.go, whose tree priming and workspace
// helpers the help contract reuses: the contract is checked on the cgo build's
// command tree, which every lane that runs this package's full suite compiles.
//
// The help contract's files: this one (the checks and TestHelpContract),
// help_contract_baseline_test.go (existing text kept as is, and the one named
// flag-name exception), help_contract_collect_test.go (collecting a tree and
// its rendered help), help_contract_visible_flags_test.go (visible flags stay
// visible), help_contract_versions_test.go (the cobra and pflag pins) and
// help_contract_mutation_test.go (each check against a tree that breaks it).

package main

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The help contract keeps bd's --help output structural and stable for tools
// that parse it. Such a tool runs `bd <path> --help` for each command and
// reads the output line by line, the way cobra lays it out: an unindented line
// ending in a colon starts a section ("Usage:", "Flags:", a command group's
// title), the indented lines under a command header list subcommands, and the
// Flags and Global Flags blocks are pflag's flag table. It compares what it
// reads with a help tree recorded from a released build. These tests hold the
// live command tree to what such a reader needs:
//
//   - The help text stays structural: no line of a command's Long text reads
//     as one of cobra's section headers or is shaped like a pflag entry, no
//     command sets cobra's Example field (cobra would print an Examples
//     section after Usage), and every command group's title is a plain
//     "Title:" line that is not a section name. Existing Long text is kept as
//     is (help_contract_baseline_test.go); new text must not add section
//     headers or flag-shaped lines.
//   - cobra's -h, --help flag stays cobra's own on every command.
//   - Every flag name uses only [a-z0-9-] (one older flag is a named
//     exception), every flag that takes a value names the value in its help
//     (pflag.UnquoteUsage), and a boolean flag names none.
//   - Every command's help, rendered through cobra by bd's own help function,
//     reads back as exactly that command's structure: one Usage section naming
//     it, its aliases, the subcommands cobra lists and the flag blocks pflag
//     renders, with nothing else after Usage; and every command path and alias
//     reaches its command.
//   - A visible flag stays visible (TestHelpContractVisibleFlags).
//   - go.mod pins the cobra and pflag versions that render the help
//     (TestHelpContractModulePins).

// helpContractSectionHeaders are the section headers cobra's help prints, as
// it prints them: unindented, ending in a colon.
var helpContractSectionHeaders = []string{
	"Usage:", "Aliases:", "Examples:", "Available Commands:", "Additional Commands:",
	"Flags:", "Global Flags:", "Additional help topics:",
}

// helpContractFlagSectionPrefixes start a flag table for a reader that trims
// every line and matches its start ("Flags: see below" included).
var helpContractFlagSectionPrefixes = []string{"Flags:", "Global Flags:"}

// helpContractSectionHeader reports the section header a line of help text
// reads as, if any. Readers differ in what they accept, so this accepts their
// union, and more: the line with its indentation and trailing whitespace
// trimmed is a header (bd's help renderer trims trailing whitespace from
// header-shaped lines, and a reader that trims lines ignores indentation), or
// it starts with a flag-table header.
func helpContractSectionHeader(line string) (string, bool) {
	s := strings.TrimSpace(line)
	for _, h := range helpContractSectionHeaders {
		if s == h {
			return h, true
		}
	}
	for _, h := range helpContractFlagSectionPrefixes {
		if strings.HasPrefix(s, h) {
			return h, true
		}
	}
	return "", false
}

// helpContractFlagEntryRE matches a line shaped like a pflag flag-table entry:
// leading blanks, then "-x, --name" or "--name".
var helpContractFlagEntryRE = regexp.MustCompile(`^[ \t]+(?:-[^\s,-], )?--[^\s-]`)

// helpContractHeaderLines reports the lines of text that read as a section
// header; what names the text ("Long", "the text before Usage,").
func helpContractHeaderLines(what string, lines []string) []helpContractFinding {
	var out []helpContractFinding
	for i, line := range lines {
		if h, ok := helpContractSectionHeader(line); ok {
			out = append(out, helpContractTextFinding(line, "%s line %d reads as the %q section header: %q", what, i+1, h, line))
		}
	}
	return out
}

// helpContractFlagEntryLines reports the lines of text shaped like a flag
// entry.
func helpContractFlagEntryLines(what string, lines []string) []helpContractFinding {
	var out []helpContractFinding
	for i, line := range lines {
		if helpContractFlagEntryRE.MatchString(line) {
			out = append(out, helpContractTextFinding(line, "%s line %d is shaped like a flag entry: %q", what, i+1, line))
		}
	}
	return out
}

// helpContractGroupTitleRE is a plain group title, the only kind a reader can
// tell is a header: it starts with a letter (so it is unindented), ends in its
// only colon, and holds no line break or other control character.
var helpContractGroupTitleRE = regexp.MustCompile(`^[A-Za-z][^:\x00-\x1f\x7f]*:$`)

// helpContractFlagNameRE is the alphabet of a flag name.
var helpContractFlagNameRE = regexp.MustCompile(`^[a-z0-9-]+$`)

// helpContractNormalizeBlock trims trailing whitespace from each line and
// blank lines from both ends, as a reader compares flag blocks.
func helpContractNormalizeBlock(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

// A line-oriented reader of cobra's help layout (helpContractReadLayout).
var (
	helpContractHeaderRE      = regexp.MustCompile(`^[A-Za-z][^:]*:$`)
	helpContractCommandLineRE = regexp.MustCompile(`^  ([A-Za-z0-9_][A-Za-z0-9_-]*)(\s|$)`)
	helpContractFooterRE      = regexp.MustCompile(`^Use "[^"]*\[command\] --help" for more information about a command\.$`)
	helpContractAliasesLineRE = regexp.MustCompile(`^  [^\s,]+(, [^\s,]+)*$`)
	// helpContractFlagHeadRE is a flag entry's first line: the shorthand
	// prefix or six blanks, the long name, an optional value name, an
	// optional no-value default, then the end of the line or a gap of two or
	// more blanks before the usage.
	helpContractFlagHeadRE = regexp.MustCompile(`^(?:  -(.), --|      --)([^\s\[=]+)( [^\s\[][^\[]*?)?(\[=(?:"[^"]*"|[^"\]]*)\])?(  .*)?$`)
)

// helpContractStructuralSections are the sections cobra prints at most once,
// after the command's text, and a reader takes the command's identity, flags
// and children from.
var helpContractStructuralSections = map[string]bool{
	"Usage": true, "Aliases": true, "Flags": true, "Global Flags": true,
	"Available Commands": true, "Additional Commands": true,
}

// helpContractLayout is one help output as helpContractReadLayout reads it.
type helpContractLayout struct {
	// PreUsage are the lines before the first Usage header: the command's
	// Long or Short text.
	PreUsage []string
	// Usage holds each Usage section's lines, trimmed.
	Usage [][]string
	// Name and Aliases come from the Aliases line.
	Name    string
	Aliases []string
	// Listed are the command names read from command listings.
	Listed []string
	// Flags and GlobalFlags are the flag blocks, normalized.
	HasFlags, HasGlobalFlags bool
	Flags, GlobalFlags       string
	Footers                  []string
	// Problems are what the reader cannot read as cobra's layout.
	Problems []string
}

// helpContractReadLayout reads one help output the way a line-oriented reader
// of cobra's layout does, recording what it cannot read as cobra's:
//
//   - A header is an unindented line ending in its only colon. The structural
//     sections (Usage, Aliases, Flags, Global Flags, Available Commands,
//     Additional Commands) appear at most once each, and none before Usage:
//     the command's own text comes first and must not read as structure.
//   - After Usage: no Examples section; "Additional help topics" only after
//     the flag blocks; the Aliases section is one comma-separated line; every
//     unindented line outside a flag block is a header or cobra's footer
//     (`Use "<path> [command] --help" ...`); every line belongs to a section;
//     and every line of a command listing (Available Commands, Additional
//     Commands, a group's title) is a command line.
//   - At the root, every other section is a command listing, also before
//     Usage (bd lists its root commands under group titles).
//   - A Flags or Global Flags block ends at a blank line only when the next
//     non-blank line is not indented: pflag indents a usage's continuation
//     lines, and a usage holding an empty line renders a blank line inside
//     its entry.
func helpContractReadLayout(out string, root bool) helpContractLayout {
	var v helpContractLayout
	section := ""
	seen := map[string]bool{}
	afterUsage, seenFlags := false, false
	problem := func(format string, a ...any) { v.Problems = append(v.Problems, fmt.Sprintf(format, a...)) }
	var flags, global []string
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		header := helpContractHeaderRE.MatchString(line)
		if !afterUsage && !(header && line == "Usage:") {
			v.PreUsage = append(v.PreUsage, line)
		}
		if !header && afterUsage && line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") && section != "Flags" && section != "Global Flags" {
			if helpContractFooterRE.MatchString(line) {
				v.Footers = append(v.Footers, line)
				section = ""
				continue
			}
			problem("after Usage, the line %q is neither a section header nor cobra's footer", line)
			section = line
			continue
		}
		if header {
			section = strings.TrimSuffix(line, ":")
			if helpContractStructuralSections[section] {
				switch {
				case seen[section]:
					problem("the %q section appears twice", section)
				case !afterUsage && section != "Usage":
					problem("the %q section appears before Usage", section)
				}
				seen[section] = true
			}
			if afterUsage {
				switch section {
				case "Examples":
					problem("an Examples section follows Usage")
				case "Additional help topics":
					if !seenFlags {
						problem("the %q section comes before the flag blocks", section)
					}
				case "Flags", "Global Flags":
					seenFlags = true
				}
			}
			switch section {
			case "Usage":
				v.Usage = append(v.Usage, []string{})
				afterUsage = true
			case "Flags":
				v.HasFlags = true
			case "Global Flags":
				v.HasGlobalFlags = true
			}
			continue
		}
		if strings.TrimSpace(line) == "" {
			switch section {
			case "Flags", "Global Flags":
				if !helpContractContinuesFlagBlock(lines[i+1:]) {
					section = ""
					continue
				}
				if section == "Flags" {
					flags = append(flags, line)
				} else {
					global = append(global, line)
				}
			case "Aliases", "Usage":
				section = ""
			}
			continue
		}
		switch section {
		case "Aliases":
			if !helpContractAliasesLineRE.MatchString(line) {
				problem("the Aliases line %q is not a comma-separated list of names", line)
			}
			names := strings.Split(strings.TrimSpace(line), ",")
			v.Name = strings.TrimSpace(names[0])
			for _, n := range names[1:] {
				if n = strings.TrimSpace(n); n != "" {
					v.Aliases = append(v.Aliases, n)
				}
			}
			section = "Aliases (read)"
		case "Aliases (read)":
			problem("the Aliases section has more than one line: %q", line)
		case "Usage":
			last := len(v.Usage) - 1
			v.Usage[last] = append(v.Usage[last], strings.TrimSpace(line))
		case "Flags":
			flags = append(flags, line)
		case "Global Flags":
			global = append(global, line)
		case "Examples", "Additional help topics":
		case "":
			if afterUsage {
				problem("after Usage, the line %q is in no section", line)
			}
		default:
			if !root && !afterUsage {
				continue
			}
			if m := helpContractCommandLineRE.FindStringSubmatch(line); m != nil {
				v.Listed = append(v.Listed, m[1])
			} else if afterUsage {
				problem("a line of the %q listing is not a command line: %q", section, line)
			}
		}
	}
	sort.Strings(v.Aliases)
	sort.Strings(v.Listed)
	v.Flags = helpContractNormalizeBlock(strings.Join(flags, "\n"))
	v.GlobalFlags = helpContractNormalizeBlock(strings.Join(global, "\n"))
	return v
}

// helpContractContinuesFlagBlock reports whether a blank line inside a flag
// block, with rest after it, is inside an entry: the next non-blank line is
// indented (a continuation, or the next entry's head).
func helpContractContinuesFlagBlock(rest []string) bool {
	for _, l := range rest {
		if strings.TrimSpace(l) == "" {
			continue
		}
		return strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")
	}
	return false
}

// helpContractFinding is one problem a rule found on one command.
type helpContractFinding struct {
	Rule, Path, Msg string
	// Text is the offending line when the finding is about one line of the
	// command's own text (its Long text, or the text its help prints before
	// Usage); HasText says it is set. The existing-text baseline lists such
	// lines.
	Text    string
	HasText bool
	// Flag is the flag when the finding is about a flag name outside
	// [a-z0-9-]; the flag-name exceptions list such flags.
	Flag string
}

func (f helpContractFinding) String() string { return f.Path + ": " + f.Msg }

func helpContractProblem(format string, a ...any) helpContractFinding {
	return helpContractFinding{Msg: fmt.Sprintf(format, a...)}
}

func helpContractTextFinding(text, format string, a ...any) helpContractFinding {
	return helpContractFinding{Msg: fmt.Sprintf(format, a...), Text: text, HasText: true}
}

// helpContractRule is one check of the help contract, run on every command
// of a tree.
type helpContractRule struct {
	name  string
	check func(c helpContractCommand) []helpContractFinding
}

// The rules the existing-text baseline and the flag-name exceptions apply to,
// and the report of what they no longer cover.
const (
	helpContractRuleLongHeaders     = "LongTextHasNoSectionHeaders"
	helpContractRuleLongFlagEntries = "LongTextHasNoFlagEntries"
	helpContractRuleFlagNames       = "FlagNamesAndValueNames"
	helpContractRuleRendered        = "RenderedHelpReadsAsItsCommand"
	helpContractRuleStale           = "BaselineHasNoStaleEntries"
)

// helpContractRules are the contract's per-command checks, in report order.
var helpContractRules = []helpContractRule{
	{helpContractRuleLongHeaders, func(c helpContractCommand) []helpContractFinding {
		return helpContractHeaderLines("Long", strings.Split(c.Long, "\n"))
	}},
	{helpContractRuleLongFlagEntries, func(c helpContractCommand) []helpContractFinding {
		return helpContractFlagEntryLines("Long", strings.Split(c.Long, "\n"))
	}},
	{"NoExampleField", func(c helpContractCommand) []helpContractFinding {
		if c.Example != "" {
			return []helpContractFinding{helpContractProblem("sets cobra's Example field, so its help prints an Examples section after Usage")}
		}
		return nil
	}},
	{"GroupTitlesArePlainHeaders", helpContractGroupProblems},
	{"HelpFlagIsCobras", helpContractHelpFlagProblems},
	{helpContractRuleFlagNames, helpContractFlagNameProblems},
	{helpContractRuleRendered, helpContractRenderedProblems},
	{"EveryRouteReachesItsCommand", helpContractRouteProblems},
}

func helpContractGroupProblems(c helpContractCommand) []helpContractFinding {
	var out []helpContractFinding
	for _, g := range c.Groups {
		if !helpContractGroupTitleRE.MatchString(g.Title) {
			out = append(out, helpContractProblem("command group %q has the title %q, not a plain \"Title:\" line (unindented, one line, its only colon at the end)", g.ID, g.Title))
		}
		name := strings.TrimSuffix(strings.TrimSpace(g.Title), ":")
		for _, h := range helpContractSectionHeaders {
			if strings.EqualFold(name, strings.TrimSuffix(h, ":")) {
				out = append(out, helpContractProblem("command group %q has the title %q, the name of a help section", g.ID, g.Title))
			}
		}
	}
	return out
}

// helpContractHelpFlagUsage is the usage cobra gives the help flag it adds
// to a command named name.
func helpContractHelpFlagUsage(name string) string {
	if name == "" {
		return "help for this command"
	}
	return "help for " + name
}

// helpContractHelpFlagUsages are the usages the command's help flag may
// carry. cobra names the command the flag was first added for, and commands
// that share one flag set share that flag: bd's hidden migrate-issues is a
// copy of migrate issues, the only such pair. The bd binary adds the flag for
// the one command it runs, so it prints that command's own name; the
// contract's collection renders every command in one process, so both
// commands of the pair show whichever was rendered first. Either name is
// accepted for the help flag of a command that shares its flag set, and only
// then.
func helpContractHelpFlagUsages(c helpContractCommand) []string {
	out := []string{helpContractHelpFlagUsage(c.DisplayName)}
	for _, name := range c.SharesFlagSetWith {
		out = append(out, helpContractHelpFlagUsage(name))
	}
	return out
}

func helpContractHelpFlagProblems(c helpContractCommand) []helpContractFinding {
	if c.HelpFlagError != "" {
		return []helpContractFinding{helpContractProblem("cobra could not add its -h, --help flag: %s", c.HelpFlagError)}
	}
	f := c.HelpFlag
	if f == nil {
		return []helpContractFinding{helpContractProblem("has no --help flag")}
	}
	var out []helpContractFinding
	if !f.ByCobra {
		out = append(out, helpContractProblem("--help is not cobra's own flag: the command or a parent defines its own"))
	}
	if len(c.PersistentHelpOwners) > 0 {
		out = append(out, helpContractProblem("a persistent --help flag is defined on %q", c.PersistentHelpOwners))
	}
	if f.Inherited {
		out = append(out, helpContractProblem("--help is inherited from a parent, not the command's own"))
	}
	if f.Shorthand != "h" || f.ShorthandDeprecated {
		out = append(out, helpContractProblem("--help has the shorthand %q (deprecated: %t), not cobra's -h", f.Shorthand, f.ShorthandDeprecated))
	}
	switch c.ShorthandHOwner {
	case "help":
	case "":
		out = append(out, helpContractProblem("no flag has the -h shorthand"))
	default:
		out = append(out, helpContractProblem("-h belongs to --%s, not to --help", c.ShorthandHOwner))
	}
	if f.Hidden {
		out = append(out, helpContractProblem("--help is hidden"))
	}
	if f.Deprecated {
		out = append(out, helpContractProblem("--help is deprecated"))
	}
	if f.Type != "bool" || f.DefValue != "false" || f.NoOptDefVal != "true" {
		out = append(out, helpContractProblem("--help is not cobra's boolean (type %s, default %q, no-value default %q)", f.Type, f.DefValue, f.NoOptDefVal))
	}
	if want := helpContractHelpFlagUsages(c); !slices.Contains(want, f.Usage) {
		out = append(out, helpContractProblem("--help has the usage %q, cobra's is %q", f.Usage, want[0]))
	}
	return out
}

// helpContractTakesValue reports whether a flag of type typ takes a value:
// pflag renders no value name for a boolean.
func helpContractTakesValue(typ string) bool {
	return typ != "bool" && typ != "boolfunc"
}

// helpContractFlagNameProblems checks the flags a command defines (inherited
// ones are checked where they are defined), hidden ones included.
func helpContractFlagNameProblems(c helpContractCommand) []helpContractFinding {
	var out []helpContractFinding
	for _, f := range c.Flags {
		if f.Inherited {
			continue
		}
		if !helpContractFlagNameRE.MatchString(f.Name) {
			p := helpContractProblem("flag --%s: the name uses characters outside [a-z0-9-]", f.Name)
			p.Flag = f.Name
			out = append(out, p)
		}
		switch takesValue := helpContractTakesValue(f.Type); {
		case takesValue && f.ValueName == "":
			out = append(out, helpContractProblem("flag --%s (%s) takes a value but its help names none, so its head reads like a boolean's", f.Name, f.Type))
		case !takesValue && f.ValueName != "":
			out = append(out, helpContractProblem("boolean flag --%s renders the value name %q, as if it took a value", f.Name, f.ValueName))
		}
		// The head ends at the first run of two blanks, and "[" starts a
		// no-value default: a value name holding either, or a line break,
		// cuts the head short.
		if v := f.ValueName; strings.Contains(v, "  ") || strings.ContainsAny(v, "[\n\r") || v != strings.TrimSpace(v) {
			out = append(out, helpContractProblem("flag --%s: the value name %q breaks the flag's head (two blanks in a row, a '[', a line break, or blanks at an end)", f.Name, v))
		}
	}
	return out
}

func helpContractRouteProblems(c helpContractCommand) []helpContractFinding {
	var out []helpContractFinding
	if c.RoutesTo != c.Path {
		out = append(out, helpContractProblem("typing %q reaches %s", c.Path, c.RoutesTo))
	}
	for _, alias := range slices.Sorted(maps.Keys(c.AliasRoutes)) {
		if to := c.AliasRoutes[alias]; to != c.Path {
			out = append(out, helpContractProblem("the alias %q reaches %s", alias, to))
		}
	}
	return out
}

// helpContractRenderedProblems reads the command's rendered help and compares
// it with what cobra lays out for the command.
func helpContractRenderedProblems(c helpContractCommand) []helpContractFinding {
	if !c.Rendered {
		return nil // takes --help as an argument; its help is not cobra's
	}
	var out []helpContractFinding
	if c.CollectError != "" {
		out = append(out, helpContractProblem("reading the command's flags failed: %s", c.CollectError))
	}
	if c.RenderError != "" {
		out = append(out, helpContractProblem("`%s` failed: %s", strings.Join(append(slices.Clone(c.Words), "--help"), " "), c.RenderError))
	}
	if c.RawHelp != "" {
		out = append(out, helpContractProblem("the help holds terminal escape sequences although its output is not a terminal and no color is forced"))
	}
	if i := strings.IndexFunc(c.Help, func(r rune) bool { return (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f }); i >= 0 {
		out = append(out, helpContractProblem("the help holds the control character %q", c.Help[i]))
	}
	l := helpContractReadLayout(c.Help, len(c.Words) == 0)
	for _, p := range l.Problems {
		out = append(out, helpContractFinding{Msg: p})
	}
	out = append(out, helpContractHeaderLines("the text before Usage,", l.PreUsage)...)
	out = append(out, helpContractFlagEntryLines("the text before Usage,", l.PreUsage)...)

	switch {
	case len(l.Usage) != 1:
		out = append(out, helpContractProblem("the help has %d Usage sections, cobra prints 1", len(l.Usage)))
	case !slices.Equal(l.Usage[0], c.UsageLines):
		out = append(out, helpContractProblem("Usage lists %q, cobra's usage of the command is %q", l.Usage[0], c.UsageLines))
	}
	aliases := slices.Sorted(slices.Values(c.Aliases))
	if len(aliases) > 0 {
		if l.Name != c.Name || !slices.Equal(l.Aliases, aliases) {
			out = append(out, helpContractProblem("the Aliases line names %q with aliases %q, the command is %q with aliases %q", l.Name, l.Aliases, c.Name, aliases))
		}
	} else if l.Name != "" || len(l.Aliases) > 0 {
		out = append(out, helpContractProblem("the help has an Aliases line (%q) for a command without aliases", l.Name))
	}
	if listed := slices.Sorted(slices.Values(c.Listed)); !slices.Equal(l.Listed, listed) {
		out = append(out, helpContractProblem("the command listings name %q, cobra lists %q", l.Listed, listed))
	}
	wantFooters := []string{}
	if c.Footer != "" {
		wantFooters = []string{c.Footer}
	}
	if !slices.Equal(append([]string{}, l.Footers...), wantFooters) {
		out = append(out, helpContractProblem("the help's footer lines are %q, cobra prints %q", l.Footers, wantFooters))
	}
	out = append(out, helpContractBlockProblems("Flags", l.HasFlags, l.Flags, c.HasLocalBlock, c.LocalBlock)...)
	out = append(out, helpContractBlockProblems("Global Flags", l.HasGlobalFlags, l.GlobalFlags, c.HasInheritedBlock, c.InheritedBlock)...)
	out = append(out, helpContractHeadProblems(c, "Flags", l.Flags, false)...)
	out = append(out, helpContractHeadProblems(c, "Global Flags", l.GlobalFlags, true)...)
	return out
}

// helpContractBlockProblems compares a flag block read from the help with
// pflag's rendering of the command's flags.
func helpContractBlockProblems(section string, has bool, got string, wantHas bool, want string) []helpContractFinding {
	switch {
	case has != wantHas:
		return []helpContractFinding{helpContractProblem("the help prints a %s block: %t, cobra prints one: %t", section, has, wantHas)}
	case got == want:
		return nil
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := 0; i < len(g) || i < len(w); i++ {
		var gl, wl string
		if i < len(g) {
			gl = g[i]
		}
		if i < len(w) {
			wl = w[i]
		}
		if gl != wl {
			return []helpContractFinding{helpContractProblem("the %s block is not pflag's rendering of the command's flags: line %d is %q, pflag renders %q", section, i+1, gl, wl)}
		}
	}
	return nil
}

// helpContractHeadProblems checks a flag block read from the help: every
// entry starts with a head a reader can parse, the heads name exactly the
// block's visible flags, once each and with their shorthands, no wrapped
// description line reads as a section header or starts with a dash once
// trimmed (a reader that trims lines would take it for a header or a flag),
// and the help flag's entry is cobra's "-h, --help".
func helpContractHeadProblems(c helpContractCommand, section, block string, inherited bool) []helpContractFinding {
	visible := map[string]helpContractFlag{}
	for _, f := range c.Flags {
		if f.Inherited == inherited && !f.Hidden {
			visible[f.Name] = f
		}
	}
	var out []helpContractFinding
	seen := map[string]int{}
	for _, line := range strings.Split(block, "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "  -") && !strings.HasPrefix(line, "      --") {
			// A wrapped flag description. A reader that trims lines takes it
			// for a header, or a flag, by its trimmed text: it is held to the
			// rules for Long text.
			if h, ok := helpContractSectionHeader(line); ok {
				out = append(out, helpContractProblem("the %s block's continuation line reads as the %q section header: %q", section, h, line))
			}
			if strings.HasPrefix(strings.TrimSpace(line), "-") {
				out = append(out, helpContractProblem("the %s block's continuation line %q starts with a dash", section, line))
			}
			continue
		}
		m := helpContractFlagHeadRE.FindStringSubmatch(line)
		if m == nil {
			out = append(out, helpContractProblem("the %s block's line %q is not a flag head a reader can parse", section, line))
			continue
		}
		name := m[2]
		seen[name]++
		f, ok := visible[name]
		if !ok {
			out = append(out, helpContractProblem("the %s block lists --%s, which is not a visible flag of that block", section, name))
			continue
		}
		// pflag drops a deprecated shorthand from the head.
		wantShorthand := f.Shorthand
		if f.ShorthandDeprecated {
			wantShorthand = ""
		}
		if m[1] != wantShorthand {
			out = append(out, helpContractProblem("the %s block shows --%s with the shorthand %q, pflag renders %q", section, name, m[1], wantShorthand))
		}
		if name == "help" && !inherited {
			usages := helpContractHelpFlagUsages(c)
			if m[1] != "h" || m[3] != "" || m[4] != "" || !slices.Contains(usages, strings.TrimSpace(m[5])) {
				out = append(out, helpContractProblem("the help flag's entry is %q, not cobra's -h, --help with %q", line, usages[0]))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(visible)) {
		if seen[name] != 1 {
			out = append(out, helpContractProblem("the %s block shows --%s %d times", section, name, seen[name]))
		}
	}
	if _, ok := visible["help"]; !ok && !inherited && seen["help"] == 0 {
		out = append(out, helpContractProblem("the Flags block does not show cobra's -h, --help entry"))
	}
	return out
}

// helpContractFindings runs every rule on every command of tree, in rule
// order and then command order.
func helpContractFindings(tree helpContractTree) []helpContractFinding {
	var out []helpContractFinding
	for _, rule := range helpContractRules {
		for _, c := range tree.Commands {
			for _, f := range rule.check(c) {
				f.Rule, f.Path = rule.name, c.Path
				out = append(out, f)
			}
		}
	}
	return out
}

// TestHelpContract checks the live bd command tree against the help
// contract: one subtest per rule, reporting what the existing-text baseline
// and the flag-name exceptions do not cover, and one reporting baseline
// entries and exceptions that no longer apply. BD_UPDATE_GOLDEN=1 removes
// those entries from the baseline; nothing adds one.
func TestHelpContract(t *testing.T) {
	pkgDir := helpContractPackageDir(t)
	baseline := readHelpContractBaseline(t, pkgDir)
	tree := helpContractLiveTree(t)
	if len(tree.Commands) < 100 {
		t.Fatalf("collected %d commands; the walk is not reading bd's tree", len(tree.Commands))
	}
	report := helpContractCheck(tree, helpContractPolicy{Baseline: baseline, FlagNameExceptions: helpContractFlagNameExceptions})
	for _, rule := range helpContractRules {
		t.Run(rule.name, func(t *testing.T) {
			fs := report.ByRule[rule.name]
			for _, f := range fs {
				t.Error(f)
			}
			if len(fs) > 0 {
				t.Logf("problem lines: %d", len(fs))
			}
			if helpContractBaselineRules[rule.name] && slices.ContainsFunc(fs, func(f helpContractFinding) bool { return f.HasText }) {
				t.Logf("Existing help text is kept as is (%s), but new text must not add section headers or flag-shaped lines, and the baseline takes no new entries.", helpContractBaselinePath)
			}
		})
	}
	update := helpContractUpdating()
	t.Run(helpContractRuleStale, func(t *testing.T) {
		if update {
			if dropped := len(baseline) - len(report.Kept); dropped > 0 {
				writeHelpContractBaseline(t, pkgDir, report.Kept)
				t.Logf("entries that no longer occur, removed from %s: %d", helpContractBaselinePath, dropped)
			}
			for _, s := range report.StaleExceptions {
				t.Error(s)
			}
			return
		}
		for _, s := range append(slices.Clone(report.StaleEntries), report.StaleExceptions...) {
			t.Error(s)
		}
	})
}
