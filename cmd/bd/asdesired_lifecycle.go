package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/remedy"
	storeops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/validation"
	"github.com/steveyegge/beads/issueops"
)

// Bind the native commands only on an experimental BDP workspace. The catalog
// tree below owns a separate Cobra command and separate flags for every op.
var lifecyclePaths = []string{"issue/assign", "issue/promote", "issue/close", "issue/reopen", "issue/reclaim", "issue/updateOne", "issue/createOne", "issue/createBatch", "issue/createGraph", "issue/deleteOne", "issue/todo/done", "issue/human/dismiss", "issue/prunePreview", "issue/purgePreview", "issue/blockedMaintenance", "issue/pruneSweep", "issue/purgeSweep"}

func lifecycleReadOnly(path string) bool {
	return path == "issue/prunePreview" || path == "issue/purgePreview" || path == "issue/blockedMaintenance"
}

func lifecycleOperation(path string) bool {
	for _, p := range lifecyclePaths {
		if p == path {
			return true
		}
	}
	return false
}

func init() {
	if !asdesiredEnabled() {
		return
	}
	bdpAnswersForItself["prune"] = true
	bdpAnswersForItself["purge"] = true
	for cmd, path := range map[*cobra.Command]string{
		doneTodoCmd: "issue/todo/done", humanDismissCmd: "issue/human/dismiss", pruneCmd: "issue/prunePreview", purgeCmd: "issue/purgePreview", recomputeBlockedCmd: "issue/blockedMaintenance",
		createCmd: "issue/createOne", deleteCmd: "issue/deleteOne",
		assignCmd: "issue/assign", promoteCmd: "issue/promote", closeCmd: "issue/close", reopenCmd: "issue/reopen", reclaimCmd: "issue/reclaim", updateCmd: "issue/updateOne",
	} {
		native := cmd.RunE
		cmd.RunE = func(cmd *cobra.Command, words []string) error {
			t, ok := asdesiredTarget()
			// Native CRUD already routes to the generic BDP primitives on a
			// standalone scope. Issue package calls belong to a Beads service.
			if !ok || (t.V0NotOffered && (cmd == createCmd || cmd == updateCmd || cmd == deleteCmd)) {
				return native(cmd, words)
			}
			return bindLifecycle(cmd, path, words, func(path string, args []wire.CallArgument) error {
				return runAsdesired(rootCtx, t, path, args, false)
			})
		}
	}
}

func mountLifecycle(top *cobra.Command, catalog *bdpcatalog.Catalog, run asbuiltRunner) error {
	for _, path := range lifecyclePaths {
		op := catalog.Op(path)
		if op == nil || op.Safe != lifecycleReadOnly(path) || op.CLI == "" {
			return fmt.Errorf("missing write command %s", path)
		}
		if path == "issue/pruneSweep" || path == "issue/purgeSweep" {
			continue
		} // selected only by explicit --force
		if path == "issue/createBatch" {
			asbuiltChild(top, op.CLI, path).Flags().StringP("file", "f", "", op.About)
			continue
		}
		if path == "issue/createGraph" {
			// The graph plan is a mutually exclusive input to create.
			if op.Param("plan") == nil {
				return fmt.Errorf("missing graph plan parameter")
			}
			asbuiltChild(top, op.CLI, path).Flags().String("graph", "", op.Param("plan").About)
			continue
		}
		leaf := top
		for _, segment := range strings.Fields(op.CLI) {
			leaf = asbuiltChild(leaf, segment, path)
		}
		leaf.Short = op.About
		n := 0
		for _, param := range op.Params {
			var hints struct {
				Extern struct{ CLI struct{ Positional *int } }
			}
			if len(param.Metadata) > 0 && json.Unmarshal(param.Metadata, &hints) != nil {
				return fmt.Errorf("invalid parameter %s", param.Name)
			}
			if pos := hints.Extern.CLI.Positional; pos != nil {
				if *pos != n {
					return fmt.Errorf("unexpected position for %s", param.Name)
				}
				n++
				continue
			}
			switch param.Name {
			case "reason":
				if path == "issue/close" {
					registerCloseReasonFlag(leaf)
				} else {
					leaf.Flags().String("reason", "", param.About)
				}
			case "requestedId":
				leaf.Flags().String("id", "", param.About)
			case "owner": // from git configuration
			case "force":
				leaf.Flags().Bool("force", false, param.About)
			case "dryRun":
				leaf.Flags().Bool("dry-run", false, param.About)
			case "priority", "session", "parent", "type", "pattern":
				def := ""
				if path == "issue/createOne" {
					if param.Name == "type" {
						def = "task"
					}
					if param.Name == "priority" {
						def = "2"
					}
				}
				leaf.Flags().String(param.Name, def, param.About)
			case "claim":
				leaf.Flags().Bool(param.Name, false, param.About)
			case "graceNanos":
				leaf.Flags().Duration("older-than", 2*storeops.DefaultLeaseTTL, param.About)
			case "previewDetails": // native text renderer
			case "initial", "dependencies", "waitsFor", "noInheritLabels": // projected create flags
			case "limit", "ageNanos", "retainIds", "wispsPlane", "ignoreReferences": // projected sweep flags
			case "suggestNext", "continue", "noAuto": // projected close flags
			case "changes", "ifAssignee", "ifStatus": // bound by the projected native update flags
			case "ifRevision":
				leaf.Flags().String("if-revision", "", param.About)
			case "cascade":
				leaf.Flags().Bool("cascade", false, param.About)
			case "ids":
				registerReclaimScopeFlags(leaf.Flags())
			case "assignees", "labels", "labelsAny", "excludeLabels", "anyReplica": // grouped with ids
			default:
				return fmt.Errorf("unsupported lifecycle parameter %s", param.Name)
			}
		}
		leaf.Args = cobra.ExactArgs(n)
		if path == "issue/human/dismiss" {
			leaf.Args = cobra.MinimumNArgs(1)
		}
		if path == "issue/deleteOne" {
			leaf.Args = cobra.ArbitraryArgs
			leaf.Flags().String("from-file", "", "Read issue IDs from this file")
		}
		if path == "issue/createOne" {
			leaf.Args = cobra.MaximumNArgs(n)
		}
		leaf.RunE = func(cmd *cobra.Command, words []string) error { return bindLifecycle(cmd, path, words, run) }
	}
	return nil
}

func bindLifecycle(cmd *cobra.Command, path string, words []string, run asbuiltRunner) error {
	catalog, err := bdpcatalog.Reflected()
	if err != nil {
		return err
	}
	if path == "issue/createOne" && cmd.Flags().Changed("file") {
		path = "issue/createBatch"
	}
	if path == "issue/createOne" && cmd.Flags().Changed("graph") {
		path = "issue/createGraph"
	}
	op := catalog.Op(path)
	if op == nil || op.Safe != lifecycleReadOnly(path) {
		return fmt.Errorf("missing write operation %s", path)
	}
	// Reject unsupported native flags before making a call. In particular a
	// conditional write must never be downgraded to an unconditional one.
	var unsupported string
	cmd.LocalNonPersistentFlags().VisitAll(func(flag *pflag.Flag) {
		if !flag.Changed {
			return
		}
		name := flag.Name
		if (path == "issue/prunePreview" || path == "issue/purgePreview") && slices.Contains(strings.Fields("force dry-run pattern older-than limit wisps-plane ignore-references retain-ids"), name) {
			return
		}
		if (path == "issue/createOne" || path == "issue/createBatch") && slices.Contains(strings.Fields(
			"file title silent dry-run force priority type status assignee description body message body-file description-file stdin design design-file acceptance notes append-notes external-ref spec-id labels skills context label id parent no-inherit-labels deps waits-for waits-for-gate estimate ephemeral no-history storage-class mol-type wisp-type validate allow-empty-description event-category event-actor event-target event-payload due defer metadata"), name) {
			return
		}
		if path == "issue/createGraph" && slices.Contains([]string{"no-history", "dry-run"}, name) {
			return
		}
		if path == "issue/updateOne" && slices.Contains(strings.Fields(
			"title status type priority assignee description body message body-file description-file stdin design design-file acceptance acceptance-criteria notes append-notes clear-notes allow-empty-description external-ref spec-id estimate add-label remove-label set-labels parent claim ttl force if-assignee if-status if-revision session due defer await-id ephemeral persistent no-history history metadata set-metadata unset-metadata"), name) {
			return
		}
		switch name {
		case "output-mode": // runAsdesired selects the response renderer before transport.
			return
		case "older-than":
			name = "graceNanos"
		case "dry-run":
			name = "dryRun"
		case "graph":
			name = "plan"
		case "id":
			if path == "issue/reclaim" {
				name = "ids"
			} else {
				name = "requestedId"
			}
		case "if-revision":
			name = "ifRevision"
		case "from-file":
			if path == "issue/deleteOne" {
				return
			}
		case "message", "comment", "resolution", "reason-file", "suggest-next", "claim-next", "continue", "no-auto":
			if path == "issue/close" {
				return
			}
		case "assignee", "label", "label-any", "exclude-label", "any-replica":
			if path == "issue/reclaim" {
				return
			}
		}
		if op.Param(name) == nil && name != "json" {
			unsupported = flag.Name
		}
	})
	if unsupported != "" {
		return HandleErrorRespectJSON("%s does not support --%s", path, unsupported)
	}
	var args []wire.CallArgument
	add := func(name string, value any) { args = append(args, wire.CallArgument{Name: name, Value: value}) }
	if path == "issue/createOne" || path == "issue/createBatch" || path == "issue/createGraph" {
		return bindLifecycleCreate(cmd, op, words, run)
	}
	if lifecycleReadOnly(path) {
		if len(words) > 0 {
			return HandleErrorRespectJSON("%s takes no positional arguments", path)
		}
		if path != "issue/blockedMaintenance" {
			dry, _ := cmd.Flags().GetBool("dry-run")
			force, _ := cmd.Flags().GetBool("force")
			pattern, _ := cmd.Flags().GetString("pattern")
			older, _ := cmd.Flags().GetString("older-than")
			plane, _ := cmd.Flags().GetBool("wisps-plane")
			if (path == "issue/prunePreview" || plane) && pattern == "" && older == "" {
				return HandleErrorRespectJSON("supply --pattern or --older-than")
			}
			add("dryRun", dry)
			if pattern != "" {
				add("pattern", pattern)
			}
			if older != "" {
				age, err := parseOlderThan(older)
				if err != nil {
					return HandleErrorRespectJSON("invalid --older-than: %v", err)
				}
				add("ageNanos", int64(age))
			}
			if plane {
				add("wispsPlane", true)
			}
			if retain, _ := cmd.Flags().GetBool("retain-ids"); retain {
				add("retainIds", true)
			}
			if ignore, _ := cmd.Flags().GetBool("ignore-references"); ignore {
				add("ignoreReferences", true)
			}
			if limit, _ := cmd.Flags().GetInt("limit"); limit != 0 {
				if limit < 0 {
					return HandleErrorRespectJSON("--limit must not be negative")
				}
				add("limit", limit)
			}
			if force && !dry {
				path = strings.TrimSuffix(path, "Preview") + "Sweep"
				add("force", true)
			}
		}
		return run(path, args)
	}
	if path == "issue/reclaim" {
		grace, err := cmd.Flags().GetDuration("older-than")
		if err != nil || grace < 0 {
			return HandleErrorRespectJSON("invalid reclaim grace period")
		}
		add("graceNanos", int64(grace))
		filter, err := reclaimFilterFromFlags(cmd)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		for _, field := range []struct {
			name   string
			values []string
		}{{"ids", filter.IDs}, {"assignees", filter.Assignees}, {"labels", filter.Labels}, {"labelsAny", filter.LabelsAny}, {"excludeLabels", filter.ExcludeLabels}} {
			if len(field.values) > 0 {
				add(field.name, field.values)
			}
		}
		if filter.AnyReplica {
			add("anyReplica", true)
		}
		if dry, _ := cmd.Flags().GetBool("dry-run"); dry {
			add("dryRun", true)
		}
		return run(path, args)
	}
	if op.Param("ifRevision") != nil {
		rev, err := parseIfRevisionFlag(cmd)
		if err != nil {
			return err
		}
		if rev != nil {
			add("ifRevision", types.RevisionToken(*rev))
		}
	}
	if path == "issue/deleteOne" {
		if !jsonOutput && !isQuiet() {
			add("previewDetails", true)
		}
		ids := slices.Clone(words)
		if file, _ := cmd.Flags().GetString("from-file"); file != "" {
			more, err := readIssueIDsFromFile(file)
			if err != nil {
				return HandleErrorRespectJSON("reading file: %v", err)
			}
			ids = append(ids, more...)
		}
		ids = uniqueStrings(ids)
		if len(ids) == 0 || (len(ids) > 1 && cmd.Flags().Changed("if-revision")) {
			return HandleErrorRespectJSON("supply issue IDs, or a single ID with --if-revision")
		}
		refs := make([]wire.Ref, 0, len(ids))
		for _, id := range ids {
			ref, err := wire.ParseRef(id)
			if err != nil || ref.ID == "" || ref.Pinned() || strings.HasPrefix(ref.ID, "external:") {
				return HandleErrorRespectJSON("supply unversioned local issue ids")
			}
			refs = append(refs, ref)
		}
		add("refs", refs)
		force, _ := cmd.Flags().GetBool("force")
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		add("force", force)
		add("dryRun", dryRun)
		if cascade, _ := cmd.Flags().GetBool("cascade"); cascade {
			add("cascade", true)
		}
		return run(path, args)
	}
	count := 1
	if path == "issue/human/dismiss" && len(words) > 0 {
		reason, _ := cmd.Flags().GetString("reason")
		reason, _, err = textFromSources(textSources{flagText: reason, flagName: "--reason", flagSet: cmd.Flags().Changed("reason"), positional: words[1:]})
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if reason = strings.TrimSpace(reason); reason != "" {
			add("reason", reason)
		}
		words = words[:1]
	}
	if path == "issue/assign" {
		count = 2
	}
	if len(words) != count {
		return HandleErrorRespectJSON("%s requires %d arguments", path, count)
	}
	ref, err := wire.ParseRef(words[0])
	if err != nil || ref.ID == "" || ref.Pinned() || strings.HasPrefix(ref.ID, "external:") {
		return HandleErrorRespectJSON("supply one unversioned local issue id")
	}
	if op.Param("refs") != nil {
		add("refs", []wire.Ref{ref})
	} else {
		add("ref", ref)
	}
	if path == "issue/assign" || path == "issue/close" {
		if force, _ := cmd.Flags().GetBool("force"); force {
			add("force", true)
		}
	}
	switch path {
	case "issue/assign":
		add("assignee", normalizeAssigneeInput(words[1]))
	case "issue/updateOne":
		if err := bindUpdateChanges(cmd, add); err != nil {
			return err
		}
	case "issue/close":
		suggest, _ := cmd.Flags().GetBool("suggest-next")
		advance, _ := cmd.Flags().GetBool("continue")
		noAuto, _ := cmd.Flags().GetBool("no-auto")
		claimNext, _ := cmd.Flags().GetBool("claim-next")
		if cmd.Flags().Changed("if-revision") && (suggest || advance || claimNext) {
			return HandleErrorRespectJSON("--if-revision does not support --continue, --suggest-next, or --claim-next")
		}
		if claimNext && !advance {
			return HandleErrorRespectJSON("close with a next claim: the server does not apply the external-dependency policy, so its claim could take externally blocked work; nothing was closed; close without --claim-next, then run bd ready --claim")
		}
		if noAuto && !advance {
			return HandleErrorRespectJSON("--no-auto requires --continue")
		}
		if suggest {
			add("suggestNext", true)
		}
		if advance {
			add("continue", true)
			add("noAuto", noAuto)
		}
		var reasons []string
		if cmd.Flags().Lookup("resolution") != nil {
			reasons, _, err = resolveCloseReasons(cmd, words)
			if err != nil {
				return err
			}
		} else {
			reason, _ := cmd.Flags().GetString("reason")
			if !cmd.Flags().Changed("reason") {
				reason = "Closed"
			}
			reasons = []string{reason}
		}
		if err := validateCloseReasons(reasons); err != nil {
			return err
		}
		add("reason", reasons[0])
		session, _ := cmd.Flags().GetString("session")
		if session == "" {
			session, _ = ambientSession()
		}
		if session != "" {
			add("session", session)
		}
	case "issue/promote", "issue/reopen", "issue/todo/done":
		if reason, _ := cmd.Flags().GetString("reason"); reason != "" {
			add("reason", reason)
		}
	}
	return run(path, args)
}

func printLifecycle(path string, raw json.RawMessage, ref wire.Ref, refs []wire.Ref, args []wire.CallArgument) error {
	var reason string
	for _, arg := range args {
		if arg.Name == "reason" {
			reason, _ = arg.Value.(string)
		}
	}
	if path == "issue/close" {
		if len(raw) > 0 && raw[0] == '[' {
			var rows []closedIssueJSON
			if json.Unmarshal(raw, &rows) != nil || len(rows) != 1 || len(refs) != 1 || rows[0].Issue == nil || rows[0].ID != refs[0].ID {
				return HandleErrorRespectJSON("invalid close result")
			}
			if jsonOutput {
				return outputJSON(raw)
			}
			printLifecycleClosed(rows[0], reason)
			return nil
		}
		var reply struct {
			Closed    []closedIssueJSON
			Unblocked []*types.Issue
			Advance   *issueops.AdvanceResult
			Warning   string
		}
		if err := json.Unmarshal(raw, &reply); err != nil {
			return err
		}
		if len(refs) != 1 || len(reply.Closed) != 1 || reply.Closed[0].Issue == nil || reply.Closed[0].ID != refs[0].ID {
			return HandleErrorRespectJSON("invalid close result")
		}
		if !jsonOutput {
			printLifecycleClosed(reply.Closed[0], reason)
		}
		if reply.Warning != "" {
			fmt.Fprintf(os.Stderr, "Warning: %s\n", reply.Warning)
		}
		if len(reply.Unblocked) > 0 {
			if !jsonOutput {
				printNewlyUnblocked(reply.Unblocked)
				return nil
			}
			return outputJSON(map[string]any{"closed": reply.Closed, "unblocked": reply.Unblocked})
		}
		if reply.Advance != nil {
			step := continueResultOf(*reply.Advance)
			if step != nil {
				if step.AutoAdvanced && step.NextStep != nil {
					SetLastTouchedID(step.NextStep.ID)
				}
				if !jsonOutput {
					PrintContinueResult(step)
					return nil
				}
				return outputJSON(map[string]any{"closed": reply.Closed, "continue": step})
			}
		}
		if !jsonOutput {
			return nil
		}
		return outputJSON(reply.Closed)
	}
	switch path {
	case "issue/blockedMaintenance":
		return renderRecomputeBlockedServerMaintained()
	case "issue/todo/done", "issue/human/dismiss":
		var row types.Issue
		if json.Unmarshal(raw, &row) != nil || row.ID != ref.ID || row.Status != types.StatusClosed {
			return HandleErrorRespectJSON("invalid close reply")
		}
		if path == "issue/todo/done" {
			if !jsonOutput {
				fmt.Printf("Closed %s\n", ui.RenderID(row.ID))
				return nil
			}
			reason := "Completed"
			for _, arg := range args {
				if arg.Name == "reason" {
					reason, _ = arg.Value.(string)
				}
			}
			return outputJSONRaw(map[string]any{"closed": []string{row.ID}, "reason": reason})
		}
		fmt.Printf("%s Bead %s dismissed.\n", ui.RenderPass("✔"), row.ID)
		return nil
	case "issue/prunePreview", "issue/purgePreview", "issue/pruneSweep", "issue/purgeSweep":
		var result issueops.SweepResult
		preview := strings.HasSuffix(path, "Preview")
		if json.Unmarshal(raw, &result) != nil || result.DryRun != preview {
			return HandleErrorRespectJSON("invalid sweep result")
		}
		var limit int
		var dry, plane bool
		var pattern, older string
		for _, arg := range args {
			switch arg.Name {
			case "limit":
				limit, _ = arg.Value.(int)
			case "dryRun":
				dry, _ = arg.Value.(bool)
			case "wispsPlane":
				plane, _ = arg.Value.(bool)
			case "pattern":
				pattern, _ = arg.Value.(string)
			case "ageNanos":
				age, _ := arg.Value.(int64)
				older = time.Duration(age).String()
			}
		}
		scope := purgeScope{cmdName: "purge", pastTense: "purged", countKey: "purged_count", dryRunCountKey: "purge_count", subjectNoun: "closed ephemeral bead", tier: issueops.SweepEphemeral}
		if strings.HasPrefix(path, "issue/prune") {
			scope = purgeScope{cmdName: "prune", pastTense: "pruned", countKey: "pruned_count", dryRunCountKey: "prune_count", subjectNoun: "closed bead", tier: issueops.SweepDurable, reportsReferences: true}
		} else if plane {
			scope.tier = issueops.SweepWispsPlane
			scope.subjectNoun = "closed wisps-plane bead"
		}
		warnSweepDefenseSkips(result.Skipped)
		switch {
		case result.Swept == 0:
			return emitSweepEmpty(scope, older, pattern, limit, result)
		case dry:
			return emitSweepDryRun(scope, limit, result)
		case preview:
			return emitSweepConfirm(scope, older, pattern, limit, result)
		default:
			commandDidWrite.Store(true)
			commandMayEmptyJSONLExport.Store(true)
			return emitSweepResult(scope, limit, result)
		}
	case "issue/createGraph":
		var result GraphApplyResult
		if json.Unmarshal(raw, &result) != nil || len(result.IDs) == 0 {
			return HandleErrorRespectJSON("invalid graph result")
		}
		return printGraphApplyResult(&result)
	case "issue/createBatch":
		var rows []*types.Issue
		if err := json.Unmarshal(raw, &rows); err != nil {
			return err
		}
		if len(rows) == 0 {
			return HandleErrorRespectJSON("empty batch result")
		}
		return reportMarkdownBatch(rows, createInput{jsonOutput: jsonOutput, markdownFile: lifecycleCreateOutput.markdownFile})
	case "issue/createOne":
		var dry bool
		for _, arg := range args {
			if arg.Name == "dryRun" {
				dry, _ = arg.Value.(bool)
			}
		}
		var row types.Issue
		if json.Unmarshal(raw, &row) != nil || row.ID == "" && !dry {
			return HandleErrorRespectJSON("invalid create result")
		}
		row.Dependencies = nil
		row.Comments = nil
		if jsonOutput {
			return outputJSON(row)
		}
		switch {
		case dry:
			renderCreateDryRunPreview(&row, row.Labels, lifecycleCreateOutput.deps)
		case lifecycleCreateOutput.silent:
			fmt.Println(row.ID)
		default:
			debug.PrintNormal("%s Created issue: %s\n", ui.RenderPass("✓"), formatFeedbackID(row.ID, row.Title))
			debug.PrintNormal("  Priority: P%d\n", row.Priority)
			debug.PrintNormal("  Status: %s\n", row.Status)
		}
		return nil
	case "issue/deleteOne":
		var result issueops.DeleteResult
		var force, dryRun, cascade bool
		for _, arg := range args {
			switch arg.Name {
			case "cascade":
				cascade, _ = arg.Value.(bool)
			case "force":
				force, _ = arg.Value.(bool)
			case "dryRun":
				dryRun, _ = arg.Value.(bool)
			}
		}
		if len(refs) == 0 || json.Unmarshal(raw, &result) != nil || result.DryRun != (dryRun || !force) || result.Deleted != len(result.DeletedIDs) || (!cascade && result.Deleted != len(refs)) {
			return HandleErrorRespectJSON("invalid deletion result")
		}
		ids := make([]string, 0, len(refs))
		for _, ref := range refs {
			if !slices.Contains(result.DeletedIDs, ref.ID) {
				return HandleErrorRespectJSON("missing deleted id %s", ref.ID)
			}
			ids = append(ids, ref.ID)
		}
		if !jsonOutput {
			return printLifecycleDeletion(raw, ids, cascade, dryRun, result)
		}
		if result.DryRun {
			return outputDeletionPreview(ids, nil, cascade, dryRun, &result, nil, true)
		}
		if len(ids) > 1 || cascade {
			return outputJSON(map[string]any{"deleted": ids, "deleted_count": result.Deleted, "dependencies_removed": result.Dependencies, "labels_removed": result.Labels, "events_removed": result.Events, "references_updated": result.ReferencesUpdated, "orphaned_issues": result.Orphaned, "deleted_ids": result.DeletedIDs})
		}
		return outputJSON(map[string]any{"deleted": refs[0].ID, "dependencies_removed": result.Dependencies, "references_updated": result.ReferencesUpdated})
	case "issue/reclaim":
		var rows []types.ReclaimedLease
		if err := json.Unmarshal(raw, &rows); err != nil {
			return err
		}
		var scoped, dry bool
		for _, arg := range args {
			switch arg.Name {
			case "dryRun":
				dry, _ = arg.Value.(bool)
			case "ids", "assignees", "labels", "labelsAny", "excludeLabels":
				scoped = true
			}
		}
		return renderReclaim(rows, scoped, dry)
	case "issue/assign", "issue/promote":
		var row types.Issue
		if json.Unmarshal(raw, &row) != nil || row.ID != ref.ID {
			return HandleErrorRespectJSON("invalid %s reply", path)
		}
		if path == "issue/promote" {
			return printPromoteResult(row.ID, &row)
		}
		if jsonOutput {
			return outputJSON(row)
		}
		if row.Assignee == "" {
			fmt.Printf("%s Unassigned %s\n", ui.RenderPass("✓"), formatFeedbackID(row.ID, row.Title))
		} else {
			fmt.Printf("%s Assigned %s to %s\n", ui.RenderPass("✓"), formatFeedbackID(row.ID, row.Title), remedy.PrintedValue(row.Assignee))
		}
		return nil
	default:
		var rows []types.Issue
		if json.Unmarshal(raw, &rows) != nil || len(refs) != 1 || len(rows) > 1 || len(rows) == 1 && rows[0].ID != refs[0].ID {
			return HandleErrorRespectJSON("invalid %s reply", path)
		}
		if len(rows) == 0 {
			if path == "issue/updateOne" {
				return HandleErrorRespectJSON("missing update result")
			}
			return nil
		}
		if jsonOutput {
			return outputJSON(raw)
		}
		if path == "issue/reopen" {
			if reason != "" {
				reason = ": " + remedy.PrintedValue(reason)
			}
			fmt.Printf("%s Reopened %s%s\n", ui.RenderAccent("↻"), rows[0].ID, reason)
		} else {
			debug.PrintNormal("%s Updated issue: %s\n", ui.RenderPass("✓"), formatFeedbackID(rows[0].ID, rows[0].Title))
		}
		return nil
	}
}

func printLifecycleClosed(row closedIssueJSON, reason string) {
	reportMoleculeAutoClose(row.AutoClosedMolecule, row.MoleculeAutoCloseRefusal)
	debug.PrintNormal("%s Closed %s: %s\n", ui.RenderPass("✓"), printedFeedbackID(row.ID, row.Title), remedy.PrintedValue(reason))
}

// The synchronous Cobra invocation owns the renderer options just as it owns
// jsonOutput. They stay local and are restored even if the call fails.
type createOutputOptions struct {
	silent       bool
	markdownFile string
	deps         []string
}

var lifecycleCreateOutput createOutputOptions

func bindLifecycleCreate(cmd *cobra.Command, op *bdpcatalog.Operation, words []string, run asbuiltRunner) error {
	args := []wire.CallArgument{{Name: "owner", Value: getOwner()}}
	if op.Path == "issue/createGraph" {
		if len(words) != 0 {
			return HandleErrorRespectJSON("cannot specify both title and --graph")
		}
		file, _ := cmd.Flags().GetString("graph")
		raw, err := os.ReadFile(file) // #nosec G304 -- explicit CLI plan path
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if err := op.Validate(op.Param("plan"), raw); err != nil {
			return HandleErrorRespectJSON("invalid graph plan: %v", err)
		}
		var plan GraphApplyPlan
		if err := json.Unmarshal(raw, &plan); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		var opts GraphApplyOptions
		opts.Force, _ = cmd.Flags().GetBool("force")
		opts.Ephemeral, _ = cmd.Flags().GetBool("ephemeral")
		opts.NoHistory, _ = cmd.Flags().GetBool("no-history")
		if err := opts.Validate(); err != nil {
			return HandleErrorRespectJSON("invalid graph options: %v", err)
		}
		if _, err := validateFullGraphPlan(&plan, graphPlanConfig{}, opts, true); err != nil {
			return HandleErrorRespectJSON("invalid graph plan: %v", err)
		}
		if dry, _ := cmd.Flags().GetBool("dry-run"); dry {
			return emitGraphApplyDryRun(&plan, opts)
		}
		if opts.Force {
			args = append(args, wire.CallArgument{Name: "force", Value: true})
		}
		if opts.Ephemeral {
			args = append(args, wire.CallArgument{Name: "ephemeral", Value: true})
		}
		if opts.NoHistory {
			args = append(args, wire.CallArgument{Name: "noHistory", Value: true})
		}
		args = append(args, wire.CallArgument{Name: "plan", Value: json.RawMessage(raw)})
		return run(op.Path, args)
	}
	in, err := gatherCreateInput(cmd, words)
	if err != nil {
		return err
	}
	prior := lifecycleCreateOutput
	lifecycleCreateOutput = createOutputOptions{silent: in.silent, markdownFile: in.markdownFile, deps: in.deps}
	defer func() { lifecycleCreateOutput = prior }()
	add := func(name string, v any) { args = append(args, wire.CallArgument{Name: name, Value: v}) }
	if in.force {
		add("force", true)
	}
	if op.Path == "issue/createBatch" {
		if in.markdownFile == "" {
			return HandleErrorRespectJSON("supply a markdown file")
		}
		templates, err := parseMarkdownFile(in.markdownFile)
		if err != nil {
			return HandleErrorRespectJSON("parsing markdown file: %v", err)
		}
		if len(templates) == 0 {
			return HandleErrorRespectJSON("no issues found in markdown file")
		}
		req, err := buildMarkdownBatchRequest(templates, in)
		if err != nil {
			return err
		}
		items := make([]map[string]any, 0, len(req.Items))
		for _, item := range req.Items {
			initial, err := initialCreateFields(item.Issue)
			if err != nil {
				return err
			}
			entry := map[string]any{"title": item.Issue.Title, "type": item.Issue.IssueType, "initial": initial}
			if !item.DefaultPriority {
				entry["priority"] = item.Issue.Priority
			}
			if len(item.Dependencies) > 0 {
				entry["dependencies"] = item.Dependencies
			}
			items = append(items, entry)
		}
		add("items", items)
		add("provenance", req.Provenance)
		return run(op.Path, args)
	}
	if err := runCreateLintIssue(in); err != nil {
		return err
	}
	if in.explicitID != "" {
		if _, err := validation.ValidateIDFormat(in.explicitID); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		add("requestedId", map[string]string{"kind": "exact", "value": in.explicitID})
	}
	if in.parentID != "" {
		ref, err := wire.ParseRef(in.parentID)
		if err != nil || ref.ID == "" || ref.Pinned() {
			return HandleErrorRespectJSON("supply a local unversioned parent id")
		}
		add("parent", ref)
	}
	if in.noInheritLabels {
		add("noInheritLabels", true)
	}
	if in.dryRun {
		add("dryRun", true)
	}
	deps, err := parseDepSpecs(in.deps)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if len(deps) > 0 {
		add("dependencies", createDependencyRequests(deps))
	}
	waits, err := buildWaitsFor(in.waitsFor, in.waitsForGate, in.waitsForGateSet)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if waits != nil {
		add("waitsFor", waitsForRequest(waits))
	}
	row := buildCreateIssueFromInput(in)
	row.Labels = in.labels
	if in.appendNotes != "" {
		if row.Notes != "" {
			row.Notes += "\n"
		}
		row.Notes += in.appendNotes
	}
	add("title", row.Title)
	add("type", row.IssueType)
	if !in.priorityDefault {
		add("priority", row.Priority)
	}
	initial, err := initialCreateFields(row)
	if err != nil {
		return err
	}
	add("initial", initial)
	return run(op.Path, args)
}

// Keep server identities, timestamps and priority selection outside the
// closed set of initial fields shared by single and markdown creates.
func initialCreateFields(row *types.Issue) (map[string]json.RawMessage, error) {
	data, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for _, name := range []string{"id", "title", "issue_type", "priority", "created_at", "updated_at", "created_by", "owner"} {
		delete(fields, name)
	}
	return fields, nil
}

// Use the same normalization and mutually exclusive flag checks as update.
// Keep absent fields distinct from explicit zeroes, empty lists and nulls.
func bindUpdateChanges(cmd *cobra.Command, add func(string, any)) error {
	claim, _ := cmd.Flags().GetBool("claim")
	ttl, err := leaseTTLFromFlags(cmd, "--claim", claim)
	if err != nil {
		return err
	}
	if ttl > 0 {
		return HandleErrorRespectJSON("%v", unsupportedRemoteLeaseTTL("claim"))
	}
	in, err := gatherUpdateWithStatus(cmd, func(status string) error {
		if strings.TrimSpace(status) == "" {
			return HandleErrorRespectJSON("status cannot be empty")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if isUpdateInputNoop(in) {
		return HandleErrorRespectJSON("supply an update or --claim")
	}
	if in.force {
		add("force", true)
	}
	if in.ifAssignee != nil {
		add("ifAssignee", *in.ifAssignee)
	}
	if in.ifStatus != nil {
		add("ifStatus", *in.ifStatus)
	}
	if claim {
		add("claim", true)
	}
	// The server handles clearing a deferred status against its current row.
	patch, err := proxiedUpdatePatch(in, &types.Issue{})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if patch.Priority.Set {
		add("priority", patch.Priority.Value)
	}
	changes := map[string]any{}
	if patch.Title.Set {
		changes["title"] = patch.Title.Value
	}
	if patch.Description.Set {
		changes["description"] = patch.Description.Value
	}
	if patch.Design.Set {
		changes["design"] = patch.Design.Value
	}
	if patch.AcceptanceCriteria.Set {
		changes["acceptance"] = patch.AcceptanceCriteria.Value
	}
	if patch.Notes.Set {
		changes["notes"] = patch.Notes.Value
	}
	if patch.AppendNotes.Set {
		changes["appendNotes"] = patch.AppendNotes.Value
	}
	if patch.SpecID.Set {
		changes["specId"] = patch.SpecID.Value
	}
	if patch.AwaitID.Set {
		changes["awaitId"] = patch.AwaitID.Value
	}
	if patch.ClosedBySession.Set {
		changes["closedBySession"] = patch.ClosedBySession.Value
	}
	if patch.Assignee.Set {
		changes["assignee"] = patch.Assignee.Value
	}
	if patch.ParentID.Set {
		changes["parentId"] = patch.ParentID.Value
	}
	if patch.Status.Set {
		changes["status"] = patch.Status.Value
	}
	if patch.IssueType.Set {
		changes["type"] = patch.IssueType.Value
	}
	if patch.EstimatedMinutes.Set {
		changes["estimate"] = patch.EstimatedMinutes.Value
	}
	if patch.ExternalRef.Set {
		changes["externalRef"] = patch.ExternalRef.Value
	}
	if patch.DueAt.Set {
		changes["dueAt"] = patch.DueAt.Value
	}
	if patch.DeferUntil.Set {
		changes["deferUntil"] = patch.DeferUntil.Value
	}
	if patch.Persistence.Set {
		changes["persistence"] = patch.Persistence.Value
	}
	if patch.Labels.Replace.Set {
		changes["setLabels"] = append([]string{}, patch.Labels.Replace.Value...)
	}
	if patch.Metadata.Merge.Set {
		changes["mergeMetadata"] = patch.Metadata.Merge.Value
	}
	if len(patch.Labels.Add) > 0 {
		changes["addLabels"] = patch.Labels.Add
	}
	if len(patch.Labels.Remove) > 0 {
		changes["removeLabels"] = patch.Labels.Remove
	}
	if len(patch.Metadata.Set) > 0 {
		changes["setMetadata"] = patch.Metadata.Set
	}
	if len(patch.Metadata.Unset) > 0 {
		changes["unsetMetadata"] = patch.Metadata.Unset
	}
	if len(changes) > 0 {
		add("changes", changes)
	}
	return nil
}

func printLifecycleDeletion(raw json.RawMessage, ids []string, cascade, dry bool, result issueops.DeleteResult) error {
	single := len(ids) == 1 && !cascade
	if !result.DryRun {
		if single {
			fmt.Printf("%s Deleted %s\n", ui.RenderPass("✓"), ids[0])
			fmt.Printf("  Removed %d dependency link(s)\n", result.Dependencies)
			fmt.Printf("  Updated text references in %d issue(s)\n", result.ReferencesUpdated)
		} else {
			renderDeleteProxiedResult(&deleteInput{ids: ids, cascade: cascade}, result)
		}
		return nil
	}
	if isQuiet() {
		return nil
	}
	var details struct {
		Titles    map[string]string
		Connected map[string]*types.Issue
		Incoming  []*types.Issue
		Edges     []*types.Dependency
	}
	if err := json.Unmarshal(raw, &details); err != nil {
		return err
	}
	issues := make(map[string]*types.Issue)
	for id, title := range details.Titles {
		issues[id] = &types.Issue{ID: id, Title: title}
	}
	if single {
		if issues[ids[0]] == nil {
			return HandleErrorRespectJSON("missing preview target")
		}
		return renderSingleDeleteDetails(ids[0], issues[ids[0]], dry, result, details.Connected, details.Incoming, details.Edges)
	}
	if err := outputDeletionPreview(ids, issues, cascade, dry, &result, nil, false); err != nil {
		return err
	}
	if !dry {
		fmt.Printf("\n%s\n", ui.RenderWarn("This operation cannot be undone!"))
		if cascade {
			fmt.Printf("To proceed with cascade deletion, run: %s\n", ui.RenderWarn("bd delete "+strings.Join(ids, " ")+" --cascade --force"))
		} else {
			fmt.Printf("To proceed, run: %s\n", ui.RenderWarn("bd delete "+strings.Join(ids, " ")+" --force"))
		}
	}
	return nil
}
