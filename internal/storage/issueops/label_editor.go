package issueops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// This file is the shared body behind publicops.LabelEditor. It lives here,
// as …InTx functions, rather than in an importable store<role> package for
// the reason CompareAndSetMetadataKeyInTx gives: each method reads a set and
// writes it in ONE transaction, and storage.DoltStorage publishes methods,
// not transactions. ALL THREE LEGS SHARE IT: the two Dolt-backed stores wrap
// it in their own write transaction and the unit-of-work provider reaches it
// through the domain label repository, whose runner satisfies DBTX.

// ValidateRenameLabelRequest is LabelEditor.RenameLabel's request check, run
// before any transaction. It answers the TRIMMED request the body runs.
func ValidateRenameLabelRequest(req publicops.RenameLabelRequest) (publicops.RenameLabelRequest, error) {
	oldLabel, err := validateEditorLabel("old label", req.OldLabel)
	if err != nil {
		return req, err
	}
	newLabel, err := validateEditorLabel("new label", req.NewLabel)
	if err != nil {
		return req, err
	}
	if oldLabel == newLabel {
		return req, fmt.Errorf("%w: %w", publicops.ErrValidation, publicops.ErrRenameLabelSameName)
	}
	if strings.TrimSpace(req.Actor) == "" {
		return req, fmt.Errorf("%w: rename label: actor is required", publicops.ErrValidation)
	}
	return publicops.RenameLabelRequest{OldLabel: oldLabel, NewLabel: newLabel, Actor: req.Actor}, nil
}

// ValidatePropagateLabelRequest is LabelEditor.PropagateLabel's request
// check, run before any transaction. It answers the TRIMMED request.
func ValidatePropagateLabelRequest(req publicops.PropagateLabelRequest) (publicops.PropagateLabelRequest, error) {
	if strings.TrimSpace(req.ParentID) == "" {
		return req, fmt.Errorf("%w: propagate label: parent id is required", publicops.ErrValidation)
	}
	label, err := validateEditorLabel("label", req.Label)
	if err != nil {
		return req, err
	}
	if strings.TrimSpace(req.Actor) == "" {
		return req, fmt.Errorf("%w: propagate label: actor is required", publicops.ErrValidation)
	}
	return publicops.PropagateLabelRequest{ParentID: req.ParentID, Label: label, Actor: req.Actor}, nil
}

// validateEditorLabel trims label and applies the rules both methods share.
func validateEditorLabel(field, label string) (string, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return "", fmt.Errorf("%w: %s must not be empty", publicops.ErrValidation, field)
	}
	if err := types.CheckFieldLen(field, label); err != nil {
		return "", fmt.Errorf("%w: %w", publicops.ErrValidation, err)
	}
	if strings.HasPrefix(label, publicops.ReservedLabelPrefix) {
		return "", fmt.Errorf("%w: %s %q: %w", publicops.ErrValidation, field, label, publicops.ErrReservedLabel)
	}
	return label, nil
}

// RenameLabelCommitMessage is the history message a rename that touched
// renamed carriers records. Shared so every leg spells it the same way, and
// the same spelling DoltStore.RenameLabel has always used.
func RenameLabelCommitMessage(req publicops.RenameLabelRequest, renamed int) string {
	return fmt.Sprintf("bd: label rename '%s' -> '%s' (%d issues)", req.OldLabel, req.NewLabel, renamed)
}

// PropagateLabelCommitMessage is the history message a propagate that
// labeled added children records — the spelling `bd label propagate` has
// always used, counting the children the call actually wrote.
func PropagateLabelCommitMessage(req publicops.PropagateLabelRequest, added int) string {
	return fmt.Sprintf("bd: propagate label '%s' from %s to %d children", req.Label, req.ParentID, added)
}

// RenameLabelRoleInTx runs a VALIDATED rename on tx: RenameLabelInTx
// unchanged, plus the durable tables it changed for the store legs to stage.
// Wisp tables are dropped by ChangedTables.Add, so a wisp-only rename stages
// nothing and records no history entry.
func RenameLabelRoleInTx(ctx context.Context, tx DBTX, req publicops.RenameLabelRequest) (publicops.RenameLabelResult, ChangedTables, error) {
	renamed, merged, ids, err := RenameLabelInTx(ctx, tx, req.OldLabel, req.NewLabel, req.Actor)
	if err != nil {
		return publicops.RenameLabelResult{}, nil, err
	}
	tables := ChangedTables{}
	if renamed > 0 {
		durable, err := anyDurable(ctx, tx, ids)
		if err != nil {
			return publicops.RenameLabelResult{}, nil, err
		}
		if durable {
			tables.Add("labels", "events")
		}
	}
	return publicops.RenameLabelResult{Renamed: renamed, Merged: merged, IDs: ids}, tables, nil
}

// PropagateLabelInTx runs a VALIDATED propagate on tx: the parent must exist
// (else ErrNotFound), the children are read by the shared ParentID filter
// INSIDE this transaction, their labels are read in bulk, and AddLabelInTx
// runs only for the children that lack the label — so a child that already
// carries it gets no event, no journal record and no version, and a re-run
// writes nothing.
//
// It answers the durable tables it changed (empty when it wrote nothing or
// wrote only wisps) and how many children it labeled.
func PropagateLabelInTx(ctx context.Context, tx DBTX, req publicops.PropagateLabelRequest) (publicops.PropagateLabelResult, ChangedTables, int, error) {
	result := publicops.PropagateLabelResult{ParentID: req.ParentID, Label: req.Label}
	if _, err := GetIssueInTx(ctx, tx, req.ParentID); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return result, nil, 0, fmt.Errorf("propagate label: parent %s: %w", req.ParentID, publicops.ErrNotFound)
		}
		return result, nil, 0, fmt.Errorf("propagate label: read parent %s: %w", req.ParentID, err)
	}
	parentID := req.ParentID
	children, err := SearchIssuesInTx(ctx, tx, "", types.IssueFilter{ParentID: &parentID})
	if err != nil {
		return result, nil, 0, fmt.Errorf("propagate label: children of %s: %w", parentID, err)
	}
	if len(children) == 0 {
		result.Children = []publicops.PropagatedChild{}
		return result, ChangedTables{}, 0, nil
	}
	ids := make([]string, 0, len(children))
	for _, child := range children {
		ids = append(ids, child.ID)
	}
	wispIDs, _, err := PartitionWispIDsInTx(ctx, tx, ids)
	if err != nil {
		return result, nil, 0, fmt.Errorf("propagate label: partition children: %w", err)
	}
	wisps := make(map[string]struct{}, len(wispIDs))
	for _, id := range wispIDs {
		wisps[id] = struct{}{}
	}
	labels, err := GetLabelsForIssuesInTx(ctx, tx, ids, wisps)
	if err != nil {
		return result, nil, 0, fmt.Errorf("propagate label: read child labels: %w", err)
	}

	tables := ChangedTables{}
	added := 0
	result.Children = make([]publicops.PropagatedChild, 0, len(children))
	for _, id := range ids {
		if hasLabel(labels[id], req.Label) {
			result.Children = append(result.Children, publicops.PropagatedChild{ID: id})
			continue
		}
		_, isWisp := wisps[id]
		_, labelTable, eventTable, _ := WispTableRouting(isWisp)
		if err := AddLabelInTx(ctx, tx, labelTable, eventTable, id, req.Label, req.Actor); err != nil {
			return publicops.PropagateLabelResult{}, nil, 0, fmt.Errorf("propagate label: add %q on %s: %w", req.Label, id, err)
		}
		tables.Add(labelTable, eventTable)
		added++
		result.Children = append(result.Children, publicops.PropagatedChild{ID: id, Added: true})
	}
	return result, tables, added, nil
}

func hasLabel(labels []string, label string) bool {
	for _, l := range labels {
		if l == label {
			return true
		}
	}
	return false
}

// anyDurable reports whether any of ids lives on the durable plane.
func anyDurable(ctx context.Context, tx DBTX, ids []string) (bool, error) {
	_, permIDs, err := PartitionWispIDsInTx(ctx, tx, ids)
	if err != nil {
		return false, fmt.Errorf("rename label: partition carriers: %w", err)
	}
	return len(permIDs) > 0, nil
}
