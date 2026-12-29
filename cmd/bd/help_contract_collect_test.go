//go:build cgo

// cgo only: see help_contract_test.go.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// The help contract's view of a command tree, collected by
// collectHelpContractTree and checked by helpContractRules.
type helpContractTree struct {
	Commands []helpContractCommand `json:"commands"`
}

type helpContractCommand struct {
	// Path is the command path as typed ("bd mol pour"); Words are the
	// words after the root.
	Path               string              `json:"path"`
	Words              []string            `json:"words,omitempty"`
	Name               string              `json:"name"`
	DisplayName        string              `json:"display_name"`
	Aliases            []string            `json:"aliases,omitempty"`
	Long               string              `json:"long,omitempty"`
	Example            string              `json:"example,omitempty"`
	Groups             []helpContractGroup `json:"groups,omitempty"`
	Hidden             bool                `json:"hidden,omitempty"`
	DisableFlagParsing bool                `json:"disable_flag_parsing,omitempty"`

	// Help is what `<Path> --help` printed, escape sequences stripped. RawHelp
	// is the unstripped output, kept only when the output had to be plain
	// and was not. A command that does not parse flags (DisableFlagParsing)
	// takes --help as an argument, so it is not rendered.
	Rendered    bool   `json:"rendered"`
	RawHelp     string `json:"raw_help,omitempty"`
	Help        string `json:"help,omitempty"`
	RenderError string `json:"render_error,omitempty"`

	// What cobra itself lays out, for comparison with the rendered help:
	// the Usage lines, the subcommands it lists under its command headers,
	// whether it prints the footer, and the flag blocks (pflag's FlagUsages
	// of LocalFlags and InheritedFlags, normalized), when it prints them.
	UsageLines        []string `json:"usage_lines,omitempty"`
	Listed            []string `json:"listed,omitempty"`
	Footer            string   `json:"footer,omitempty"`
	HasLocalBlock     bool     `json:"has_local_block,omitempty"`
	LocalBlock        string   `json:"local_block,omitempty"`
	HasInheritedBlock bool     `json:"has_inherited_block,omitempty"`
	InheritedBlock    string   `json:"inherited_block,omitempty"`

	// Flags are LocalFlags (Inherited false) and InheritedFlags, hidden ones
	// included, once cobra's help flag is added as an execution adds it.
	Flags []helpContractFlag `json:"flags,omitempty"`
	// HelpFlag is c.Flags().Lookup("help"); HelpFlagError is set when cobra
	// could not add its help flag; ShorthandHOwner names the flag -h belongs
	// to; PersistentHelpOwners are the command paths (c and its ancestors)
	// whose persistent flags define a help flag.
	HelpFlag             *helpContractFlag `json:"help_flag,omitempty"`
	HelpFlagError        string            `json:"help_flag_error,omitempty"`
	ShorthandHOwner      string            `json:"shorthand_h_owner,omitempty"`
	PersistentHelpOwners []string          `json:"persistent_help_owners,omitempty"`
	// CollectError is set when reading the command's flags panicked.
	CollectError string `json:"collect_error,omitempty"`
	// SharesFlagSetWith are the display names of the other commands that
	// share this command's flag set.
	SharesFlagSetWith []string `json:"shares_flag_set_with,omitempty"`

	// RoutesTo is the command path root.Find(Words) reaches; AliasRoutes
	// maps each alias to the command path that typing it in place of Name
	// reaches.
	RoutesTo    string            `json:"routes_to"`
	AliasRoutes map[string]string `json:"alias_routes,omitempty"`
}

type helpContractGroup struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type helpContractFlag struct {
	Name                string `json:"name"`
	Shorthand           string `json:"shorthand,omitempty"`
	ShorthandDeprecated bool   `json:"shorthand_deprecated,omitempty"`
	Type                string `json:"type"`
	// ValueName is the value name pflag renders in the flag's head
	// (pflag.UnquoteUsage).
	ValueName   string `json:"value_name,omitempty"`
	Usage       string `json:"usage,omitempty"`
	DefValue    string `json:"def_value,omitempty"`
	NoOptDefVal string `json:"no_opt_def_val,omitempty"`
	Hidden      bool   `json:"hidden,omitempty"`
	Deprecated  bool   `json:"deprecated,omitempty"`
	// Inherited is true for a flag of InheritedFlags (the help's Global
	// Flags block), false for one of LocalFlags (its Flags block).
	Inherited bool `json:"inherited,omitempty"`
	// ByCobra marks a flag cobra added itself (FlagSetByCobraAnnotation).
	ByCobra bool `json:"by_cobra,omitempty"`
}

// collectHelpContractTree walks root's tree, children by name, renders every
// command's help through root.ExecuteC as `<path> --help` dispatches it, and
// records what the contract checks read. plain says the output is not a
// terminal and no color is forced, so the help must hold no escape sequences.
//
// Rendering mutates the tree the way executions do: cobra merges each
// command's inherited flags into its own flag set and adds its --help flag.
// The live bd tree is therefore only collected in a helper process
// (helpContractLiveTree); the checks' own tests collect throwaway trees.
func collectHelpContractTree(t *testing.T, root *cobra.Command, plain bool) helpContractTree {
	t.Helper()
	type node struct {
		cmd   *cobra.Command
		words []string
	}
	var nodes []node
	var walk func(*cobra.Command, []string)
	walk = func(c *cobra.Command, words []string) {
		nodes = append(nodes, node{c, words})
		for _, sub := range c.Commands() {
			// cobra adds its hidden completion request commands only for an
			// execution that invokes them; they are not part of the surface.
			if sub.Name() == cobra.ShellCompRequestCmd || sub.Name() == cobra.ShellCompNoDescRequestCmd {
				continue
			}
			walk(sub, append(append([]string(nil), words...), sub.Name()))
		}
	}
	walk(root, nil)
	// A copied cobra.Command shares the original's flag set (bd's hidden
	// migrate-issues is a copy of migrate issues).
	sharers := map[*pflag.FlagSet][]*cobra.Command{}
	for _, n := range nodes {
		sharers[n.cmd.Flags()] = append(sharers[n.cmd.Flags()], n.cmd)
	}
	var tree helpContractTree
	for _, n := range nodes {
		hc := collectHelpContractCommand(t, root, n.cmd, n.words, plain)
		for _, other := range sharers[n.cmd.Flags()] {
			if other != n.cmd {
				hc.SharesFlagSetWith = append(hc.SharesFlagSetWith, other.DisplayName())
			}
		}
		tree.Commands = append(tree.Commands, hc)
	}
	return tree
}

func collectHelpContractCommand(t *testing.T, root, c *cobra.Command, words []string, plain bool) helpContractCommand {
	t.Helper()
	hc := helpContractCommand{
		Path:               c.CommandPath(),
		Words:              words,
		Name:               c.Name(),
		DisplayName:        c.DisplayName(),
		Aliases:            append([]string(nil), c.Aliases...),
		Long:               c.Long,
		Example:            c.Example,
		Hidden:             c.Hidden,
		DisableFlagParsing: c.DisableFlagParsing,
	}
	for _, g := range c.Groups() {
		hc.Groups = append(hc.Groups, helpContractGroup{ID: g.ID, Title: g.Title})
	}

	// guard runs one step of the collection, recording a panic: a tree whose
	// flags collide makes cobra and pflag panic, and the checks report it.
	guard := func(errp *string, step func()) {
		defer func() {
			if r := recover(); r != nil && *errp == "" {
				*errp = fmt.Sprint(r)
			}
		}()
		step()
	}

	// What an execution adds before it parses flags; done here first, so a
	// command whose help flag cannot be added is reported as such.
	guard(&hc.HelpFlagError, c.InitDefaultHelpFlag)

	if !c.DisableFlagParsing {
		hc.Rendered = true
		argv := append(append([]string(nil), words...), "--help")
		var execErr error
		raw := captureStdout(t, func() error {
			guard(&hc.RenderError, func() {
				root.SetArgs(argv)
				defer root.SetArgs(nil)
				_, execErr = root.ExecuteC()
			})
			return nil
		})
		if hc.RenderError != "" {
			hc.RenderError = "panic: " + hc.RenderError
		} else if execErr != nil {
			hc.RenderError = execErr.Error()
		}
		hc.Help = ansi.Strip(raw)
		if plain && raw != hc.Help {
			hc.RawHelp = raw
		}
	}

	guard(&hc.CollectError, func() {
		if c.Runnable() {
			hc.UsageLines = append(hc.UsageLines, c.UseLine())
		}
		if c.HasAvailableSubCommands() {
			hc.UsageLines = append(hc.UsageLines, c.CommandPath()+" [command]")
			hc.Footer = `Use "` + c.CommandPath() + ` [command] --help" for more information about a command.`
			for _, sub := range c.Commands() {
				if sub.IsAvailableCommand() || sub.Name() == "help" {
					hc.Listed = append(hc.Listed, sub.Name())
				}
			}
		}
		if c.HasAvailableLocalFlags() {
			hc.HasLocalBlock = true
			hc.LocalBlock = helpContractNormalizeBlock(c.LocalFlags().FlagUsages())
		}
		if c.HasAvailableInheritedFlags() {
			hc.HasInheritedBlock = true
			hc.InheritedBlock = helpContractNormalizeBlock(c.InheritedFlags().FlagUsages())
		}
		record := func(f *pflag.Flag, inherited bool) helpContractFlag {
			valueName, _ := pflag.UnquoteUsage(f)
			_, byCobra := f.Annotations[cobra.FlagSetByCobraAnnotation]
			return helpContractFlag{
				Name: f.Name, Shorthand: f.Shorthand, ShorthandDeprecated: f.ShorthandDeprecated != "",
				Type: f.Value.Type(), ValueName: valueName, Usage: f.Usage, DefValue: f.DefValue,
				NoOptDefVal: f.NoOptDefVal, Hidden: f.Hidden, Deprecated: f.Deprecated != "",
				Inherited: inherited, ByCobra: byCobra,
			}
		}
		c.LocalFlags().VisitAll(func(f *pflag.Flag) { hc.Flags = append(hc.Flags, record(f, false)) })
		c.InheritedFlags().VisitAll(func(f *pflag.Flag) { hc.Flags = append(hc.Flags, record(f, true)) })
		if f := c.Flags().Lookup("help"); f != nil {
			hf := record(f, c.LocalFlags().Lookup("help") != f)
			hc.HelpFlag = &hf
		}
		if f := c.Flags().ShorthandLookup("h"); f != nil {
			hc.ShorthandHOwner = f.Name
		}
		for p := c; p != nil; p = p.Parent() {
			if p.PersistentFlags().Lookup("help") != nil {
				hc.PersistentHelpOwners = append(hc.PersistentHelpOwners, p.CommandPath())
			}
		}
	})

	hc.RoutesTo = helpContractRoute(root, words)
	if len(words) > 0 && len(c.Aliases) > 0 {
		hc.AliasRoutes = map[string]string{}
		for _, alias := range c.Aliases {
			typed := append(append([]string(nil), words[:len(words)-1]...), alias)
			hc.AliasRoutes[alias] = helpContractRoute(root, typed)
		}
	}
	return hc
}

// helpContractRoute is the command path cobra's lookup reaches for words, or
// a description of where it stops.
func helpContractRoute(root *cobra.Command, words []string) string {
	found, rest, err := root.Find(words)
	switch {
	case err != nil:
		return "no command (" + err.Error() + ")"
	case found == nil:
		return "no command"
	case len(rest) > 0:
		return found.CommandPath() + " with arguments " + strings.Join(rest, " ")
	}
	return found.CommandPath()
}

const (
	helpContractHelperEnv = "BD_HELP_CONTRACT_HELPER_OUT"
	// helpContractHelperHangEnv makes the helper hang instead of rendering,
	// for TestHelpContractHelperDeadline.
	helpContractHelperHangEnv = "BD_HELP_CONTRACT_HELPER_HANG"
	// helpContractHelperMargin is how long before the test's own deadline
	// the helper is killed: time to report it, with its output, before
	// -test.timeout ends the whole binary. With less than twice that left,
	// the helper gets half of what is left.
	helpContractHelperMargin = 30 * time.Second
	// helpContractHelperLimit bounds the helper when the test has no
	// deadline (-test.timeout=0). It renders the tree in a few seconds.
	helpContractHelperLimit = 10 * time.Minute
	// helpContractHelperWaitDelay bounds the wait for the helper's output
	// once it is killed.
	helpContractHelperWaitDelay = 5 * time.Second
)

var helpContractLive struct {
	once sync.Once
	tree helpContractTree
	err  error
}

// helpContractLiveTree collects the live bd command tree once per test
// process, in a child process: this test binary running
// TestHelpContractHelperProcess. Rendering every command's help merges each
// command's inherited flags into its own flag set and adds cobra's --help
// flag to it, and tests sharing this binary read those flag sets (see
// goldenLocalFlags), so this process never renders the whole tree. The child
// reads its help from a pipe with no color forced, as a parsing tool does, and
// is killed at helpContractHelperDeadline, so a hung child cannot outlive the
// test.
func helpContractLiveTree(t *testing.T) helpContractTree {
	t.Helper()
	helpContractLive.once.Do(func() {
		ctx, cancel := context.WithDeadline(context.Background(), helpContractHelperDeadline(t))
		defer cancel()
		helpContractLive.tree, helpContractLive.err = runHelpContractHelper(ctx)
	})
	if helpContractLive.err != nil {
		t.Fatalf("collect the bd command tree: %v", helpContractLive.err)
	}
	return helpContractLive.tree
}

// helpContractHelperDeadline is when the helper process is killed: the test's
// deadline less helpContractHelperMargin, or helpContractHelperLimit from now
// when the test has no deadline.
func helpContractHelperDeadline(t *testing.T) time.Time {
	deadline, ok := t.Deadline()
	return helpContractHelperDeadlineAt(time.Now(), deadline, ok)
}

func helpContractHelperDeadlineAt(now, deadline time.Time, ok bool) time.Time {
	if !ok {
		return now.Add(helpContractHelperLimit)
	}
	margin := helpContractHelperMargin
	if left := deadline.Sub(now); left < 2*margin {
		margin = left / 2
	}
	return deadline.Add(-margin)
}

// runHelpContractHelper runs TestHelpContractHelperProcess in a child of this
// test binary, killed when ctx ends, with extraEnv added to its environment.
func runHelpContractHelper(ctx context.Context, extraEnv ...string) (helpContractTree, error) {
	exe, err := os.Executable()
	if err != nil {
		return helpContractTree{}, err
	}
	dir, err := testTempDir("help-contract-*")
	if err != nil {
		return helpContractTree{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	outPath := filepath.Join(dir, "tree.json")
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelpContractHelperProcess$")
	cmd.WaitDelay = helpContractHelperWaitDelay
	var env []string
	for _, kv := range bazeltest.ShardFreeEnv(os.Environ()) {
		if k, _, _ := strings.Cut(kv, "="); k == "CLICOLOR_FORCE" || k == helpContractHelperEnv || k == helpContractHelperHangEnv {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(append(env, helpContractHelperEnv+"="+outPath), extraEnv...)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			deadline, _ := ctx.Deadline()
			return helpContractTree{}, fmt.Errorf("helper process killed at its deadline %s (%v): %w\n%s", deadline.Format(time.RFC3339), ctxErr, err, output.String())
		}
		return helpContractTree{}, fmt.Errorf("helper process: %w\n%s", err, output.String())
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return helpContractTree{}, fmt.Errorf("helper process wrote no tree: %w\n%s", err, output.String())
	}
	var tree helpContractTree
	if err := json.Unmarshal(data, &tree); err != nil {
		return helpContractTree{}, err
	}
	return tree, nil
}

// TestHelpContractHelperProcess is the child helpContractLiveTree starts: it
// renders the live tree, primed as the bd binary primes it, and writes it to
// the file BD_HELP_CONTRACT_HELPER_OUT names. Run without it, it does nothing.
func TestHelpContractHelperProcess(t *testing.T) {
	out := os.Getenv(helpContractHelperEnv)
	if out == "" {
		return
	}
	if os.Getenv(helpContractHelperHangEnv) == "1" {
		time.Sleep(time.Hour)
	}
	enterOrdinaryWorkspaceForGolden(t)
	primeCommandTreeForGolden()
	data, err := json.Marshal(collectHelpContractTree(t, rootCmd, true))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
