package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/ui"
)

var (
	callArgumentsJSON string
	callArgFlags      []string
)

// bd call and bd bdp call are one command: bd bdp call is BDP's call
// primitive (bdp-cli.md §3), and bd call its top-level alias, with the same
// flags, output and exit status. bd bdp call also takes bd bdp's --scope.
var (
	callCmd    = newCallCommand(true)
	bdpCallCmd = newCallCommand(false)
)

const callLong = `Call one operation of the BDP service this workspace is connected to
(bd connect <url> --protocol bdp), by its operation path, and print the
outcome.

The operation path may be given with or without a leading "/":
sys/packages/stdlib/reflect and /sys/packages/stdlib/reflect are the same
operation. bd knows nothing about the operation; it sends the arguments you
give and prints what the service answers.

Arguments:
  --arguments '<json object>'  each member becomes one argument, its value
                               sent as the JSON it is
  --arg name=value             one argument whose value is the string after
                               the first "="; repeatable

Both can be given; an --arg replaces an --arguments member of the same name.

The outcome is printed as BDP Core encodes it: {"kind": "success", "value":
...}, {"kind": "failure", "error": ...}, {"kind": "fault", "problem": ...} or
{"kind": "canceled", "reason": ...}. A call the service refused before running
it (bad arguments, no credential, no such operation) has no outcome: bd prints
{"problem": ...} and names the problem on stderr.

Output (--output-mode): text (the default: the success value as a table or
property view, a refusal's problem as a property view), json (the outcome,
pretty) or raw (the outcome, compact; --json is raw). The bdp.output-mode
setting changes the default (see bd bdp --help).

Exit status, by the Outcome: 0 success or canceled; 4 failure; a fault
exits as its problem does. By the problem, for a fault or a refusal: 3
capability-not-supported; 4 any other 4xx (not found, conflict, bad
arguments); 5 anything else, a 501 with no code included. 1 bd could not
make the call.

Examples:
  bd call sys/packages/stdlib/reflect --arguments '{"memberType":"operation"}'
  bd call sys/packages/asbuilt/getIssue --arguments '{"id":"bd-a1b"}'
  bd call /sys/packages/asbuilt/getIssue --arg id=bd-a1b
`

func newCallCommand(top bool) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "call <operation> [--arguments '<json object>'] [--arg name=value ...]",
		Short: "call: any operation of the BDP service, by its operation path",
		Long:  callLong,
		Args:  cobra.ExactArgs(1),
		// Like connect, call reaches only the http sidecar, never a local store.
		Annotations:   map[string]string{skipStoreAnnotation: "1"},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          runCallCommand,
	}
	if top {
		cmd.GroupID = "advanced"
		cmd.Short = "Call any operation of the BDP service this workspace is connected to (bd bdp call)"
		addOutputModeFlag(cmd)
	}
	cmd.Flags().StringVar(&callArgumentsJSON, "arguments", "", "a JSON object whose members are the call's arguments")
	cmd.Flags().StringArrayVar(&callArgFlags, "arg", nil, "one argument as name=value, its value a string (repeatable; wins over an --arguments member of the same name)")
	return cmd
}

// addOutputModeFlag gives a top-level alias of a bd bdp command bd bdp's
// --output-mode.
func addOutputModeFlag(cmd *cobra.Command) {
	cmd.Flags().StringVar(&bdpOutputModeFlag, "output-mode", "", "text (shape-aware), markdown (experimental), json (pretty) or raw (compact); default: the bdp.output-mode setting, else text")
}

func runCallCommand(cmd *cobra.Command, args []string) error {
	evt := metrics.NewCommandEvent("call")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	mode, err := bdpOutputMode(cmd)
	if err != nil {
		return HandleError("%v", err)
	}
	op, err := wire.NormalizeCallOp(args[0])
	if err != nil {
		return HandleError("%v", err)
	}
	callArguments, err := buildCallArguments(callArgumentsJSON, callArgFlags)
	if err != nil {
		return HandleError("%v", err)
	}

	caller, err := dialCallerFor(cmd)
	if err != nil {
		return err
	}
	caller.mode = mode
	return caller.run(op, callArguments)
}

// dialCallerFor dials --scope when cmd has bd bdp's and it is given,
// otherwise this workspace's BDP service.
func dialCallerFor(cmd *cobra.Command) (*caller, error) {
	if f := cmd.Flag("scope"); f != nil && f.Value.String() != "" {
		conn, serverURL, err := dialBDPScope(f.Value.String())
		if err != nil {
			return nil, err
		}
		return &caller{conn: conn, serverURL: serverURL}, nil
	}
	return dialCaller()
}

// caller is a dialed connection to the BDP service this workspace is
// connected to, for calls: `bd call` and the `bd sandbox` leaves share it.
type caller struct {
	conn      *httpclient.Conn
	serverURL string
	// mode is the output mode (text, json or raw); empty prints the outcome
	// as JSON, compact under --json, as bd call always has.
	mode string
}

// dialCaller dials this workspace's http target for calls. Any failure is
// already reported (the *exitError HandleError returns).
func dialCaller() (*caller, error) {
	beadsDir := resolveInitBeadsDir()
	if beadsDir == "" {
		return nil, HandleError("cannot resolve a workspace directory (set BEADS_DIR, or run from inside a workspace)")
	}
	target, err := httpclient.LoadTarget(beadsDir)
	if errors.Is(err, httpclient.ErrNotConnected) {
		return nil, HandleError("%s is not connected to a service; run `bd connect <url> --protocol bdp` first", beadsDir)
	}
	if err != nil {
		return nil, HandleError("reading %s: %v", httpclient.TargetFileName, err)
	}
	// A call is BDP whatever wire the workspace's issue commands speak, and
	// carries no project pin: the pin is a v0 handshake check.
	target.Protocol = string(wire.ProtocolBDP)
	target.ExpectProjectID = ""
	target.V0NotOffered = false
	conn, err := httpclient.Dial(target, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return nil, HandleError("%v", err)
	}
	bdpAnswerScope = target.String()
	return &caller{conn: conn, serverURL: target.String()}, nil
}

// call sends one call and returns the answer, or reports why it could not.
// In read-only mode (--readonly, or readonly: true in config) only a call bd
// knows to change nothing is sent (wire.CallOnlyReads): bd call, bd bdp call
// and the bd asbuilt and bd stdlib leaves all come here, and none of them
// opens a store, so neither the read-only store policy nor CheckReadonly
// would stop a write.
func (c *caller) call(op string, args []wire.CallArgument) (*wire.CallResult, error) {
	if readonlyMode && !wire.CallOnlyReads(op) {
		return nil, HandleError("operation 'call %s' is not allowed in read-only mode: bd cannot tell that it only reads (read-only mode calls only %s and bd's own v0 reads, the GET operations under %s)",
			op, reflectOp, wire.AsbuiltCallPrefix)
	}
	res, err := c.conn.Call(context.Background(), op, args)
	if err != nil {
		return nil, HandleError("%v", err)
	}
	return res, nil
}

// run is `bd call`: send one call, print its answer, and exit as it says.
func (c *caller) run(op string, args []wire.CallArgument) error {
	res, err := c.call(op, args)
	if err != nil {
		return err
	}
	return reportCallResult(op, c.serverURL, res, c.mode)
}

func init() {
	rootCmd.AddCommand(callCmd)
	bdpCmd.AddCommand(bdpCallCmd)
}

// buildCallArguments is the call's argument list: the members of the
// --arguments object in the order given, then each --arg. An --arg whose name
// is already in the list replaces that argument in place.
func buildCallArguments(argumentsJSON string, args []string) ([]wire.CallArgument, error) {
	var out []wire.CallArgument
	if strings.TrimSpace(argumentsJSON) != "" {
		members, err := jsonObjectMembers([]byte(argumentsJSON))
		if err != nil {
			return nil, fmt.Errorf("--arguments: %v", err)
		}
		out = members
	}
	index := make(map[string]int, len(out))
	for i, a := range out {
		if _, dup := index[a.Name]; dup {
			return nil, fmt.Errorf("--arguments: member %q is given twice", a.Name)
		}
		index[a.Name] = i
	}
	for _, kv := range args {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("--arg %q: want name=value", kv)
		}
		arg := wire.CallArgument{Name: name, Value: value}
		if i, seen := index[name]; seen {
			out[i] = arg
			continue
		}
		index[name] = len(out)
		out = append(out, arg)
	}
	return out, nil
}

// jsonObjectMembers reads a JSON object's members in order, each value kept
// as the JSON it is.
func jsonObjectMembers(raw []byte) ([]wire.CallArgument, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("not JSON: %v", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("want a JSON object, whose members become the arguments")
	}
	var out []wire.CallArgument
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("not JSON: %v", err)
		}
		name, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("member %q: not JSON: %v", name, err)
		}
		out = append(out, wire.CallArgument{Name: name, Value: v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("not JSON: %v", err)
	}
	if dec.More() {
		return nil, errors.New("trailing data after the object")
	}
	return out, nil
}

// reportCallResult prints a call's answer and picks the exit status by
// bdp-cli.md §10, as bd bdp does: bdpOutcomeExit for an Outcome,
// bdpProblemExit for a refusal's Problem. (1, bd could not make the call, is
// decided before.) stdout always carries the outcome (or, for a refusal, the
// problem) as JSON; stderr names whatever was not a success.
func reportCallResult(op, serverURL string, res *wire.CallResult, mode string) error {
	var shown json.RawMessage
	if res.Outcome != nil {
		shown = res.Outcome
	} else {
		shown = json.RawMessage(`{"problem":` + string(res.Problem) + `}`)
	}
	if err := printCallAnswer(mode, shown); err != nil {
		return HandleError("printing the answer: %v", err)
	}

	switch {
	case res.Outcome != nil && res.Kind == "success":
		return nil
	case res.Outcome != nil:
		code := bdpOutcomeExit(res.Status, res.Outcome)
		if !jsonOutput {
			label := "Error"
			if code == 0 {
				label = "Note"
			}
			fmt.Fprintf(os.Stderr, "%s: %s settled as %s%s\n", label, op, ui.SanitizeForTerminal(res.Kind), describeCallProblem(res))
		}
		if code == 0 {
			return nil
		}
		return &exitError{Code: code}
	case res.NotOffered:
		if !jsonOutput {
			fmt.Fprintf(os.Stderr, "Error: the BDP service at %s does not offer %s (%d%s)\n", serverURL, op, res.Status, problemSummary(res.Problem))
		}
		return &exitError{Code: bdpProblemExit(res.Status, res.Problem)}
	default:
		if !jsonOutput {
			fmt.Fprintf(os.Stderr, "Error: the BDP service at %s refused %s before running it (%d%s)\n", serverURL, op, res.Status, problemSummary(res.Problem))
		}
		return &exitError{Code: bdpProblemExit(res.Status, res.Problem)}
	}
}

// printCallAnswer writes a call's answer (an outcome, or {"problem": ...})
// in the output mode. Text shows a success's value by its shape and anything
// else's problem or error as a property view; an empty mode is printCallJSON.
func printCallAnswer(mode string, v json.RawMessage) error {
	switch mode {
	case "":
		return printCallJSON(v)
	case "text":
		var o struct {
			Kind    string          `json:"kind"`
			Value   json.RawMessage `json:"value"`
			Error   json.RawMessage `json:"error"`
			Problem json.RawMessage `json:"problem"`
		}
		shown := v
		if json.Unmarshal(v, &o) == nil {
			switch {
			case o.Kind == "success":
				shown = o.Value
			case len(o.Problem) > 0:
				shown = o.Problem
			case len(o.Error) > 0:
				shown = o.Error
			}
		}
		return bdpSanitized(os.Stdout, func(w io.Writer) error { return bdpPrintValue(w, shown) })
	case "markdown":
		// As text does: a success prints as its value, anything else as
		// its problem or error.
		var o struct {
			Kind    string          `json:"kind"`
			Value   json.RawMessage `json:"value"`
			Error   json.RawMessage `json:"error"`
			Problem json.RawMessage `json:"problem"`
		}
		if json.Unmarshal(v, &o) == nil {
			switch {
			case o.Kind == "success" && len(o.Value) > 0:
				v = o.Value
			case len(o.Problem) > 0:
				v = o.Problem
			case len(o.Error) > 0:
				v = o.Error
			}
		}
	}
	return bdpPrint(os.Stdout, mode, v, false)
}

// printCallJSON writes v indented, or compact under --json.
func printCallJSON(v json.RawMessage) error {
	var buf bytes.Buffer
	var err error
	if jsonOutput {
		err = json.Compact(&buf, v)
	} else {
		err = json.Indent(&buf, v, "", "  ")
	}
	if err != nil {
		return err
	}
	buf.WriteByte('\n')
	_, err = os.Stdout.Write(buf.Bytes())
	return err
}

// describeCallProblem is the problem of a failure or fault outcome, as
// problemSummary spells it.
func describeCallProblem(res *wire.CallResult) string {
	var o struct {
		Error   json.RawMessage `json:"error"`
		Problem json.RawMessage `json:"problem"`
		Reason  string          `json:"reason"`
	}
	_ = json.Unmarshal(res.Outcome, &o)
	switch {
	case len(o.Problem) > 0:
		return problemSummary(o.Problem)
	case len(o.Error) > 0:
		return problemSummary(o.Error)
	case o.Reason != "":
		return ": " + ui.SanitizeForTerminal(o.Reason)
	}
	return ""
}

// problemSummary is a Problem's code, title and detail on one line, each
// when present and not a repeat of the one before, led by ": ". Every member
// is the service's text, bound for stderr, so nothing in it that acts on the
// terminal is kept (ui.SanitizeForTerminal).
func problemSummary(raw json.RawMessage) string {
	var p struct {
		Code   string `json:"code"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	var parts []string
	for _, s := range []string{p.Code, p.Title, p.Detail} {
		s = ui.SanitizeForTerminal(s)
		if s != "" && (len(parts) == 0 || parts[len(parts)-1] != s) {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, ": ")
}
