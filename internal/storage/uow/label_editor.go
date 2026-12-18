package uow

import (
	"context"
	"fmt"

	storeops "github.com/steveyegge/beads/internal/storage/issueops"
	publicops "github.com/steveyegge/beads/issueops"
)

// LabelEditorSource is the capability accessor a unit-of-work provider offers
// for the workspace-wide label writes, the sibling of MetadataCASSource.
type LabelEditorSource interface {
	LabelEditor() (publicops.LabelEditor, error)
}

// labelEditor runs both label writes through a unit of work.
type labelEditor struct {
	provider UnitOfWorkProvider
}

// LabelEditor returns the workspace-wide label surface for this provider.
func (p *doltSQLProvider) LabelEditor() (publicops.LabelEditor, error) {
	return NewLabelEditor(p)
}

// NewLabelEditor constructs a public label-editor surface backed by provider.
func NewLabelEditor(provider UnitOfWorkProvider) (publicops.LabelEditor, error) {
	if isNilUnitOfWorkProvider(provider) {
		return nil, fmt.Errorf("new label editor: unit-of-work provider must not be nil")
	}
	return &labelEditor{provider: provider}, nil
}

var _ publicops.LabelEditor = (*labelEditor)(nil)

// RenameLabel runs the rename inside ONE unit of work (rows and Dolt commit
// together, RunTxResult).
//
// THIS LEG IS NOT AN INDEPENDENT BODY: the label use case reaches
// issueops.RenameLabelInTx through the domain label repository, the function
// both store backends wrap, and the notifying wrapper journals one update per
// touched id (recordingLabelUC.RenameLabel). What it can still get wrong is
// the wrapper, which is what the contract's wiring checks.
//
// A RENAME THAT TOUCHED NOTHING COMPOSES NO COMMIT MESSAGE, RunTxResult's
// signal for a unit of work with nothing to version. One that touched only
// wisps still composes one: here the message is what commits the SQL
// transaction too, and an empty one would roll the write back.
func (e *labelEditor) RenameLabel(ctx context.Context, req publicops.RenameLabelRequest) (publicops.RenameLabelResult, error) {
	req, err := storeops.ValidateRenameLabelRequest(req)
	if err != nil {
		return publicops.RenameLabelResult{}, err
	}
	return RunTxResult(ctx, e.provider, func(ctx context.Context, uw UnitOfWork) (publicops.RenameLabelResult, string, error) {
		renamed, merged, ids, err := uw.LabelUseCase().RenameLabel(ctx, req.OldLabel, req.NewLabel, req.Actor)
		if err != nil {
			return publicops.RenameLabelResult{}, "", err
		}
		result := publicops.RenameLabelResult{Renamed: renamed, Merged: merged, IDs: ids}
		if renamed == 0 {
			return result, "", nil
		}
		return result, storeops.RenameLabelCommitMessage(req, renamed), nil
	})
}

// PropagateLabel runs the propagate inside ONE unit of work, the children read
// on its transaction. The same one-body note as RenameLabel applies, and the
// same message rule: no message only when nothing was written.
func (e *labelEditor) PropagateLabel(ctx context.Context, req publicops.PropagateLabelRequest) (publicops.PropagateLabelResult, error) {
	req, err := storeops.ValidatePropagateLabelRequest(req)
	if err != nil {
		return publicops.PropagateLabelResult{}, err
	}
	return RunTxResult(ctx, e.provider, func(ctx context.Context, uw UnitOfWork) (publicops.PropagateLabelResult, string, error) {
		result, added, err := uw.LabelUseCase().PropagateLabel(ctx, req)
		if err != nil || added == 0 {
			return result, "", err
		}
		return result, storeops.PropagateLabelCommitMessage(req, added), nil
	})
}
