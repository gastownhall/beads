package storage

import (
	"context"

	"github.com/steveyegge/beads/issueops"
)

// LabelEditor returns the inner store's workspace-wide label surface with this
// decorator's completion hooks layered over it.
//
// It WRAPS rather than recursing unwrapped: every issue a rename or propagate
// touches is an update the hook vocabulary publishes, and the legacy paths
// these replace — RenameLabel and the per-child AddLabel — fire on_update per
// touched issue (hook_decorator.go). A blind delegation would hand back the
// inner surface and silently stop firing them.
func (h *HookFiringStore) LabelEditor() (issueops.LabelEditor, error) {
	inner, err := h.inner.LabelEditor()
	if err != nil {
		return nil, err
	}
	return &hookLabelEditor{inner: inner, hooks: h}, nil
}

type hookLabelEditor struct {
	inner issueops.LabelEditor
	hooks issueOperationHooks
}

// RenameLabel fires the update hook once per touched id, as
// HookFiringStore.RenameLabel does.
func (e *hookLabelEditor) RenameLabel(ctx context.Context, request issueops.RenameLabelRequest) (issueops.RenameLabelResult, error) {
	result, err := e.inner.RenameLabel(ctx, request)
	if err != nil {
		return result, err
	}
	for _, id := range result.IDs {
		e.hooks.CompleteIssueOperationUpdateByID(ctx, id)
	}
	return result, nil
}

// PropagateLabel fires the update hook once per child the call LABELED. A
// child that already carried the label had nothing written, so there is no
// change for a script to observe.
func (e *hookLabelEditor) PropagateLabel(ctx context.Context, request issueops.PropagateLabelRequest) (issueops.PropagateLabelResult, error) {
	result, err := e.inner.PropagateLabel(ctx, request)
	if err != nil {
		return result, err
	}
	for _, child := range result.Children {
		if child.Added {
			e.hooks.CompleteIssueOperationUpdateByID(ctx, child.ID)
		}
	}
	return result, nil
}
