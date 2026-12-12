package main

import (
	"context"
	"encoding/json"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/bdpmd"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// bd bdp revisions: BDP revisions (core.lumen#revisions),
// GET /{id}/-/revisions, one resource's history a page at a time
// (bdp-cli.md §3).

var (
	bdpRevisionsLimit   int
	bdpRevisionsCursor  string
	bdpRevisionsInclude []string
	bdpRevisionsOmit    []string
	bdpRevisionsExpand  []string
	bdpRevisionsSelect  string
)

var bdpRevisionsCmd = &cobra.Command{
	Use:   "revisions <id>",
	Short: "revisions: one resource's history, one page at a time",
	Long: `revisions: one resource's history (BDP revisions,
GET /{id}/-/revisions), by its path id, one page at a time. The answer is a
page, {items, cursor, channel}, as list answers: items are the revisions, a
deleted resource's last one a tombstone (retired, no body), and when more
remain, channel holds them all and cursor is where this page stops. bd
prints a cursor that holds both, and --cursor with it is one pull of the
channel for the next page. The id names the resource, not a revision, so
ID@REV is refused; read one revision with bd bdp get ID@REV.

Only a scope that keeps revisions (revisionModel versioned) offers
revisions; any other refuses it capability-not-supported (exit 3).

--include, --omit and --expand project each revision (a selector). When the
service advertises a selector on revisions, bd sends it; otherwise bd
applies --include and --omit to the answer itself, and refuses --expand,
which only the service can do.

Examples:
  bd bdp revisions notes/hi
  bd bdp revisions notes/hi -n 5 --output-mode json
  bd bdp revisions notes/hi --include /body/title
  bd bdp revisions notes/hi --cursor <cursor>`,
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
		if ref.Rev != "" {
			return bdpLocalError("revisions reads a resource's whole history, so it takes an id, not %s; read one revision with bd bdp get %s", args[0], args[0])
		}
		if _, err := wire.ParsePathID(ref.ID); err != nil {
			return bdpLocalError("%v", err)
		}
		if bdpRevisionsLimit < 0 {
			return bdpLocalError("--limit: want a count of 0 or more")
		}
		params := wire.RevisionsParams{Limit: bdpRevisionsLimit}
		sel, err := bdpSelector(bdpRevisionsSelect, bdpRevisionsInclude, bdpRevisionsOmit, bdpRevisionsExpand)
		if err != nil {
			return bdpLocalError("%v", err)
		}

		conn, serverURL, err := dialBDPScope(bdpScopeFlag)
		if err != nil {
			return err
		}
		ctx := context.Background()
		var local *bdpSelection
		if sel != nil {
			advertised, err := bdpSelectorAdvertised(ctx, conn, "revisions")
			if err != nil {
				return bdpLocalError("%v", err)
			}
			if advertised {
				params.Select, _ = json.Marshal(sel)
			} else {
				if len(sel.Expand) > 0 {
					return bdpLocalError("--expand: the BDP service at %s advertises no selector on revisions, and only the service can expand a reference", serverURL)
				}
				local = sel
			}
		}

		res, pulled, err := bdpFirstOrPull(ctx, conn, bdpRevisionsCursor, bdpRevisionsLimit, func(after string) (*wire.ListResult, error) {
			params.After = after
			return conn.Revisions(ctx, ref.ID, params)
		})
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if res.Page == nil {
			return bdpReportProblem(os.Stdout, mode, bdpPagePrimitive(pulled, false, "revisions"), serverURL, res.Status, res.Problem)
		}
		page, err := bdpResumable(res.Page, pulled)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if local != nil {
			if page, err = local.projectPage(page); err != nil {
				return bdpLocalError("projecting the answer: %v", err)
			}
		}
		if err := bdpPrintHistory(mode, page); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
		return nil
	},
}

// bdpPrintHistory prints a page of one resource's revisions. Every row is
// the same resource, so text and markdown lead with what differs: the
// revision, when it was committed and by whom.
func bdpPrintHistory(mode string, page json.RawMessage) error {
	switch mode {
	case "text":
		return bdpSanitized(os.Stdout, func(w io.Writer) error { return bdpPrintResourceTable(w, page, true) })
	case "markdown":
		md, err := bdpmd.Render(page, bdpmd.Options{Scope: bdpAnswerScope, Page: true, History: true})
		if err != nil {
			return err
		}
		return bdpWriteMarkdown(os.Stdout, md)
	}
	return bdpPrint(os.Stdout, mode, page, true)
}

func init() {
	bdpRevisionsCmd.Flags().IntVarP(&bdpRevisionsLimit, "limit", "n", 0, "cap the page at this many revisions")
	bdpRevisionsCmd.Flags().StringVar(&bdpRevisionsCursor, "cursor", "", "resume after this cursor, the one a previous page printed")
	bdpRevisionsCmd.Flags().StringArrayVar(&bdpRevisionsInclude, "include", nil, "keep only this subtree of each revision, a JSON Pointer (repeatable); id and type stay")
	bdpRevisionsCmd.Flags().StringArrayVar(&bdpRevisionsOmit, "omit", nil, "drop this subtree of each revision, a JSON Pointer (repeatable); id and type stay")
	bdpRevisionsCmd.Flags().StringArrayVar(&bdpRevisionsExpand, "expand", nil, "inline this named reference (repeatable); needs the service's selector")
	bdpRevisionsCmd.Flags().StringVar(&bdpRevisionsSelect, "select", "", `the whole selector as JSON, {"include":[...],"omit":[...],"expand":[...]}`)
	bdpCmd.AddCommand(bdpRevisionsCmd)
}
