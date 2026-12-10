package main

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
)

// closedWispsReader is a minimal molReader for the closed-purge filter: the
// embedded nil interface makes any call but IsInfraTypeCtx panic loudly.
type closedWispsReader struct {
	molReader
	infraTypes map[types.IssueType]bool
}

func (r closedWispsReader) IsInfraTypeCtx(_ context.Context, t types.IssueType) bool {
	return r.infraTypes[t]
}

// TestFilterClosedWispCandidatesAppliesEveryHoldBack pins the one filter both
// routes of `wisp gc --closed` select through: pinned wisps, configured infra
// types and the labels.protected hold-back are each counted and kept out,
// in that order — a pinned wisp that also carries a protected label counts as
// pinned, never both — and an unlabelled closed wisp still goes through.
// The unset setting keeps the labelled row deletable, exactly as before the
// mechanism existed.
func TestFilterClosedWispCandidatesAppliesEveryHoldBack(t *testing.T) {
	// "agent" stands for a configured infra type: the filter asks the reader,
	// so any name the workspace counts as infra serves.
	infraType := types.IssueType("agent")
	pinned := &types.Issue{ID: "gc-pinned", Pinned: true}
	pinnedLabeled := &types.Issue{ID: "gc-pinned-labeled", Pinned: true, Labels: []string{"gt:merge-request"}}
	infra := &types.Issue{ID: "gc-infra", IssueType: infraType}
	labeled := &types.Issue{ID: "gc-labeled", Labels: []string{"gt:merge-request"}}
	plain := &types.Issue{ID: "gc-plain"}
	issues := []*types.Issue{pinned, pinnedLabeled, infra, labeled, plain}

	r := closedWispsReader{infraTypes: map[types.IssueType]bool{infraType: true}}
	protected := workapi.ProtectedLabelsFromSetting(`["gt:merge-request"]`)

	kept, pinnedCount, infraCount, labeledCount := filterClosedWispCandidates(context.Background(), r, issues, protected)
	if len(kept) != 1 || kept[0] != plain {
		keptIDs := make([]string, len(kept))
		for i, issue := range kept {
			keptIDs[i] = issue.ID
		}
		t.Errorf("filterClosedWispCandidates kept %v, want only %q", keptIDs, plain.ID)
	}
	if pinnedCount != 2 {
		t.Errorf("pinned count = %d, want 2 (a pinned wisp that also carries a protected label counts as pinned)", pinnedCount)
	}
	if infraCount != 1 {
		t.Errorf("infra count = %d, want 1", infraCount)
	}
	if labeledCount != 1 {
		t.Errorf("protected-label count = %d, want 1", labeledCount)
	}

	// The unset setting changes nothing: the labelled row is deletable.
	kept, pinnedCount, infraCount, labeledCount = filterClosedWispCandidates(context.Background(), r, issues, workapi.ProtectedLabels{})
	if len(kept) != 2 || kept[0] != labeled || kept[1] != plain {
		t.Errorf("filterClosedWispCandidates (unset setting) kept %d wisp(s), want the labeled and the plain one", len(kept))
	}
	if pinnedCount != 2 || infraCount != 1 || labeledCount != 0 {
		t.Errorf("filterClosedWispCandidates (unset setting) counts = pinned %d, infra %d, protected %d; want 2, 1, 0",
			pinnedCount, infraCount, labeledCount)
	}
}

// captureClosedPurgeJSON runs render with --json on, returning the stdout
// object it printed. Renderer tests swap os.Stdout and the jsonOutput flag;
// nothing here may run in parallel with another test doing the same.
func captureClosedPurgeJSON(t *testing.T, render func() error) map[string]interface{} {
	t.Helper()
	oldJSON, oldStdout := jsonOutput, os.Stdout
	jsonOutput = true
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	defer func() {
		jsonOutput = oldJSON
		os.Stdout = oldStdout
	}()

	renderErr := render()
	if closeErr := w.Close(); closeErr != nil {
		t.Fatalf("close pipe: %v", closeErr)
	}
	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	if renderErr != nil {
		t.Fatalf("render: %v", renderErr)
	}
	var answer map[string]interface{}
	if err := json.Unmarshal(buf[:n], &answer); err != nil {
		t.Fatalf("unmarshal %q: %v", string(buf[:n]), err)
	}
	return answer
}

// TestClosedPurgeShapesCarryProtectedLabelSkipped pins the --json side of the
// closed purge: the hold-back count rides the empty answer, the forced
// outcome and the preview as protected_label_skipped, and only when one
// exists — a workspace without the setting sees the memberless shapes these
// paths have always printed.
func TestClosedPurgeShapesCarryProtectedLabelSkipped(t *testing.T) {
	if got := captureClosedPurgeJSON(t, func() error { return renderNoClosedWisps(false, 3) })["protected_label_skipped"]; got != float64(3) {
		t.Errorf("renderNoClosedWisps protected_label_skipped = %v, want 3", got)
	}
	if _, present := captureClosedPurgeJSON(t, func() error { return renderNoClosedWisps(false, 0) })["protected_label_skipped"]; present {
		t.Error("renderNoClosedWisps carries protected_label_skipped at count 0; want it omitted")
	}

	if got := captureClosedPurgeJSON(t, func() error {
		return renderWispPurgeOutcome(wispPurgeOutcome{confirmed: []string{}, deletedIDs: []string{}, orphaned: []string{}}, false, true, 2)
	})["protected_label_skipped"]; got != float64(2) {
		t.Errorf("renderWispPurgeOutcome protected_label_skipped = %v, want 2", got)
	}
	if _, present := captureClosedPurgeJSON(t, func() error {
		return renderWispPurgeOutcome(wispPurgeOutcome{confirmed: []string{}, deletedIDs: []string{}, orphaned: []string{}}, false, true, 0)
	})["protected_label_skipped"]; present {
		t.Error("renderWispPurgeOutcome carries protected_label_skipped at count 0; want it omitted")
	}
}
