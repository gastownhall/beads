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
	desiredLabels = "stdlib/label/list"
	desiredState  = "issue/state"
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
func runAsdesiredLabels(ctx context.Context, t httpclient.Target, id string) error {
	ref, err := wire.ParseRef(id)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return runAsdesiredRead(ctx, t, desiredLabels, []wire.CallArgument{{Name: "ref", Value: ref}})
}

func runAsdesiredState(ctx context.Context, t httpclient.Target, id, dimension string) error {
	ref, err := wire.ParseRef(id)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return runAsdesiredRead(ctx, t, desiredState, []wire.CallArgument{{Name: "ref", Value: ref}, {Name: "dimension", Value: dimension}})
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
				return runAsdesiredRead(rootCtx, t, path, arguments)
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
	for _, path := range []string{desiredLabels, desiredState} {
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
func runAsdesiredRead(ctx context.Context, t httpclient.Target, path string, args []wire.CallArgument) error {
	var ref wire.Ref
	var dimension string
	for _, arg := range args {
		switch arg.Name {
		case "ref":
			ref, _ = arg.Value.(wire.Ref)
		case "dimension":
			dimension, _ = arg.Value.(string)
		}
	}
	if (path != desiredState && path != desiredLabels) || ref.ID == "" || ref.Pinned() {
		return HandleErrorRespectJSON("%s requires a local unversioned issue ID", path)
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
	op := wire.PackagesPath + path
	res, err := conn.Call(ctx, op, args)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if res.Kind != "success" {
		return reportCallResult(op, t.String(), res, "")
	}
	var answer struct{ Value json.RawMessage }
	if err := json.Unmarshal(res.Outcome, &answer); err != nil || len(answer.Value) == 0 || string(answer.Value) == "null" {
		return HandleErrorRespectJSON("invalid %s result", path)
	}
	if path == desiredLabels {
		var labels []string
		if err := json.Unmarshal(answer.Value, &labels); err != nil {
			return HandleErrorRespectJSON("%s: %v", path, err)
		}
		return printLabelList(ref.ID, labels)
	}
	var value string
	if err := json.Unmarshal(answer.Value, &value); err != nil {
		return HandleErrorRespectJSON("%s: %v", path, err)
	}
	return printState(ref.ID, dimension, value)
}
