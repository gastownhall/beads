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

// bd asbuilt: an experiment in building bd's command tree from a BDP
// service's reflection, with no metadata beyond what reflect returns. The
// tree is built only when argv reaches `asbuilt`, from one call to
// sys/stdlib/reflect, and is thrown away when the command ends: every other
// command pays nothing, and nothing outside this node changes.

// asbuiltReflectOp is the reflect operation the asbuilt tree is built from.
const asbuiltReflectOp = "sys/stdlib/reflect"

var asbuiltCmd = &cobra.Command{
	Use:     "asbuilt [<operation>...] [args] [--<parameter> <value>...]",
	GroupID: "advanced",
	Short:   "Experimental: the connected BDP service's operations, as commands built from its reflection",
	Long: `Experimental: the operations of the BDP service this workspace is connected
to (bd connect <url> --protocol bdp), as a command tree built from the
service's own reflection (sys/stdlib/reflect), with no other metadata.

bd's own as-built v0 operations, tunneled through BDP call, mount directly
under asbuilt: bd asbuilt getIssue calls v0/getIssue. Every other operation
path keeps its segments as nested commands: sys/stdlib/reflect is
bd asbuilt sys stdlib reflect. Command names match in any case
(getissue, getIssue); help lists them as the service spells them.

Each parameter is a flag, --<name> <value>, sent as a string; an array
parameter is a repeatable flag, sent as an array of strings.
A required parameter can also be given positionally, in declaration order.
Running an operation is bd call <operation> with those arguments: the same
output and the same exit status.

The tree is read from the service every time; nothing is cached. A service
that takes no calls or has no reflection has no tree, and bd asbuilt exits 3.

Examples:
  bd asbuilt --help
  bd asbuilt getissue bd-a1b
  bd asbuilt sys stdlib reflect --member-type operation
`,
	// The tree below this node exists only once reflect answers, so the
	// flags and arguments are the built tree's to parse, --help included.
	DisableFlagParsing: true,
	SilenceUsage:       true,
	SilenceErrors:      true,
	Annotations:        map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("asbuilt")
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
		root := buildAsbuiltTree(ops, c.run)
		root.SetOut(cmd.OutOrStdout())
		root.SetErr(cmd.ErrOrStderr())
		if err := executeAsbuiltTree(root, args); err != nil {
			if isReportedExit(err) {
				return err
			}
			return HandleError("%v", err)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(asbuiltCmd)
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
	res, err := c.call(asbuiltReflectOp, []wire.CallArgument{{Name: "member-type", Value: "operation"}})
	if err != nil {
		return nil, err
	}
	if res.Outcome == nil && res.NotOffered {
		fmt.Fprintf(os.Stderr, "Error: the BDP service at %s has no %s (or takes no calls), so bd asbuilt has no operations to show (%d%s)\n",
			c.serverURL, asbuiltReflectOp, res.Status, problemSummary(res.Problem))
		return nil, &exitError{Code: callExitNotOffered}
	}
	if res.Kind != "success" {
		// Say what reflect answered, exactly as bd call would.
		return nil, reportCallResult(asbuiltReflectOp, c.serverURL, res)
	}
	var o struct {
		Value []reflectedOp `json:"value"`
	}
	if err := json.Unmarshal(res.Outcome, &o); err != nil {
		return nil, HandleError("%s at %s answered a value that is not a list of operations: %v", asbuiltReflectOp, c.serverURL, err)
	}
	return o.Value, nil
}

// asbuiltRunner runs one operation: bd call's own path in production, a
// recorder in tests.
type asbuiltRunner func(op string, args []wire.CallArgument) error

// buildAsbuiltTree is the command tree for ops: a root `bd` holding
// `asbuilt`, under which each operation path's segments are nested commands
// and each operation is a leaf. Items that are not core/operation, or have
// no id, are skipped; an item whose body cannot be read is a leaf with no
// parameters.
func buildAsbuiltTree(ops []reflectedOp, run asbuiltRunner) *cobra.Command {
	root := &cobra.Command{Use: "bd", SilenceErrors: true, SilenceUsage: true}
	root.CompletionOptions.DisableDefaultCmd = true
	asbuilt := asbuiltGroup("asbuilt", "")
	asbuilt.Short = "The connected BDP service's operations; bd's as-built v0 operations, tunneled through BDP call, mount directly here"
	asbuilt.PersistentFlags().BoolVar(&jsonOutput, "json", jsonOutput, "Output in JSON format")
	root.AddCommand(asbuilt)

	for _, item := range ops {
		if item.Type != "" && item.Type != "core/operation" {
			continue
		}
		path, err := wire.NormalizeCallOp(item.ID.ID)
		if err != nil {
			continue
		}
		segs := strings.Split(path, "/")
		shown := segs
		if len(segs) > 1 && asbuiltMountedDirectly[segs[0]] {
			shown = segs[1:]
		}
		node := asbuilt
		for i, seg := range shown[:len(shown)-1] {
			node = asbuiltChild(node, seg, strings.Join(segs[:len(segs)-len(shown)+i+1], "/"))
		}
		var body reflectedOperation
		_ = json.Unmarshal(item.Body, &body)
		addAsbuiltLeaf(node, shown[len(shown)-1], path, item.Body, body, run)
	}
	return root
}

// executeAsbuiltTree runs `bd asbuilt <args>` against a built tree.
// Operation names are wire ids (getIssue) and a user types getissue, so
// command names match in any case; only this throwaway tree is parsed while
// that switch is on.
func executeAsbuiltTree(root *cobra.Command, args []string) error {
	root.SetArgs(append([]string{"asbuilt"}, args...))
	prev := cobra.EnableCaseInsensitive
	cobra.EnableCaseInsensitive = true
	defer func() { cobra.EnableCaseInsensitive = prev }()
	return root.Execute()
}

// asbuiltMountedDirectly names the first path segments whose operations
// mount straight under asbuilt, without a command for the segment: v0/getIssue
// is bd asbuilt getIssue. Display only: the operation id, its call path and
// the wire keep the segment.
var asbuiltMountedDirectly = map[string]bool{"v0": true}

// asbuiltGroup is a command that only holds others: run bare, it shows its
// help; given anything else, cobra says the command is unknown.
func asbuiltGroup(name, prefix string) *cobra.Command {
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

// asbuiltChild is parent's child command named seg, made a group if there
// is none yet.
func asbuiltChild(parent *cobra.Command, seg, prefix string) *cobra.Command {
	for _, c := range parent.Commands() {
		if c.Name() == seg {
			return c
		}
	}
	child := asbuiltGroup(seg, prefix)
	parent.AddCommand(child)
	return child
}

// asbuiltReservedFlags are flag names the tree itself defines.
var asbuiltReservedFlags = map[string]bool{"help": true, "json": true}

// addAsbuiltLeaf makes op callable as parent's child named seg. If seg is
// already a group (another operation's path runs through it), the group
// itself becomes runnable too.
func addAsbuiltLeaf(parent *cobra.Command, seg, op string, rawBody json.RawMessage, body reflectedOperation, run asbuiltRunner) {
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
		fv := flagValue{param: p, flag: p.Name, array: asbuiltTypeKind(p.Type) == "array"}
		if asbuiltReservedFlags[fv.flag] || leaf.Flags().Lookup(fv.flag) != nil {
			fv.flag = "arg-" + p.Name
		}
		usage := asbuiltTypeString(p.Type)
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
	leaf.Long = asbuiltLeafHelp(op, rawBody, params)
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

// asbuiltLeafHelp is an operation's --help body: its path, effect markers
// and parameters, from reflect alone.
func asbuiltLeafHelp(op string, rawBody json.RawMessage, params []reflectedParam) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Calls %s on the connected BDP service (bd call %s).\n", op, op)
	if markers := asbuiltEffectMarkers(rawBody); markers != "" {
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
		fmt.Fprintf(&b, "  %s  %s%s\n", p.Name, asbuiltTypeString(p.Type), req)
	}
	return b.String()
}

// asbuiltEffectMarkers is the boolean members of an operation body (safe,
// idempotent, pure, …) that are true, in name order: reflect includes a
// marker only when it is known.
func asbuiltEffectMarkers(rawBody json.RawMessage) string {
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

// asbuiltTypeKind is a reflected type's kind, or "".
func asbuiltTypeKind(t json.RawMessage) string {
	var k struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(t, &k)
	return k.Kind
}

// asbuiltTypeString renders a reflected type for help: its kind, and for
// the kinds that carry one, what they are about.
func asbuiltTypeString(t json.RawMessage) string {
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
		return "array of " + asbuiltTypeString(ty.Element)
	case ty.Kind == "literal" && len(ty.Value) > 0:
		return "literal " + string(ty.Value)
	case ty.Kind == "json-schema" && ty.Text != "":
		return "json-schema " + ty.Text
	}
	return ty.Kind
}
