package telemetry

import (
	"context"

	"github.com/steveyegge/beads/issueops"
)

// LabelEditor returns the inner store's workspace-wide label surface wrapped
// in this layer's instrumentation. It recurses instead of delegating: a blind
// delegation would return the inner surface unspanned and untimed.
func (s *InstrumentedStorage) LabelEditor() (issueops.LabelEditor, error) {
	inner, err := s.Unwrap().LabelEditor()
	if err != nil {
		return nil, err
	}
	return s.WrapLabelEditor(inner), nil
}

// WrapLabelEditor instruments workspace-wide label writes with this storage
// layer's existing telemetry meter and tracer.
func (s *InstrumentedStorage) WrapLabelEditor(inner issueops.LabelEditor) issueops.LabelEditor {
	return &instrumentedLabelEditor{storage: s, inner: inner}
}

type instrumentedLabelEditor struct {
	storage *InstrumentedStorage
	inner   issueops.LabelEditor
}

// RenameLabel spans the rename.
func (e *instrumentedLabelEditor) RenameLabel(ctx context.Context, request issueops.RenameLabelRequest) (result issueops.RenameLabelResult, err error) {
	ctx, span, started := e.storage.op(ctx, "LabelEditor.RenameLabel")
	result, err = e.inner.RenameLabel(ctx, request)
	e.storage.done(ctx, span, started, err)
	return result, err
}

// PropagateLabel spans the propagate.
func (e *instrumentedLabelEditor) PropagateLabel(ctx context.Context, request issueops.PropagateLabelRequest) (result issueops.PropagateLabelResult, err error) {
	ctx, span, started := e.storage.op(ctx, "LabelEditor.PropagateLabel")
	result, err = e.inner.PropagateLabel(ctx, request)
	e.storage.done(ctx, span, started, err)
	return result, err
}
