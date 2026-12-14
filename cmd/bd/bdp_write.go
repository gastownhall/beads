package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// bd bdp create, put, update and delete: the BDP write primitives
// (core.lumen#create, #put, #patch, #delete), routed as bdp-cli.md §3 gives
// them. They are untyped: bd knows no pack, so --type names the type path and
// the properties are whatever the flags say (bdp-cli.md §6's typed
// per-property flags arrive with the packages, in stage 2).
//
// The write modifiers are §6's 5 + 5, over /body (properties) and /metadata:
//
//	--properties J          --metadata J           merge the object's keys in
//	--replace-properties J  --replace-metadata J   replace the sub-tree (update)
//	--set-property K=V      --set-metadata K=V     set one key (repeatable)
//	--unset-property K      --unset-metadata K     remove one key (update)
//	--patch-properties A    --patch-metadata A     an RFC 6902 patch, rebased (update)
//
// On create and put only the initializers apply (--properties, --set-*): they
// build the whole body. On update every modifier lowers to one root-addressed
// JSON Patch, with --expect-property / --expect-metadata prepended as `test`
// operations, and a raw --patch is the escape hatch, exclusive with the rest.

// bdpTree is one open sub-tree's modifiers.
type bdpTree struct {
	merge   string
	replace string
	set     []string
	unset   []string
	patch   string
	expect  []string
}

// bdpWriteFlags are one write command's flags.
type bdpWriteFlags struct {
	typ          string
	authority    string
	id           string
	idPrefix     string
	idemKey      string
	props        bdpTree
	meta         bdpTree
	rawPatch     string
	ifRevision   string
	ifAbsent     bool
	precondition string
	force        bool
	cascade      bool
	dryRun       bool
}

var (
	bdpCreateFlags bdpWriteFlags
	bdpPutFlags    bdpWriteFlags
	bdpUpdateFlags bdpWriteFlags
	bdpDeleteFlags bdpWriteFlags
)

const bdpValueHelp = "V is JSON when it parses as JSON (2, true, \"2\", [..], {..}), otherwise a string"

func (f *bdpWriteFlags) addInitializers(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.StringVar(&f.typ, "type", "", "the resource's type path, such as issue/task (required)")
	fl.StringVar(&f.authority, "authority", "", "the package the type belongs to, as a bare ref such as pkg/issue")
	fl.StringVar(&f.props.merge, "properties", "", "a JSON object whose keys are set in the body")
	fl.StringArrayVar(&f.props.set, "set-property", nil, "set one body key, K=V (repeatable); "+bdpValueHelp)
	fl.StringVar(&f.meta.merge, "metadata", "", "a JSON object whose keys are set in the metadata")
	fl.StringArrayVar(&f.meta.set, "set-metadata", nil, "set one metadata key, K=V (repeatable); "+bdpValueHelp)
}

func (f *bdpWriteFlags) addGuards(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.StringVar(&f.ifRevision, "if-revision", "", "write only if the resource is at this revision (If-Match)")
	fl.StringVar(&f.precondition, "precondition", "", "write only if the resource matches this filter, a JSON array of conditions")
}

var bdpCreateCmd = &cobra.Command{
	Use:   "create --type <type> [--properties <json>] [--set-property K=V ...]",
	Short: "create: a new resource (POST /-/create)",
	Long: `create: a new resource (BDP create, POST /-/create). The service picks
the id unless --id (exact) or --id-prefix (a fresh id under the prefix) asks
for one, and answers with the new resource's pinned ref.

The body is built from --properties and --set-property, the metadata from
--metadata and --set-metadata; a key set twice is refused.

Examples:
  bd bdp create --type note --set-property title=Hello --set-property pinned=true
  bd bdp create --type issue/task --id issues/demo/t-1 --properties '{"title":"Try BDP","priority":2}'`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := bdpReadonlyRefusal("bdp create"); err != nil {
			return err
		}
		f := &bdpCreateFlags
		mode, err := bdpOutputMode(cmd)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if f.id != "" && f.idPrefix != "" {
			return bdpLocalError("--id and --id-prefix: give one")
		}
		wb, err := f.writeBody()
		if err != nil {
			return bdpLocalError("%v", err)
		}
		switch {
		case f.id != "":
			if _, err := wire.ParsePathID(f.id); err != nil {
				return bdpLocalError("--id: %v", err)
			}
			wb["requestedId"] = map[string]string{"kind": "exact", "value": f.id}
		case f.idPrefix != "":
			wb["requestedId"] = map[string]string{"kind": "prefix", "value": f.idPrefix}
		}
		body, _ := json.Marshal(wb)
		conn, serverURL, err := dialBDPScope(bdpScopeFlag)
		if err != nil {
			return err
		}
		res, err := conn.Create(context.Background(), body, f.idemKey)
		return bdpReportWrite(mode, "create", serverURL, res, err)
	},
}

var bdpPutCmd = &cobra.Command{
	Use:   "put <id> --type <type> [--properties <json>] [--set-property K=V ...]",
	Short: "put: create or wholly replace the resource at an id (PUT /{id})",
	Long: `put: create or wholly replace the resource at a path id (BDP put,
PUT /{id}). put is a full-state write, not a merge: the body is exactly what
--properties and --set-property build, and a key left out is gone. To change
some keys and keep the rest, use update.

--if-revision writes only over that revision; --if-absent writes only if
nothing is there (create-if-absent); --precondition writes only if the
resource matches a filter.

Examples:
  bd bdp put notes/hello --type note --set-property title=Hello
  bd bdp put notes/hello --type note --properties '{"title":"Hi"}' --if-revision r3`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := bdpReadonlyRefusal("bdp put"); err != nil {
			return err
		}
		f := &bdpPutFlags
		mode, err := bdpOutputMode(cmd)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if f.ifAbsent && f.ifRevision != "" {
			return bdpLocalError("--if-absent and --if-revision: give one")
		}
		g, err := f.guards()
		if err != nil {
			return bdpLocalError("%v", err)
		}
		g.IfAbsent = f.ifAbsent
		wb, err := f.writeBody()
		if err != nil {
			return bdpLocalError("%v", err)
		}
		body, _ := json.Marshal(wb)
		if _, err := wire.ParsePathID(args[0]); err != nil {
			return bdpLocalError("%v", err)
		}
		conn, serverURL, err := dialBDPScope(bdpScopeFlag)
		if err != nil {
			return err
		}
		res, err := conn.Put(context.Background(), args[0], body, g)
		return bdpReportWrite(mode, "put", serverURL, res, err)
	},
}

var bdpUpdateCmd = &cobra.Command{
	Use:     "update <id> [modifiers]",
	Aliases: []string{"patch"},
	Short:   "update: change part of a resource (PATCH /{id})",
	Long: `update: change part of a resource (BDP patch, PATCH /{id}). Every
modifier lowers to one root-addressed JSON Patch:

  --properties J          --metadata J           set each of the object's keys
  --replace-properties J  --replace-metadata J   replace the whole sub-tree
  --set-property K=V      --set-metadata K=V     set one key (repeatable)
  --unset-property K      --unset-metadata K     remove one key (repeatable)
  --patch-properties A    --patch-metadata A     an RFC 6902 patch, its paths
                                                 rebased under /body or /metadata

Key modifiers compose, but a key touched twice is refused; --replace-* and
--patch-* are each exclusive with every other modifier on their sub-tree.
--patch is a raw, root-addressed patch (/body/..., /metadata/..., /type,
/authority), exclusive with all of them.

Guards: --if-revision (If-Match), --precondition (a filter), and
--expect-property K=V / --expect-metadata K=V, each a JSON Patch test
prepended to the patch, so the write is refused if the value differs.

Examples:
  bd bdp update notes/hello --set-property title=Hi --unset-property draft
  bd bdp update notes/hello --set-property status=closed --expect-property status=open
  bd bdp update notes/hello --patch '[{"op":"replace","path":"/type","value":"note/archived"}]'`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := bdpReadonlyRefusal("bdp update"); err != nil {
			return err
		}
		f := &bdpUpdateFlags
		mode, err := bdpOutputMode(cmd)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		g, err := f.guards()
		if err != nil {
			return bdpLocalError("%v", err)
		}
		patch, err := f.patchOps()
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if _, err := wire.ParsePathID(args[0]); err != nil {
			return bdpLocalError("%v", err)
		}
		conn, serverURL, err := dialBDPScope(bdpScopeFlag)
		if err != nil {
			return err
		}
		res, err := conn.Patch(context.Background(), args[0], patch, g)
		return bdpReportWrite(mode, "patch", serverURL, res, err)
	},
}

var bdpDeleteCmd = &cobra.Command{
	Use:   "delete <id> --force",
	Short: "delete: retire a resource (DELETE /{id})",
	Long: `delete: retire a resource (BDP delete, DELETE /{id}), minting its
tombstone revision. It needs --force, unless --dry-run asks only what a delete
would do. --cascade also retires the resources that structurally depend on it.

Examples:
  bd bdp delete notes/hello --dry-run
  bd bdp delete notes/hello --force --if-revision r4`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := bdpReadonlyRefusal("bdp delete"); err != nil {
			return err
		}
		f := &bdpDeleteFlags
		mode, err := bdpOutputMode(cmd)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if !f.force && !f.dryRun {
			return bdpLocalError("delete %s: pass --force to retire it (or --dry-run to see what a delete would do)", args[0])
		}
		g, err := f.guards()
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if _, err := wire.ParsePathID(args[0]); err != nil {
			return bdpLocalError("%v", err)
		}
		conn, serverURL, err := dialBDPScope(bdpScopeFlag)
		if err != nil {
			return err
		}
		res, err := conn.Delete(context.Background(), args[0], g, wire.DeleteOptions{Cascade: f.cascade, DryRun: f.dryRun})
		return bdpReportWrite(mode, "delete", serverURL, res, err)
	},
}

func init() {
	for _, c := range []*cobra.Command{bdpCreateCmd, bdpPutCmd, bdpUpdateCmd, bdpDeleteCmd} {
		c.SilenceUsage = true
		c.SilenceErrors = true
		c.Annotations = map[string]string{skipStoreAnnotation: "1"}
		bdpCmd.AddCommand(c)
	}

	bdpCreateFlags.addInitializers(bdpCreateCmd)
	bdpCreateCmd.Flags().StringVar(&bdpCreateFlags.id, "id", "", "ask for this exact path id")
	bdpCreateCmd.Flags().StringVar(&bdpCreateFlags.idPrefix, "id-prefix", "", "ask for a fresh id under this prefix")
	bdpCreateCmd.Flags().StringVar(&bdpCreateFlags.idemKey, "idempotency-key", "", "a key that makes a repeat of this create return the first one's answer")

	bdpPutFlags.addInitializers(bdpPutCmd)
	bdpPutFlags.addGuards(bdpPutCmd)
	bdpPutCmd.Flags().BoolVar(&bdpPutFlags.ifAbsent, "if-absent", false, "write only if nothing is at the id (If-None-Match: *)")

	u := bdpUpdateCmd.Flags()
	f := &bdpUpdateFlags
	u.StringVar(&f.props.merge, "properties", "", "set each key of this JSON object in the body")
	u.StringVar(&f.props.replace, "replace-properties", "", "replace the whole body with this JSON object")
	u.StringArrayVar(&f.props.set, "set-property", nil, "set one body key, K=V (repeatable); "+bdpValueHelp)
	u.StringArrayVar(&f.props.unset, "unset-property", nil, "remove one body key (repeatable)")
	u.StringVar(&f.props.patch, "patch-properties", "", "an RFC 6902 patch whose paths are under /body")
	u.StringArrayVar(&f.props.expect, "expect-property", nil, "refuse the write unless body key K is V, K=V (repeatable)")
	u.StringVar(&f.meta.merge, "metadata", "", "set each key of this JSON object in the metadata")
	u.StringVar(&f.meta.replace, "replace-metadata", "", "replace the whole metadata with this JSON object")
	u.StringArrayVar(&f.meta.set, "set-metadata", nil, "set one metadata key, K=V (repeatable); "+bdpValueHelp)
	u.StringArrayVar(&f.meta.unset, "unset-metadata", nil, "remove one metadata key (repeatable)")
	u.StringVar(&f.meta.patch, "patch-metadata", "", "an RFC 6902 patch whose paths are under /metadata")
	u.StringArrayVar(&f.meta.expect, "expect-metadata", nil, "refuse the write unless metadata key K is V, K=V (repeatable)")
	u.StringVar(&f.rawPatch, "patch", "", "a raw root-addressed RFC 6902 patch; exclusive with the other modifiers")
	f.addGuards(bdpUpdateCmd)

	bdpDeleteFlags.addGuards(bdpDeleteCmd)
	d := bdpDeleteCmd.Flags()
	d.BoolVar(&bdpDeleteFlags.force, "force", false, "retire the resource")
	d.BoolVar(&bdpDeleteFlags.cascade, "cascade", false, "also retire the resources that structurally depend on it")
	d.BoolVar(&bdpDeleteFlags.dryRun, "dry-run", false, "report what a delete would do, and do nothing")
}

// guards are the flags' write guards.
func (f *bdpWriteFlags) guards() (wire.WriteGuards, error) {
	g := wire.WriteGuards{IfRevision: f.ifRevision}
	if p := strings.TrimSpace(f.precondition); p != "" {
		var conds []json.RawMessage
		if err := json.Unmarshal([]byte(p), &conds); err != nil {
			return g, fmt.Errorf("--precondition: want a JSON array of conditions: %v", err)
		}
		g.Precondition = json.RawMessage(p)
	}
	return g, nil
}

// writeBody is create's and put's WriteBody, built by the initializers.
func (f *bdpWriteFlags) writeBody() (map[string]any, error) {
	if strings.TrimSpace(f.typ) == "" {
		return nil, fmt.Errorf("--type: a type path is required, such as issue/task")
	}
	wb := map[string]any{"type": f.typ}
	if a := strings.TrimSpace(f.authority); a != "" {
		if strings.HasPrefix(a, "{") {
			return nil, fmt.Errorf("--authority %q: want a bare ref such as pkg/issue, not JSON", a)
		}
		wb["authority"] = map[string]string{"id": a}
	}
	body, err := f.props.initial("--properties", "--set-property")
	if err != nil {
		return nil, err
	}
	wb["body"] = body
	meta, err := f.meta.initial("--metadata", "--set-metadata")
	if err != nil {
		return nil, err
	}
	if len(meta) > 0 {
		wb["metadata"] = meta
	}
	return wb, nil
}

// initial is the sub-tree an initializer builds: the merge object's keys,
// then each K=V. A key set twice is refused.
func (t bdpTree) initial(mergeFlag, setFlag string) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	if strings.TrimSpace(t.merge) != "" {
		props, err := bdpObjectProperties(json.RawMessage(t.merge))
		if err != nil {
			return nil, fmt.Errorf("%s: want a JSON object: %v", mergeFlag, err)
		}
		for _, p := range props {
			out[p.key] = p.value
		}
	}
	for _, kv := range t.set {
		k, v, err := bdpKeyValue(setFlag, kv)
		if err != nil {
			return nil, err
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("%s %s: key %q is set twice", setFlag, kv, k)
		}
		out[k] = v
	}
	return out, nil
}

// bdpKeyValue splits K=V, V read as JSON when it parses, else a string.
func bdpKeyValue(flag, kv string) (string, json.RawMessage, error) {
	k, v, ok := strings.Cut(kv, "=")
	if !ok || k == "" {
		return "", nil, fmt.Errorf("%s %q: want K=V", flag, kv)
	}
	return k, bdpLooseValue(v), nil
}

// bdpLooseValue is v as JSON when it is JSON, otherwise v as a JSON string.
func bdpLooseValue(v string) json.RawMessage {
	if json.Valid([]byte(v)) {
		return json.RawMessage(v)
	}
	return bdpQuoted(v)
}

// bdpPatchOp is one RFC 6902 operation.
type bdpPatchOp struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	From  string          `json:"from,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
}

// bdpEscape is one JSON Pointer reference token (RFC 6901).
func bdpEscape(k string) string {
	return strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")
}

// patchOps is update's JSON Patch: the expectations as tests, then each
// sub-tree's modifiers, or the raw --patch.
func (f *bdpWriteFlags) patchOps() (json.RawMessage, error) {
	trees := []struct {
		t     bdpTree
		root  string
		names [6]string
	}{
		{f.props, "/body", [6]string{"--properties", "--replace-properties", "--set-property", "--unset-property", "--patch-properties", "--expect-property"}},
		{f.meta, "/metadata", [6]string{"--metadata", "--replace-metadata", "--set-metadata", "--unset-metadata", "--patch-metadata", "--expect-metadata"}},
	}
	var ops []bdpPatchOp
	for _, tr := range trees {
		for _, kv := range tr.t.expect {
			k, v, err := bdpKeyValue(tr.names[5], kv)
			if err != nil {
				return nil, err
			}
			ops = append(ops, bdpPatchOp{Op: "test", Path: tr.root + "/" + bdpEscape(k), Value: v})
		}
	}
	tests := len(ops)
	var mods int
	for _, tr := range trees {
		sub, err := tr.t.lower(tr.root, tr.names)
		if err != nil {
			return nil, err
		}
		mods += len(sub)
		ops = append(ops, sub...)
	}
	if raw := strings.TrimSpace(f.rawPatch); raw != "" {
		if mods > 0 {
			return nil, fmt.Errorf("--patch is a raw patch, exclusive with the other modifiers")
		}
		var rawOps []bdpPatchOp
		if err := json.Unmarshal([]byte(raw), &rawOps); err != nil {
			return nil, fmt.Errorf("--patch: want an RFC 6902 patch, a JSON array of operations: %v", err)
		}
		ops = append(ops, rawOps...)
	}
	if len(ops) == tests {
		return nil, fmt.Errorf("update: nothing to change; give a modifier such as --set-property K=V (see bd bdp update --help)")
	}
	return json.Marshal(ops)
}

// lower is one sub-tree's modifiers as patch operations under root.
func (t bdpTree) lower(root string, names [6]string) ([]bdpPatchOp, error) {
	whole := 0
	if strings.TrimSpace(t.replace) != "" {
		whole++
	}
	if strings.TrimSpace(t.patch) != "" {
		whole++
	}
	keyed := len(t.set) + len(t.unset)
	if strings.TrimSpace(t.merge) != "" {
		keyed++
	}
	if whole > 1 || (whole == 1 && keyed > 0) {
		return nil, fmt.Errorf("%s and %s are each exclusive with every other modifier on %s", names[1], names[4], root)
	}
	var ops []bdpPatchOp
	switch {
	case strings.TrimSpace(t.replace) != "":
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(t.replace), &obj); err != nil {
			return nil, fmt.Errorf("%s: want a JSON object: %v", names[1], err)
		}
		return []bdpPatchOp{{Op: "replace", Path: root, Value: json.RawMessage(t.replace)}}, nil
	case strings.TrimSpace(t.patch) != "":
		var sub []bdpPatchOp
		if err := json.Unmarshal([]byte(t.patch), &sub); err != nil {
			return nil, fmt.Errorf("%s: want an RFC 6902 patch, a JSON array of operations: %v", names[4], err)
		}
		for i := range sub {
			if !strings.HasPrefix(sub[i].Path, "/") {
				return nil, fmt.Errorf("%s: path %q: want one that starts with \"/\"", names[4], sub[i].Path)
			}
			sub[i].Path = root + sub[i].Path
			if sub[i].From != "" {
				sub[i].From = root + sub[i].From
			}
		}
		return sub, nil
	}
	seen := map[string]string{}
	touch := func(flag, k string) error {
		if prev, dup := seen[k]; dup {
			return fmt.Errorf("%s key %q is touched by both %s and %s", root, k, prev, flag)
		}
		seen[k] = flag
		return nil
	}
	if strings.TrimSpace(t.merge) != "" {
		props, err := bdpObjectProperties(json.RawMessage(t.merge))
		if err != nil {
			return nil, fmt.Errorf("%s: want a JSON object: %v", names[0], err)
		}
		for _, p := range props {
			if err := touch(names[0], p.key); err != nil {
				return nil, err
			}
			ops = append(ops, bdpPatchOp{Op: "add", Path: root + "/" + bdpEscape(p.key), Value: p.value})
		}
	}
	for _, kv := range t.set {
		k, v, err := bdpKeyValue(names[2], kv)
		if err != nil {
			return nil, err
		}
		if err := touch(names[2], k); err != nil {
			return nil, err
		}
		ops = append(ops, bdpPatchOp{Op: "add", Path: root + "/" + bdpEscape(k), Value: v})
	}
	for _, k := range t.unset {
		if k == "" {
			return nil, fmt.Errorf("%s: want a key", names[3])
		}
		if err := touch(names[3], k); err != nil {
			return nil, err
		}
		ops = append(ops, bdpPatchOp{Op: "remove", Path: root + "/" + bdpEscape(k)})
	}
	return ops, nil
}

// bdpReportWrite prints a write's answer in the output mode, or its refusal
// by bdp-cli.md §10.
func bdpReportWrite(mode, primitive, serverURL string, res *wire.WriteResult, err error) error {
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if res.Problem != nil {
		return bdpReportProblem(os.Stdout, mode, primitive, serverURL, res.Status, res.Problem)
	}
	if res.Answer == nil {
		return nil
	}
	if err := bdpPrint(os.Stdout, mode, res.Answer, false); err != nil {
		return bdpLocalError("printing the answer: %v", err)
	}
	return nil
}
