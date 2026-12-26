package httpclient

import (
	"context"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	storageops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/issueops"
)

// httpLabelEditor serves issueops.LabelEditor over the two workspace-wide
// label operations, labels:rename and labels:propagate.
//
// Each method is ONE request, because each is one server transaction: there
// is no client-side composition and no fallback. A server that does not
// advertise `labels.rename` / `labels.propagate` is refused before the dial
// (the wire's Preflight), naming the token, because composing the write from
// per-issue edits would silently change what it means: atomic per request
// instead of per workspace, label_removed plus label_added instead of
// label_renamed, and template carriers refused where the local body edits
// them.
//
// The request is checked by the same validator the store bodies run, before
// the dial, so a request the role contract calls invalid never reaches a
// shared server and is refused with the local words.
type httpLabelEditor struct {
	store *Store
	wire  WriteWire
}

var _ issueops.LabelEditor = (*httpLabelEditor)(nil)

// LabelEditor serves the workspace-wide label writes over labels:rename and
// labels:propagate.
func (s *Store) LabelEditor() (issueops.LabelEditor, error) {
	w, err := s.roleWire("LabelEditor")
	if err != nil {
		return nil, err
	}
	return &httpLabelEditor{store: s, wire: w}, nil
}

// RenameLabel is storage.DoltStorage's rename, over labels:rename. The CLI's
// rename path calls it unchanged, so the report and JSON are the local ones.
func (s *Store) RenameLabel(ctx context.Context, oldLabel, newLabel, actor string) (renamed, merged int, ids []string, err error) {
	editor, err := s.LabelEditor()
	if err != nil {
		return 0, 0, nil, err
	}
	res, err := editor.RenameLabel(ctx, issueops.RenameLabelRequest{OldLabel: oldLabel, NewLabel: newLabel, Actor: actor})
	if err != nil {
		return 0, 0, nil, err
	}
	return res.Renamed, res.Merged, res.IDs, nil
}

func (e *httpLabelEditor) RenameLabel(ctx context.Context, req issueops.RenameLabelRequest) (issueops.RenameLabelResult, error) {
	req, err := storageops.ValidateRenameLabelRequest(req)
	if err != nil {
		return issueops.RenameLabelResult{}, err
	}
	res, err := e.wire.RenameLabel(ctx, apigen.RenameLabelRequest{OldLabel: req.OldLabel, NewLabel: req.NewLabel, Actor: req.Actor})
	if err != nil {
		return issueops.RenameLabelResult{}, err
	}
	out := issueops.RenameLabelResult{Renamed: res.Renamed, Merged: res.Merged}
	if len(res.Ids) > 0 {
		// Nil for no carriers, as the local body answers it.
		out.IDs = append([]string(nil), res.Ids...)
	}
	return out, nil
}

func (e *httpLabelEditor) PropagateLabel(ctx context.Context, req issueops.PropagateLabelRequest) (issueops.PropagateLabelResult, error) {
	req, err := storageops.ValidatePropagateLabelRequest(req)
	if err != nil {
		return issueops.PropagateLabelResult{}, err
	}
	res, err := e.wire.PropagateLabel(ctx, apigen.PropagateLabelRequest{ParentId: req.ParentID, Label: req.Label, Actor: req.Actor})
	if err != nil {
		return issueops.PropagateLabelResult{}, err
	}
	// Never nil: a childless parent is an EMPTY Children, as the store
	// bodies answer it.
	out := issueops.PropagateLabelResult{ParentID: res.ParentId, Label: res.Label, Children: make([]issueops.PropagatedChild, 0, len(res.Children))}
	for _, child := range res.Children {
		out.Children = append(out.Children, issueops.PropagatedChild{ID: child.Id, Added: child.Added})
	}
	return out, nil
}
