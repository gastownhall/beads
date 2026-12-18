package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

// resolveLabelTargetProxied is `bd label`'s exact-id lookup on the
// proxied-server route: the same issue-then-wisp resolution
// workapi.GetIssueOrWisp gives every other proxied front door, with not-found
// normalized to the shape the direct route's resolver produces.
//
// It is what is LEFT of this route's label plumbing. The four-way
// wisp-by-operation switch that used to live here, and the read that used to
// ask a label use case for one issue's labels, are gone: both routes now end at
// issueops.Lifecycle and issueops.Reader, which resolve the plane themselves
// inside their own transaction. Only the resolution stays, because the roles
// take an exact id by contract.
func resolveLabelTargetProxied(ctx context.Context, id string) (string, error) {
	uw, err := proxiedOpenReadUOW(ctx)
	if err != nil {
		return "", err
	}
	defer uw.Close(ctx)

	issue, _, rerr := workapi.GetIssueOrWisp(ctx, workapi.NewUOWDetailSource(uw), id)
	if errors.Is(rerr, storage.ErrNotFound) {
		return "", errors.New("not found")
	}
	if rerr != nil {
		return "", rerr
	}
	return issue.ID, nil
}

func runLabelListAllProxiedServer(ctx context.Context) error {
	uw, err := proxiedOpenReadUOW(ctx)
	if err != nil {
		return err
	}
	defer uw.Close(ctx)

	page, err := uw.IssueUseCase().SearchIssues(ctx, "", types.IssueFilter{})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	var permIDs, wispIDs []string
	for _, issue := range page.Items {
		if issue.Ephemeral {
			wispIDs = append(wispIDs, issue.ID)
		} else {
			permIDs = append(permIDs, issue.ID)
		}
	}

	labelCounts := make(map[string]int)
	accumulate := func(byIssue map[string][]string) {
		for _, labels := range byIssue {
			for _, label := range labels {
				labelCounts[label]++
			}
		}
	}
	// THE QUESTION HAS NO ROLE, which is the reason ga-26w10 left `list-all`
	// behind and the reason it is still here: no issueops surface answers
	// "every distinct label in this workspace, with a count". Reader.Get is one
	// detail view per call, so asking it would be one round trip per bead to
	// build a histogram. A label-vocabulary role is the follow-up
	// (ga-2ltro.12).
	if len(permIDs) > 0 {
		byIssue, err := uw.LabelUseCase().GetLabelsForIssues(ctx, permIDs) //nolint:forbidigo // label histogram; no role answers the workspace's label vocabulary
		if err != nil {
			return HandleErrorRespectJSON("getting labels: %v", err)
		}
		accumulate(byIssue)
	}
	if len(wispIDs) > 0 {
		byWisp, err := uw.LabelUseCase().GetLabelsForWisps(ctx, wispIDs) //nolint:forbidigo // label histogram; see GetLabelsForIssues above
		if err != nil {
			return HandleErrorRespectJSON("getting labels: %v", err)
		}
		accumulate(byWisp)
	}

	type labelInfo struct {
		Label string `json:"label"`
		Count int    `json:"count"`
	}
	if len(labelCounts) == 0 {
		if jsonOutput {
			return outputJSON([]labelInfo{})
		}
		fmt.Println("\nNo labels found in database")
		return nil
	}

	labels := make([]string, 0, len(labelCounts))
	for label := range labelCounts {
		labels = append(labels, label)
	}
	sort.Strings(labels)

	if jsonOutput {
		result := make([]labelInfo, 0, len(labels))
		for _, label := range labels {
			result = append(result, labelInfo{Label: label, Count: labelCounts[label]})
		}
		return outputJSON(result)
	}
	fmt.Printf("\n%s All labels (%d unique):\n", ui.RenderAccent("🏷"), len(labels))
	maxLen := 0
	for _, label := range labels {
		if len(label) > maxLen {
			maxLen = len(label)
		}
	}
	for _, label := range labels {
		padding := strings.Repeat(" ", maxLen-len(label))
		fmt.Printf("  %s%s  (%d issues)\n", label, padding, labelCounts[label])
	}
	fmt.Println()
	return nil
}

// runLabelRenameProxiedServer is the proxied-server counterpart of
// DoltStore/EmbeddedDoltStore.RenameLabel. It calls the same
// domain.LabelUseCase.RenameLabel every proxied write reaches through
// uw.LabelUseCase(), which in turn delegates to issueops.RenameLabelInTx -
// the identical merge semantics, same-name refusal and one EventLabelRenamed
// per touched issue that the direct route produces. A prior version of this
// route fanned each issue out into a per-issue AddLabel-then-RemoveLabel
// pair, journaling label_added/label_removed instead of label_renamed; that
// divergence is what this delegation replaces.
func runLabelRenameProxiedServer(ctx context.Context, oldLabel, newLabel string) (renamed, merged int, err error) {
	if uowProvider == nil {
		return 0, 0, HandleError("proxied-server UOW provider not initialized")
	}

	err = uow.RunTx(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) (string, error) {
		var rerr error
		renamed, merged, _, rerr = uw.LabelUseCase().RenameLabel(ctx, oldLabel, newLabel, currentActor()) //nolint:forbidigo // bulk rename; no role serves it, and Patch.Labels would reintroduce the per-issue add/remove event divergence this delegation replaced
		if rerr != nil {
			return "", fmt.Errorf("rename label '%s' -> '%s': %w", oldLabel, newLabel, rerr)
		}
		if renamed == 0 {
			return "", nil
		}
		return fmt.Sprintf("bd: label rename '%s' -> '%s' (%d issues)", oldLabel, newLabel, renamed), nil
	})
	return renamed, merged, err
}

// proxiedLabelEditor hands back the workspace-wide label role on the
// proxied-server route, through the provider's capability accessor.
//
// It replaced the last wisp switch this file kept: propagate used to search
// the children and fan AddLabel/AddWispLabel out per child inside a unit of
// work it opened by hand. issueops.LabelEditor.PropagateLabel reads the
// children and routes each child's plane inside its own transaction, so the
// route fork is now only which accessor answers.
func proxiedLabelEditor() (issueops.LabelEditor, error) {
	if uowProvider == nil {
		return nil, errors.New("proxied-server UOW provider not initialized")
	}
	src, ok := uowProvider.(uow.LabelEditorSource)
	if !ok {
		return nil, fmt.Errorf("proxied-server provider %T does not offer the label-editor surface", uowProvider)
	}
	return src.LabelEditor()
}
