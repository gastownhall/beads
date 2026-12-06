package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/metrics"
)

// bd sandbox: an experiment in building bd's command tree from a BDP
// service's reflection, with no metadata beyond what reflect returns. The
// tree is built only when argv reaches `sandbox`, from one call to
// sys/stdlib/reflect, and is thrown away when the command ends: every other
// command pays nothing, and nothing outside this node changes.

// sandboxReflectOp is the reflect operation the sandbox tree is built from.
const sandboxReflectOp = "sys/stdlib/reflect"

var sandboxCmd = &cobra.Command{
	Use:     "sandbox [<segment>...] [args] [--<parameter> <value>...]",
	GroupID: "advanced",
	Short:   "Experimental: the connected BDP service's operations, as commands built from its reflection",
	Long: `Experimental: the operations of the BDP service this workspace is connected
to (bd connect <url> --protocol bdp), as a command tree built from the
service's own reflection (sys/stdlib/reflect), with no other metadata.

Each segment of an operation's path is one command: sys/stdlib/reflect is
bd sandbox sys stdlib reflect. bd's own v0 operations show under asbuilt:
v0/getIssue is bd sandbox asbuilt getIssue, and still calls v0/getIssue.

Each parameter is a flag, --<name> <value>, sent as a string; an array
parameter is a repeatable flag, sent as an array of strings.
A required parameter can also be given positionally, in declaration order.
Running an operation is bd call <operation> with those arguments: the same
output and the same exit status.

The tree is read from the service every time; nothing is cached. A service
that takes no calls or has no reflection has no tree, and bd sandbox exits 3.

Examples:
  bd sandbox --help
  bd sandbox asbuilt --help
  bd sandbox asbuilt getIssue bd-a1b
  bd sandbox sys stdlib reflect --member-type operation
`,
	// The tree below this node exists only once reflect answers, so the
	// flags and arguments are the built tree's to parse, --help included.
	DisableFlagParsing: true,
	SilenceUsage:       true,
	SilenceErrors:      true,
	Annotations:        map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("sandbox")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		c, err := dialCaller()
		if err != nil {
			return err
		}
		ops, err := c.reflectOperations()
		if err != nil {
			return err
		}
		root := buildSandboxTree(ops, c.run)
		root.SetArgs(append([]string{"sandbox"}, args...))
		root.SetOut(cmd.OutOrStdout())
		root.SetErr(cmd.ErrOrStderr())
		if err := root.Execute(); err != nil {
			if isReportedExit(err) {
				return err
			}
			return HandleError("%v", err)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(sandboxCmd)
}

// reflectedOp is one item of a reflect answer: an operation and its body.
type reflectedOp struct {
	ID struct {
		ID string `json:"id"`
	} `json:"id"`
	Type string          `json:"type"`
	Body json.RawMessage `json:"body"`
}

// reflectedOperation is the part of a core/operation body the tree reads.
type reflectedOperation struct {
	Signature struct {
		Parameters []reflectedParam `json:"parameters"`
		Async      string           `json:"async"`
	} `json:"signature"`
}

type reflectedParam struct {
	Name     string          `json:"name"`
	Type     json.RawMessage `json:"type"`
	Required bool            `json:"required"`
}

// reflectOperations asks the service for its operations. A service that has
// no reflect, or takes no calls, is reported here (exit 3), as is a reflect
// that answers anything but a list (exit 4 or 1).
func (c *caller) reflectOperations() ([]reflectedOp, error) {
	res, err := c.call(sandboxReflectOp, []wire.CallArgument{{Name: "member-type", Value: "operation"}})
	if err != nil {
		return nil, err
	}
	if res.Outcome == nil && res.NotOffered {
		fmt.Fprintf(os.Stderr, "Error: the BDP service at %s has no %s (or takes no calls), so bd sandbox has no operations to show (%d%s)\n",
			c.serverURL, sandboxReflectOp, res.Status, problemSummary(res.Problem))
		return nil, &exitError{Code: callExitNotOffered}
	}
	if res.Kind != "success" {
		// Say what reflect answered, exactly as bd call would.
		return nil, reportCallResult(sandboxReflectOp, c.serverURL, res)
	}
	var o struct {
		Value []reflectedOp `json:"value"`
	}
	if err := json.Unmarshal(res.Outcome, &o); err != nil {
		return nil, HandleError("%s at %s answered a value that is not a list of operations: %v", sandboxReflectOp, c.serverURL, err)
	}
	return o.Value, nil
}

// sandboxRunner runs one operation: bd call's own path in production, a
// recorder in tests.
type sandboxRunner func(op string, args []wire.CallArgument) error

// buildSandboxTree is the command tree for ops: a root `bd` holding
// `sandbox`, under which each operation path's segments are nested commands
// and each operation is a leaf. Items that are not core/operation, or have
// no id, are skipped; an item whose body cannot be read is a leaf with no
// parameters.
func buildSandboxTree(ops []reflectedOp, run sandboxRunner) *cobra.Command {
	root := &cobra.Command{Use: "bd", SilenceErrors: true, SilenceUsage: true}
	root.CompletionOptions.DisableDefaultCmd = true
	sandbox := sandboxGroup("sandbox", "")
	sandbox.Short = "The connected BDP service's operations"
	sandbox.PersistentFlags().BoolVar(&jsonOutput, "json", jsonOutput, "Output in JSON format")
	root.AddCommand(sandbox)

	for _, item := range ops {
		if item.Type != "" && item.Type != "core/operation" {
			continue
		}
		path, err := wire.NormalizeCallOp(item.ID.ID)
		if err != nil {
			continue
		}
		segs := strings.Split(path, "/")
		node := sandbox
		for i, seg := range segs[:len(segs)-1] {
			node = sandboxChild(node, sandboxSegmentName(i, seg), strings.Join(segs[:i+1], "/"))
		}
		var body reflectedOperation
		_ = json.Unmarshal(item.Body, &body)
		addSandboxLeaf(node, segs[len(segs)-1], path, item.Body, body, run)
	}
	return root
}

// sandboxTopLevel renames a first path segment for display. Only the
// command name changes: the operation id, its call path and the wire keep
// the segment as reflect gives it.
var sandboxTopLevel = map[string]struct{ name, short string }{
	"v0": {"asbuilt", "bd's as-built v0 operations, tunneled through BDP call (v0/…)"},
}

// sandboxSegmentName is the command name for segment i of an operation path.
func sandboxSegmentName(i int, seg string) string {
	if t, ok := sandboxTopLevel[seg]; ok && i == 0 {
		return t.name
	}
	return seg
}

// sandboxGroup is a command that only holds others: run bare, it shows its
// help; given anything else, cobra says the command is unknown.
func sandboxGroup(name, prefix string) *cobra.Command {
	short := "Operations under " + prefix + "/"
	return &cobra.Command{
		Use:           name,
		Short:         short,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE:          func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
}

// sandboxChild is parent's child command named seg, made a group if there
// is none yet.
func sandboxChild(parent *cobra.Command, seg, prefix string) *cobra.Command {
	for _, c := range parent.Commands() {
		if c.Name() == seg {
			return c
		}
	}
	child := sandboxGroup(seg, prefix)
	if t, ok := sandboxTopLevel[prefix]; ok && t.name == seg {
		child.Short = t.short
	}
	parent.AddCommand(child)
	return child
}

// sandboxReservedFlags are flag names the tree itself defines.
var sandboxReservedFlags = map[string]bool{"help": true, "json": true}

// addSandboxLeaf makes op callable as parent's child named seg. If seg is
// already a group (another operation's path runs through it), the group
// itself becomes runnable too.
func addSandboxLeaf(parent *cobra.Command, seg, op string, rawBody json.RawMessage, body reflectedOperation, run sandboxRunner) {
	var leaf *cobra.Command
	for _, c := range parent.Commands() {
		if c.Name() == seg {
			leaf = c
		}
	}
	if leaf == nil {
		leaf = &cobra.Command{Use: seg, SilenceErrors: true, SilenceUsage: true}
		parent.AddCommand(leaf)
	}

	params := body.Signature.Parameters
	var positional []reflectedParam
	type flagValue struct {
		param  reflectedParam
		flag   string
		array  bool
		str    *string
		values *[]string
	}
	var flags []flagValue
	for _, p := range params {
		if p.Name == "" {
			continue
		}
		fv := flagValue{param: p, flag: p.Name, array: sandboxTypeKind(p.Type) == "array"}
		if sandboxReservedFlags[fv.flag] || leaf.Flags().Lookup(fv.flag) != nil {
			fv.flag = "arg-" + p.Name
		}
		usage := sandboxTypeString(p.Type)
		if p.Required {
			usage += ", required"
		}
		if fv.array {
			fv.values = leaf.Flags().StringArray(fv.flag, nil, usage+" (repeatable)")
		} else {
			fv.str = leaf.Flags().String(fv.flag, "", usage)
		}
		flags = append(flags, fv)
		if p.Required {
			positional = append(positional, p)
		}
	}

	var names []string
	for _, p := range positional {
		names = append(names, "<"+p.Name+">")
	}
	leaf.Use = strings.TrimSpace(seg + " " + strings.Join(names, " "))
	leaf.Short = op
	leaf.Long = sandboxLeafHelp(op, rawBody, params)
	leaf.Args = cobra.MaximumNArgs(len(positional))
	leaf.RunE = func(cmd *cobra.Command, args []string) error {
		byName := make(map[string]string, len(args))
		for i, a := range args {
			byName[positional[i].Name] = a
		}
		var callArgs []wire.CallArgument
		for _, fv := range flags {
			given := cmd.Flags().Changed(fv.flag)
			pos, isPos := byName[fv.param.Name]
			switch {
			case isPos && given:
				return fmt.Errorf("%s is given both as an argument and as --%s", fv.param.Name, fv.flag)
			case isPos:
				callArgs = append(callArgs, wire.CallArgument{Name: fv.param.Name, Value: pos})
			case given && fv.array:
				callArgs = append(callArgs, wire.CallArgument{Name: fv.param.Name, Value: *fv.values})
			case given:
				callArgs = append(callArgs, wire.CallArgument{Name: fv.param.Name, Value: *fv.str})
			case fv.param.Required:
				return fmt.Errorf("%s needs %s: give it as an argument or as --%s", op, fv.param.Name, fv.flag)
			}
		}
		return run(op, callArgs)
	}
}

// sandboxLeafHelp is an operation's --help body: its path, effect markers
// and parameters, from reflect alone.
func sandboxLeafHelp(op string, rawBody json.RawMessage, params []reflectedParam) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Calls %s on the connected BDP service (bd call %s).\n", op, op)
	if markers := sandboxEffectMarkers(rawBody); markers != "" {
		fmt.Fprintf(&b, "\nEffects: %s\n", markers)
	}
	if len(params) == 0 {
		b.WriteString("\nParameters: none\n")
		return b.String()
	}
	b.WriteString("\nParameters:\n")
	for _, p := range params {
		req := ""
		if p.Required {
			req = ", required"
		}
		fmt.Fprintf(&b, "  %s  %s%s\n", p.Name, sandboxTypeString(p.Type), req)
	}
	return b.String()
}

// sandboxEffectMarkers is the boolean members of an operation body (safe,
// idempotent, pure, …) that are true, in name order: reflect includes a
// marker only when it is known.
func sandboxEffectMarkers(rawBody json.RawMessage) string {
	var members map[string]json.RawMessage
	if json.Unmarshal(rawBody, &members) != nil {
		return ""
	}
	var on []string
	for name, v := range members {
		var flag bool
		if json.Unmarshal(v, &flag) == nil && flag {
			on = append(on, name)
		}
	}
	sort.Strings(on)
	return strings.Join(on, ", ")
}

// sandboxTypeKind is a reflected type's kind, or "".
func sandboxTypeKind(t json.RawMessage) string {
	var k struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(t, &k)
	return k.Kind
}

// sandboxTypeString renders a reflected type for help: its kind, and for
// the kinds that carry one, what they are about.
func sandboxTypeString(t json.RawMessage) string {
	var ty struct {
		Kind    string          `json:"kind"`
		Element json.RawMessage `json:"element"`
		Value   json.RawMessage `json:"value"`
		Text    string          `json:"text"`
	}
	if json.Unmarshal(t, &ty) != nil || ty.Kind == "" {
		return "(untyped)"
	}
	switch {
	case ty.Kind == "array" && len(ty.Element) > 0:
		return "array of " + sandboxTypeString(ty.Element)
	case ty.Kind == "literal" && len(ty.Value) > 0:
		return "literal " + string(ty.Value)
	case ty.Kind == "json-schema" && ty.Text != "":
		return "json-schema " + ty.Text
	}
	return ty.Kind
}
