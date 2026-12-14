package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/bdpmd"
	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/uimd"
)

// bd bdp: the BDP primitives, one command each, as the bdp CLI specifies
// them (gastownhall/bdp docs/cli-design/bdp-cli.md). Each command sends only
// its primitive on the wire, takes that primitive's flags, prints what the
// service answers in the spec's output modes, and exits by the spec's exit
// status table (bdp-cli.md §10). Nothing here knows bd's issue model: these
// are the commands that work against any BDP scope, and they are the
// baseline the package redesign maps bd's own commands onto.
//
// `list` and `get` are here so far; the rest of the primitive table
// (bdp-cli.md §3) follows.
//
// The output mode defaults to text, not bdp-cli.md's json (Donna's call for
// bd): --output-mode wins, then --json (raw), then the workspace or user
// setting bdp.output-mode (BD_BDP_OUTPUT_MODE), then text.

// Exit statuses, bdp-cli.md §10. bdpExitLocal is a refusal that never
// reached the scope, so it carries no Problem.
const (
	bdpExitNotSupported = 3
	bdpExitClientError  = 4
	bdpExitOther        = 5
	bdpExitLocal        = 5
)

// bdpOutputModes are the --output-mode values bdp-cli.md §2 defines, and
// markdown, which it does not: an experiment (internal/bdpmd).
var bdpOutputModes = []string{"json", "raw", "text", "markdown"}

// bdpAnswerScope is the URL of the scope the command dialed. The markdown
// mode prints a reference into it as its id alone.
var bdpAnswerScope string

var bdpCmd = &cobra.Command{
	Use:     "bdp",
	GroupID: "advanced",
	Short:   "Experimental: the BDP primitives, one command each, against any BDP service",
	Long: `Experimental: the BDP primitives, one command each, as the BDP CLI specifies
them (bdp-cli.md in gastownhall/bdp). Each command sends only its primitive
to the BDP service and prints the service's answer, so it works against any
BDP scope, not only bd serve.

The target is --scope <url> when given, otherwise the BDP service this
workspace is connected to (bd connect <url> --protocol bdp).

Reads: get (alias show), list, revisions, and scope (what the scope says of
itself). Writes: create, put, update (alias patch), delete. Operations and
channels: call and pull, which bd call and bd pull are the top-level aliases
of.

Output (--output-mode): text (the default: a table for a list, a property
view for one resource), json (pretty) or raw (compact JSON). --json is raw.
markdown is an experiment: the answer as markdown, nested values and mixed
lists included, derived from the answer alone. A terminal shows it rendered;
a pipe, a file and an agent (BD_AGENT_MODE=1) get the markdown itself.
Change the default with the bdp.output-mode setting: for every workspace,
'output-mode: json' under 'bdp:' in ~/.config/bd/config.yaml; for one
workspace that has a config.yaml, 'bd config set bdp.output-mode json'; or
the BD_BDP_OUTPUT_MODE environment variable.

Exit status: 0 ok; 3 the service answered capability-not-supported, at
whatever status; 4 the service refused the request with any other 4xx; 5
anything else, including a 501 with no code and a request bd refused before
sending. call and pull keep bd call's and bd pull's: 1, not 5, for a
request bd could not make.`,
	Annotations: map[string]string{skipStoreAnnotation: "1"},
}

var (
	bdpScopeFlag      string
	bdpOutputModeFlag string
	bdpListWhere      string
	bdpListLimit      int
	bdpListCursor     string
	bdpListInclude    []string
	bdpListOmit       []string
	bdpListExpand     []string
	bdpListSelect     string
)

var bdpListCmd = &cobra.Command{
	Use:   "list",
	Short: "list: the scope's current resources, one page at a time",
	Long: `list: the scope's current resources (BDP enumerate, GET /-/enumerate), one
page at a time. The answer is a page, {items, cursor, channel}: items are
the resources and, when more remain, channel holds them all and cursor is
where this page stops. bd prints a cursor that holds both, and --cursor
with it is one pull of the channel for the next page. Without --limit the
service picks the page size. A service from before enumerate is sent BDP
list, GET /-/list, instead, and its own cursor resumes the list.

--where is a Filter, the flat conjunction of conditions list takes, as JSON.
--include, --omit and --expand project each item (a selector). When the
service advertises a selector on list, bd sends it; otherwise bd applies
--include and --omit to the answer itself, and refuses --expand, which only
the service can do.

Examples:
  bd bdp list
  bd bdp list -n 20 --output-mode text
  bd bdp list --where '[{"kind":"isType","type":"issue"}]'
  bd bdp list --include /body/title
  bd bdp list --scope https://example.com/bdp --cursor <cursor>`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, _ []string) error {
		mode, err := bdpOutputMode(cmd)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		var params wire.ListParams
		if strings.TrimSpace(bdpListWhere) != "" {
			if !json.Valid([]byte(bdpListWhere)) || !strings.HasPrefix(strings.TrimSpace(bdpListWhere), "[") {
				return bdpLocalError("--where: want a Filter, a JSON array of conditions")
			}
			params.Where = json.RawMessage(bdpListWhere)
		}
		if bdpListLimit < 0 {
			return bdpLocalError("--limit: want a count of 0 or more")
		}
		params.Limit = bdpListLimit
		sel, err := bdpSelector(bdpListSelect, bdpListInclude, bdpListOmit, bdpListExpand)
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
			advertised, err := bdpSelectorAdvertised(ctx, conn, "list")
			if err != nil {
				return bdpLocalError("%v", err)
			}
			if advertised {
				raw, _ := json.Marshal(sel)
				params.Select = raw
			} else {
				if len(sel.Expand) > 0 {
					return bdpLocalError("--expand: the BDP service at %s advertises no selector on list, and only the service can expand a reference", serverURL)
				}
				local = sel
			}
		}

		res, pulled, err := bdpFirstOrPull(ctx, conn, bdpListCursor, bdpListLimit, func(after string) (*wire.ListResult, error) {
			params.After = after
			if after != "" {
				params.OldList = true
			} else if rec, ok := loadRoutedProfile(serverURL); ok {
				params.OldList = !rec.profile().Enumerates()
			}
			return conn.List(ctx, params)
		})
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if res.Page == nil {
			return bdpReportProblem(os.Stdout, mode, bdpPagePrimitive(pulled, params.OldList, "enumerate"), serverURL, res.Status, res.Problem)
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
		if err := bdpPrint(os.Stdout, mode, page, true); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
		return nil
	},
}

func init() {
	bdpCmd.PersistentFlags().StringVar(&bdpScopeFlag, "scope", "", "the BDP scope, by URL (default: the BDP service this workspace is connected to)")
	bdpCmd.PersistentFlags().StringVar(&bdpOutputModeFlag, "output-mode", "", "text (shape-aware), markdown (experimental), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text")

	bdpListCmd.Flags().StringVar(&bdpListWhere, "where", "", "a Filter as JSON: a list of conditions, all of which must hold")
	bdpListCmd.Flags().IntVarP(&bdpListLimit, "limit", "n", 0, "cap the page at this many resources")
	bdpListCmd.Flags().StringVar(&bdpListCursor, "cursor", "", "resume after this cursor, the one a previous page printed")
	bdpListCmd.Flags().StringArrayVar(&bdpListInclude, "include", nil, "keep only this subtree of each item, a JSON Pointer (repeatable); id and type stay")
	bdpListCmd.Flags().StringArrayVar(&bdpListOmit, "omit", nil, "drop this subtree of each item, a JSON Pointer (repeatable); id and type stay")
	bdpListCmd.Flags().StringArrayVar(&bdpListExpand, "expand", nil, "inline this named reference (repeatable); needs the service's selector")
	bdpListCmd.Flags().StringVar(&bdpListSelect, "select", "", `the whole selector as JSON, {"include":[...],"omit":[...],"expand":[...]}`)

	bdpCmd.AddCommand(bdpListCmd)
	rootCmd.AddCommand(bdpCmd)
}

// bdpOutputModeKey is the setting that picks the default output mode, in
// config.yaml or as BD_BDP_OUTPUT_MODE.
const bdpOutputModeKey = "bdp.output-mode"

// bdpDefaultOutputMode is the output mode when nothing else picks one.
const bdpDefaultOutputMode = "text"

// bdpOutputMode is the command's output mode: --output-mode when given, raw
// under --json, then the bdp.output-mode setting, then text.
func bdpOutputMode(cmd *cobra.Command) (string, error) {
	mode, from := bdpOutputModeFlag, "--output-mode"
	// cmd.Flag finds the persistent flag on bd bdp too, before cobra has
	// merged it into the subcommand's own set.
	f := cmd.Flag("output-mode")
	switch {
	case f != nil && f.Changed:
	case jsonOutput:
		mode = "raw"
	default:
		mode, from = strings.TrimSpace(config.GetString(bdpOutputModeKey)), bdpOutputModeKey
		if mode == "" {
			mode = bdpDefaultOutputMode
		}
	}
	for _, m := range bdpOutputModes {
		if mode == m {
			return mode, nil
		}
	}
	return "", fmt.Errorf("%s %q: want one of %s", from, mode, strings.Join(bdpOutputModes, ", "))
}

// bdpLocalError reports a refusal that never reached the scope and exits
// bdpExitLocal (bdp-cli.md §10: it has no Problem to print).
func bdpLocalError(format string, args ...any) error {
	fmt.Fprintf(os.Stderr, "Error: "+format+"\n", args...) //nolint:gosec // G705: a terminal, not a browser context
	return &exitError{Code: bdpExitLocal}
}

// bdpReadonlyRefusal refuses a BDP write, before anything is sent, when bd
// runs read-only (--readonly, or readonly: true in config: the worker-sandbox
// posture CheckReadonly holds bd's own writes to). The BDP commands open no
// store, so neither the read-only store policy nor CheckReadonly sees them,
// and the service cannot tell a sandboxed caller from any other.
func bdpReadonlyRefusal(operation string) error {
	if !readonlyMode {
		return nil
	}
	return bdpLocalError("operation '%s' is not allowed in read-only mode", operation)
}

// dialBDPScope dials the scope named by scope, or, when it is "", the BDP
// service this workspace is connected to. It returns the connection and the
// scope's URL as messages name it.
func dialBDPScope(scope string) (*httpclient.Conn, string, error) {
	var target httpclient.Target
	if scope != "" {
		u, err := url.Parse(scope)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, "", bdpLocalError("--scope %q: want the scope's http(s) URL", scope)
		}
		target.BaseURL = u
	} else {
		beadsDir := resolveInitBeadsDir()
		if beadsDir == "" {
			return nil, "", bdpLocalError("no --scope, and no workspace to read a connection from (set BEADS_DIR, or run from inside a workspace)")
		}
		t, err := httpclient.LoadTarget(beadsDir)
		if errors.Is(err, httpclient.ErrNotConnected) {
			return nil, "", bdpLocalError("no --scope, and %s is not connected to a service (run 'bd connect <url> --protocol bdp')", beadsDir)
		}
		if err != nil {
			return nil, "", bdpLocalError("reading %s: %v", httpclient.TargetFileName, err)
		}
		if t.Protocol != string(wire.ProtocolBDP) {
			return nil, "", bdpLocalError("no --scope, and %s is connected over v0, not BDP (reconnect with 'bd connect <url> --protocol bdp')", beadsDir)
		}
		target = t
	}
	// The primitives are BDP's own, not v0 operations: no project pin (a v0
	// handshake check) applies, and they do not need bd's v0 operations.
	target.Protocol = string(wire.ProtocolBDP)
	target.ExpectProjectID = ""
	target.V0NotOffered = false
	conn, err := httpclient.Dial(target, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return nil, "", bdpLocalError("%v", err)
	}
	bdpAnswerScope = target.String()
	return conn, target.String(), nil
}

// bdpFirstOrPull sends a windowed read's one request. With no cursor, or a
// service's own cursor from before gastownhall/bdp#819, it is first(after).
// With a cursor bd printed (bdproute.EncodeResume) it is the pull of the
// channel that cursor holds, and pulled names that channel.
func bdpFirstOrPull(ctx context.Context, conn *httpclient.Conn, cursor string, limit int, first func(after string) (*wire.ListResult, error)) (res *wire.ListResult, pulled string, err error) {
	if !bdproute.IsResume(cursor) {
		res, err = first(cursor)
		return res, "", err
	}
	channel, after, err := bdproute.DecodeResume(cursor)
	if err != nil {
		return nil, "", err
	}
	res, err = conn.PullPage(ctx, channel, after, limit)
	return res, channel, err
}

// bdpPagePrimitive names the primitive a windowed read sent, for a refusal.
func bdpPagePrimitive(pulled string, old bool, current string) string {
	switch {
	case pulled != "":
		return "pull"
	case old && current == "enumerate":
		return "list"
	}
	return current
}

// bdpSelectorAdvertised reports whether the service advertises a selector on
// primitive (core.lumen#GetCaps / #ListCaps `selector`). A service that does
// not offer the primitive says no here; the request itself then gets the
// service's own refusal.
func bdpSelectorAdvertised(ctx context.Context, conn *httpclient.Conn, primitive string) (bool, error) {
	core, err := conn.CoreCapabilities(ctx)
	if err != nil {
		return false, err
	}
	var caps struct {
		Selector bool `json:"selector"`
	}
	if raw, ok := core[primitive]; ok {
		_ = json.Unmarshal(raw, &caps)
	}
	return caps.Selector, nil
}

// bdpReportProblem prints a refusal's Problem in the output mode and picks
// the exit status by bdp-cli.md §10 (bdpProblemExit).
func bdpReportProblem(w io.Writer, mode, primitive, serverURL string, status int, problem json.RawMessage) error {
	if err := bdpPrint(w, mode, problem, false); err != nil {
		// A Problem that is not JSON was wrapped by the client, so this is
		// only a write failure.
		return bdpLocalError("printing the answer: %v", err)
	}
	fmt.Fprintf(os.Stderr, "Error: the BDP service at %s refused %s (%d%s)\n", serverURL, primitive, status, problemSummary(problem)) //nolint:gosec // G705: a terminal, not a browser context
	return &exitError{Code: bdpProblemExit(status, problem)}
}

// bdpProblemExit is the exit status of a service's Problem, by bdp-cli.md
// §10, for every command that reports one: 3 when its code is
// capability-not-supported, at whatever status it comes (Core sends it as
// 405, never 501); 4 for any other 4xx; 5 for the rest. It keys on the
// code, never on the status alone: a bare 501, or a 404 or 405 with no
// code, is not 3. status is the HTTP status the Problem came with; when it
// is 0, the Problem's own status member stands in for it.
func bdpProblemExit(status int, problem json.RawMessage) int {
	var p struct {
		Code   string `json:"code"`
		Status int    `json:"status"`
	}
	_ = json.Unmarshal(problem, &p)
	if status == 0 {
		status = p.Status
	}
	return bdpProblemCodeExit(status, p.Code)
}

// bdpProblemErrorExit is bdpProblemExit for a Problem the client already
// read into a *wire.ProblemError.
func bdpProblemErrorExit(pe *wire.ProblemError) int {
	return bdpProblemCodeExit(pe.Status, pe.Code)
}

func bdpProblemCodeExit(status int, code string) int {
	switch {
	case code == "capability-not-supported":
		return bdpExitNotSupported
	case status >= 400 && status < 500:
		return bdpExitClientError
	}
	return bdpExitOther
}

// bdpOutcomeExit is the exit status of a call's Outcome, by bdp-cli.md §10:
// success and canceled (a settled fate the caller asked for) 0, failure (a
// declared domain error) 4, and a fault its Problem's own status. status is
// the HTTP status the Outcome came with, which a fault's Problem's own
// status member overrides. An arm this client does not know (the union is
// open) is 5.
func bdpOutcomeExit(status int, outcome json.RawMessage) int {
	var o struct {
		Kind    string          `json:"kind"`
		Problem json.RawMessage `json:"problem"`
	}
	_ = json.Unmarshal(outcome, &o)
	switch o.Kind {
	case "success", "canceled":
		return 0
	case "failure":
		return bdpExitClientError
	case "fault":
		var p struct {
			Status int `json:"status"`
		}
		_ = json.Unmarshal(o.Problem, &p)
		if p.Status != 0 {
			status = p.Status
		}
		return bdpProblemExit(status, o.Problem)
	}
	return bdpExitOther
}

// bdpPrint writes v in the output mode: indented JSON, compact JSON, markdown,
// or for text a table when v is a page and a property view when it is one
// object.
func bdpPrint(w io.Writer, mode string, v json.RawMessage, isPage bool) error {
	var buf bytes.Buffer
	switch {
	case mode == "markdown":
		md, err := bdpmd.Render(v, bdpmd.Options{Scope: bdpAnswerScope, Page: isPage})
		if err != nil {
			return err
		}
		return bdpWriteMarkdown(w, md)
	case mode == "text" && isPage:
		return bdpSanitized(w, func(w io.Writer) error { return bdpPrintPageTable(w, v) })
	case mode == "text" && bytes.HasPrefix(bytes.TrimSpace(v), []byte("{")):
		return bdpSanitized(w, func(w io.Writer) error { return bdpPrintPropertyView(w, v) })
	case mode == "raw":
		if err := json.Compact(&buf, v); err != nil {
			return err
		}
	default:
		if err := json.Indent(&buf, v, "", "  "); err != nil {
			return err
		}
	}
	buf.WriteByte('\n')
	_, err := w.Write(buf.Bytes())
	return err
}

// bdpWriteMarkdown writes md. The markdown itself is the output: a pipe, a
// file and an agent get it as it is. On a terminal a person gets it
// rendered, by the renderer native bd show uses for a description.
func bdpWriteMarkdown(w io.Writer, md []byte) error {
	if w == io.Writer(os.Stdout) && ui.IsTerminal() && !ui.IsAgentMode() {
		_, err := io.WriteString(w, uimd.RenderMarkdown(string(md))) //nolint:gosec // G705: a terminal, not a browser context
		return err
	}
	_, err := w.Write(md)
	return err
}

// bdpSanitized runs render against a buffer and writes what it rendered to w
// with nothing left in it that acts on the terminal (ui.SanitizeForTerminal):
// text output lays out what a service sent (values, keys, ids, cursors), and
// any BDP service, not only bd serve, can put an escape sequence in a string.
// Layout survives: newlines and tabs are kept.
func bdpSanitized(w io.Writer, render func(io.Writer) error) error {
	var buf bytes.Buffer
	if err := render(&buf); err != nil {
		return err
	}
	_, err := io.WriteString(w, ui.SanitizeForTerminal(buf.String()))
	return err
}

// bdpTableColumns are the body properties a text table shows after the id,
// in order (bdp-cli.md §5.1: the title or name, status, priority). A column
// no item fills is left out.
var bdpTableColumns = []struct {
	header string
	keys   []string
}{
	{"TITLE", []string{"title", "name"}},
	{"STATUS", []string{"status"}},
	{"PRIORITY", []string{"priority"}},
}

// bdpPrintPageTable writes a page as a table, one row per item, then a line
// saying how many items it holds and, when a cursor is present, how to read
// the next page.
func bdpPrintPageTable(w io.Writer, raw json.RawMessage) error {
	return bdpPrintResourceTable(w, raw, false)
}

// bdpPrintResourceTable is bdpPrintPageTable, and with history (a page of
// one resource's revisions) it leads each row with the revision and when it
// was committed, and marks a tombstone's id "(retired)".
func bdpPrintResourceTable(w io.Writer, raw json.RawMessage, history bool) error {
	var generic struct {
		Items  []json.RawMessage `json:"items"`
		Cursor string            `json:"cursor"`
	}
	if err := json.Unmarshal(raw, &generic); err != nil {
		return fmt.Errorf("the answer is not a page: %v", err)
	}
	for _, it := range generic.Items {
		if !bdpIsResource(it) {
			if err := bdpPrintItemsTable(w, generic.Items); err != nil {
				return err
			}
			return bdpPageFooter(w, len(generic.Items), generic.Cursor)
		}
	}
	var page struct {
		Items []struct {
			ID struct {
				ID  string `json:"id"`
				Rev string `json:"rev"`
			} `json:"id"`
			Body       map[string]any `json:"body"`
			Retired    bool           `json:"retired"`
			Provenance struct {
				CommittedAt string `json:"committedAt"`
			} `json:"provenance"`
		} `json:"items"`
		Cursor string `json:"cursor"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return fmt.Errorf("the answer is not a page: %v", err)
	}
	cells := make([][]string, len(page.Items))
	used := make([]bool, len(bdpTableColumns))
	for i, it := range page.Items {
		row := make([]string, len(bdpTableColumns))
		for c, col := range bdpTableColumns {
			for _, k := range col.keys {
				if v, ok := it.Body[k]; ok && v != nil {
					row[c] = bdpCell(v)
					used[c] = true
					break
				}
			}
		}
		cells[i] = row
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	header := []string{"ID"}
	if history {
		header = []string{"REV", "COMMITTED", "ID"}
	}
	for c, col := range bdpTableColumns {
		if used[c] {
			header = append(header, col.header)
		}
	}
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	for i, it := range page.Items {
		row := []string{it.ID.ID}
		if history {
			id := it.ID.ID
			if it.Retired {
				id += " (retired)"
			}
			row = []string{bdpOrDash(it.ID.Rev), bdpOrDash(it.Provenance.CommittedAt), id}
		}
		for c := range bdpTableColumns {
			if used[c] {
				v := cells[i][c]
				if v == "" {
					v = "-"
				}

				row = append(row, v)
			}
		}
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	return bdpPageFooter(w, len(page.Items), page.Cursor)
}

// bdpOrDash is v, or "-" when it is empty.
func bdpOrDash(v string) string {
	if v == "" {
		return "-"
	}
	return v
}

// bdpPageFooter says how many items a table showed, and the cursor to the
// rest when there is one.
func bdpPageFooter(w io.Writer, n int, cursor string) error {
	if cursor != "" {
		_, err := fmt.Fprintf(w, "\n(%d shown; more remain: --cursor %s)\n", n, cursor)
		return err
	}
	_, err := fmt.Fprintf(w, "\n(%d shown)\n", n)
	return err
}

// bdpIsResource reports whether v is a representation: an object whose id
// is an object with an id.
func bdpIsResource(v json.RawMessage) bool {
	var r struct {
		ID struct {
			ID string `json:"id"`
		} `json:"id"`
	}
	return json.Unmarshal(v, &r) == nil && r.ID.ID != ""
}

// bdpMaxItemColumns bounds a table of items that are not representations.
const bdpMaxItemColumns = 6

// bdpPrintItemsTable prints items that are not representations (a call's
// list, such as reflect's members) as a table: one column for each of the
// first scalar members the items have, in the order they first appear.
func bdpPrintItemsTable(w io.Writer, items []json.RawMessage) error {
	var cols []string
	have := map[string]bool{}
	rows := make([]map[string]string, len(items))
	for i, it := range items {
		rows[i] = map[string]string{}
		props, err := bdpObjectProperties(it)
		if err != nil {
			rows[i][""] = bdpValueText(it)
			continue
		}
		for _, p := range props {
			v := bytes.TrimSpace(p.value)
			if len(v) == 0 || v[0] == '{' || v[0] == '[' || string(v) == "null" {
				continue
			}
			rows[i][p.key] = strings.Join(strings.Fields(bdpValueText(v)), " ")
			if !have[p.key] && len(cols) < bdpMaxItemColumns {
				have[p.key] = true
				cols = append(cols, p.key)
			}
		}
	}
	if len(cols) == 0 {
		for _, it := range items {
			if _, err := fmt.Fprintln(w, bdpValueText(it)); err != nil {
				return err
			}
		}
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	header := make([]string, len(cols))
	for c, k := range cols {
		header[c] = strings.ToUpper(k)
	}
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, r := range rows {
		cells := make([]string, len(cols))
		for c, k := range cols {
			if cells[c] = r[k]; cells[c] == "" {
				cells[c] = "-"
			}
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	return tw.Flush()
}

// bdpPrintValue prints any JSON value in text: a page or a list as a table,
// an object as a property view, anything else on one line.
func bdpPrintValue(w io.Writer, v json.RawMessage) error {
	t := bytes.TrimSpace(v)
	switch {
	case len(t) == 0:
		return nil
	case t[0] == '[':
		var items []json.RawMessage
		if err := json.Unmarshal(t, &items); err != nil {
			return err
		}
		if err := bdpPrintItemsTable(w, items); err != nil {
			return err
		}
		return bdpPageFooter(w, len(items), "")
	case t[0] == '{':
		var page struct {
			Items json.RawMessage `json:"items"`
		}
		if json.Unmarshal(t, &page) == nil && bytes.HasPrefix(bytes.TrimSpace(page.Items), []byte("[")) {
			return bdpPrintPageTable(w, t)
		}
		return bdpPrintPropertyView(w, t)
	}
	_, err := fmt.Fprintln(w, bdpValueText(t))
	return err
}

// bdpCell is a body value as one table cell: a string as it is, anything
// else as compact JSON, cut to 60 runes.
func bdpCell(v any) string {
	s, ok := v.(string)
	if !ok {
		b, _ := json.Marshal(v)
		s = string(b)
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 60 {
		s = string(r[:59]) + "…"
	}
	return s
}

// bdpProperty is one key and its value, in the order the answer gave them.
type bdpProperty struct {
	key   string
	value json.RawMessage
}

// bdpObjectProperties reads a JSON object's members in their order.
func bdpObjectProperties(raw json.RawMessage) ([]bdpProperty, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("not a JSON object")
	}
	var out []bdpProperty
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, bdpProperty{key, v})
	}
	return out, nil
}

// bdpPrintPropertyView writes one object as aligned "key: value" lines
// (bdp-cli.md §5.1): for a representation, its id and type first, then its
// body's properties in the order the service gave them, then the rest of the
// envelope; any other object (a Problem) as its members in order. A null
// value is left out.
func bdpPrintPropertyView(w io.Writer, raw json.RawMessage) error {
	top, err := bdpObjectProperties(raw)
	if err != nil {
		return fmt.Errorf("the answer is not an object: %v", err)
	}
	var head, body, rest []bdpProperty
	for _, p := range top {
		switch p.key {
		case "id":
			var id struct {
				ID  string `json:"id"`
				Rev string `json:"rev"`
			}
			if json.Unmarshal(p.value, &id) == nil && id.ID != "" {
				head = append(head, bdpProperty{"id", bdpQuoted(id.ID)})
				if id.Rev != "" {
					rest = append(rest, bdpProperty{"rev", bdpQuoted(id.Rev)})
				}
				continue
			}
			head = append(head, p)
		case "type":
			head = append(head, p)
		case "body":
			if props, err := bdpObjectProperties(p.value); err == nil {
				body = props
				continue
			}
			rest = append(rest, p)
		default:
			rest = append(rest, p)
		}
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, group := range [][]bdpProperty{head, body, rest} {
		for _, p := range group {
			if string(bytes.TrimSpace(p.value)) == "null" {
				continue
			}
			fmt.Fprintf(tw, "%s:\t%s\n", p.key, bdpValueText(p.value))
		}
	}
	return tw.Flush()
}

// bdpQuoted is s as a JSON string.
func bdpQuoted(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

// bdpValueText is a value on one line of a property view: a string as it
// is, anything else as compact JSON, cut to 200 runes.
func bdpValueText(v json.RawMessage) string {
	var s string
	if json.Unmarshal(v, &s) != nil {
		var buf bytes.Buffer
		if json.Compact(&buf, v) != nil {
			return string(v)
		}
		s = buf.String()
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:199]) + "…"
	}
	return s
}
