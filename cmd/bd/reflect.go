package main

import (
	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/metrics"
)

var (
	reflectMemberType string
	reflectAuthority  string
)

var reflectCmd = &cobra.Command{
	Use:     "reflect [--member-type operation|type|channel] [--authority <url>]",
	GroupID: "advanced",
	Short:   "List the package members of the connected BDP service (stdlib/reflect)",
	Long: `List the package members the BDP service this workspace is connected to
(bd connect <url> --protocol bdp) offers, by calling its stdlib/reflect
(gastownhall/bdp#653 §6), and print the outcome as bd call does.

  --member-type  only members of this kind: operation, type or channel
  --authority    only members of the package this authority URL names

Either may be left out; the service decides what an unfiltered list holds.
Exit status is bd call's: 0 success, 4 any other outcome or a refusal, 3 the
service has no stdlib/reflect or takes no calls, 1 bd could not call.

Examples:
  bd reflect --member-type operation
  bd reflect --member-type operation --authority https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml
`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, _ []string) error {
		evt := metrics.NewCommandEvent("reflect")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()
		c, err := dialCaller()
		if err != nil {
			return err
		}
		return c.run(reflectOp, reflectArguments(cmd))
	},
}

func init() {
	reflectCmd.Flags().StringVar(&reflectMemberType, "member-type", "", "only members of this kind: operation, type or channel")
	reflectCmd.Flags().StringVar(&reflectAuthority, "authority", "", "only members of the package this authority URL names")
	rootCmd.AddCommand(reflectCmd)
}

// reflectArguments is stdlib/reflect's arguments: each filter flag that was
// given, in the service's spelling.
func reflectArguments(cmd *cobra.Command) []wire.CallArgument {
	var args []wire.CallArgument
	if cmd.Flags().Changed("member-type") {
		args = append(args, wire.CallArgument{Name: "memberType", Value: reflectMemberType})
	}
	if cmd.Flags().Changed("authority") {
		args = append(args, wire.CallArgument{Name: "authority", Value: reflectAuthority})
	}
	return args
}
