package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/ui"
)

// bd asbuilt: an experiment in building bd's command tree from a BDP
// service's reflection (gastownhall/bdp#653), with no metadata beyond what
// reflect returns. The tree is binding-rooted, `bd <binding> <memberName
// segments…>`: a binding is a client-side name for a package authority, and
// asbuilt is the binding for bd's own v0 operations. It is built only when
// argv reaches `asbuilt`, from one call to sys/packages/stdlib/reflect, and
// is thrown away when the command ends: every other command pays nothing,
// and nothing outside this node changes.

// reflectOp is the operation that lists a service's package members.
const reflectOp = wire.StdlibCallPrefix + "reflect"

// binding is a client-side name for a package authority: the command a
// package's members mount under, and the prefix that turns a member name
// into the operation path it is called at: /sys/packages/<binding>/, the
// address stdlib.lumen#reflect gives a member (gastownhall/bdp#727). Reflect
// does not carry the address, so the prefix stays a client-side table.
type binding struct {
	// Name is the command the authority's members mount under.
	Name string
	// Authority is the package authority's id; a member matches on id
	// alone, whatever its rev.
	Authority string
	// CallPrefix is prepended to a member name to call it.
	CallPrefix string
	// Short describes the binding in help.
	Short string
}

// bindings is the client-side binding table. Each row is mounted as a
// command (bd asbuilt, bd stdlib). A member mounts under its authority's
// binding; only CLI metadata could mount it elsewhere, and reflect carries
// none yet, so stdlib's own reflect is bd stdlib reflect.
var bindings = []binding{
	{
		Name:       "asbuilt",
		Authority:  "https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml",
		CallPrefix: wire.AsbuiltCallPrefix,
		Short:      "bd's as-built v0 operations, tunneled through BDP call",
	},
	{
		Name:       "stdlib",
		Authority:  "https://github.com/gastownhall/bdp/blob/main/specs/src/packs/stdlib/stdlib.lumen",
		CallPrefix: wire.StdlibCallPrefix,
		Short:      "The BDP standard library",
	},
}

// bindingNamed is the binding table's row for name.
func bindingNamed(name string) (binding, bool) {
	for _, b := range bindings {
		if b.Name == name {
			return b, true
		}
	}
	return binding{}, false
}

var asbuiltCmd = bindingCommand("asbuilt",
	"Experimental: bd's as-built v0 operations, as commands built from the service's reflection",
	`Experimental: bd's as-built v0 operations on the BDP service this workspace
is connected to (bd connect <url> --protocol bdp), as a command tree built
from the service's own reflection (sys/packages/stdlib/reflect), with no
other metadata.

asbuilt is a binding: a client-side name for the package authority of bd's
v0 operations. Each member's name is a command under it, and running one
calls sys/packages/asbuilt/<memberName>: bd asbuilt getIssue calls
sys/packages/asbuilt/getIssue. A member name with "/" in it nests a
command per segment. Command names match in any case (getissue, getIssue);
help lists them as the service spells them.

Each parameter is a flag, --<name> <value>, sent as a string; an array
parameter is a repeatable flag, sent as an array of strings.
A required parameter can also be given positionally, in declaration order.
Running an operation is bd call <operation> with those arguments: the same
output and the same exit status.

The tree is read from the service every time; nothing is cached. A service
that takes no calls or has no reflection has no tree, and bd asbuilt exits as
bd call would on that answer (3 for capability-not-supported).
bd stdlib reflect prints the reflection itself.

Examples:
  bd asbuilt --help
  bd asbuilt getissue bd-a1b
`)

var stdlibCmd = bindingCommand("stdlib",
	"Experimental: the BDP standard library's operations, as commands built from the service's reflection",
	`Experimental: the BDP standard library's operations on the BDP service this
workspace is connected to (bd connect <url> --protocol bdp), as a command
tree built from the service's own reflection (sys/packages/stdlib/reflect),
with no other metadata.

stdlib is a binding: a client-side name for the standard library's package
authority. Each member's name is a command under it, and running one calls
sys/packages/stdlib/<memberName>: bd stdlib reflect calls
sys/packages/stdlib/reflect. Parameters, positionals, case matching and
exit status are as for bd asbuilt.

reflect lists a service's package members:
  --memberType  only members of this kind: operation, type or channel
  --authority   only members of the package this authority URL names

Examples:
  bd stdlib --help
  bd stdlib reflect --memberType operation
  bd stdlib reflect --memberType operation --authority https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml
`)

// bindingCommand is the command for the binding named name: it reads the
// service's reflection for that binding's authority, builds the tree, and
// runs args against it.
func bindingCommand(name, short, long string) *cobra.Command {
	return &cobra.Command{
		Use:     name + " [<operation>...] [args] [--<parameter> <value>...]",
		GroupID: "advanced",
		Short:   short,
		Long:    long,
		// The tree below this node exists only once reflect answers, so the
		// flags and arguments are the built tree's to parse, --help included.
		DisableFlagParsing: true,
		SilenceUsage:       true,
		SilenceErrors:      true,
		Annotations:        map[string]string{skipStoreAnnotation: "1"},
		RunE: func(cmd *cobra.Command, args []string) error {
			evt := metrics.NewCommandEvent(name)
			defer func() {
				if c := metrics.Global(); c != nil {
					c.CloseEventAndAdd(evt)
				}
			}()

			c, err := dialCaller()
			if err != nil {
				return err
			}
			b, _ := bindingNamed(name)
			members, err := c.reflectOperations(b, "bd "+name)
			if err != nil {
				return err
			}
			root := buildBindingTree(b, members, c.run)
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
}

func init() {
	rootCmd.AddCommand(asbuiltCmd, stdlibCmd)
}

// reflectedMember is one item of a reflect answer: a bare PackageMember
// body (gastownhall/bdp#653). Items carry no type discriminator; reflect is
// asked for memberType "operation", so every item is an Operation.
type reflectedMember struct {
	PackageAuthority struct {
		Scope string `json:"scope"`
		ID    string `json:"id"`
		Rev   string `json:"rev"`
	} `json:"packageAuthority"`
	MemberName string `json:"memberName"`
	Signature  struct {
		Parameters []reflectedParam `json:"parameters"`
		Async      string           `json:"async"`
	} `json:"signature"`
	// raw is the whole body, for the effect markers (safe, pure, …).
	raw json.RawMessage
}

func (m *reflectedMember) UnmarshalJSON(b []byte) error {
	type plain reflectedMember
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*m = reflectedMember(p)
	m.raw = append(json.RawMessage(nil), b...)
	return nil
}

type reflectedParam struct {
	Name     string          `json:"name"`
	Type     json.RawMessage `json:"type"`
	Required bool            `json:"required"`
}

// reflectOperations asks the service for b's operations. A service that has
// no reflect, or takes no calls, is reported here, as is a reflect that
// answers anything but a list; each exits as bd call would (bdp-cli.md §10),
// or 1 for a value that is not a list. who names the command, for that
// report.
func (c *caller) reflectOperations(b binding, who string) ([]reflectedMember, error) {
	res, err := c.call(reflectOp, []wire.CallArgument{
		{Name: "memberType", Value: "operation"},
		{Name: "authority", Value: b.Authority},
	})
	if err != nil {
		return nil, err
	}
	if res.Outcome == nil && res.NotOffered {
		fmt.Fprintf(os.Stderr, "Error: the BDP service at %s has no %s (or takes no calls), so %s has no operations to show (%d%s)\n",
			c.serverURL, reflectOp, who, res.Status, problemSummary(res.Problem))
		return nil, &exitError{Code: bdpProblemExit(res.Status, res.Problem)}
	}
	if res.Kind != "success" {
		// Say what reflect answered, exactly as bd call would. A canceled
		// reflect exits 0 as bd call's does, but there is no tree to run.
		if err := reportCallResult(reflectOp, c.serverURL, res, c.mode); err != nil {
			return nil, err
		}
		return nil, &exitError{Code: 0}
	}
	var o struct {
		Value []reflectedMember `json:"value"`
	}
	if err := json.Unmarshal(res.Outcome, &o); err != nil {
		return nil, HandleError("%s at %s answered a value that is not a list of package members: %v", reflectOp, c.serverURL, err)
	}
	return o.Value, nil
}

// asbuiltRunner runs one operation: bd call's own path in production, a
// recorder in tests.
type asbuiltRunner func(op string, args []wire.CallArgument) error

// bindingAnnotation, on a built tree's root, names the binding command it
// holds (cobra adds its own help command beside it once it has run).
const bindingAnnotation = "bd.binding"

// buildBindingTree is the command tree for b's members: a root `bd`
// holding the binding's command, under which each member name's segments are
// nested commands and each member is a leaf called at b.CallPrefix +
// memberName. Members of another authority, and members with no name, are
// skipped.
func buildBindingTree(b binding, members []reflectedMember, run asbuiltRunner) *cobra.Command {
	root := &cobra.Command{Use: "bd", SilenceErrors: true, SilenceUsage: true, Annotations: map[string]string{bindingAnnotation: b.Name}}
	root.CompletionOptions.DisableDefaultCmd = true
	top := asbuiltGroup(b.Name, "")
	top.Short = b.Short
	top.PersistentFlags().BoolVar(&jsonOutput, "json", jsonOutput, "Output in JSON format")
	// bd's own --readonly, like --json, reaches this tree unparsed (the
	// binding command takes its arguments raw); caller.call enforces it.
	top.PersistentFlags().BoolVar(&readonlyMode, "readonly", readonlyMode, "Read-only mode: block write operations (for worker sandboxes)")
	root.AddCommand(top)

	seen := map[string]bool{}
	for _, m := range members {
		if m.PackageAuthority.ID != b.Authority {
			continue
		}
		name, err := wire.NormalizeCallOp(m.MemberName)
		if err != nil {
			continue
		}
		// A member reflected twice is one operation: mounting it again would
		// define its flags a second time. A name holding a rune that acts on
		// the terminal (ui.SanitizeForTerminal would change it) cannot be
		// typed as a command, and help would print it: it is not mounted.
		if seen[name] || ui.SanitizeForTerminal(name) != name {
			continue
		}
		seen[name] = true
		segs := strings.Split(name, "/")
		node := top
		for i, seg := range segs[:len(segs)-1] {
			node = asbuiltChild(node, seg, strings.Join(segs[:i+1], "/"))
		}
		addAsbuiltLeaf(node, segs[len(segs)-1], b.CallPrefix+name, m.raw, m.Signature.Parameters, run)
	}
	return root
}

// executeAsbuiltTree runs `bd <binding> <args>` against a built tree.
// Operation names are wire ids (getIssue) and a user types getissue, so
// command names match in any case; only this throwaway tree is parsed while
// that switch is on.
func executeAsbuiltTree(root *cobra.Command, args []string) error {
	root.SetArgs(append([]string{root.Annotations[bindingAnnotation]}, args...))
	prev := cobra.EnableCaseInsensitive
	cobra.EnableCaseInsensitive = true
	defer func() { cobra.EnableCaseInsensitive = prev }()
	return root.Execute()
}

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
var asbuiltReservedFlags = map[string]bool{"help": true, "json": true, "readonly": true}

// addAsbuiltLeaf makes op callable as parent's child named seg. If seg is
// already a group (another operation's path runs through it), the group
// itself becomes runnable too.
func addAsbuiltLeaf(parent *cobra.Command, seg, op string, rawBody json.RawMessage, params []reflectedParam, run asbuiltRunner) {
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
		// A parameter whose name holds a rune that acts on the terminal is
		// not a flag anyone can type, and help would print it.
		if p.Name == "" || ui.SanitizeForTerminal(p.Name) != p.Name {
			continue
		}
		fv := flagValue{param: p, flag: p.Name, array: asbuiltTypeKind(p.Type) == "array"}
		// The reflection is the service's: a parameter whose name is taken
		// (a reserved flag, a repeated name, or a name like arg-help beside
		// help) is renamed until the name is free, since pflag panics on a
		// flag defined twice.
		for asbuiltReservedFlags[fv.flag] || leaf.Flags().Lookup(fv.flag) != nil {
			fv.flag = "arg-" + fv.flag
		}
		usage := ui.SanitizeForTerminal(asbuiltTypeString(p.Type))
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
	// The help is the service's reflection (names, types, effect markers):
	// nothing in it may act on the terminal.
	leaf.Long = ui.SanitizeForTerminal(asbuiltLeafHelp(op, rawBody, params))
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
				v, err := asbuiltArgValue(fv.param.Type, pos)
				if err != nil {
					return fmt.Errorf("%s: %w", fv.param.Name, err)
				}
				callArgs = append(callArgs, wire.CallArgument{Name: fv.param.Name, Value: v})
			case given && fv.array:
				v, err := asbuiltArrayValue(fv.param.Type, *fv.values)
				if err != nil {
					return fmt.Errorf("--%s: %w", fv.flag, err)
				}
				callArgs = append(callArgs, wire.CallArgument{Name: fv.param.Name, Value: v})
			case given:
				v, err := asbuiltArgValue(fv.param.Type, *fv.str)
				if err != nil {
					return fmt.Errorf("--%s: %w", fv.flag, err)
				}
				callArgs = append(callArgs, wire.CallArgument{Name: fv.param.Name, Value: v})
			case fv.param.Required:
				return fmt.Errorf("%s needs %s: give it as an argument or as --%s", op, fv.param.Name, fv.flag)
			}
		}
		return run(op, callArgs)
	}
}

// asbuiltArgValue is the call argument for a value typed on the command
// line, for a parameter of reflected type t. The CLI hands every value over
// as the string typed; here, where the parameter's type is known, it becomes
// the JSON value that type takes (gastownhall/bdp#684): a ref<T> (`ID` or
// `ID@REV`) the ResourceId object (wire.ParseRef), an integer, number or
// bool scalar a JSON number or boolean. A value that is not of its type is
// refused before anything is sent. Any other type keeps the string.
func asbuiltArgValue(t json.RawMessage, s string) (any, error) {
	if wire.IsRefType(t) {
		return wire.ParseRef(s)
	}
	switch asbuiltScalarOf(t) {
	case "integer":
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%q is not an integer", s)
		}
		return n, nil
	case "number":
		v := strings.TrimSpace(s)
		if _, err := strconv.ParseFloat(v, 64); err != nil || !json.Valid([]byte(v)) {
			return nil, fmt.Errorf("%q is not a number", s)
		}
		return json.Number(v), nil
	case "bool":
		b, err := strconv.ParseBool(strings.TrimSpace(s))
		if err != nil {
			return nil, fmt.Errorf("%q is not true or false", s)
		}
		return b, nil
	}
	return s, nil
}

// asbuiltScalarOf is the JSON scalar a reflected type takes: "integer",
// "number" or "bool", or "" for any other type. It reads Core's Scalar
// (`{"kind":"scalar","of":...}`) and a json-type whose inline schema is a
// bare scalar type (`{"type":"integer"}`), the form older services reflect.
func asbuiltScalarOf(t json.RawMessage) string {
	var ty struct {
		Kind       string `json:"kind"`
		Of         string `json:"of"`
		JSONSchema struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
		} `json:"jsonSchema"`
	}
	if json.Unmarshal(t, &ty) != nil {
		return ""
	}
	switch ty.Kind {
	case "scalar":
		switch ty.Of {
		case "integer", "number", "bool":
			return ty.Of
		}
	case "json-type":
		if ty.JSONSchema.Kind != "inline" {
			return ""
		}
		var schema struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(ty.JSONSchema.Text), &schema) != nil {
			return ""
		}
		switch schema.Type {
		case "integer", "number":
			return schema.Type
		case "boolean":
			return "bool"
		}
	}
	return ""
}

// asbuiltArrayValue is asbuiltArgValue for each element of an array
// parameter of reflected type t.
func asbuiltArrayValue(t json.RawMessage, values []string) (any, error) {
	var arr struct {
		Element json.RawMessage `json:"element"`
	}
	if json.Unmarshal(t, &arr) != nil || (!wire.IsRefType(arr.Element) && asbuiltScalarOf(arr.Element) == "") {
		return values, nil
	}
	out := make([]any, 0, len(values))
	for _, v := range values {
		e, err := asbuiltArgValue(arr.Element, v)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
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
		Kind    string            `json:"kind"`
		Element json.RawMessage   `json:"element"`
		Value   json.RawMessage   `json:"value"`
		Text    string            `json:"text"`
		Options []json.RawMessage `json:"options"`
	}
	if json.Unmarshal(t, &ty) != nil || ty.Kind == "" {
		return "(untyped)"
	}
	switch {
	case ty.Kind == "array" && len(ty.Element) > 0:
		return "array of " + asbuiltTypeString(ty.Element)
	case ty.Kind == "literal" && len(ty.Value) > 0:
		return "literal " + string(ty.Value)
	case ty.Kind == "union" && len(ty.Options) > 0:
		opts := make([]string, len(ty.Options))
		for i, o := range ty.Options {
			opts[i] = asbuiltTypeString(o)
		}
		return "one of " + strings.Join(opts, " | ")
	case ty.Kind == "ref":
		return "ref (ID or ID@REV)"
	case ty.Kind == "scalar" && asbuiltScalarOf(t) != "":
		return asbuiltScalarOf(t)
	case ty.Kind == "json-type":
		return asbuiltJSONTypeString(t)
	// The pre-RC4 arm (rc3.1 and older servers), which RC4's json-type replaced.
	case ty.Kind == "json-schema" && ty.Text != "":
		return "json-schema " + ty.Text
	}
	return ty.Kind
}

// asbuiltJSONTypeString renders BeadSchema's json-type arm (gastownhall/bdp#653):
// its id when it names one, else the schema itself, inline text or a URL.
func asbuiltJSONTypeString(t json.RawMessage) string {
	var jt struct {
		ID         string `json:"id"`
		JSONSchema struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
			URL  string `json:"url"`
		} `json:"jsonSchema"`
	}
	if json.Unmarshal(t, &jt) != nil {
		return "json-type"
	}
	switch {
	case jt.ID != "":
		return "json-type " + jt.ID
	case jt.JSONSchema.Kind == "inline" && jt.JSONSchema.Text != "":
		return "json-type " + jt.JSONSchema.Text
	case jt.JSONSchema.Kind == "url" && jt.JSONSchema.URL != "":
		return "json-type " + jt.JSONSchema.URL
	}
	return "json-type"
}
