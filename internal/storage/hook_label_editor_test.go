package storage

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/steveyegge/beads/issueops"
)

type fakeLabelEditor struct {
	rename    issueops.RenameLabelResult
	propagate issueops.PropagateLabelResult
	err       error
}

func (f *fakeLabelEditor) RenameLabel(context.Context, issueops.RenameLabelRequest) (issueops.RenameLabelResult, error) {
	return f.rename, f.err
}

func (f *fakeLabelEditor) PropagateLabel(context.Context, issueops.PropagateLabelRequest) (issueops.PropagateLabelResult, error) {
	return f.propagate, f.err
}

// TestHookLabelEditorRenameFiresOncePerTouchedID pins the rename half: one
// on_update per id the rename touched, every one of them, as
// HookFiringStore.RenameLabel does.
func TestHookLabelEditorRenameFiresOncePerTouchedID(t *testing.T) {
	recorder := &recordingIssueOperationHooks{}
	editor := &hookLabelEditor{
		inner: &fakeLabelEditor{rename: issueops.RenameLabelResult{Renamed: 3, Merged: 1, IDs: []string{"bd-1", "bd-2", "bd-w"}}},
		hooks: recorder,
	}
	if _, err := editor.RenameLabel(context.Background(), issueops.RenameLabelRequest{}); err != nil {
		t.Fatalf("RenameLabel: %v", err)
	}
	want := []string{"update-by-id:bd-1", "update-by-id:bd-2", "update-by-id:bd-w"}
	if !reflect.DeepEqual(recorder.completions, want) {
		t.Fatalf("hooks fired = %v, want %v", recorder.completions, want)
	}
}

// TestHookLabelEditorPropagateFiresOnlyForLabeledChildren pins the propagate
// half: a child that already carried the label had nothing written, so it
// fires nothing.
func TestHookLabelEditorPropagateFiresOnlyForLabeledChildren(t *testing.T) {
	recorder := &recordingIssueOperationHooks{}
	editor := &hookLabelEditor{
		inner: &fakeLabelEditor{propagate: issueops.PropagateLabelResult{Children: []issueops.PropagatedChild{
			{ID: "bd-1.1", Added: true}, {ID: "bd-1.2"}, {ID: "bd-1.3", Added: true},
		}}},
		hooks: recorder,
	}
	if _, err := editor.PropagateLabel(context.Background(), issueops.PropagateLabelRequest{}); err != nil {
		t.Fatalf("PropagateLabel: %v", err)
	}
	want := []string{"update-by-id:bd-1.1", "update-by-id:bd-1.3"}
	if !reflect.DeepEqual(recorder.completions, want) {
		t.Fatalf("hooks fired = %v, want %v", recorder.completions, want)
	}
}

// TestHookLabelEditorFiresNothingOnError pins that a refused or failed call,
// which rolled back, fires nothing.
func TestHookLabelEditorFiresNothingOnError(t *testing.T) {
	recorder := &recordingIssueOperationHooks{}
	editor := &hookLabelEditor{
		inner: &fakeLabelEditor{
			rename:    issueops.RenameLabelResult{IDs: []string{"bd-1"}},
			propagate: issueops.PropagateLabelResult{Children: []issueops.PropagatedChild{{ID: "bd-1.1", Added: true}}},
			err:       errors.New("boom"),
		},
		hooks: recorder,
	}
	_, _ = editor.RenameLabel(context.Background(), issueops.RenameLabelRequest{})
	_, _ = editor.PropagateLabel(context.Background(), issueops.PropagateLabelRequest{})
	if len(recorder.completions) != 0 {
		t.Fatalf("hooks fired on error: %v", recorder.completions)
	}
}
