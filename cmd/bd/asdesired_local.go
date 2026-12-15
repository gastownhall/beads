package main

import (
	"context"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/storage"
)

// Local projections have no remote callable. Build a fresh parser with its
// own arity and flags, sharing only the implementation of each action. The
// two session hooks invoke prime, whose memory reads use its own BDP route.
type desiredLocalCommand struct {
	path  string
	arity int
	run   func(*cobra.Command, []string) error
}

func addDesiredLocalCommands(top *cobra.Command) {
	bindPrimeFlags(asbuiltChildPath(top, "prime"))
	for _, native := range []*cobra.Command{gateListCmd, gateCheckCmd, gateDiscoverCmd, gateResolveCmd} {
		leaf := asbuiltChildPath(top, "gate "+native.Name())
		leaf.RunE = func(cmd *cobra.Command, args []string) error {
			if _, ok := asdesiredTarget(); !ok {
				return HandleErrorRespectJSON("bd reflected requires a connected BDP workspace")
			}
			return native.RunE(cmd, args)
		}
	}
	// Resolve YAML-only settings on the client even with a connected store.
	// The native setter owns the git-tracked secret check and its opt-in.
	for _, native := range []*cobra.Command{configGetCmd, configSetCmd, configUnsetCmd} {
		leaf := asbuiltChildPath(top, "config "+native.Name())
		if native == configSetCmd {
			leaf.Flags().BoolVar(&forceGitTracked, "force-git-tracked", false, "Allow secrets in git-tracked configuration")
		}
		call := leaf.RunE
		leaf.RunE = func(cmd *cobra.Command, args []string) error {
			if !config.IsYamlOnlyKey(args[0]) && !cmd.Flags().Changed("force-git-tracked") {
				return call(cmd, args)
			}
			if _, ok := asdesiredTarget(); !ok {
				return HandleErrorRespectJSON("bd reflected requires a connected BDP workspace")
			}
			if native != configGetCmd {
				CheckReadonly("config " + native.Name())
			}
			return native.RunE(cmd, args)
		}
	}
	// A connected workspace has no local database to size.
	backup := newBackupStatusCommand(func(context.Context) (int64, bool, error) {
		return 0, false, nil
	})
	for _, spec := range []desiredLocalCommand{
		{"ado status", 0, runADOStatus},
		{"config show", 0, configShowCmd.RunE},
		{"github status", 0, runGitHubStatus},
		{"gitlab status", 0, runGitLabStatus},
		{"notion status", 0, runNotionStatus},
		{"where", 0, whereCmd.RunE},
		{"dep", 1, func(_ *cobra.Command, _ []string) error {
			// With an ID and no --blocks the native action is just its help.
			depCmd.InitDefaultHelpFlag()
			return depCmd.Help()
		}},
		{"dolt show", 0, doltShowCmd.RunE},
		{"dolt commit", 0, doltCommitCmd.RunE},
		{"vc commit", 0, vcCommitCmd.RunE},
		{"restore", 1, restoreCmd.RunE},
		{"rules audit", 0, runRulesAudit},
		{"rules compact", 0, runRulesCompact},
		{"mol wisp", 0, func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return runWisp(cmd, args)
			}
			wispCmd.InitDefaultHelpFlag()
			return wispCmd.Help()
		}},
		{"mol seed", 1, runMolSeed},
		{"mol pour", 1, runPour},
		{"mol wisp create", 1, runWispCreate},
		{"audit record", 0, auditRecordCmd.RunE},
		{"backup status", 0, backup.RunE},
		{"codex-hook", 1, codexHookCmd.RunE},
		{"config validate", 0, configValidateCmd.RunE},
		{"context", 0, contextCmd.RunE},
		{"cook", 1, runCook},
		{"cursor-hook", 1, cursorHookCmd.RunE},
		{"init-safety", 0, func(cmd *cobra.Command, args []string) error {
			initSafetyHelpCmd.Run(cmd, args)
			return nil
		}},
		{"upgrade status", 0, func(cmd *cobra.Command, args []string) error {
			trackBdVersionPreview()
			return upgradeStatusCmd.RunE(cmd, args)
		}},
	} {
		leaf := asbuiltChildPath(top, spec.path)
		leaf.Args = cobra.ExactArgs(spec.arity)
		leaf.Short = "Local workspace command: " + spec.path
		leaf.RunE = func(cmd *cobra.Command, args []string) error {
			if _, ok := asdesiredTarget(); !ok {
				return HandleErrorRespectJSON("bd reflected requires a workspace connected with bd connect --protocol bdp")
			}
			return spec.run(cmd, args)
		}
		switch spec.path {
		case "mol wisp":
			leaf.Args = cobra.MaximumNArgs(1)
			leaf.Flags().StringArray("var", nil, "Variable substitution (key=value)")
			leaf.Flags().Bool("dry-run", false, "Preview without writing")
			leaf.Flags().Bool("root-only", false, "Preview the root only")
		case "rules audit":
			leaf.Flags().String("path", ".claude/rules/", "Path to rules directory")
			leaf.Flags().Float64("threshold", 0.6, "Jaccard similarity threshold")
		case "rules compact":
			leaf.Flags().String("path", ".claude/rules/", "Path to rules directory")
			leaf.Flags().StringSlice("group", nil, "Rule names to merge")
			leaf.Flags().Bool("auto", false, "Use audit suggestions")
			leaf.Flags().Bool("dry-run", false, "Preview without applying")
			leaf.Flags().Bool("force", false, "Write the composite and delete the source files")
		case "dolt commit":
			leaf.Flags().StringP("message", "m", "", "Commit message")
		case "vc commit":
			leaf.Flags().StringVarP(&vcCommitMessage, "message", "m", "", "Commit message")
			leaf.Flags().BoolVar(&vcCommitStdin, "stdin", false, "Read message from stdin")
		case "mol seed", "mol pour", "mol wisp create":
			leaf.Flags().StringArray("var", nil, "Variable substitution (key=value)")
			if spec.path != "mol seed" {
				leaf.Flags().Bool("dry-run", false, "Preview without writing")
				if err := leaf.MarkFlagRequired("dry-run"); err != nil {
					panic(err)
				}
			}
			if spec.path == "mol pour" {
				leaf.Flags().String("assignee", "", "Assignee for the root issue")
			}
			if spec.path == "mol wisp create" {
				leaf.Flags().Bool("root-only", false, "Preview the root only")
			}
		case "config show":
			leaf.Flags().String("source", "", "Filter by configuration source")
		case "init-safety":
			leaf.Long = initSafetyHelpCmd.Long
		case "audit record":
			bindAuditRecordFlags(leaf)
		case "cook":
			leaf.Flags().Bool("persist", false, "Create a new stored proto")
			leaf.Flags().Bool("force", false, "Replace an existing proto (unavailable over BDP)")
			leaf.Flags().Bool("dry-run", false, "Preview what would be created")
			leaf.Flags().StringSlice("search-path", nil, "Formula search paths")
			leaf.Flags().String("prefix", "", "Proto ID prefix")
			leaf.Flags().StringArray("var", nil, "Variable substitution (key=value)")
			leaf.Flags().String("mode", "", "Cooking mode (compile or runtime)")
		}
	}
}

func asbuiltChildPath(top *cobra.Command, path string) *cobra.Command {
	leaf := top
	for _, segment := range strings.Fields(path) {
		leaf = asbuiltChild(leaf, segment, path)
	}
	return leaf
}

// The projected parser skips the normal store open. For the explicit
// commit commands, use the real HTTP backend's CommitAll contract: there
// is no local working set. Never change the process-wide store.
func desiredCommitStore(ctx context.Context, st storage.DoltStorage) (storage.DoltStorage, error) {
	if st != nil {
		return st, nil
	}
	t, ok := asdesiredTarget()
	if !ok {
		return nil, HandleError("no store available")
	}
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	snapshot, err := conn.ServerContext(ctx)
	if err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	return httpclient.New(t, conn, snapshot), nil
}
