package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// The commands that are not about issues, in a workspace connected to a
// native BDP service (gastownhall/bdp#810): key-value data, memories,
// comments, labels, versions and ping. Each is one request, sent as the
// operation it stands for where the service reflects it, and otherwise as
// the primitive that operation is a thin face of. Each prints through the
// native command's printer, so text and --json keep their native shape.
//
// --output-mode json prints the service's own answer instead: the resource
// a get read, what a write answered, a call's value, or the items of the
// pages a list or a pull read, as one {"items": [...]}. Nothing of the
// native shape is in it. --json alone is the native JSON, as before.
//
// In every other workspace these commands run as they always have.

// bdpWorkspace is a workspace connected to a native BDP service, as one of
// these commands uses it.
type bdpWorkspace struct {
	caller    string // Optional provenance for catalog writes.
	command   string
	conn      *httpclient.Conn
	serverURL string
	rec       routedProfileRecord
	profile   bdproute.Profile
	// reread says the record was read from the service in this run.
	reread bool
	// out is the output mode when the command prints the service's own
	// answer ("json" or "raw"), and "" when it prints natively.
	out string
	// answer is the last single answer the service gave. items is what the
	// pages read held, and paged says a page was read at all: the command
	// then prints the items and not answer.
	answer json.RawMessage
	items  []json.RawMessage
	paged  bool
}

// The --output-mode flag of the commands here. A command that only ever
// refuses on a BDP service (bd note, bd label rename) or sends it nothing
// (bd info, bd where, bd context) has none.
func init() {
	for _, cmd := range []*cobra.Command{
		kvGetCmd, kvSetCmd, kvClearCmd, kvListCmd,
		rememberCmd, recallCmd, memoriesCmd, forgetCmd,
		commentCmd, commentsCmd, commentsAddCmd,
		labelAddCmd, labelRemoveCmd, labelListCmd, labelListAllCmd, tagCmd,
		versionsCmd, pingCmd, countCmd, searchCmd, staleCmd, statusCmd,
		eventsTailCmd, eventsExportCmd,
		duplicatesCmd, findDuplicatesCmd, lintCmd,
		batchCmd, importCmd, editCmd, priorityCmd, quickCmd, createFormCmd,
	} {
		cmd.Flags().StringVar(&bdpOutputModeFlag, "output-mode", "", "How a BDP service's answer is printed: text (this command's own output), json (the service's answer itself, pretty) or raw (the same, compact); default: the bdp.output-mode setting, else text")
	}
}

// bdpGenericModes is the --output-mode values these commands take. They
// have no markdown: that experiment is bd bdp's and the routed commands'.
var bdpGenericModes = []string{"text", "json", "raw"}

// bdpGenericOutputMode is how one of these commands prints the service's
// answer: "json" or "raw" for the answer itself, "" for the native output.
// --output-mode decides when it is given, even beside --json. Without it,
// --json is the native JSON, and only then does the bdp.output-mode
// setting (BD_BDP_OUTPUT_MODE) pick: so the setting never changes what
// --json prints.
func bdpGenericOutputMode() (string, error) {
	mode, from := strings.TrimSpace(bdpOutputModeFlag), "--output-mode"
	if mode == "" {
		if jsonOutput {
			return "", nil
		}
		mode, from = strings.TrimSpace(config.GetString(bdpOutputModeKey)), bdpOutputModeKey
		// The setting is the routed commands' too, where markdown is a
		// mode. Here it is the default it replaces.
		if mode == "markdown" {
			mode = bdpDefaultOutputMode
		}
	}
	switch mode {
	case "":
		return "", nil
	case "text":
		if from == "--output-mode" {
			// Text was asked for by name, so --json does not make it JSON.
			jsonOutput = false
		}
		return "", nil
	case "json", "raw":
		return mode, nil
	}
	return "", fmt.Errorf("%s %q: want one of %s", from, mode, strings.Join(bdpGenericModes, ", "))
}

// bdpOutputModeElsewhere refuses --output-mode in a workspace that is not
// connected to a native BDP service: the command runs as it always has
// there and would ignore it.
func bdpOutputModeElsewhere() error {
	if strings.TrimSpace(bdpOutputModeFlag) == "" {
		return nil
	}
	return HandleErrorRespectJSON("--output-mode applies only in a workspace connected to a BDP service, for now")
}

// workspaceHTTPTarget ignores a stale connection after the workspace
// switches back to local storage. The sidecar alone cannot select a backend.
func workspaceHTTPTarget(dir string) (httpclient.Target, error) {
	target, err := httpclient.LoadTarget(dir)
	if err != nil {
		return httpclient.Target{}, err
	}
	cfg, err := configfile.LoadForDiscovery(dir)
	if err != nil {
		return httpclient.Target{}, err
	}
	if cfg == nil || cfg.GetBackend() != httpclient.Backend {
		return httpclient.Target{}, httpclient.ErrNotConnected
	}
	return target, nil
}

// bdpNativeTarget is the native BDP service the workspace is connected
// to. ok is false for every other workspace. It is a variable so a test
// can stand a service in for the workspace's.
var bdpNativeTarget = func() (target httpclient.Target, ok bool) {
	beadsDir := resolveInitBeadsDir()
	if beadsDir == "" {
		return target, false
	}
	target, err := workspaceHTTPTarget(beadsDir)
	if err != nil || target.Protocol != string(wire.ProtocolBDP) || !target.V0NotOffered {
		return target, false
	}
	return target, true
}

// openBDPWorkspace opens the workspace for command when it is connected to
// a native BDP service. ws is nil for every other workspace, and the
// command then runs as it always has.
func openBDPWorkspace(command string) (ws *bdpWorkspace, err error) {
	target, ok := bdpNativeTarget()
	if !ok {
		return nil, bdpOutputModeElsewhere()
	}
	return openBDPWorkspaceAt(command, target)
}

// openBDPWorkspaceAt opens the connection and the stored record of what
// the service offers, as routedRun does.
func openBDPWorkspaceAt(command string, target httpclient.Target) (*bdpWorkspace, error) {
	out, err := bdpGenericOutputMode()
	if err != nil {
		return nil, bdpLocalError("%v", err)
	}
	serverURL := target.String()
	bdpAnswerScope = serverURL
	target.ExpectProjectID = ""
	target.V0NotOffered = false
	conn, err := httpclient.Dial(target, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return nil, bdpLocalError("%v", err)
	}
	ws := &bdpWorkspace{command: command, conn: conn, serverURL: serverURL, out: out}
	rec, ok := loadRoutedProfile(serverURL)
	if !ok {
		if rec, err = discoverRoutedProfile(context.Background(), conn, serverURL); err != nil {
			return nil, bdpLocalError("reading what %s offers: %v", serverURL, err)
		}
		saveRoutedProfile(rec)
		ws.reread = true
	}
	ws.rec, ws.profile = rec, rec.profile()
	return ws, nil
}

// refresh reads the service again, once, when the record is old. It
// reports whether the profile may have changed.
func (ws *bdpWorkspace) refresh(ctx context.Context) bool {
	if ws.reread {
		return false
	}
	ws.reread = true
	rec, ok := routedReread(ctx, ws.conn, ws.serverURL, ws.rec)
	if ok {
		ws.rec, ws.profile = rec, rec.profile()
	}
	return ok
}

// refuse says why bd sends nothing, and exits 3.
func (ws *bdpWorkspace) refuse(reasons ...string) error {
	fmt.Fprintf(os.Stderr, "Error: bd %s cannot be sent to the BDP service at %s as one request:\n", ws.command, ws.serverURL)
	for _, r := range reasons {
		fmt.Fprintf(os.Stderr, "  %s\n", r)
	}
	return &exitError{Code: bdpExitNotSupported}
}

// pick is how the command is sent: the operation op of package pkg where
// the service reflects it, else primitive. When the record says the
// service offers neither, an old record is read again before bd refuses.
func (ws *bdpWorkspace) pick(ctx context.Context, pkg, op, primitive string) (bdproute.Carrier, error) {
	c, refusal := bdproute.PickCarrier(ws.profile, pkg, op, primitive)
	if refusal != "" && ws.refresh(ctx) {
		c, refusal = bdproute.PickCarrier(ws.profile, pkg, op, primitive)
	}
	if refusal != "" {
		return c, ws.refuse(refusal)
	}
	return c, nil
}

// annotationFilter is bdproute.AnnotationFilter, with the same second look
// at an old record before bd refuses.
func (ws *bdpWorkspace) annotationFilter(ctx context.Context, typ, target string) ([]bdproute.Condition, error) {
	where, err := bdproute.AnnotationFilter(ws.profile, typ, target)
	if err != nil && ws.refresh(ctx) {
		where, err = bdproute.AnnotationFilter(ws.profile, typ, target)
	}
	var needs *bdproute.NeedsError
	if errors.As(err, &needs) {
		return nil, ws.refuse(needs.Error())
	}
	if err != nil {
		return nil, bdpLocalError("%v", err)
	}
	return where, nil
}

// mode is how a service's Problem is printed: in the output mode when the
// command prints the service's own answer, else as JSON under --json.
func (ws *bdpWorkspace) mode() string {
	if ws.out != "" {
		return ws.out
	}
	if jsonOutput {
		return "json"
	}
	return "text"
}

// problem prints the service's refusal and picks the exit code. A refusal
// that says the service does not offer what the record promised drops the
// record.
func (ws *bdpWorkspace) problem(what string, status int, problem json.RawMessage) error {
	err := bdpReportProblem(os.Stdout, ws.mode(), what, ws.serverURL, status, problem)
	var exit *exitError
	if errors.As(err, &exit) && exit.Code == bdpExitNotSupported {
		dropRoutedProfile(ws.serverURL)
	}
	return err
}

// took keeps a single answer the service gave, for printAnswer.
func (ws *bdpWorkspace) took(answer json.RawMessage) {
	ws.answer = answer
}

// tookItems keeps the items of one page the service gave, for printAnswer.
func (ws *bdpWorkspace) tookItems(items []json.RawMessage) {
	ws.paged = true
	ws.items = append(ws.items, items...)
}

// tookPage keeps the items of page, a page as the service wrote it. It
// does nothing when the command prints natively, where nothing reads them.
func (ws *bdpWorkspace) tookPage(page json.RawMessage) {
	if ws.out == "" {
		return
	}
	var p struct {
		Items []json.RawMessage `json:"items"`
	}
	_ = json.Unmarshal(page, &p)
	ws.tookItems(p.Items)
}

// print prints what the command did: the service's own answer under
// --output-mode json, and otherwise whatever native prints.
func (ws *bdpWorkspace) print(native func() error) error {
	if ws.out == "" {
		return native()
	}
	return ws.printAnswer()
}

// printAnswer prints the service's answer in the output mode: the items of
// the pages read as one {"items": [...]}, else the last single answer.
func (ws *bdpWorkspace) printAnswer() error {
	answer := ws.answer
	if ws.paged {
		// Joined by hand: each item stays as the service wrote it, which
		// json.Marshal would not leave alone (it escapes <, > and &).
		page := []byte(`{"items":[`)
		for i, item := range ws.items {
			if i > 0 {
				page = append(page, ',')
			}
			page = append(page, item...)
		}
		answer = append(page, `]}`...)
	}
	if len(answer) == 0 {
		answer = json.RawMessage("null")
	}
	if err := bdpPrint(os.Stdout, ws.out, answer, false); err != nil {
		return bdpLocalError("printing the answer: %v", err)
	}
	return nil
}

// bdpListAllPages bounds how far listAll follows a cursor.
const bdpListAllPages = 1000

// bdpResource is the part of a resource these commands read.
type bdpResource struct {
	ID struct {
		ID  string `json:"id"`
		Rev string `json:"rev"`
	} `json:"id"`
	Type       json.RawMessage            `json:"type"`
	Body       map[string]json.RawMessage `json:"body"`
	Provenance struct {
		Principals []struct {
			ID          string `json:"id"`
			DisplayName string `json:"displayName"`
		} `json:"principals"`
		CommittedAt string `json:"committedAt"`
		Message     string `json:"message"`
	} `json:"provenance"`
	CreatedAt string `json:"createdAt"`
}

// text is the string member name of the body, or "".
func (r bdpResource) text(name string) string {
	var s string
	_ = json.Unmarshal(r.Body[name], &s)
	return s
}

// actor names who wrote the revision: the first principal's display name,
// else its id, else "".
func (r bdpResource) actor() string {
	for _, p := range r.Provenance.Principals {
		if p.DisplayName != "" {
			return p.DisplayName
		}
		if p.ID != "" {
			return p.ID
		}
	}
	return ""
}

// readPages reads a paged answer to its end: first is the first request,
// and next is the request that continues after a cursor. These commands
// natively print a whole set, in shapes with no place for a cursor, and a
// continued read is the same read: the cursor carries the selection. When a
// page names a channel (enumerate and revisions since gastownhall/bdp#819)
// the rest is pulled from that channel after the page's cursor instead:
// the channel holds the sequence from its first value, so the cursor is
// where to start.
func (ws *bdpWorkspace) readPages(ctx context.Context, what string, first func() (*wire.ListResult, error), next func(cursor string) (*wire.ListResult, error)) ([]bdpResource, error) {
	var all []bdpResource
	read := first
	channel := ""
	for page := 0; ; page++ {
		if page == bdpListAllPages {
			return nil, bdpLocalError("%s at %s did not end within %d pages", what, ws.serverURL, bdpListAllPages)
		}
		res, err := read()
		if err != nil {
			return nil, bdpLocalError("%v", err)
		}
		if res.Page == nil {
			return nil, ws.problem(what, res.Status, res.Problem)
		}
		var p struct {
			Items   []bdpResource `json:"items"`
			Cursor  string        `json:"cursor"`
			Channel *struct {
				ID string `json:"id"`
			} `json:"channel"`
		}
		if err := json.Unmarshal(res.Page, &p); err != nil {
			return nil, bdpLocalError("%s at %s did not answer with a page: %v", what, ws.serverURL, err)
		}
		all = append(all, p.Items...)
		ws.tookPage(res.Page)
		if p.Channel != nil && p.Channel.ID != "" {
			channel = p.Channel.ID
		}
		// No cursor is the end. (Only a first answer to a limit of 0 names
		// a channel with no cursor, and bd never sends one here.)
		if p.Cursor == "" {
			return all, nil
		}
		cursor := p.Cursor
		if channel != "" {
			from := channel
			read = func() (*wire.ListResult, error) { return ws.conn.PullPage(ctx, from, cursor, 0) }
			continue
		}
		read = func() (*wire.ListResult, error) { return next(cursor) }
	}
}

// listAll lists every resource the filter selects.
func (ws *bdpWorkspace) listAll(ctx context.Context, where []bdproute.Condition) ([]bdpResource, error) {
	filter, _ := json.Marshal(where)
	old := !ws.profile.Enumerates()
	return ws.readPages(ctx, "list",
		func() (*wire.ListResult, error) {
			return ws.conn.List(ctx, wire.ListParams{Where: filter, OldList: old})
		},
		func(cursor string) (*wire.ListResult, error) {
			return ws.conn.List(ctx, wire.ListParams{After: cursor, OldList: true})
		})
}

// call calls the operation and decodes its value into out. gone reports a
// not-found failure, which the reads and the removals treat as "nothing
// there". A command that prints the service's own answer has no such
// reading: there the failure is the answer, and it is reported.
func (ws *bdpWorkspace) call(ctx context.Context, op string, args []wire.CallArgument, out any) (gone bool, err error) {
	return ws.callOp(ctx, op, args, out, allowMissing)
}

// callWrite is call for an operation that stores something: a not-found
// or removed answer is a refusal there, never "nothing there".
func (ws *bdpWorkspace) callWrite(ctx context.Context, op string, args []wire.CallArgument, out any) error {
	_, err := ws.callOp(ctx, op, args, out, rejectMissing)
	return err
}

type missingPolicy int

const (
	rejectMissing missingPolicy = iota
	allowMissing
	// An unmounted catalog operation can answer with the same bare
	// resource-not-found Problem as a missing resource. Only a Reply
	// from the operation can attest to absence on the experimental route.
	allowMissingInReply
)

func (ws *bdpWorkspace) callOp(ctx context.Context, op string, args []wire.CallArgument, out any, policy missingPolicy) (gone bool, err error) {
	missingOK := policy != rejectMissing && ws.out == ""
	path := wire.PackagesPath + op
	res, cerr := ws.conn.CallAs(ctx, path, args, ws.caller)
	if cerr != nil {
		return false, bdpLocalError("%v", cerr)
	}
	if res.Problem != nil {
		// Not there, or removed: one answer for bd. The code tells a
		// resource that is not there from an operation that is not there,
		// which is a bare 404 too.
		var p struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(res.Problem, &p)
		if missingOK && policy == allowMissing && ((res.Status == 404 && (!res.NotOffered || p.Code == "resource-not-found")) || res.Status == 410) {
			return true, nil
		}
		return false, ws.problem(op, res.Status, res.Problem)
	}
	if res.Kind != "success" {
		var o struct {
			Problem json.RawMessage `json:"problem"`
			Error   json.RawMessage `json:"error"`
		}
		_ = json.Unmarshal(res.Outcome, &o)
		var p struct {
			Status int `json:"status"`
		}
		if o.Problem != nil && json.Unmarshal(o.Problem, &p) == nil {
			if missingOK && (p.Status == 404 || p.Status == 410) {
				return true, nil
			}
			return false, ws.problem(op, p.Status, o.Problem)
		}
		return false, bdpLocalError("%s at %s did not succeed: %s", op, ws.serverURL, res.Outcome)
	}
	var o struct {
		Value json.RawMessage `json:"value"`
	}
	decoded := json.Unmarshal(res.Outcome, &o)
	ws.took(o.Value)
	if out == nil || ws.out != "" {
		// The value is printed as it is, so bd need not be able to read it.
		if out != nil {
			_ = json.Unmarshal(o.Value, out)
		}
		return false, nil
	}
	if decoded != nil || json.Unmarshal(o.Value, out) != nil {
		return false, bdpLocalError("%s at %s answered a value bd cannot read: %s", op, ws.serverURL, res.Outcome)
	}
	return false, nil
}

// writeBody is the body of a create or a put: the type, as a plain type
// path, and the resource's own body.
func writeBody(typ string, body map[string]any) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"type": typ, "body": body})
	return raw
}

// written reads a write's answer. It returns the service's Problem as the
// command's error, except a 404 or a 410, which the caller decides about
// when the command prints natively.
func (ws *bdpWorkspace) written(what string, res *wire.WriteResult, err error) (status int, failed error) {
	if err != nil {
		return 0, bdpLocalError("%v", err)
	}
	if res.Problem != nil && (ws.out != "" || (res.Status != 404 && res.Status != 410)) {
		return res.Status, ws.problem(what, res.Status, res.Problem)
	}
	if res.Problem == nil {
		ws.took(res.Answer)
	}
	return res.Status, nil
}
