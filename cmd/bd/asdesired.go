package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

const (
	desiredComments = "stdlib/comments"
	desiredRecall   = "memory/recall"
	desiredLabels   = "stdlib/label/list"
	desiredState    = "issue/state"
)

func asdesiredEnabled() bool { return wire.AsdesiredEnabled() }

func asdesiredTarget() (httpclient.Target, bool) {
	if asdesiredEnabled() {
		if dir := resolveInitBeadsDir(); dir != "" {
			t, err := httpclient.LoadTarget(dir)
			return t, err == nil && t.Protocol == string(wire.ProtocolBDP)
		}
	}
	return httpclient.Target{}, false
}

// Ordinary commands already know which argument is the issue ID. The projected
// tree below derives that independently from the pinned operation's signature.
func runAsdesiredIssueRead(ctx context.Context, t httpclient.Target, path, id string, localTime bool) error {
	ref, err := wire.ParseRef(id)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return runAsdesiredRead(ctx, t, path, []wire.CallArgument{{Name: "ref", Value: ref}}, localTime)
}

func runAsdesiredState(ctx context.Context, t httpclient.Target, id, dimension string) error {
	ref, err := wire.ParseRef(id)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return runAsdesiredRead(ctx, t, desiredState, []wire.CallArgument{{Name: "ref", Value: ref}, {Name: "dimension", Value: dimension}}, false)
}

func runAsdesiredRecall(ctx context.Context, t httpclient.Target, key string) error {
	return runAsdesiredRead(ctx, t, desiredRecall, []wire.CallArgument{{Name: "key", Value: wire.Ref{ID: key}}}, false)
}

func init() {
	if !asdesiredEnabled() {
		return
	}
	bdpClassify(bdpClassBDP, "", "asdesired")
	rootCmd.AddCommand(&cobra.Command{
		Use: "asdesired", Short: "Experimental commands from the pinned BDP catalog", GroupID: "advanced",
		Annotations:        map[string]string{skipStoreAnnotation: "1"},
		DisableFlagParsing: true, SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			tree, err := asdesiredTree(func(path string, arguments []wire.CallArgument) error {
				t, ok := asdesiredTarget()
				if !ok {
					return HandleErrorRespectJSON("bd asdesired requires a workspace connected with bd connect --protocol bdp")
				}
				return runAsdesiredRead(rootCtx, t, path, arguments, false)
			})
			if err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			tree.SetOut(cmd.OutOrStdout())
			tree.SetErr(cmd.ErrOrStderr())
			tree.SetArgs(args)
			if err := tree.Execute(); err != nil {
				if isReportedExit(err) {
					return err
				}
				return HandleErrorRespectJSON("%v", err)
			}
			return nil
		},
	})
}

// Only mount operations for which we can render the response. Refuse to
// guess a CLI if a repin changes positional metadata or parameter types.
func asdesiredTree(run asbuiltRunner) (*cobra.Command, error) {
	c, err := bdpcatalog.Asdesired()
	if err != nil {
		return nil, err
	}
	top := asbuiltGroup(c.Pack, "")
	top.CompletionOptions.DisableDefaultCmd = true
	top.PersistentFlags().BoolVar(&jsonOutput, "json", jsonOutput, "Output in JSON format")
	top.PersistentFlags().BoolVar(&readonlyMode, "readonly", readonlyMode, "Read-only mode")
	for _, path := range []string{desiredLabels, desiredState, desiredRecall, desiredComments} {
		op := c.Op(path)
		if op == nil || !op.Safe || len(strings.Fields(op.CLI)) == 0 {
			return nil, fmt.Errorf("%s has no safe catalog command", path)
		}
		leaf := top
		for _, segment := range strings.Fields(op.CLI) {
			leaf = asbuiltChild(leaf, segment, path)
		}
		leaf.Short = op.About
		var params []*bdpcatalog.Parameter
		for _, p := range op.Params {
			if p.Name == "scope" {
				continue
			} // the connected workspace is the scope
			var hints struct {
				Extern struct{ CLI struct{ Positional *int } }
			}
			if json.Unmarshal(p.Metadata, &hints) != nil || hints.Extern.CLI.Positional == nil || *hints.Extern.CLI.Positional != len(params) {
				return nil, fmt.Errorf("%s: unsupported CLI position for %s", path, p.Name)
			}
			params = append(params, p)
		}
		leaf.Args = cobra.ExactArgs(len(params))
		leaf.RunE = func(_ *cobra.Command, words []string) error {
			var args []wire.CallArgument
			for i, p := range params {
				var value any
				switch {
				case p.Type == "ref<Memory>":
					// A v0 memory key is literal. Stripping an @current suffix
					// here could return a different memory.
					value = wire.Ref{ID: words[i]}
				case strings.HasPrefix(p.Type, "ref<"):
					ref, err := wire.ParseRef(words[i])
					if err != nil {
						return err
					}
					value = ref
				case p.Type == "text":
					value = words[i]
				default:
					return fmt.Errorf("unsupported CLI type %s", p.Type)
				}
				args = append(args, wire.CallArgument{Name: p.Name, Value: value})
			}
			return run(op.Path, args)
		}
	}
	return top, nil
}

// Both parsers share the transport and the ordinary CLI's output format.
// The operation allowlist is local, so no remote can claim a write is safe.
func runAsdesiredRead(ctx context.Context, t httpclient.Target, path string, args []wire.CallArgument, localTime bool) error {
	var ref wire.Ref
	var dimension string
	for _, arg := range args {
		switch arg.Name {
		case "ref", "key":
			ref, _ = arg.Value.(wire.Ref)
		case "dimension":
			dimension, _ = arg.Value.(string)
		}
	}
	switch path {
	case desiredRecall:
		if err := bdpOutputModeElsewhere(); err != nil {
			return err
		}
	case desiredState, desiredLabels, desiredComments:
	default:
		return HandleErrorRespectJSON("unsupported operation %s", path)
	}
	if ref.ID == "" || ref.Pinned() {
		return HandleErrorRespectJSON("%s requires a local unversioned ID", path)
	}
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	// A direct catalog call bypasses the store's normal identity check.
	// Verify the connected project before sending any issue reference.
	if t.ExpectProjectID != "" {
		if _, err := conn.Handshake(ctx); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	ws := bdpWorkspace{command: path, conn: conn, serverURL: t.String()}
	var valueJSON json.RawMessage
	gone, err := ws.callOp(ctx, path, args, &valueJSON, path == desiredRecall)
	if err != nil {
		return err
	}
	if gone {
		return printRecallResult(ref.ID, "", false)
	}
	if len(valueJSON) == 0 || string(valueJSON) == "null" {
		return HandleErrorRespectJSON("invalid %s result", path)
	}
	switch path {
	case desiredComments:
		return printAsdesiredComments(ref.ID, valueJSON, localTime)
	case desiredRecall:
		var view struct {
			Body *string `json:"body"`
		}
		if json.Unmarshal(valueJSON, &view) != nil || view.Body == nil {
			return HandleErrorRespectJSON("invalid %s result: missing body", path)
		}
		return printRecallResult(ref.ID, *view.Body, true)
	case desiredLabels:
		var labels []string
		if err := json.Unmarshal(valueJSON, &labels); err != nil {
			return HandleErrorRespectJSON("%s: %v", path, err)
		}
		return printLabelList(ref.ID, labels)
	}
	var value string
	if err := json.Unmarshal(valueJSON, &value); err != nil {
		return HandleErrorRespectJSON("%s: %v", path, err)
	}
	return printState(ref.ID, dimension, value)
}
