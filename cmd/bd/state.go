// Package main implements the bd CLI state management commands.
// These commands provide convenient access to the labels-as-state pattern
// documented in docs/core-concepts/labels.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/issueops"
)

// resolveStateTarget reads one issue's detail view for the state commands, on
// whichever route this invocation is on.
//
// STATE IS LABELS, so this is the same two moves `bd label list` makes after
// ga-26w10: resolve the positional argument to the exact id the roles take,
// then ask issueops.Reader for the detail view, whose Labels are already
// hydrated and already sorted. There is no label-shaped read here and no plane
// to choose — Reader.Get's issue-then-wisp lookup finds an ephemeral row on its
// own, which is how the DIRECT route acquires wisp support it never had: it
// used to call store.GetLabels, which only ever reads the durable table.
//
// Resolution stays a front-door job, and stays shared with `bd label`:
// GetRequest.ID is exact by contract, so the partial-id affordance the direct
// route offers cannot live below this line.
func resolveStateTarget(ctx context.Context, issueID string) (*issueops.IssueDetails, error) {
	fullID, err := resolveLabelTarget(ctx, issueID)
	if err != nil {
		return nil, err
	}
	reader, err := openIssueReader()
	if err != nil {
		return nil, err
	}
	details, err := reader.Get(ctx, issueops.GetRequest{ID: fullID})
	if errors.Is(err, storage.ErrNotFound) {
		return nil, errors.New("not found")
	}
	if err != nil {
		return nil, err
	}
	return details, nil
}

var stateCmd = &cobra.Command{
	Use:     "state <issue-id> <dimension>",
	GroupID: "issues",
	Short:   "Query the current value of a state dimension",
	Long: `Query the current value of a state dimension from an issue's labels.

State labels follow the convention <dimension>:<value>, for example:
  patrol:active
  mode:degraded
  health:healthy

This command extracts the value for a given dimension.

Examples:
  bd state witness-abc patrol     # Output: active
  bd state witness-abc mode       # Output: normal
  bd state witness-abc health     # Output: healthy`,
	Args:          cobra.ExactArgs(2),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("state")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		return runState(rootCtx, args[0], args[1])
	},
}

func runState(ctx context.Context, issueID, dimension string) error {
	if t, ok := asdesiredTarget(); ok {
		return runAsdesiredState(ctx, t, issueID, dimension)
	}
	details, err := resolveStateTarget(ctx, issueID)
	if err != nil {
		return HandleErrorRespectJSON("resolving %s: %v", issueID, err)
	}

	value, _ := findStateLabel(details.Labels, dimension)
	return printState(details.ID, dimension, value)
}

func printState(issueID, dimension, value string) error {
	if jsonOutput {
		result := map[string]interface{}{
			"issue_id":  issueID,
			"dimension": dimension,
			"value":     value,
		}
		if value == "" {
			result["value"] = nil
		}
		return outputJSON(result)
	}

	if value == "" {
		fmt.Printf("(no %s state set)\n", dimension)
	} else {
		fmt.Println(value)
	}
	return nil
}

var setStateCmd = &cobra.Command{
	Use:     "set-state <issue-id> <dimension>=<value>",
	GroupID: "issues",
	Short:   "Set operational state (creates event + updates label)",
	Long: `Atomically set operational state on an issue.

This command:
1. Creates an event bead recording the state change (source of truth)
2. Removes every label of the dimension (each label starting with <dimension>:)
3. Adds the new dimension:value label (fast lookup cache)

State labels follow the convention <dimension>:<value>, for example:
  patrol:active, patrol:muted
  mode:normal, mode:degraded
  health:healthy, health:failing

Examples:
  bd set-state agent-abc patrol=muted --reason "Investigating stuck worker"
  bd set-state agent-abc mode=degraded --reason "High error rate detected"
  bd set-state agent-abc health=healthy

The --reason flag provides context for the event bead (recommended).`,
	Args:          cobra.ExactArgs(2),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("set-state")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		issueID := args[0]
		stateSpec := args[1]

		parts := strings.SplitN(stateSpec, "=", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return HandleErrorRespectJSON("invalid state format %q, expected <dimension>=<value>", stateSpec)
		}
		dimension := parts[0]
		newValue := parts[1]

		reason, _ := cmd.Flags().GetString("reason")

		CheckReadonly("set-state")

		return runSetState(rootCtx, issueID, dimension, newValue, reason)
	},
}

func runSetState(ctx context.Context, issueID, dimension, newValue, reason string) error {
	details, err := resolveStateTarget(ctx, issueID)
	if err != nil {
		return HandleErrorRespectJSON("resolving %s: %v", issueID, err)
	}
	fullID := details.ID

	newLabel := dimension + ":" + newValue
	// The dimension's labels as read, which can be more than one: a stale
	// read-modify-write elsewhere can leave two values behind (GH#5657). Only
	// a dimension holding exactly the requested label is already set; any
	// other shape is healed by the prefix patch below.
	held := stateLabelValues(details.Labels, dimension)
	oldValue := ""
	for _, value := range held {
		if value != newValue {
			oldValue = value
			break
		}
	}

	if len(held) == 1 && held[0] == newValue {
		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"issue_id":  fullID,
				"dimension": dimension,
				"value":     newValue,
				"changed":   false,
			})
		}
		fmt.Printf("(no change: %s already set to %s)\n", dimension, newValue)
		return nil
	}

	eventTitle := fmt.Sprintf("State change: %s → %s", dimension, newValue)
	eventDesc := ""
	if oldValue != "" {
		eventDesc = fmt.Sprintf("Changed %s from %s to %s", dimension, oldValue, newValue)
	} else {
		eventDesc = fmt.Sprintf("Set %s to %s", dimension, newValue)
	}
	if reason != "" {
		// The same marker types.GateDescription writes, from the one constant
		// that owns its spelling — types.GateReason reads any description
		// carrying it, so the two writers must not drift apart by accident.
		eventDesc += types.ReasonMarker + reason
	}

	lifecycle, err := openIssueLifecycle()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	// The role commits its own Dolt version inside the storage layer, so
	// `--dolt-auto-commit batch` is deferred on the CONTEXT rather than by
	// blanking a commit message — see applyLabelEdit in cmd/bd/label.go.
	ctx, err = issueOpsContext(ctx)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	// The swap's shape is settled before the event is written: see
	// setStateLabelPatch. The proxied-server route is a local transaction and
	// takes the prefix, so only the global store can need asking.
	var prober storage.DoltStorage
	if !usesProxiedServer() {
		prober = store
	}
	labelPatch, err := setStateLabelPatch(ctx, prober, dimension, newLabel, details.Labels)
	if err != nil {
		return HandleErrorRespectJSON("setting %s: %v; no event was written", dimension, err)
	}

	// THE EVENT IS CREATED IN THE PLANE ITS SUBJECT LIVES IN, and the role
	// is what makes that a copied fact instead of a chosen one. The
	// retired proxied route branched here between IssueUseCase().CreateWisp
	// and CreateIssue; the retired direct route branched not at all and put
	// every event in the durable table, so a wisp's state history landed
	// beside issues that outlive it. Carrying the subject's own retention
	// mode onto the event says the SAME thing to both routes, and it is
	// checked rather than trusted: a guarded create refuses a parent edge it
	// could not write, so an event that disagreed with its subject's plane
	// fails the command instead of silently landing in the wrong table.
	created, err := lifecycle.Create(ctx, issueops.CreateRequest{
		Actor: currentActor(),
		Issue: &types.Issue{
			Title:       eventTitle,
			Description: eventDesc,
			Status:      types.StatusClosed,
			Priority:    4,
			IssueType:   types.TypeEvent,
			Ephemeral:   details.Ephemeral,
			NoHistory:   details.NoHistory,
		},
		ParentID: fullID,
	})
	if err != nil {
		return HandleErrorRespectJSON("creating event: %v", err)
	}
	commandDidWrite.Store(true)
	eventID := created.Issue.ID

	// ONE PATCH SWAPS THE DIMENSION. Both retired routes removed the old
	// label and added the new one as two writes, and both treated a failed
	// removal as a warning — which leaves an issue carrying two values for
	// one dimension, a state findStateLabel resolves by whichever the label
	// read happens to return first. The patch names the dimension by its
	// literal "<dimension>:" prefix rather than the label this command read,
	// so it drops every value the transaction sees, including one a
	// concurrent writer added after the read (GH#5657), and the dimension has
	// one value or the command failed. The plane needs no branch:
	// IssuePlaneOnly stays false and the role resolves it inside its own
	// transaction.
	if _, err := lifecycle.Update(ctx, issueops.UpdateRequest{
		Actor:   currentActor(),
		IssueID: fullID,
		Patch:   issueops.IssuePatch{Labels: labelPatch},
		// bd set-state has always edited templates; the role's template guard
		// stands down for it (issueops.UpdateRequest.AllowTemplate).
		AllowTemplate: true,
	}); err != nil {
		return HandleErrorRespectJSON("setting %s: %v", dimension, err)
	}

	if jsonOutput {
		result := map[string]interface{}{
			"issue_id":  fullID,
			"dimension": dimension,
			"old_value": oldValue,
			"new_value": newValue,
			"event_id":  eventID,
			"changed":   true,
		}
		if oldValue == "" {
			result["old_value"] = nil
		}
		return outputJSON(result)
	}

	fmt.Printf("%s Set %s = %s on %s\n", ui.RenderPass("✓"), dimension, newValue, fullID)
	if oldValue != "" {
		fmt.Printf("  Previous: %s\n", oldValue)
	}
	fmt.Printf("  Event: %s\n", eventID)
	return nil
}

// stateListCmd lists all state dimensions on an issue
var stateListCmd = &cobra.Command{
	Use:   "list <issue-id>",
	Short: "List all state dimensions on an issue",
	Long: `List all state labels (dimension:value format) on an issue.

This filters labels to only show those following the state convention.

Example:
  bd state list witness-abc
  # Output:
  #   patrol: active
  #   mode: normal
  #   health: healthy`,
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("state-list")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		return runStateList(rootCtx, args[0])
	},
}

func runStateList(ctx context.Context, issueID string) error {
	details, err := resolveStateTarget(ctx, issueID)
	if err != nil {
		return HandleErrorRespectJSON("resolving %s: %v", issueID, err)
	}
	fullID := details.ID

	states := collectStateLabels(details.Labels)

	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"issue_id": fullID,
			"states":   states,
		})
	}

	if len(states) == 0 {
		fmt.Printf("\n%s has no state labels\n", fullID)
		return nil
	}

	fmt.Printf("\n%s State for %s:\n", ui.RenderAccent("📊"), fullID)
	for dimension, value := range states {
		fmt.Printf("  %s: %s\n", dimension, value)
	}
	fmt.Println()
	return nil
}

func init() {
	// set-state flags
	setStateCmd.Flags().String("reason", "", "Reason for the state change (recorded in event)")

	// Add subcommands
	stateCmd.AddCommand(stateListCmd)

	rootCmd.AddCommand(stateCmd)
	rootCmd.AddCommand(setStateCmd)
}

// Ensure ctx is available
var _ context.Context = rootCtx

func findStateLabel(labels []string, dimension string) (string, bool) {
	prefix := dimension + ":"
	for _, label := range labels {
		if strings.HasPrefix(label, prefix) {
			return strings.TrimPrefix(label, prefix), true
		}
	}
	return "", false
}

// setStateLabelPatch is the label half of `bd set-state`: the dimension swap,
// decided BEFORE the command writes its event, so that a store that cannot
// take it never leaves an event behind for a change that did not happen.
//
// Every local route, and a bd serve advertising issues.update.labelPrefixes,
// takes the literal "<dimension>:" prefix (LabelPatch.RemovePrefixes). The
// update evaluates it against the labels its own transaction sees, so every
// value of the dimension goes, including one a concurrent writer added after
// this command's read (GH#5657). An older bd serve refuses that member, so
// against one the swap names the exact labels the read found instead: every
// value of the dimension except the new one, the shape set-state sent before
// the prefix existed, with that shape's race. s is the store to ask, or nil
// for a route that needs no asking. A probe that fails is an error, not a
// guess: the caller has written nothing yet.
func setStateLabelPatch(ctx context.Context, s storage.DoltStorage, dimension, newLabel string, labels []string) (issueops.LabelPatch, error) {
	prefix := dimension + ":"
	served := true
	if s != nil {
		var err error
		if served, err = storage.ServesLabelPrefixPatch(ctx, s); err != nil {
			return issueops.LabelPatch{}, fmt.Errorf("reading whether the server takes issues.update.labelPrefixes: %w", err)
		}
	}
	if served {
		return issueops.LabelPatch{RemovePrefixes: []string{prefix}, Add: []string{newLabel}}, nil
	}
	var remove []string
	for _, label := range labels {
		if strings.HasPrefix(label, prefix) && label != newLabel {
			remove = append(remove, label)
		}
	}
	return issueops.LabelPatch{Add: []string{newLabel}, Remove: remove}, nil
}

// stateLabelValues lists every value labels holds for dimension, in label
// order: the literal "<dimension>:" prefix, the same match the set-state
// patch's RemovePrefixes uses.
func stateLabelValues(labels []string, dimension string) []string {
	prefix := dimension + ":"
	var values []string
	for _, label := range labels {
		if strings.HasPrefix(label, prefix) {
			values = append(values, strings.TrimPrefix(label, prefix))
		}
	}
	return values
}

func collectStateLabels(labels []string) map[string]string {
	states := make(map[string]string)
	for _, label := range labels {
		if index := strings.Index(label, ":"); index > 0 {
			states[label[:index]] = label[index+1:]
		}
	}
	return states
}
