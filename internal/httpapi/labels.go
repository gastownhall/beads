package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// The two workspace-wide label writes: POST /v0/beads/labels:rename and
// POST /v0/beads/labels:propagate. Each is ONE transaction across the whole
// workspace, made by the LabelEditor role; this file owns only the wire edge:
// a strict decode, the one-wide large-write slot, then the role.

var (
	renameLabelMembers    = []string{"actor", "new_label", "old_label"}
	propagateLabelMembers = []string{"actor", "label", "parent_id"}
)

// maxLabelBytes is the label column's bound, and the document's maxLength for
// every label member here and for `add_labels`.
const maxLabelBytes = 255

// handleRenameLabel moves every carrier of one label onto another.
func (s *Server) handleRenameLabel(w http.ResponseWriter, r *http.Request) {
	if !s.requireNoQuery(w, r) {
		return
	}
	if !s.requireJSONContent(w, r) {
		return
	}
	request, ok := s.renameLabelRequest(w, r)
	if !ok {
		return
	}

	r, release, ok := s.labelWriteSlot(w, r)
	if !ok {
		return
	}
	defer release()

	editor, err := s.labelEditor(r)
	if err != nil {
		s.failLabelWrite(w, r, err)
		return
	}
	result, err := editor.RenameLabel(r.Context(), request)
	if err != nil {
		s.failLabelWrite(w, r, err)
		return
	}
	ids := result.IDs
	if ids == nil {
		ids = []string{}
	}
	writeJSON(w, apigen.RenameLabelResponse{Renamed: result.Renamed, Merged: result.Merged, Ids: ids})
}

// handlePropagateLabel adds one label to every child of one parent.
func (s *Server) handlePropagateLabel(w http.ResponseWriter, r *http.Request) {
	if !s.requireNoQuery(w, r) {
		return
	}
	if !s.requireJSONContent(w, r) {
		return
	}
	request, ok := s.propagateLabelRequest(w, r)
	if !ok {
		return
	}

	r, release, ok := s.labelWriteSlot(w, r)
	if !ok {
		return
	}
	defer release()

	editor, err := s.labelEditor(r)
	if err != nil {
		s.failLabelWrite(w, r, err)
		return
	}
	result, err := editor.PropagateLabel(r.Context(), request)
	if err != nil {
		s.failLabelWrite(w, r, err)
		return
	}
	children := make([]apigen.PropagatedChild, 0, len(result.Children))
	for _, child := range result.Children {
		children = append(children, apigen.PropagatedChild{Id: child.ID, Added: child.Added})
	}
	writeJSON(w, apigen.PropagateLabelResponse{ParentId: result.ParentID, Label: result.Label, Children: children})
}

// labelWriteSlot takes the one-wide large-write slot for a label write. Both
// operations take it UNCONDITIONALLY: their work is the workspace's own
// carriers or children, which the request does not bound, so there is no item
// count to decide on, and a workspace-wide write must never race another
// large write. The returned request carries the slot's extended run budget.
func (s *Server) labelWriteSlot(w http.ResponseWriter, r *http.Request) (*http.Request, func(), bool) {
	runCtx, release, err := s.acquireLargeApply(r.Context())
	if err != nil {
		s.failErr(w, r, err)
		return r, nil, false
	}
	return r.WithContext(runCtx), release, true
}

// failLabelWrite answers a failed label write. The role's validation
// refusals are 400s here rather than in ClassifyError, as for the other
// role-backed writes; everything else (not_found, busy, db_unavailable,
// internal) goes through the shared classifier.
func (s *Server) failLabelWrite(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, issueops.ErrReservedLabel):
		s.fail(w, r, InvalidArgument("label", ReasonReservedLabel, "`provides:` labels are reserved for cross-project capabilities and are written only by `bd ship`"))
	case errors.Is(err, issueops.ErrRenameLabelSameName):
		s.fail(w, r, InvalidArgument("new_label", ReasonSameLabel, "old_label and new_label are the same label"))
	case errors.Is(err, storage.ErrValidation):
		s.event("request_refused", "request_id", requestInfo(r.Context()).id, "error", err.Error())
		s.fail(w, r, InvalidArgument("label", ReasonInvalidValue, "the label edit was refused by this workspace's own validation; nothing was written"))
	default:
		s.failErr(w, r, err)
	}
}

func (s *Server) renameLabelRequest(w http.ResponseWriter, r *http.Request) (issueops.RenameLabelRequest, bool) {
	members, res := decodeJSONObject(w, r, maxJSONBodyBytes)
	if res != nil {
		s.fail(w, r, *res)
		return issueops.RenameLabelRequest{}, false
	}
	if offender, unknown := unknownMember(members, renameLabelMembers); unknown {
		s.failUnknownMember(w, r, offender, renameLabelMembers)
		return issueops.RenameLabelRequest{}, false
	}
	actor, ok := s.bodyActor(w, r, members)
	if !ok {
		return issueops.RenameLabelRequest{}, false
	}
	oldLabel, res := requiredLabelMember(members, "old_label")
	if res != nil {
		s.fail(w, r, *res)
		return issueops.RenameLabelRequest{}, false
	}
	newLabel, res := requiredLabelMember(members, "new_label")
	if res != nil {
		s.fail(w, r, *res)
		return issueops.RenameLabelRequest{}, false
	}
	if oldLabel == newLabel {
		s.fail(w, r, InvalidArgument("new_label", ReasonSameLabel, "old_label and new_label are the same label after trimming"))
		return issueops.RenameLabelRequest{}, false
	}
	return issueops.RenameLabelRequest{OldLabel: oldLabel, NewLabel: newLabel, Actor: actor}, true
}

func (s *Server) propagateLabelRequest(w http.ResponseWriter, r *http.Request) (issueops.PropagateLabelRequest, bool) {
	members, res := decodeJSONObject(w, r, maxJSONBodyBytes)
	if res != nil {
		s.fail(w, r, *res)
		return issueops.PropagateLabelRequest{}, false
	}
	if offender, unknown := unknownMember(members, propagateLabelMembers); unknown {
		s.failUnknownMember(w, r, offender, propagateLabelMembers)
		return issueops.PropagateLabelRequest{}, false
	}
	actor, ok := s.bodyActor(w, r, members)
	if !ok {
		return issueops.PropagateLabelRequest{}, false
	}
	// An exact canonical id under the edge endpoints' bounds: not trimmed,
	// non-empty, at most the id column.
	parentID, res := requiredEndpointMember(members, "parent_id")
	if res != nil {
		s.fail(w, r, *res)
		return issueops.PropagateLabelRequest{}, false
	}
	label, res := requiredLabelMember(members, "label")
	if res != nil {
		s.fail(w, r, *res)
		return issueops.PropagateLabelRequest{}, false
	}
	return issueops.PropagateLabelRequest{ParentID: parentID, Label: label, Actor: actor}, true
}

// requiredLabelMember reads one label member, trimmed, or reports the
// refusal it earned: absent, non-string, empty after trimming, longer than
// the column, or in the reserved `provides:` namespace.
func requiredLabelMember(members map[string]json.RawMessage, member string) (string, *Result) {
	refuse := func(reason Reason, detail string) *Result {
		res := InvalidArgument(member, reason, detail)
		return &res
	}
	raw, ok := members[member]
	if !ok {
		return "", refuse(ReasonInvalidValue, "`"+member+"` is required")
	}
	// Through a POINTER so that `null` reaches the type-mismatch branch, for
	// the reason bodyActor gives.
	var label *string
	if err := json.Unmarshal(raw, &label); err != nil || label == nil {
		return "", refuse(ReasonInvalidValue, "`"+member+"` must be a string")
	}
	trimmed := strings.TrimSpace(*label)
	switch {
	case trimmed == "":
		return "", refuse(ReasonInvalidValue, "`"+member+"` is empty after trimming")
	case len(trimmed) > maxLabelBytes:
		return "", refuse(ReasonInvalidValue, "`"+member+"` is longer than 255 bytes")
	case strings.HasPrefix(trimmed, issueops.ReservedLabelPrefix):
		return "", refuse(ReasonReservedLabel, "`provides:` labels are reserved for cross-project capabilities and are written only by `bd ship`")
	}
	return trimmed, nil
}
