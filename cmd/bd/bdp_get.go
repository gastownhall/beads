package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// bd bdp get: BDP get (core.lumen#get), GET /{id}, the primitive the bdp
// CLI spells `show` (bdp-cli.md §3). It reads one resource by its path id,
// at a pinned revision when the ref is ID@REV.

var (
	bdpGetInclude []string
	bdpGetOmit    []string
	bdpGetExpand  []string
	bdpGetSelect  string
)

var bdpGetCmd = &cobra.Command{
	Use:     "get <id>[@<rev>]",
	Aliases: []string{"show"},
	Short:   "get: one resource, by its path id",
	Long: `get: one resource (BDP get, GET /{id}), by its path id, such as
collections/article/ask-the-wonk. ID@REV reads that revision, and bd checks
that the service answered it.

--include, --omit and --expand project the resource (a selector). When the
service advertises a selector on get, bd sends it; otherwise bd applies
--include and --omit to the answer itself, and refuses --expand, which only
the service can do.

Examples:
  bd bdp get collections/article/ask-the-wonk
  bd bdp get issues/team-a/bd-42@r3 --output-mode json
  bd bdp get collections/article/ask-the-wonk --include /body/title`,
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		mode, err := bdpOutputMode(cmd)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		ref, err := wire.ParseRef(args[0])
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if _, err := wire.ParsePathID(ref.ID); err != nil {
			return bdpLocalError("%v", err)
		}
		sel, err := bdpSelector(bdpGetSelect, bdpGetInclude, bdpGetOmit, bdpGetExpand)
		if err != nil {
			return bdpLocalError("%v", err)
		}

		conn, serverURL, err := dialBDPScope(bdpScopeFlag)
		if err != nil {
			return err
		}
		ctx := context.Background()
		var send json.RawMessage
		var local *bdpSelection
		if sel != nil {
			advertised, err := bdpSelectorAdvertised(ctx, conn, "get")
			if err != nil {
				return bdpLocalError("%v", err)
			}
			if advertised {
				send, _ = json.Marshal(sel)
			} else {
				if len(sel.Expand) > 0 {
					return bdpLocalError("--expand: the BDP service at %s advertises no selector on get, and only the service can expand a reference", serverURL)
				}
				local = sel
			}
		}

		res, err := conn.GetSelect(ctx, ref, send)
		if err != nil {
			if errors.Is(err, wire.ErrGetNotPinned) || errors.Is(err, wire.ErrGetNotJSON) {
				return bdpLocalError("the BDP service at %s: %v", serverURL, err)
			}
			return bdpLocalError("%v", err)
		}
		if res.Representation == nil {
			return bdpReportProblem(os.Stdout, mode, "get", serverURL, res.Status, res.Problem)
		}
		rep := res.Representation
		if qualifiedGet {
			if _, err := checkedRemoteReply(rep, ref, true); err != nil {
				return bdpLocalError("%v", err)
			}
		}
		if local != nil {
			if rep, err = local.projectOne(rep); err != nil {
				return bdpLocalError("projecting the answer: %v", err)
			}
		}
		if err := bdpPrint(os.Stdout, mode, rep, false); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
		return nil
	},
}

func init() {
	bdpGetCmd.Flags().StringArrayVar(&bdpGetInclude, "include", nil, "keep only this subtree, a JSON Pointer (repeatable); id and type stay")
	bdpGetCmd.Flags().StringArrayVar(&bdpGetOmit, "omit", nil, "drop this subtree, a JSON Pointer (repeatable); id and type stay")
	bdpGetCmd.Flags().StringArrayVar(&bdpGetExpand, "expand", nil, "inline this named reference (repeatable); needs the service's selector")
	bdpGetCmd.Flags().StringVar(&bdpGetSelect, "select", "", `the whole selector as JSON, {"include":[...],"omit":[...],"expand":[...]}`)
	bdpCmd.AddCommand(bdpGetCmd)
}
