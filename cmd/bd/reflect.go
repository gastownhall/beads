package main

import (
	"encoding/json"
	"fmt"
	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpapi"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/metrics"
)

// bd reflect: the standard library's reflect at the top of the tree, a
// shorthand for bd stdlib reflect and for
// bd call sys/packages/stdlib/reflect. Unlike bd stdlib, it needs no
// reflection to build itself: its two parameters are fixed by stdlib.lumen.

var (
	reflectMemberType string
	reflectAuthority  string
)

var reflectCmd = &cobra.Command{
	Use:     "reflect [--member-type operation|type|channel] [--authority <url>]",
	GroupID: "advanced",
	Short:   "Experimental: list the package members the connected BDP service offers",
	Long: `Experimental: list the package members (operations, types and channels)
the BDP service this workspace is connected to offers (bd connect <url>
--protocol bdp). It calls the standard library's reflect,
sys/packages/stdlib/reflect: the same call as bd stdlib reflect and
bd call sys/packages/stdlib/reflect, with the same output (text by default,
a table of the members; --output-mode json or raw for the outcome) and exit
status.

  --member-type  only members of this kind: operation, type or channel
  --authority    only members of the package this authority URL names

Exit status: as bd call's: 0 success or canceled; 4 failure; for a fault or
a refusal, 3 capability-not-supported, 4 any other 4xx, 5 anything else (a
501 with no code included); 1 bd could not make the call.

Examples:
  bd reflect
  bd reflect --member-type operation
  bd reflect --member-type operation --authority https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	// Like call, reflect reaches only the http sidecar, never a local store.
	Annotations: map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, _ []string) error {
		evt := metrics.NewCommandEvent("reflect")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()
		mode, err := bdpOutputMode(cmd)
		if err != nil {
			return HandleError("%v", err)
		}
		commands, _ := cmd.Flags().GetBool("commands")
		if commands && (cmd.Flags().Changed("authority") || cmd.Flags().Changed("memberType")) {
			return HandleError("--commands selects the reflected CLI authority and cannot be combined with another filter")
		}
		args := reflectArguments(cmd)
		c, err := dialCaller()
		if err != nil {
			return err
		}
		c.mode = mode
		if commands {
			res, err := c.call(reflectOp, args)
			if err != nil {
				return err
			}
			if res.Kind != "success" {
				return reportCallResult(reflectOp, c.serverURL, res, mode)
			}
			var reply struct{ Value []json.RawMessage }
			if err := json.Unmarshal(res.Outcome, &reply); err != nil {
				return HandleError("decoding reflection: %v", err)
			}
			members, err := liveDeclarations(reply.Value)
			if err != nil {
				return HandleError("decoding commands: %v", err)
			}
			if len(members) == 0 {
				return HandleError("the connected service does not publish a reflected CLI")
			}
			if mode != "text" {
				// Preserve exact declarations and signatures in machine-readable output.
				var selected []json.RawMessage
				for _, raw := range reply.Value {
					var item struct {
						Type             string
						PackageAuthority struct{ ID string }
					}
					if err := json.Unmarshal(raw, &item); err != nil {
						return HandleError("decoding member: %v", err)
					}
					if item.Type == "operation" || item.PackageAuthority.ID == httpapi.ReflectedCLIAuthority {
						selected = append(selected, raw)
					}
				}
				out, err := json.Marshal(map[string]any{"kind": "success", "value": selected})
				if err != nil {
					return err
				}
				return printCallAnswer(mode, out)
			}
			for _, m := range members {
				cli := m.Metadata.Extern.CLI
				if cli.Path == "" || cli.Status == "" {
					return HandleError("missing reflected CLI metadata")
				}
				if cli.Binding != "" {
					fmt.Fprintf(cmd.OutOrStdout(), "%-13s %-30s -> %s\n", cli.Status, cli.Path, cli.Binding)
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "%-13s %s\n", cli.Status, cli.Path)
				}
			}
			return nil
		}
		return c.run(reflectOp, args)
	},
}

// reflectArguments are the arguments bd reflect sends: one per flag given.
// The flag is dashed (--member-type); the parameter keeps stdlib.lumen's
// spelling, memberType. --memberType is the flag's deprecated spelling.
func reflectArguments(cmd *cobra.Command) []wire.CallArgument {
	var args []wire.CallArgument
	if cmd.Flags().Changed("member-type") || cmd.Flags().Changed("memberType") {
		args = append(args, wire.CallArgument{Name: "memberType", Value: reflectMemberType})
	}
	if cmd.Flags().Changed("authority") {
		args = append(args, wire.CallArgument{Name: "authority", Value: reflectAuthority})
	}
	return args
}

func init() {
	reflectCmd.Flags().StringVar(&reflectMemberType, "member-type", "", "only members of this kind: operation, type or channel")
	reflectCmd.Flags().StringVar(&reflectMemberType, "memberType", "", "DEPRECATED: use --member-type")
	_ = reflectCmd.Flags().MarkHidden("memberType") // Only fails if flag missing (caught in tests)
	reflectCmd.MarkFlagsMutuallyExclusive("member-type", "memberType")
	reflectCmd.Flags().StringVar(&reflectAuthority, "authority", "", "only members of the package this authority URL names")
	if asdesiredEnabled() {
		reflectCmd.Flags().Bool("commands", false, "List the connected server's CLI tree and implementation status")
	}
	addOutputModeFlag(reflectCmd)
	rootCmd.AddCommand(reflectCmd)
}
