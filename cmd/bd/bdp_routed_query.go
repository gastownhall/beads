package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/query"
)

// bd query and bd export on a native BDP service (gastownhall/bdp#806).
//
// bd query is one call of the standard library's query. Its reply holds
// the first rows and, when more remain, a channel for the rest; bd prints
// the rows as a page, with one cursor that holds the channel and a
// position. bd query --cursor is then one pull of that channel.
//
// bd export is one export request, written out as the service wrote it.
// When the service cuts the stream it names a cursor, and bd export
// --cursor asks for the next part by that cursor alone.

// routedQueryOp is where the standard library's query is called.
const routedQueryOp = wire.StdlibCallPrefix + bdproute.QueryOperation

func init() {
	queryCmd.Flags().StringVar(&bdpOutputModeFlag, "output-mode", "", "How a BDP service's answer is printed: text (shape-aware), markdown (experimental), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text")
	queryCmd.Flags().String("cursor", "", "Continue an earlier query on a BDP service after this cursor, the one its last page printed. The expression and the order are not given again")
	exportCmd.Flags().StringVar(&bdpOutputModeFlag, "output-mode", "", "Accepted on a BDP service as the other commands take it, and changes nothing: an export is the service's own stream, written as it came, in every mode")
	exportCmd.Flags().StringArray("where", nil, "On a BDP service, export only what passes this test, written FIELD OP VALUE as bd list --where takes it (repeatable)")
	exportCmd.Flags().Bool("revisions", false, "On a BDP service, export every revision of every resource, not the current state")
	exportCmd.Flags().Int("limit", 0, "On a BDP service, the most records one answer holds; the rest is continued with --cursor")
	exportCmd.Flags().String("cursor", "", "Continue an earlier export on a BDP service after this cursor, the one it printed. The filter is not given again")
}

// routedQueryExpr copies the parser's tree into the router's own form.
func routedQueryExpr(node query.Node) (bdproute.Expr, error) {
	switch n := node.(type) {
	case *query.AndNode:
		return routedQueryPair("and", n.Left, n.Right)
	case *query.OrNode:
		return routedQueryPair("or", n.Left, n.Right)
	case *query.NotNode:
		sub, err := routedQueryExpr(n.Operand)
		if err != nil {
			return bdproute.Expr{}, err
		}
		return bdproute.Expr{Kind: "not", Of: []bdproute.Expr{sub}}, nil
	case *query.ComparisonNode:
		return bdproute.Expr{Kind: "test", Field: n.Field, Op: n.Op.String(), Value: n.Value, Duration: n.ValueType == query.TokenDuration}, nil
	}
	return bdproute.Expr{}, fmt.Errorf("an expression of a kind bd does not know: %T", node)
}

// routedQueryPair is a AND b, or a OR b. A run of the same operator is one
// node with every operand, not a nest of pairs.
func routedQueryPair(kind string, left, right query.Node) (bdproute.Expr, error) {
	out := bdproute.Expr{Kind: kind}
	for _, side := range []query.Node{left, right} {
		sub, err := routedQueryExpr(side)
		if err != nil {
			return bdproute.Expr{}, err
		}
		if sub.Kind == kind {
			out.Of = append(out.Of, sub.Of...)
		} else {
			out.Of = append(out.Of, sub)
		}
	}
	return out, nil
}

// routedParseQuery reads bd query's arguments as its expression.
func routedParseQuery(args []string) (*bdproute.Expr, error) {
	node, err := query.Parse(strings.Join(args, " "))
	if err != nil {
		return nil, fmt.Errorf("invalid query expression: %v", err)
	}
	expr, err := routedQueryExpr(node)
	if err != nil {
		return nil, err
	}
	return &expr, nil
}

// routedSendQuery sends the one call and prints the reply as a page: its
// first rows as items, and a cursor only when a channel carries more.
func routedSendQuery(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
	args := []wire.CallArgument{{Name: "where", Value: req.Query}}
	if len(req.Sort) > 0 {
		// The operation's sort key spells its direction "order", and
		// Core's list spells it "direction".
		keys := make([]map[string]any, 0, len(req.Sort))
		for _, k := range req.Sort {
			order := k.Direction
			if order == "" {
				order = "asc"
			}
			keys = append(keys, map[string]any{"field": k.Field, "order": order})
		}
		args = append(args, wire.CallArgument{Name: "sort", Value: keys})
	}
	// The call takes a limit of 1 or more; none asks for the service's own.
	if req.Limit > 0 {
		args = append(args, wire.CallArgument{Name: "limit", Value: req.Limit})
	}
	called, err := conn.Call(ctx, routedQueryOp, args)
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if called.Problem != nil {
		return bdpReportProblem(os.Stdout, mode, routedQueryOp, serverURL, called.Status, called.Problem)
	}
	// The reply is a Page {items, channel?, cursor?}: the channel holds the
	// whole result from its first row, and the cursor is just after items.
	// A service from before gastownhall/bdp#819 answered {initial,
	// channel?}, whose channel held only the rest, read from its start.
	var outcome struct {
		Value struct {
			Items   json.RawMessage `json:"items"`
			Initial json.RawMessage `json:"initial"`
			Channel json.RawMessage `json:"channel"`
			Cursor  string          `json:"cursor"`
		} `json:"value"`
	}
	var initial []byte
	if called.Kind == "success" && json.Unmarshal(called.Outcome, &outcome) == nil {
		initial = bytes.TrimSpace(outcome.Value.Items)
		if len(initial) == 0 {
			initial, outcome.Value.Cursor = bytes.TrimSpace(outcome.Value.Initial), ""
		}
	}
	if !bytes.HasPrefix(initial, []byte("[")) {
		return bdpLocalError("%s at %s did not answer with its first resources: %s", routedQueryOp, serverURL, bytes.TrimSpace(called.Outcome))
	}
	var channel struct {
		ID string `json:"id"`
	}
	more := len(outcome.Value.Channel) > 0 && string(bytes.TrimSpace(outcome.Value.Channel)) != "null"
	if more && (json.Unmarshal(outcome.Value.Channel, &channel) != nil || channel.ID == "") {
		return bdpLocalError("%s at %s named a channel that is not a reference: %s", routedQueryOp, serverURL, outcome.Value.Channel)
	}
	cursor := ""
	if more {
		cursor = bdproute.EncodeResume(channel.ID, outcome.Value.Cursor)
	}
	return routedPrintQueryPage(mode, req, initial, cursor)
}

// routedSendQueryResume sends the one pull and prints its page. The page's
// own cursor is a position in the channel; the cursor bd prints holds the
// channel too, since the next pull needs both.
func routedSendQueryResume(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
	res, err := conn.PullPage(ctx, req.Channel, req.After, req.Limit)
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if res.Page == nil {
		if res.Status == 410 {
			fmt.Fprintln(os.Stderr, "Hint: the service has let go of the rest of that query. Run the query again.")
		}
		return bdpReportProblem(os.Stdout, mode, "pull", serverURL, res.Status, res.Problem)
	}
	var page struct {
		Items  json.RawMessage `json:"items"`
		Cursor string          `json:"cursor"`
	}
	if err := json.Unmarshal(res.Page, &page); err != nil || !bytes.HasPrefix(bytes.TrimSpace(page.Items), []byte("[")) {
		return bdpLocalError("pull at %s did not answer with a page of resources: %s", serverURL, bytes.TrimSpace(res.Page))
	}
	cursor := ""
	if page.Cursor != "" {
		cursor = bdproute.EncodeResume(req.Channel, page.Cursor)
	}
	return routedPrintQueryPage(mode, req, bytes.TrimSpace(page.Items), cursor)
}

// routedPrintQueryPage prints rows as bd list prints a page: {items} and,
// when more remain, the cursor that continues them.
func routedPrintQueryPage(mode string, req bdproute.Request, items []byte, cursor string) error {
	page := append([]byte(`{"items":`), items...)
	if cursor != "" {
		quoted, _ := json.Marshal(cursor)
		page = append(append(page, `,"cursor":`...), quoted...)
	}
	page = append(page, '}')
	return routedPrintPage(mode, req, page)
}

// routedExportOutput is where bd export writes, set by the routed command
// from --output. Empty is stdout.
var routedExportOutput string

// routedSendExport sends the one export request and writes the lines the
// service answered with, as they arrive (gastownhall/bdp#809): an export has
// no upper size, so bd neither holds it in memory nor caps it. The cursor is
// read from the headers first. A part that continues an earlier one is added
// to the end of the file, so the parts make one export.
func routedSendExport(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
	params := wire.ExportParams{Revisions: req.Revisions, Limit: req.Limit, After: req.After}
	if len(req.Where) > 0 {
		params.Where, _ = json.Marshal(req.Where)
	}
	res, err := conn.ExportStream(ctx, params)
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if res.Problem != nil {
		return bdpReportProblem(os.Stdout, mode, "export", serverURL, res.Status, res.Problem)
	}
	defer func() { _ = res.Lines.Close() }()
	var lines io.Reader = res.Lines
	if exportFormat == recordFormatNative {
		// The service's stream, converted to bd's own records on the way
		// out (bdp_format.go). A stream cut short has nothing to fold the
		// rest of its labels and comments into, so none of it is read.
		if res.Cursor != "" {
			return bdpLocalError("the service at %s cut the export short, and --format native converts only a whole one: export without --format, or with --format bdp, to get it in parts", serverURL)
		}
		native, notes, err := bdpToNative(res.Lines)
		if err != nil {
			return bdpLocalError("the export from %s does not convert to bd's own records: %v", serverURL, err)
		}
		bdpPrintNotes(notes)
		lines = bytes.NewReader(native)
	}
	out := os.Stdout
	if routedExportOutput != "" {
		flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
		if req.After != "" {
			flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
		}
		// #nosec G304 - the path is the user's own --output
		f, err := os.OpenFile(routedExportOutput, flags, 0o600)
		if err != nil {
			return bdpLocalError("--output: %v", err)
		}
		defer func() { _ = f.Close() }()
		out = f
	}
	w := &lastByteWriter{w: out}
	if _, err := io.Copy(w, lines); err != nil {
		return bdpLocalError("writing the export: %v", err)
	}
	if w.n > 0 && w.last != '\n' {
		if _, err := out.Write([]byte{'\n'}); err != nil {
			return bdpLocalError("writing the export: %v", err)
		}
	}
	if res.Cursor != "" {
		fmt.Fprintf(os.Stderr, "The export is not complete: the service cut it here. Continue with: bd export --cursor %s%s\n",
			res.Cursor, map[bool]string{true: " --output " + routedExportOutput, false: ""}[routedExportOutput != ""])
	}
	return nil
}

// lastByteWriter passes writes through to w and remembers how many bytes
// went and the last of them, so a stream that does not end in a newline
// gets one.
type lastByteWriter struct {
	w    io.Writer
	n    int64
	last byte
}

func (l *lastByteWriter) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	if n > 0 {
		l.n += int64(n)
		l.last = p[n-1]
	}
	return n, err
}

// routedExportFlags reads what only the routed bd export needs from the
// command line.
func routedExportFlags(cmd *cobra.Command) {
	routedExportOutput, _ = cmd.Flags().GetString("output")
}
