package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/ui"
)

// The local CLI overlay covers client options as well as wire parameters.
// Carry the native value bindings for custom parsers (e.g. repeated --status)
// and flags backed by command variables, but keep Cobra's parser, name lookup,
// Changed bits and annotations separate from the ordinary command tree.
//
//go:embed asdesired.parameters.json
var desiredParameterJSON []byte

// Paths observed by the v0 connect matrix, classified by the most extensive
// request in any of their cases. The documented group only opens the store
// according to the fixture. It is outside the runnable matrix.
//
//go:embed asdesired.v0.json
var desiredV0JSON []byte

type desiredParameter struct {
	Name, Short, Type, Default, Implicit, Usage string
	Annotations                                 map[string][]string
}

func mountDesiredParameters(top *cobra.Command) error {
	var paths map[string][]desiredParameter
	if err := json.Unmarshal(desiredParameterJSON, &paths); err != nil {
		return err
	}

	for path, params := range paths {
		words := strings.Fields(path)
		native, rest, err := rootCmd.Find(words)
		if err != nil || len(rest) != 0 {
			return fmt.Errorf("missing native command %q", path)
		}
		leaf, rest, err := top.Find(words)
		if err != nil || len(rest) != 0 || leaf == top || !leaf.Runnable() {
			return fmt.Errorf("missing projection for %q", path)
		}

		old := leaf.Flags()
		leaf.ResetFlags()
		for _, p := range params {
			f := native.LocalFlags().Lookup(p.Name)
			if f == nil || f.Value.Type() != p.Type {
				return fmt.Errorf("%s --%s: expected %s binding", path, p.Name, p.Type)
			}
			binding := f.Value
			if prev := old.Lookup(p.Name); path != "remember" && prev != nil && prev.Value.Type() == p.Type && prev.DefValue == p.Default {
				binding = prev.Value
			}
			leaf.Flags().AddFlag(&pflag.Flag{Name: p.Name, Shorthand: p.Short, Usage: p.Usage, Value: binding, DefValue: p.Default, NoOptDefVal: p.Implicit, Annotations: p.Annotations})
		}
		leaf.Short = native.Short

		switch path {
		case "count", "status", "types", "comment", "comments", "comments add", "dep add", "dep", "link", "remember", "label remove":
			original := leaf.RunE
			arity := leaf.Args
			leaf.Args = func(cmd *cobra.Command, argv []string) error {
				if _, ok := asdesiredTarget(); ok && native.Args != nil {
					return native.Args(cmd, argv)
				}
				if arity != nil {
					return arity(cmd, argv)
				}
				return nil
			}
			leaf.RunE = func(cmd *cobra.Command, argv []string) error {
				if _, ok := asdesiredTarget(); ok && native.RunE != nil && (path != "dep" || cmd.Flags().Changed("blocks")) {
					return native.RunE(cmd, argv)
				}
				for _, p := range params {
					if cmd.Flags().Changed(p.Name) && old.Lookup(p.Name) == nil {
						return fmt.Errorf("--%s requires a connected BDP workspace", p.Name)
					}
				}
				return original(cmd, argv)
			}
		}
	}
	// Walk the actual command tree on each build. The parameter overlay
	// identifies executable projections, never the universe of commands.
	top.SetUsageTemplate(strings.ReplaceAll(top.UsageTemplate(), "{{.UseLine}}", "bd {{.UseLine}}"))
	rootCmd.InitDefaultHelpCmd()
	registerHelpAllFlag()
	rootCmd.InitDefaultCompletionCmd()
	var mount func(*cobra.Command, *cobra.Command, string)
	mount = func(native, parent *cobra.Command, prefix string) {
		for _, child := range native.Commands() {
			if native == rootCmd && child.Name() == "reflected" {
				continue
			}
			path := strings.TrimSpace(prefix + " " + child.Name())
			leaf := asbuiltChild(parent, child.Name(), path)
			leaf.Aliases = append([]string(nil), child.Aliases...)
			leaf.Hidden = child.Hidden
			leaf.Use = child.Use
			if _, ok := paths[path]; !ok {
				leaf.Short = child.Short
				leaf.Args = cobra.ArbitraryArgs

				if path == "help" {
					top.SetHelpCommand(leaf)
					leaf.RunE = func(cmd *cobra.Command, argv []string) error {
						if len(argv) == 0 {
							return top.Help()
						}
						target, rest, err := top.Find(argv)
						if err != nil || len(rest) != 0 {
							return fmt.Errorf("unknown reflected command %q", strings.Join(argv, " "))
						}
						return target.Help()
					}
				} else if child.Runnable() {
					leaf.Annotations = map[string]string{"bd:unavailable": "true"}
					leaf.Short = "[unavailable] " + child.Short
					leaf.Long = child.Short + "\n\nThis command has no reflected implementation."
					leaf.RunE = func(_ *cobra.Command, _ []string) error {
						return fmt.Errorf("bd reflected %s is not implemented", path)
					}
				} else {
					leaf.RunE = nil
				}
				// Copy only declarations. Even a custom native Value.Set must not
				// run for an unavailable command.
				child.LocalFlags().VisitAll(func(f *pflag.Flag) {
					if f.Name == "help" || f.Hidden || f.Deprecated != "" || leaf.Flags().Lookup(f.Name) != nil {
						return
					}
					stub := *f
					stub.Changed = false
					stub.Value = unavailableValue{kind: f.Value.Type(), value: f.DefValue}
					leaf.Flags().AddFlag(&stub)
				})
			}
			mount(child, leaf, path)
		}
	}
	mount(rootCmd, top, "")
	top.SetHelpFunc(reflectedHelp(top, top.HelpFunc()))
	return nil
}

type unavailableValue struct{ kind, value string }

func (v unavailableValue) Type() string     { return v.kind }
func (v unavailableValue) String() string   { return v.value }
func (v unavailableValue) Set(string) error { return nil }

func reflectedInventory(top *cobra.Command) []httpapi.ReflectedCommand {
	var out []httpapi.ReflectedCommand
	var walk func(*cobra.Command, string)
	walk = func(cmd *cobra.Command, path string) {
		var parent, name string
		if i := strings.LastIndexByte(path, ' '); i >= 0 {
			parent, name = path[:i], path[i+1:]
		} else {
			parent, name = "", path
		}
		status := "projected"
		if !cmd.Runnable() {
			status = "group"
		} else if cmd.Annotations["bd:unavailable"] == "true" {
			status = "unavailable"
		}
		row := httpapi.ReflectedCommand{Path: path, Name: name, Mount: "/" + strings.ReplaceAll(parent, " ", "/"), Use: cmd.Use, About: strings.TrimPrefix(cmd.Short, "[unavailable] "), Aliases: cmd.Aliases, Hidden: cmd.Hidden, Status: status, Implemented: status == "projected", Runnable: cmd.Runnable(), Flags: []httpapi.ReflectedFlag{}}
		if cmd == top {
			row.Status = "group"
			row.Implemented = false
			row.Runnable = false
			row.About = "Reflected CLI"
			row.Use = "bd reflected"
		}
		cmd.LocalFlags().VisitAll(func(f *pflag.Flag) {
			if f.Hidden || f.Deprecated != "" || f.Name == "help" {
				return
			}
			flag := httpapi.ReflectedFlag{Name: f.Name, Type: f.Value.Type(), Short: f.Shorthand, Usage: f.Usage, Implicit: f.NoOptDefVal, Annotations: f.Annotations}
			// Never publish ambient settings or secrets from the serving process.
			if row.Implemented {
				flag.Default = f.DefValue
			}
			row.Flags = append(row.Flags, flag)
		})
		out = append(out, row)
		for _, c := range cmd.Commands() {
			walk(c, path+" "+c.Name())
		}
	}
	walk(top, "bd")
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func reflectedHelp(top *cobra.Command, inherited func(*cobra.Command, []string)) func(*cobra.Command, []string) {
	return func(cmd *cobra.Command, args []string) {
		if cmd != top {
			inherited(cmd, args)
			return
		}
		out := cmd.OutOrStdout()
		if top.Annotations["bd:live"] == "true" {
			fmt.Fprintln(out, "Commands discovered from the connected BDP service.")
		} else {
			fmt.Fprintln(out, "Commands projected from the local BDP catalog snapshot. Use bd reflected --help for the connected service.")
		}
		fmt.Fprintf(out, "\nUsage:\n  bd %s <command> [flags]\n", top.Name())
		rows := reflectedInventory(top)
		if top.Annotations["bd:live"] == "true" {
			for i := range rows {
				if rows[i].Path == "bd help" {
					rows[i].Status = "group"
				}
			}
		}
		for _, section := range []struct{ status, title string }{{"projected", "Available Commands"}, {"unavailable", "Unavailable in reflected"}, {"group", "Command Groups"}} {
			n := 0
			for _, row := range rows {
				if row.Path != "bd" && row.Status == section.status {
					n++
				}
			}
			fmt.Fprintf(out, "\n%s (%d paths):\n", section.title, n)
			for _, row := range rows {
				if row.Path != "bd" && row.Status == section.status {
					fmt.Fprintf(out, "  %-22s %s\n", strings.TrimPrefix(row.Path, "bd "), row.About)
				}
			}
		}
		fmt.Fprintln(out, "\nUse bd reflected <command> --help for flags. Global flags include --json and --readonly.")
	}
}

// Decode only the service contract. This path has no catalog lookup, native
// command registry, command-specific binders, or local execution fallback.
type liveMember struct {
	route      string
	localScope bool
	flags      map[string]string
	positions  map[string]int

	PackageAuthority struct{ ID string }
	MemberName       string
	Safe             bool
	Signature        struct {
		Parameters []reflectedParam
		Async      string
	}
	Metadata struct {
		Extern struct{ CLI httpapi.ReflectedCommand }
	}
}

type liveInvoke func(string, []wire.CallArgument, bool) (*wire.CallResult, error)

func liveReflectedTree() (*cobra.Command, error) {
	return liveOperationTree(false)
}

func liveOperationTree(qualified bool) (*cobra.Command, error) {
	t, ok := packageTarget()
	if !ok {
		return nil, fmt.Errorf("connect a workspace with bd connect --protocol bdp first")
	}
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return nil, err
	}
	if t.ExpectProjectID != "" {
		if _, err := conn.Handshake(rootCtx); err != nil {
			return nil, err
		}
	}
	res, err := conn.Call(rootCtx, reflectOp, nil)
	if err != nil {
		return nil, err
	}
	if res.Kind != "success" {
		return nil, fmt.Errorf("service refused stdlib/reflect (HTTP %d)", res.Status)
	}
	var outcome struct{ Value []json.RawMessage }
	if err := json.Unmarshal(res.Outcome, &outcome); err != nil {
		return nil, err
	}
	members, err := operationDeclarations(outcome.Value, qualified)
	if err != nil {
		return nil, err
	}
	tree, err := buildLiveTree(members, func(member string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
		actor := ""
		if !safe {
			if t.ExpectProjectID == "" && !t.V0NotOffered {
				return nil, fmt.Errorf("writes require a verified project")
			}
			if t.ExpectProjectID == "" {
				// Pure BDP scopes have no Beads project identity. Verify the
				// connected service before writing, as bd connect does.
				if _, err := conn.Discover(rootCtx); err != nil {
					return nil, err
				}
			}
			actor = currentActor()
			if actor == "" && !t.V0NotOffered {
				return nil, fmt.Errorf("writes require an actor (set BEADS_ACTOR)")
			}
		}
		return conn.CallAs(rootCtx, wire.PackagesPath+member, args, actor)
	})
	if err == nil && qualified {
		tree.Use = "package"
		tree.Annotations[cobra.CommandDisplayNameAnnotation] = "bd package"
	}
	return tree, err
}

var liveName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

func buildLiveTree(members []liveMember, invoke liveInvoke) (*cobra.Command, error) {
	top := asbuiltGroup("reflected", "bd")
	top.CompletionOptions.DisableDefaultCmd = true
	top.Annotations = map[string]string{"bd:live": "true", cobra.CommandDisplayNameAnnotation: "bd reflected"}
	top.SetHelpFunc(reflectedHelp(top, top.HelpFunc()))
	mode := "text"
	jsonMode, readOnly := jsonOutput, readonlyMode
	top.PersistentFlags().BoolVar(&jsonMode, "json", jsonMode, "Return the operation value as JSON")
	top.PersistentFlags().BoolVar(&readOnly, "readonly", readOnly, "Refuse calls not marked safe")
	top.PersistentFlags().StringVar(&mode, "output-mode", mode, "text, json, raw or markdown")
	seen := map[string]bool{}
	for _, m := range members {
		c := m.Metadata.Extern.CLI
		parts := strings.Split(m.MemberName, "/")
		if m.PackageAuthority.ID != httpapi.ReflectedCLIAuthority || parts[0] != "bd" || strings.Join(parts, " ") != c.Path || seen[m.MemberName] {
			return nil, fmt.Errorf("invalid or duplicate reflected member %q", m.MemberName)
		}
		seen[m.MemberName] = true
		if c.Status != "group" && c.Status != "unavailable" && c.Status != "projected" || c.Implemented != (c.Status == "projected") || c.Binding != "" && (!c.Runnable || !c.Implemented || m.Signature.Async != "no") {
			return nil, fmt.Errorf("inconsistent reflected member %q", m.MemberName)
		}
		if len(parts) == 1 {
			if c.Status != "group" {
				return nil, fmt.Errorf("invalid reflected root")
			}
			continue
		}
		leaf := top
		for index, part := range parts[1:] {
			if !liveName.MatchString(part) {
				return nil, fmt.Errorf("invalid command segment %q", part)
			}
			leaf = asbuiltChild(leaf, part, "")
			if index < len(parts)-2 && !seen[strings.Join(parts[:index+2], "/")] {
				leaf.RunE = nil
				leaf.Short = "Commands under " + strings.Join(parts[1:index+2], " ")
			}
		}
		leaf.Short = ui.SanitizeForTerminal(c.About)
		if m.MemberName == "bd/help" && c.Binding == "" {
			leaf.Annotations = map[string]string{"bd:client-help": "true"}
			top.SetHelpCommand(leaf)
			leaf.Args = cobra.ArbitraryArgs
			leaf.RunE = func(_ *cobra.Command, args []string) error {
				target, rest, err := top.Find(args)
				if err != nil || len(rest) != 0 {
					return fmt.Errorf("unknown reflected command %q", strings.Join(args, " "))
				}
				return target.Help()
			}
			continue
		}
		if c.Status == "group" {
			leaf.RunE = nil
			continue
		}
		if c.Binding == "" {
			leaf.Annotations = map[string]string{"bd:unavailable": "true"}
			leaf.Long = leaf.Short + "\n\nNo server binding (no reflected implementation)."
			leaf.Args = cobra.ArbitraryArgs
			leaf.RunE = func(*cobra.Command, []string) error {
				return fmt.Errorf("%s is not implemented by the connected service", m.MemberName)
			}
			continue
		}
		route := m.route
		if route == "" {
			route = m.MemberName
		}
		leaf.Long = leaf.Short + "\n\nBDP member: " + route
		bind, err := liveParameters(leaf, m)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.MemberName, err)
		}
		leaf.RunE = func(cmd *cobra.Command, argv []string) error {
			if !m.Safe && (readOnly || readonlyMode) {
				return fmt.Errorf("read-only mode refuses %s", m.MemberName)
			}
			format := mode
			if jsonMode {
				format = "json"
			}
			switch format {
			case "text", "raw", "json", "markdown":
			default:
				return fmt.Errorf("unknown output mode %q", format)
			}
			args, err := bind(argv)
			if err != nil {
				return err
			}
			if m.localScope {
				args = append([]wire.CallArgument{arg("scope", nil)}, args...)
			}
			res, err := invoke(route, args, m.Safe)
			if err != nil {
				return err
			}
			if res.Kind != "success" {
				return reportCallResult(m.MemberName, "connected service", res, format)
			}
			var outcome struct{ Value json.RawMessage }
			if err := json.Unmarshal(res.Outcome, &outcome); err != nil {
				return err
			}
			if len(outcome.Value) == 0 {
				return fmt.Errorf("%s returned no value", m.MemberName)
			}
			if format == "text" && outcome.Value[0] == '[' {
				var items []json.RawMessage
				if err := json.Unmarshal(outcome.Value, &items); err != nil {
					return err
				}
				if len(items) > 0 {
					if bdpIsResource(items[0]) {
						page, _ := json.Marshal(map[string]any{"items": items})
						return bdpPrint(cmd.OutOrStdout(), format, page, true)
					}
					return bdpSanitized(cmd.OutOrStdout(), func(w io.Writer) error { return bdpPrintItemsTable(w, items) })
				}
			}
			if format == "text" && outcome.Value[0] == '{' {
				var page struct{ Items []json.RawMessage }
				if json.Unmarshal(outcome.Value, &page) == nil && page.Items != nil {
					return bdpPrint(cmd.OutOrStdout(), format, outcome.Value, true)
				}
				// Nested collections are hard to read as a single property line.
				var props map[string]json.RawMessage
				if json.Unmarshal(outcome.Value, &props) == nil {
					for _, val := range props {
						if len(val) > 2 && val[0] == '[' {
							format = "json"
							break
						}
					}
				}
			}
			return bdpPrint(cmd.OutOrStdout(), format, outcome.Value, false)
		}
	}
	if !seen["bd"] || len(seen) < 2 {
		return nil, fmt.Errorf("service did not advertise a reflected CLI tree")
	}
	return top, nil
}

// Resolve scalars, references and arrays from the inline JSON Schema.
// Structured parameters accept JSON. The server enforces the full schema.
type liveSchema struct {
	Type  string
	Ref   string                 `json:"$ref"`
	Defs  map[string]*liveSchema `json:"$defs"`
	Items *liveSchema
}

func liveKind(s *liveSchema, defs map[string]*liveSchema) string {
	for n := 0; s != nil && n <= len(defs); n++ {
		if s.Type == "ref" {
			return "ref"
		}
		if s.Ref == "" {
			return s.Type
		}
		if strings.HasSuffix(s.Ref, ".ref") || strings.HasSuffix(s.Ref, ".ResourceRef") {
			return "ref"
		}
		s = defs[strings.TrimPrefix(s.Ref, "#/$defs/")]
	}
	return ""
}

func liveValue(kind, value string) (any, error) {
	switch kind {
	case "string":
		return value, nil
	case "ref":
		if !strings.HasPrefix(strings.TrimSpace(value), "{") {
			return wire.ParseRef(value)
		}
	case "integer", "number", "boolean":
		typ, _ := json.Marshal(map[string]string{"kind": "scalar", "of": map[string]string{"integer": "integer", "number": "number", "boolean": "bool"}[kind]})
		return asbuiltArgValue(typ, value)
	}
	if !json.Valid([]byte(value)) {
		return nil, fmt.Errorf("expected JSON")
	}
	return json.RawMessage(value), nil
}

// Keep the schema type in generated help, including for repeated values.
// Binding happens after parsing so duplicate scalar options can be refused.
type liveFlag struct {
	label  string
	values []string
}

func (f *liveFlag) Type() string       { return f.label }
func (f *liveFlag) String() string     { return "" }
func (f *liveFlag) Set(s string) error { f.values = append(f.values, s); return nil }

func liveParameters(leaf *cobra.Command, m liveMember) (func([]string) ([]wire.CallArgument, error), error) {
	type input struct {
		param reflectedParam
		flag  *liveFlag
		kind  string
		array bool
		pos   int
		name  string
	}
	var inputs []input
	var positions []string
	for _, p := range m.Signature.Parameters {
		flag := m.flags[p.Name]
		if flag == "" {
			flag = p.Name
		}

		if ui.SanitizeForTerminal(p.Name) != p.Name || !liveName.MatchString(flag) || asbuiltReservedFlags[flag] || flag == "output-mode" || leaf.Flags().Lookup(flag) != nil {
			return nil, fmt.Errorf("invalid or duplicate parameter %q", p.Name)
		}
		var typ struct {
			Kind       string
			JSONSchema struct{ Text string }
		}
		var schema liveSchema
		if json.Unmarshal(p.Type, &typ) != nil || typ.Kind != "json-type" || json.Unmarshal([]byte(typ.JSONSchema.Text), &schema) != nil {
			return nil, fmt.Errorf("unsupported type for %s", p.Name)
		}
		kind := liveKind(&schema, schema.Defs)
		array := kind == "array"
		if array {
			kind = liveKind(schema.Items, schema.Defs)
		}
		i := input{param: p, kind: kind, array: array, pos: -1, name: flag}
		label := kind
		if label == "" || label == "object" {
			label = "JSON"
		}
		if !liveName.MatchString(label) {
			return nil, fmt.Errorf("invalid schema type for %s", p.Name)
		}
		if array {
			label = "[]" + label
		}
		i.flag = &liveFlag{label: label}
		usage := "Optional"
		if p.Required {
			usage = "Required"
		}
		if index, ok := m.positions[p.Name]; ok {
			if index < 0 || index >= len(m.Signature.Parameters) {
				return nil, fmt.Errorf("invalid position for %s", p.Name)
			}
			for len(positions) <= index {
				positions = append(positions, "")
			}
			if positions[index] != "" {
				return nil, fmt.Errorf("duplicate position %d", index)
			}
			i.pos = index
			positions[index] = "[" + p.Name + "]"
			if p.Required {
				positions[index] = "<" + p.Name + ">"
			}
		} else if p.Required && len(m.positions) == 0 {
			i.pos = len(positions)
			positions = append(positions, "<"+p.Name+">")
		}
		if array {
			usage += " (repeat or supply a JSON array)"
		}
		for _, f := range m.Metadata.Extern.CLI.Flags {
			if f.Name == p.Name && f.Usage != "" {
				usage += ". " + strings.ReplaceAll(ui.SanitizeForTerminal(f.Usage), string(rune(96)), "'")
				break
			}
		}
		leaf.Flags().Var(i.flag, flag, usage)
		if kind == "boolean" && !array {
			leaf.Flags().Lookup(flag).NoOptDefVal = "true"
		}
		inputs = append(inputs, i)
	}
	if len(positions) == 0 && m.route == "" {
		for j, in := range inputs {
			if strings.Contains(m.Metadata.Extern.CLI.Use, "["+in.name+"]") || in.kind == "ref" && strings.Contains(m.Metadata.Extern.CLI.Use, "[id") {
				inputs[j].pos = 0
				positions = append(positions, "["+in.name+"]")
				break
			}
		}
	}
	leaf.Use = strings.TrimSpace(leaf.Name() + " " + strings.Join(positions, " "))
	leaf.Args = cobra.MaximumNArgs(len(positions))
	return func(argv []string) ([]wire.CallArgument, error) {
		args := []wire.CallArgument{}
		for _, in := range inputs {
			values := in.flag.values
			if in.pos >= 0 && in.pos < len(argv) {
				if len(values) > 0 {
					return nil, fmt.Errorf("duplicate argument %s", in.name)
				}
				values = []string{argv[in.pos]}
			}
			if len(values) == 0 {
				if in.param.Required {
					return nil, fmt.Errorf("missing --%s", in.name)
				}
				continue
			}
			if !in.array && len(values) > 1 {
				return nil, fmt.Errorf("duplicate --%s", in.name)
			}
			var val any
			if in.array && len(values) == 1 && strings.HasPrefix(strings.TrimSpace(values[0]), "[") {
				if !json.Valid([]byte(values[0])) {
					return nil, fmt.Errorf("invalid JSON array for --%s", in.name)
				}
				val = json.RawMessage(values[0])
			} else {
				var items []any
				for _, v := range values {
					item, err := liveValue(in.kind, v)
					if err != nil {
						return nil, fmt.Errorf("--%s: %w", in.name, err)
					}
					items = append(items, item)
				}
				val = items[0]
				if in.array {
					val = items
				}
			}
			args = append(args, arg(in.param.Name, val))
		}
		return args, nil
	}, nil
}

// Whole operation beads carry their address in id, their signature in body,
// and CLI placement on the outer bead. Never infer the wire path from a CLI
// name. Older servers return bare CLI declarations under a separate authority.
func liveDeclarations(raw []json.RawMessage) ([]liveMember, error) {
	return operationDeclarations(raw, false)
}

func operationDeclarations(raw []json.RawMessage, qualified bool) ([]liveMember, error) {
	var rows []liveMember
	var ops []liveMember
	for _, data := range raw {
		var bead struct {
			ID          struct{ ID string }
			Type        string
			Implemented *bool
			Metadata    struct {
				Extern     struct{ CLI struct{ Name, Mount string } }
				Playground struct{ PreviewOnly bool }
			}
			Body struct {
				MemberName, About string
				Pure, Safe        bool
				Signature         struct {
					Parameters []struct {
						Name     string
						Required bool
						Type     json.RawMessage
						Metadata struct {
							Extern struct {
								CLI struct {
									Flag       string
									Positional *int
								}
							}
						}
					}
				}
			}
		}
		if err := json.Unmarshal(data, &bead); err != nil {
			return nil, err
		}
		if bead.ID.ID == "" {
			if qualified {
				continue
			}
			var m liveMember
			if err := json.Unmarshal(data, &m); err != nil {
				return nil, err
			}
			if m.PackageAuthority.ID == httpapi.ReflectedCLIAuthority {
				rows = append(rows, m)
			}
			continue
		}
		if bead.Type != "operation" {
			continue
		}
		route, ok := strings.CutPrefix(bead.ID.ID, wire.PackagesPath)
		if !ok {
			continue
		}
		for _, part := range strings.Split(route, "/") {
			if !liveName.MatchString(part) {
				return nil, fmt.Errorf("invalid operation address %q", route)
			}
		}
		cli := bead.Metadata.Extern.CLI
		name := cli.Name
		if name == "" {
			_, name, _ = strings.Cut(route, "/")
		}
		name = strings.ReplaceAll(strings.Trim(cli.Mount+"/"+name, "/"), "/", " ")
		if qualified {
			name = strings.ReplaceAll(route, "/", " ")
		}
		var m liveMember
		m.route = route
		m.PackageAuthority.ID = httpapi.ReflectedCLIAuthority
		m.MemberName = "bd/" + strings.ReplaceAll(name, " ", "/")
		m.Safe = bead.Body.Safe || bead.Body.Pure
		m.Signature.Async = "no"
		m.flags = map[string]string{}
		m.positions = map[string]int{}
		c := &m.Metadata.Extern.CLI
		c.Path = "bd " + name
		c.About = bead.Body.About
		c.Runnable = true
		c.Status = "projected"
		c.Implemented = true
		c.Binding = route
		if bead.Metadata.Playground.PreviewOnly || (bead.Implemented != nil && !*bead.Implemented) {
			c.Binding = ""
			c.Status = "unavailable"
			c.Implemented = false
		} else {
			for _, param := range bead.Body.Signature.Parameters {
				if param.Name == "scope" {
					m.localScope = true
					continue
				}
				hints := param.Metadata.Extern.CLI
				m.flags[param.Name] = hints.Flag
				if hints.Positional != nil {
					m.positions[param.Name] = *hints.Positional
				}
				schema, err := liveCoreSchema(param.Type)
				if err != nil {
					return nil, fmt.Errorf("%s %s: %w", route, param.Name, err)
				}
				typ, _ := json.Marshal(map[string]any{"kind": "json-type", "jsonSchema": map[string]string{"kind": "inline", "text": string(schema)}})
				m.Signature.Parameters = append(m.Signature.Parameters, reflectedParam{Name: param.Name, Type: typ, Required: param.Required})
			}
		}
		ops = append(ops, m)
	}
	if len(rows) > 0 {
		return rows, nil
	}
	if len(ops) == 0 {
		if qualified {
			return nil, fmt.Errorf("service returned no package operations")
		}
		return rows, nil
	}
	var root liveMember
	root.MemberName = "bd"
	root.PackageAuthority.ID = httpapi.ReflectedCLIAuthority
	root.Metadata.Extern.CLI = httpapi.ReflectedCommand{Path: "bd", Status: "group"}
	return append([]liveMember{root}, ops...), nil
}

func liveCoreSchema(data json.RawMessage) (json.RawMessage, error) {
	var typ struct {
		Kind, Of   string
		Element    json.RawMessage
		JSONSchema struct{ Text string }
	}
	if err := json.Unmarshal(data, &typ); err != nil {
		return nil, err
	}
	switch typ.Kind {
	case "ref":
		return json.RawMessage(`{"type":"ref"}`), nil
	case "scalar":
		if typ.Of == "bool" {
			typ.Of = "boolean"
		}
		return json.Marshal(map[string]string{"type": typ.Of})
	case "array":
		element, err := liveCoreSchema(typ.Element)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"type": "array", "items": element})
	case "json-type":
		if json.Valid([]byte(typ.JSONSchema.Text)) {
			return json.RawMessage(typ.JSONSchema.Text), nil
		}
	}
	return json.RawMessage(`{}`), nil
}
