package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage/depid"
	"github.com/steveyegge/beads/internal/types"
)

const (
	desiredStatuses    = "issue/statuses"
	desiredStateList   = "issue/stateList"
	desiredMemories    = "memory/listValues"
	desiredRemember    = "memory/store"
	desiredStatus      = "issue/status"
	desiredPing        = "ops/ping"
	desiredConfigUnset = "ops/config/unset"
	desiredConfigSet   = "ops/config/set"
	desiredConfigGet   = "ops/config/get"
	desiredConfigList  = "ops/config/list"
	desiredTypes       = "stdlib/types"
	desiredMolProgress = "issue/mol/progress"
	desiredCount       = "stdlib/count"
	desiredComment     = "stdlib/comment"
	desiredLabelAdd    = "stdlib/label/add"
	desiredLabelRemove = "stdlib/label/remove"
	desiredComments    = "stdlib/comments"
	desiredForget      = "memory/forget"
	desiredRecall      = "memory/recall"
	desiredLabels      = "stdlib/label/list"
	desiredLink        = "stdlib/link"
	desiredDepAdd      = "issue/dep/add"
	desiredDepRemove   = "issue/dep/remove"
	desiredHeartbeat   = "issue/heartbeat"
	desiredSetState    = "issue/setState"
	desiredState       = "issue/state"
)

func asdesiredEnabled() bool { return wire.AsdesiredEnabled() }

func asdesiredTarget() (httpclient.Target, bool) {
	if !asdesiredEnabled() {
		return httpclient.Target{}, false
	}
	return packageTarget()
}

func packageTarget() (httpclient.Target, bool) {
	if dir := resolveInitBeadsDir(); dir != "" {
		t, err := httpclient.LoadTarget(dir)
		return t, err == nil && t.Protocol == string(wire.ProtocolBDP)
	}
	return httpclient.Target{}, false
}

// Ordinary commands already know which argument is the issue ID. The projected
// tree below derives that independently from the pinned operation's signature.
func runAsdesiredIssueRef(ctx context.Context, t httpclient.Target, path, id string, localTime bool) error {
	ref, err := wire.ParseRef(id)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return runAsdesired(ctx, t, path, []wire.CallArgument{{Name: "ref", Value: ref}}, localTime)
}

func runAsdesiredState(ctx context.Context, t httpclient.Target, id, dimension string) error {
	ref, err := wire.ParseRef(id)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return runAsdesired(ctx, t, desiredState, []wire.CallArgument{{Name: "ref", Value: ref}, {Name: "dimension", Value: dimension}}, false)
}

func runAsdesiredDependency(ctx context.Context, t httpclient.Target, path string, cmd *cobra.Command, args []string) error {
	for _, name := range []string{"type", "file", "no-cycle-check", "blocked-by", "depends-on"} {
		if cmd.Flags().Changed(name) {
			return HandleErrorRespectJSON("experimental %s requires two positional IDs and the default blocks type", path)
		}
	}
	if len(args) != 2 {
		return HandleErrorRespectJSON("expected two issue IDs")
	}
	from, to := args[0], args[1]
	source, err := wire.ParseRef(from)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	target, err := wire.ParseRef(to)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return runAsdesired(ctx, t, path, []wire.CallArgument{arg("source", source), arg("target", target)}, false)
}

// link returns a GraphEdge, dep add a representation of the same edge.
func validateAsdesiredEdge(path string, raw json.RawMessage, source, target wire.Ref) error {
	return validateDesiredEdgeKind(path, raw, source, target, "issue/Blocks")
}

func validateDesiredEdgeKind(path string, raw json.RawMessage, source, target wire.Ref, kind string) error {
	type localRef struct {
		wire.Ref
		Scope json.RawMessage
	}
	type endpoints struct{ Source, Target localRef }
	var edge struct {
		endpoints
		Edge localRef
		Type string
	}
	if path == desiredDepAdd {
		var rep struct {
			ID   localRef
			Type string
			Body endpoints
		}
		if err := json.Unmarshal(raw, &rep); err != nil {
			return err
		}
		edge.Edge, edge.Type, edge.endpoints = rep.ID, rep.Type, rep.Body
	} else if err := json.Unmarshal(raw, &edge); err != nil {
		return err
	}
	if edge.Type != kind || edge.Source.Ref != source || edge.Target.Ref != target ||
		len(edge.Source.Scope) != 0 || len(edge.Target.Scope) != 0 || len(edge.Edge.Scope) != 0 ||
		edge.Edge.Pinned() || edge.Edge.ID != depid.New(source.ID, target.ID) {
		return fmt.Errorf("incomplete or mismatched %s edge", path)
	}
	return nil
}

func asdesiredStatistics(raw json.RawMessage) (*types.Statistics, error) {
	var summary struct {
		Total, Pinned, EpicsCloseable, Gates, Templates int
		ByStatus                                        map[string]int
		Ready, Blocked                                  *int
		AverageLeadTimeHours                            *float64
	}
	if err := json.Unmarshal(raw, &summary); err != nil {
		return nil, err
	}
	if summary.Ready == nil || summary.Blocked == nil || summary.AverageLeadTimeHours == nil {
		return nil, fmt.Errorf("incomplete workspace statistics")
	}
	remaining := summary.Total
	for _, count := range summary.ByStatus {
		if count < 0 || count > remaining {
			return nil, fmt.Errorf("invalid status count")
		}
		remaining -= count
	}
	if remaining != 0 {
		return nil, fmt.Errorf("incomplete status counts")
	}
	return &types.Statistics{
		TotalIssues: summary.Total, OpenIssues: summary.ByStatus[string(types.StatusOpen)],
		InProgressIssues: summary.ByStatus[string(types.StatusInProgress)], ClosedIssues: summary.ByStatus[string(types.StatusClosed)],
		DeferredIssues: summary.ByStatus[string(types.StatusDeferred)], ReadyIssues: summary.Ready, BlockedIssues: summary.Blocked,
		PinnedIssues: summary.Pinned, EpicsEligibleForClosure: summary.EpicsCloseable, GateIssues: summary.Gates,
		TemplateIssues: summary.Templates, AverageLeadTime: *summary.AverageLeadTimeHours,
	}, nil
}

func printAsdesiredDepRemove(source, target string, removed bool) error {
	status := "not_found"
	if removed {
		status = "removed"
	}
	return outputJSON(map[string]any{
		"status": status, "removed": removed, "issue_id": source, "depends_on_id": target,
	})
}

func runAsdesiredSetState(ctx context.Context, t httpclient.Target, id, assignment, reason string) error {
	ref, err := wire.ParseRef(id)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	args := []wire.CallArgument{{Name: "ref", Value: ref}, {Name: "assignment", Value: assignment}}
	if reason != "" {
		args = append(args, wire.CallArgument{Name: "reason", Value: reason})
	}
	return runAsdesired(ctx, t, desiredSetState, args, false)
}

func runAsdesiredMemory(ctx context.Context, t httpclient.Target, path, key string) error {
	return runAsdesired(ctx, t, path, []wire.CallArgument{{Name: "key", Value: wire.Ref{ID: key}}}, false)
}

// Native count omits wisps by default. An absent catalog predicate
// includes both planes, so make the CLI's narrower default explicit.
func asdesiredCountArgs(includeEphemeral bool) []wire.CallArgument {
	if includeEphemeral {
		return nil
	}
	return []wire.CallArgument{{Name: "where", Value: map[string]any{
		"kind": "cond", "condition": map[string]any{
			"kind": "compare", "field": []string{"storageClass"}, "op": "eq", "value": "durable",
		},
	}}}
}

func init() {
	bdpClassify(bdpClassBDP, "", "package")
	rootCmd.AddCommand(&cobra.Command{
		Use: "package", Short: "Explore and call operations under sys/packages on the connected BDP service", GroupID: "advanced",
		Annotations:        map[string]string{skipStoreAnnotation: "1"},
		DisableFlagParsing: true, Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			tree, err := liveOperationTree(true)
			if err != nil {
				return HandleErrorRespectJSON("package discovery: %v", err)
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
	if !asdesiredEnabled() {
		return
	}
	bdpClassify(bdpClassBDP, "", bdpcatalog.ReflectedPack)
	rootCmd.AddCommand(&cobra.Command{
		Use: bdpcatalog.ReflectedPack, Aliases: []string{"asdesired"}, Short: "Call operations discovered from the connected BDP service", GroupID: "advanced",
		Annotations:        map[string]string{skipStoreAnnotation: "1"},
		DisableFlagParsing: true, SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var tree *cobra.Command
			var err error
			if cmd.CalledAs() == "asdesired" {
				// Keep the local parity harness separate from the reflection client.
				tree, err = asdesiredTree(func(path string, arguments []wire.CallArgument) error {
					t, ok := asdesiredTarget()
					if !ok {
						return HandleErrorRespectJSON("bd asdesired requires a workspace connected with bd connect --protocol bdp")
					}
					return runAsdesired(rootCtx, t, path, arguments, false)
				})
				if err != nil {
					return HandleErrorRespectJSON("%v", err)
				}

			} else {
				if len(args) > 0 && args[0] == "--live" {
					args = args[1:]
				}
				tree, err = liveReflectedTree()
				if err != nil {
					return HandleErrorRespectJSON("live reflection: %v", err)
				}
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

func asdesiredWrite(path string) bool {
	if path == "issue/mol/burn" || path == "issue/mol/squash" {
		return true
	}
	if lifecycleOperation(path) {
		return !lifecycleReadOnly(path)
	}
	switch path {
	case "issue/gate/createHuman", "issue/gate/wait", "issue/gate/resolve", desiredRemember, desiredDepAdd, desiredLink, desiredDepRemove, desiredHeartbeat, desiredSetState, desiredForget,
		desiredConfigSet, desiredConfigUnset, desiredLabelAdd, desiredLabelRemove, desiredComment:
		return true
	}
	return false
}

// Only mount operations for which we can render the response. Refuse to
// guess a CLI if a repin changes positional metadata or parameter types.
func asdesiredTree(run asbuiltRunner) (*cobra.Command, error) {
	c, err := bdpcatalog.Reflected()
	if err != nil {
		return nil, err
	}
	top := asbuiltGroup(c.Pack, "")
	top.CompletionOptions.DisableDefaultCmd = true
	top.PersistentFlags().BoolVar(&jsonOutput, "json", jsonOutput, "Output in JSON format")
	top.PersistentFlags().BoolVar(&readonlyMode, "readonly", readonlyMode, "Read-only mode")
	for _, path := range []string{
		"issue/gate/open", "issue/gate/show", "issue/gate/inspect", "issue/gate/pending", "issue/gate/wait", "issue/gate/resolve",
		desiredLabelAdd, desiredLabelRemove, desiredLabels, desiredState, desiredSetState, desiredHeartbeat, desiredDepRemove, desiredDepAdd, desiredLink,
		desiredComment, desiredComments, desiredForget, desiredRecall, desiredStateList, desiredStatuses, desiredMemories, desiredRemember,
		desiredStatus, desiredCount, desiredMolProgress, desiredTypes, desiredPing,
		desiredConfigGet, desiredConfigList, desiredConfigSet, desiredConfigUnset,
	} {
		op := c.Op(path)
		if op == nil || op.Safe == asdesiredWrite(path) || len(strings.Fields(op.CLI)) == 0 {
			return nil, fmt.Errorf("%s has no matching catalog command", path)
		}
		leaf := top
		for _, segment := range strings.Fields(op.CLI) {
			leaf = asbuiltChild(leaf, segment, path)
		}
		leaf.Short = op.About
		if path == desiredRemember {
			var key string
			leaf.Flags().StringVar(&key, "key", "", "Memory key")
			leaf.Args = cobra.ExactArgs(1)
			leaf.RunE = func(_ *cobra.Command, words []string) error {
				return run(op.Path, []wire.CallArgument{arg("body", words[0]), arg("key", key)})
			}
			continue
		}
		if path == desiredMemories {
			leaf.Args = cobra.MaximumNArgs(1)
			leaf.RunE = func(_ *cobra.Command, words []string) error {
				var args []wire.CallArgument
				if len(words) > 0 && words[0] != "" {
					args = append(args, arg("search", words[0]))
				}
				return run(op.Path, args)
			}
			continue
		}
		var includeEphemeral bool
		var reason string
		var params []*bdpcatalog.Parameter
		for _, p := range op.Params {
			if p.Name == "scope" {
				continue
			} // the connected workspace is the scope
			var hints struct {
				Extern struct{ CLI struct{ Positional *int } }
			}
			if len(p.Metadata) != 0 && json.Unmarshal(p.Metadata, &hints) != nil {
				return nil, fmt.Errorf("%s: invalid metadata for %s", path, p.Name)
			}
			if !p.Required && hints.Extern.CLI.Positional == nil {
				// Unimplemented optional parameters stay absent. Cobra
				// rejects their flags instead of quietly dropping them.
				if path == desiredHeartbeat && p.Name == "ttl" && p.Type == "Duration" {
					// Recognize the pinned flag to give the same refusal as
					// the native route. Never silently grant a default lease.
					addLeaseTTLFlag(leaf, heartbeatLeaseTTLUsage)
				}
				if path == desiredSetState && p.Name == "reason" && p.Type == "text" {
					leaf.Flags().StringVar(&reason, "reason", "", p.About)
				}
				if path == desiredCount && p.Name == "where" && p.Type == "QueryExpr" {
					leaf.Flags().BoolVar(&includeEphemeral, "include-ephemeral", false, "Include ephemeral issues")
				}
				continue
			}
			if hints.Extern.CLI.Positional == nil || *hints.Extern.CLI.Positional != len(params) {
				return nil, fmt.Errorf("%s: unsupported CLI position for %s", path, p.Name)
			}
			params = append(params, p)
		}
		leaf.Args = cobra.ExactArgs(len(params))
		if path == desiredHeartbeat {
			leaf.Args = cobra.MatchAll(leaf.Args, validateCatalogHeartbeatTTL)
		}
		leaf.RunE = func(_ *cobra.Command, words []string) error {
			var args []wire.CallArgument
			for i, p := range params {
				var value any
				switch {
				case p.Type == "[ ref<any> ]" && p.Name == "refs":
					ref, err := wire.ParseRef(words[i])
					if err != nil {
						return err
					}
					value = []wire.Ref{ref}
				case p.Type == "[ text ]" && p.Name == "labels":
					value = splitLabelArg(words[i])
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
				case p.Type == "text" || p.Type == "string":
					value = words[i]
				default:
					return fmt.Errorf("unsupported CLI type %s", p.Type)
				}
				args = append(args, wire.CallArgument{Name: p.Name, Value: value})
			}
			if op.Path == desiredCount {
				args = asdesiredCountArgs(includeEphemeral)
			}
			if reason != "" {
				args = append(args, wire.CallArgument{Name: "reason", Value: reason})
			}
			return run(op.Path, args)
		}
		// Reuse the same parameters and handler only for aliases in the pin.
		if path == desiredStatus {
			for _, alias := range op.CLIAliases {
				if alias == "/stats" {
					leaf.Aliases = append(leaf.Aliases, "stats")
				}
			}
		}
		if path == desiredComments {
			// Like the ordinary CLI, reject "list" locally instead of
			// treating a misplaced subcommand as an issue ID.
			leaf.AddCommand(newCommentsMisplacedListCmd())
		}
		if path == desiredComment {
			// Keep the catalog arity and both native reserved-ID guards.
			arity := leaf.Args
			leaf.Args = cobra.MatchAll(arity, validateCommentArgs)
			for _, alias := range op.CLIAliases {
				if alias != "/comments/add" {
					continue
				}
				group := asbuiltChild(top, "comments", path)
				add := asbuiltChild(group, "add", path)
				add.Short, add.Args, add.RunE = leaf.Short, cobra.MatchAll(arity, validateCommentsAddArgs), leaf.RunE
			}
		}
	}
	create := c.Op("issue/gate/createHuman")
	if create == nil || create.Safe || create.CLI != "gate create" {
		return nil, fmt.Errorf("invalid gate creation descriptor")
	}
	gate := asbuiltChildPath(top, create.CLI)
	gate.Args = cobra.NoArgs
	gate.Short = create.About
	gate.Flags().String("blocks", "", "Issue ID to block")
	gate.Flags().String("title", "", "Custom gate title")
	gate.Flags().StringP("type", "t", "human", "Gate type")
	gate.RunE = func(cmd *cobra.Command, _ []string) error {
		return desiredCreateGate(cmd, run)
	}
	prime := c.Op("memory/prime")
	if prime == nil || !prime.Safe || prime.CLI != "prime" {
		return nil, fmt.Errorf("missing prime descriptor")
	}
	primeLeaf := asbuiltChild(top, prime.CLI, prime.Path)
	primeLeaf.Short, primeLeaf.Args = prime.About, cobra.NoArgs
	primeLeaf.RunE = func(cmd *cobra.Command, args []string) error {
		if _, ok := asdesiredTarget(); !ok {
			return HandleErrorRespectJSON("bd reflected prime requires a connected BDP workspace")
		}
		return primeCmd.RunE(cmd, args)
	}
	addDesiredLocalCommands(top)
	if err := mountLifecycle(top, c, run); err != nil {
		return nil, err
	}
	if err := addDesiredReads(top, c, run); err != nil {
		return nil, err
	}
	return top, mountDesiredParameters(top)
}

// Both parsers share the transport and the ordinary CLI's output format.
// The operation allowlist is local, so no remote can claim a write is safe.
func runAsdesired(ctx context.Context, t httpclient.Target, path string, args []wire.CallArgument, localTime bool) error {
	var ref, source wire.Ref
	var dimension, assignment, newValue string
	var key, setting, body, label, caller, author string
	var refs []wire.Ref
	var labels []string
	for _, arg := range args {
		switch arg.Name {
		case "refs":
			refs, _ = arg.Value.([]wire.Ref)
		case "labels":
			labels, _ = arg.Value.([]string)
		case "search":
			setting, _ = arg.Value.(string)
		case "author":
			author, _ = arg.Value.(string)
		case "body":
			body, _ = arg.Value.(string)
		case "source":
			source, _ = arg.Value.(wire.Ref)
		case "ref", "key", "target":
			ref, _ = arg.Value.(wire.Ref)
			key, _ = arg.Value.(string)
		case "value":
			setting, _ = arg.Value.(string)
		case "assignment":
			assignment, _ = arg.Value.(string)
		case "dimension":
			dimension, _ = arg.Value.(string)
		}
	}
	switch path {
	case "issue/mol/burn", "issue/mol/squash", "issue/mol/distillGraph":
		if !jsonOutput || ref.ID == "" || ref.Pinned() {
			return HandleErrorRespectJSON("%s requires one unversioned issue and --json", path)
		}
		if asdesiredWrite(path) {
			caller = currentActor()
		}
	case desiredDepAdd, desiredLink, desiredDepRemove:
		if !jsonOutput {
			return HandleErrorRespectJSON("experimental %s requires --json", path)
		}
		for _, id := range []wire.Ref{source, ref} {
			if id.ID == "" || id.Pinned() || strings.HasPrefix(id.ID, "external:") {
				return HandleErrorRespectJSON("%s requires local unversioned issue IDs", path)
			}
		}
		caller = currentActor()
	case desiredLabelAdd, desiredLabelRemove:
		if len(refs) != 1 || len(labels) != 1 || refs[0].Pinned() || refs[0].ID == "" || labels[0] == "" {
			return HandleErrorRespectJSON("supply one local unversioned issue and one label")
		}
		ref, label = refs[0], labels[0]
		if path == desiredLabelAdd && strings.HasPrefix(label, "provides:") {
			return HandleErrorRespectJSON("provides: labels are reserved")
		}
		caller = currentActor()
	case desiredComment:
		if ref.ID == "" || ref.Pinned() || strings.TrimSpace(body) == "" {
			return HandleErrorRespectJSON("supply an unversioned issue ID and nonempty comment")
		}
		if err := checkCommentIDNotReservedWord(ref.ID); err != nil {
			return err
		}
		caller = getActorWithGit()
	case desiredConfigUnset:
		if !config.CatalogSettingRemovable(key) {
			return HandleErrorRespectJSON("experimental config unset requires a non-secret database setting")
		}
	case desiredConfigSet:
		if !config.CatalogSettingWritable(key, setting) {
			return HandleErrorRespectJSON("experimental config set requires a non-secret database setting with a nonempty value")
		}
	case desiredConfigGet:
		if key == "" || key == "backup.enabled" || key == "beads.role" || config.IsYamlOnlyKey(key) || config.IsSecretKey(key) {
			return HandleErrorRespectJSON("experimental config get requires a non-secret database setting")
		}
	case "issue/gate/createHuman", "issue/gate/open", "issue/gate/show", "issue/gate/inspect", "issue/gate/pending", "issue/gate/wait", "issue/gate/resolve":
		if !jsonOutput || ref.Pinned() {
			return HandleErrorRespectJSON("experimental gate requires --json and unversioned references")
		}
		if asdesiredWrite(path) {
			caller = currentActor()
		}
	case desiredRemember:
		if strings.TrimSpace(key) == "" || strings.TrimSpace(body) == "" {
			return HandleErrorRespectJSON("remember requires a key and nonempty content")
		}
		caller = currentActor()
	case desiredStatuses, desiredMemories, desiredStatus, desiredCount, desiredTypes, desiredConfigList, desiredPing:
		// No resource reference.
	case desiredForget, desiredRecall, desiredSetState, desiredHeartbeat, desiredState, desiredStateList, desiredLabels, desiredComments, desiredMolProgress:
		if ref.ID == "" || ref.Pinned() {
			return HandleErrorRespectJSON("%s requires a local unversioned ID", path)
		}
		switch path {
		case desiredForget, desiredRecall:
			// DeleteResult cannot carry the deleted text that the human renderer needs.
			if path == desiredForget && !jsonOutput {
				return HandleErrorRespectJSON("experimental forget requires --json")
			}

		case desiredSetState:
			dimension, newValue, _ = strings.Cut(assignment, "=")
			if dimension == "" || newValue == "" {
				return HandleErrorRespectJSON("invalid state format %q, expected <dimension>=<value>", assignment)
			}
			caller = currentActor()
		case desiredHeartbeat:
			caller = currentActor()
		}
	default:
		if lifecycleOperation(path) {
			caller = currentActor()
		} else if !desiredReadPaths[path] {
			return HandleErrorRespectJSON("unsupported operation %s", path)
		} else if !jsonOutput && path != "stdlib/export" {
			if path != "issue/show" {
				return HandleErrorRespectJSON("%s requires --json", path)
			}
			args = append(args, wire.CallArgument{Name: "includeDependents", Value: true}, wire.CallArgument{Name: "includeComments", Value: true})
		}
	}
	catalog, err := bdpcatalog.Reflected()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	op := catalog.Op(path)
	if op == nil || op.Safe == asdesiredWrite(path) {
		return HandleErrorRespectJSON("missing or mismatched catalog operation %s", path)
	}
	if asdesiredWrite(path) {
		CheckReadonly(op.CLI)
		if path != desiredForget && path != desiredConfigSet && path != desiredConfigUnset && strings.TrimSpace(caller) == "" {
			return HandleErrorRespectJSON("%s requires an actor", path)
		}
		if t.ExpectProjectID == "" {
			return HandleErrorRespectJSON("%s requires a verified project", path)
		}
	}
	// Measure the local stages just as bd ping does. Its query interval
	// includes the project check and the full round trip to the store.
	var start time.Time
	var resolveMs, storeMs int64
	if path == desiredPing {
		start = time.Now()
		if beads.FindBeadsDir() == "" {
			return pingFail(start, "no .beads directory found")
		}
		resolveMs = time.Since(start).Milliseconds()
	}
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if path == desiredPing {
		storeMs = time.Since(start).Milliseconds()
	}
	// A direct catalog call bypasses the store's normal identity check.
	// Verify the connected project before sending any issue reference.
	if t.ExpectProjectID != "" {
		if _, err := conn.Handshake(ctx); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	ws := bdpWorkspace{caller: caller, command: path, conn: conn, serverURL: t.String()}
	if bdpOutputModeFlag != "" {
		mode, e := bdpGenericOutputMode()
		if e != nil {
			return HandleErrorRespectJSON("%v", e)
		}
		ws.out = mode
	}
	var valueJSON json.RawMessage
	policy := rejectMissing
	if path == desiredRecall || path == desiredForget || path == desiredDepRemove {
		policy = allowMissingInReply
	}
	gone, err := ws.callOp(ctx, path, args, &valueJSON, policy)
	if err != nil {
		return err
	}
	if ws.out != "" {
		return ws.printAnswer()
	}
	if gone {
		if path == desiredDepRemove {
			return printAsdesiredDepRemove(source.ID, ref.ID, false)
		}
		if path == desiredForget {
			return printForgetNotFound(ref.ID)
		}
		return printRecallResult(ref.ID, "", false)
	}
	if err := catalog.ValidateType(op.Returns, valueJSON); err != nil {
		return HandleErrorRespectJSON("invalid %s result: %v", path, err)
	}
	if strings.HasPrefix(path, "issue/gate/") {
		return printDesiredGates(ctx, path, valueJSON, ref, args)
	}
	if lifecycleOperation(path) {
		return printLifecycle(path, valueJSON, ref, refs, args)
	}
	switch path {
	case "issue/mol/burn", "issue/mol/squash", "issue/mol/distillGraph":
		return printDesiredMolecule(path, ref.ID, args, valueJSON)
	}
	if desiredReadPaths[path] {
		return printDesiredRead(path, valueJSON)
	}
	switch path {
	case desiredHeartbeat:
		var rep struct {
			ID   wire.Ref
			Body struct {
				Title, Status               string
				HeartbeatAt, LeaseExpiresAt time.Time
			}
		}
		if json.Unmarshal(valueJSON, &rep) != nil || rep.ID != ref || rep.Body.Status != string(types.StatusInProgress) ||
			rep.Body.HeartbeatAt.IsZero() || !rep.Body.LeaseExpiresAt.After(rep.Body.HeartbeatAt) {
			return HandleErrorRespectJSON("invalid heartbeat result for %s", ref.ID)
		}
		return renderHeartbeatSuccess(ref.ID, rep.Body.Title)
	case desiredSetState:
		var change struct {
			Issue                    wire.Ref
			Dimension, Before, After string
			Event                    *wire.Ref
		}
		if json.Unmarshal(valueJSON, &change) != nil || change.Issue != ref || change.Dimension != dimension || change.After != newValue {
			return HandleErrorRespectJSON("unexpected set-state result for %s", ref.ID)
		}
		var eventID string
		if change.Event != nil {
			if change.Event.ID == "" || change.Event.Pinned() {
				return HandleErrorRespectJSON("invalid state event for %s", ref.ID)
			}
			eventID = change.Event.ID
			commandDidWrite.Store(true)
		} else if change.Before != newValue {
			return HandleErrorRespectJSON("missing state event for %s", ref.ID)
		}
		return printSetState(ref.ID, dimension, change.Before, newValue, eventID)
	case desiredStatus:
		stats, err := asdesiredStatistics(valueJSON)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return renderStatus(stats, getGitActivity(24))
	case desiredPing:
		var report struct{ Status string }
		if json.Unmarshal(valueJSON, &report) != nil || report.Status != "ok" {
			return pingFail(start, "service health check failed: "+report.Status)
		}
		return printPing(resolveMs, storeMs, time.Since(start).Milliseconds())
	case desiredConfigUnset:
		var result struct {
			Key     string
			Removed *bool
		}
		if json.Unmarshal(valueJSON, &result) != nil || result.Key != key || result.Removed == nil {
			return HandleErrorRespectJSON("invalid setting removal for %s", key)
		}
		// Both outcomes establish absence. Clear the local YAML layer
		// even if the server had no row, as the native command does.
		return finishConfigUnset(key)
	case desiredConfigGet, desiredConfigList, desiredConfigSet:
		return printAsdesiredConfig(path, key, valueJSON)
	case desiredTypes:
		return printAsdesiredTypes(valueJSON)
	case desiredMolProgress:
		return printAsdesiredProgress(ref.ID, valueJSON)
	case desiredCount:
		var result struct {
			Total *int64 `json:"total"`
		}
		if json.Unmarshal(valueJSON, &result) != nil || result.Total == nil || *result.Total < 0 {
			return HandleErrorRespectJSON("invalid %s result: expected a nonnegative total", path)
		}
		return printCountTotal(*result.Total)
	case desiredLabelAdd, desiredLabelRemove:
		var rows []struct {
			Target        wire.Ref
			Label, Change string
		}
		operation := labelOperationAdded
		if path == desiredLabelRemove {
			operation = labelOperationRemoved
		}
		if json.Unmarshal(valueJSON, &rows) != nil || len(rows) != 1 || rows[0].Target != ref || rows[0].Label != label || (rows[0].Change != operation && rows[0].Change != labelStatusUnchanged) {
			return HandleErrorRespectJSON("invalid label result for %s", ref.ID)
		}
		return reportLabelEdit([]labelEditOutcome{{issueID: ref.ID, labels: labels, changed: []bool{rows[0].Change == operation}}}, operation, jsonOutput)
	case desiredComment:
		var resource bdpResource
		if err := json.Unmarshal(valueJSON, &resource); err != nil {
			return HandleErrorRespectJSON("invalid comment result: %v", err)
		}
		comment := commentOf(resource)
		if author == "" {
			author = caller
		}
		if !resource.isType("stdlib/comment") || comment.ID == "" || comment.IssueID != ref.ID || comment.Author != author || comment.Text != body || comment.CreatedAt.IsZero() {
			return HandleErrorRespectJSON("incomplete or mismatched comment for %s", ref.ID)
		}
		return printCatalogComment(ref.ID, comment)
	case desiredComments:
		return printAsdesiredComments(ref.ID, valueJSON, localTime)
	case desiredDepAdd, desiredLink:
		if err := validateAsdesiredEdge(path, valueJSON, source, ref); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		SetLastTouchedID(source.ID)
		if path == desiredDepAdd {
			warnImplicitBlocksDefault(types.DepBlocks, false)
		}
		return outputJSON(map[string]any{"status": "added", "issue_id": source.ID, "depends_on_id": ref.ID, "type": string(types.DepBlocks)})
	case desiredForget, desiredDepRemove:
		var deletion struct {
			DryRun   bool
			Cascaded []wire.Ref
		}
		if json.Unmarshal(valueJSON, &deletion) != nil || deletion.DryRun || len(deletion.Cascaded) != 0 {
			return HandleErrorRespectJSON("unexpected %s deletion result", path)
		}
		if path == desiredDepRemove {
			return printAsdesiredDepRemove(source.ID, ref.ID, true)
		}
		return printForgetResult(ref.ID, "", nil)
	case desiredRecall:
		var view struct {
			Body *string `json:"body"`
		}
		if json.Unmarshal(valueJSON, &view) != nil || view.Body == nil {
			return HandleErrorRespectJSON("invalid %s result: missing body", path)
		}
		return printRecallResult(ref.ID, *view.Body, true)
	case desiredStatuses:
		var custom []types.CustomStatus
		if err := json.Unmarshal(valueJSON, &custom); err != nil {
			return err
		}
		return renderStatuses(custom)
	case desiredRemember:
		var result struct {
			Key, Value string
			Replaced   bool
		}
		if err := json.Unmarshal(valueJSON, &result); err != nil {
			return err
		}
		verb := "Remembered"
		if result.Replaced {
			verb = "Updated"
		}
		commandDidWrite.Store(true)
		return printRememberResult(verb, result.Key, result.Value, nil)
	case desiredMemories:
		values, err := decodeDesiredMemories(valueJSON)
		if err != nil {
			return err
		}
		return printMemoriesResult(values, strings.ToLower(setting))
	case desiredStateList, desiredLabels:
		var labels []string
		if err := json.Unmarshal(valueJSON, &labels); err != nil {
			return HandleErrorRespectJSON("%s: %v", path, err)
		}
		if path == desiredStateList {
			return printStateList(ref.ID, labels)
		}
		return printLabelList(ref.ID, labels)
	}
	var value string
	if err := json.Unmarshal(valueJSON, &value); err != nil {
		return HandleErrorRespectJSON("%s: %v", path, err)
	}
	return printState(ref.ID, dimension, value)
}

func printAsdesiredConfig(path, key string, raw json.RawMessage) error {
	type entry struct{ Key, Value, Source string }
	if key != "" {
		var row entry
		if json.Unmarshal(raw, &row) != nil || row.Key != key || row.Source == "client" {
			return HandleErrorRespectJSON("invalid workspace setting for %s", key)
		}
		if path == desiredConfigSet {
			if row.Value == "" {
				return HandleErrorRespectJSON("missing stored value for %s", key)
			}
			return printConfigSet(row.Key, row.Value)
		}
		return printConfigSetting(row.Key, row.Value)
	}
	stored, err := decodeDesiredSettings(raw)
	if err != nil {
		return err
	}
	return printStoredConfig(stored)
}

func decodeDesiredSettings(raw json.RawMessage) (desiredSettings, error) {
	var rows []struct{ Key, Value, Source string }
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	stored := make(desiredSettings, len(rows))
	for _, row := range rows {
		if _, duplicate := stored[row.Key]; duplicate || row.Source == "client" || config.IsSecretKey(row.Key) {
			return nil, HandleErrorRespectJSON("invalid workspace configuration list")
		}
		stored[row.Key] = row.Value
	}
	return stored, nil
}

func printAsdesiredProgress(id string, raw json.RawMessage) error {
	var view struct {
		Molecule                     wire.Ref
		Title                        string
		Total, Completed, InProgress int
		Current                      wire.Ref
		FirstClosedAt, LastClosedAt  *time.Time
	}
	if json.Unmarshal(raw, &view) != nil || view.Molecule.ID != id || view.Molecule.Pinned() || view.Current.Pinned() {
		return HandleErrorRespectJSON("invalid molecule progress for %s", id)
	}
	return printMolProgress(&types.MoleculeProgressStats{
		MoleculeID: id, MoleculeTitle: view.Title, Total: view.Total, Completed: view.Completed,
		InProgress: view.InProgress, CurrentStepID: view.Current.ID,
		FirstClosed: view.FirstClosedAt, LastClosed: view.LastClosedAt,
	})
}

func decodeDesiredMemories(raw json.RawMessage) (map[string]string, error) {
	var rows []struct{ Key, Value string }
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		if _, ok := values[row.Key]; ok {
			return nil, fmt.Errorf("duplicate memory key")
		}
		values[row.Key] = row.Value
	}
	return values, nil
}

// The demo exposes gate reads separately from operations that can change a gate.
// Discovery and checks refuse workloads that would require unsupported effects.
func runDesiredGate(cmd *cobra.Command, args []string, path string, arity int) (bool, error) {
	t, ok := asdesiredTarget()
	if !ok {
		return false, nil
	}
	if len(args) != arity || !jsonOutput {
		return true, HandleErrorRespectJSON("experimental gate requires --json and %d arguments", arity)
	}
	var call []wire.CallArgument
	if arity > 0 {
		ref, err := wire.ParseRef(args[0])
		if err != nil {
			return true, HandleErrorRespectJSON("%v", err)
		}
		call = append(call, arg("ref", ref))
	}
	if arity == 2 {
		call = append(call, arg("waiter", args[1]))
	}
	if path == "issue/gate/open" {
		all, _ := cmd.Flags().GetBool("all")
		limit, _ := cmd.Flags().GetInt("limit")
		call = append(call, arg("all", all), arg("limit", limit))
	}
	if path == "issue/gate/resolve" && cmd.Flags().Changed("reason") {
		reason, _ := cmd.Flags().GetString("reason")
		call = append(call, arg("reason", reason))
	}
	return true, runAsdesired(rootCtx, t, path, call, false)
}

func printDesiredGates(ctx context.Context, path string, raw json.RawMessage, ref wire.Ref, args []wire.CallArgument) error {
	switch path {
	case "issue/gate/show", "issue/gate/createHuman":
		var gate types.Issue
		if err := json.Unmarshal(raw, &gate); err != nil {
			return err
		}
		if gate.ID == "" || (path == "issue/gate/show" && gate.ID != ref.ID) || gate.IssueType != "gate" {
			return HandleErrorRespectJSON("wrong gate identity")
		}
		if path == "issue/gate/createHuman" {
			commandDidWrite.Store(true)
		}
		return outputJSON(&gate)
	case "issue/gate/wait", "issue/gate/resolve":
		var changed bool
		if err := json.Unmarshal(raw, &changed); err != nil {
			return err
		}
		if changed {
			commandDidWrite.Store(true)
		}
		if path == "issue/gate/resolve" {
			var reason string
			for _, param := range args {
				if param.Name == "reason" {
					reason, _ = param.Value.(string)
				}
			}
			renderGateResolved(ref.ID, reason)
			return nil
		}
		if changed {
			renderGateWaiterAdded(ref.ID, fmt.Sprint(args[1].Value))
		} else {
			renderGateWaiterAlready(ref.ID)
		}
		return nil
	}
	var gates []*types.Issue
	if err := json.Unmarshal(raw, &gates); err != nil {
		return err
	}
	switch path {
	case "issue/gate/open":
		return outputJSON(gates)
	case "issue/gate/pending":
		for _, g := range gates {
			if !g.IsTemplate && needsDiscovery(g) {
				return HandleErrorRespectJSON("gate discovery requires GitHub run matching")
			}
		}
		fmt.Println("No pending gh:run gates found (all gates have numeric run IDs)")
		return nil
	case "issue/gate/inspect":
		filtered := filterCheckableGates(gates, "")
		if len(filtered) == 0 {
			printNoOpenGates("")
			return nil
		}
		for _, g := range filtered {
			if strings.HasPrefix(g.AwaitType, "gh:") || g.AwaitType == "bead" || g.AwaitType == "timer" {
				return HandleErrorRespectJSON("gate %s needs an external or timed check", g.ID)
			}
		}
		results := evaluateGates(ctx, filtered, time.Now(), nil, nil, nil)
		return printGateCheckSummary(len(results), 0, 0, 0, false)
	}
	return HandleErrorRespectJSON("unknown gate operation %s", path)
}

// Keep local templates, repository context, caps and hook formatting on the
// client. Only the memory plane needs the connected project's authority.
func desiredPrimeMemories(t httpclient.Target, compact bool) string {
	timeout := primeStoreTimeout()
	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	fail := func(err error) string {
		if ctx.Err() == context.DeadlineExceeded {
			return formatPrimeMemoryTimeout(compact, timeout)
		}
		return formatPrimeMemoryUnavailable(compact, err)
	}
	if t.ExpectProjectID == "" {
		return fail(fmt.Errorf("missing project identity"))
	}
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return fail(err)
	}
	if _, err = conn.Handshake(ctx); err != nil {
		return fail(err)
	}
	ws := bdpWorkspace{command: desiredMemories, conn: conn, serverURL: t.String()}
	var raw json.RawMessage
	if _, err = ws.callOp(ctx, desiredMemories, nil, &raw, rejectMissing); err != nil {
		return fail(err)
	}
	c, err := bdpcatalog.Reflected()
	if err != nil {
		return fail(err)
	}
	if err = c.ValidateType(c.Op(desiredMemories).Returns, raw); err != nil {
		return fail(err)
	}
	values, err := decodeDesiredMemories(raw)
	if err != nil {
		return fail(err)
	}
	return renderPrimeMemoryPlane(values, compact)
}

func desiredCreateGate(cmd *cobra.Command, run asbuiltRunner) error {
	in, err := gatherGateCreateInput(cmd)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if in.blocksID == "" || in.gateType == "" {
		return HandleErrorRespectJSON("gate create requires --blocks and a gate type")
	}
	target, err := wire.ParseRef(in.blocksID)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	gate := buildGateIssue(in, target.ID)
	params := []wire.CallArgument{arg("ref", target), arg("title", gate.Title), arg("creator", gate.CreatedBy), arg("owner", gate.Owner)}
	if in.reason != "" {
		params = append(params, arg("reason", in.reason))
	}
	if in.awaitID != "" {
		params = append(params, arg("awaitID", in.awaitID))
	}
	if in.timeout != 0 {
		params = append(params, arg("timeout", int64(in.timeout)))
	}
	if in.gateType != "human" {
		params = append(params, arg("gateType", in.gateType))
	}
	if in.repo != "" || isGitHubGateType(in.gateType) {
		var blocked *types.Issue
		if in.repo == "" {
			t, ok := asdesiredTarget()
			if !ok {
				return HandleErrorRespectJSON("gate creation requires a connected BDP workspace")
			}
			blocked, err = desiredRestoreIssue(rootCtx, t, in.blocksID)
			if err != nil {
				return err
			}
		}
		gate.Metadata, err = gateMetadataForCreate(in, blocked)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		repo, err := githubRepoFromIssue(gate)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if repo != "" {
			params = append(params, arg("repo", repo))
		}
	}
	return run("issue/gate/createHuman", params)
}
