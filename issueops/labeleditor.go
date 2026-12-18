package issueops

import (
	"context"
	"errors"
)

// LabelEditor is the workspace-wide label surface: the two label writes whose
// unit is not one issue but every issue a label (or a parent) reaches.
//
// It is a role of its own rather than two more verbs on Lifecycle because the
// QUESTION differs. Lifecycle.Update edits one named issue under that issue's
// fences (claim, template, notes); these two decide WHICH issues they touch
// inside their own transaction — every carrier of a label, every child of a
// parent — and a caller that composed them from per-issue updates would read
// the set in one snapshot and write it in N others. That is the defect the
// role exists to remove: `bd label propagate` used to read its children
// outside the transaction that labeled them.
//
// ONE TRANSACTION PER CALL, workspace-wide, on every implementation. A
// concurrent edit of the same label lands wholly before the call (and is
// included) or wholly after it (and is not), never in between. A failure or a
// deadline rolls the whole call back: there is no partial answer. The body is
// one …InTx function each implementation hands a transaction it opened itself,
// and the conformance contract pins the rollback by injecting a failure into
// each carrier's or child's write in turn.
//
// NAMES ARE LABELS, AND ONLY LABELS. Neither method moves an assignee, a claim
// or a status, and no claim guards a label edit, so a caller may relabel an
// issue another principal has claimed. Closed issues and templates are
// INCLUDED, matching the local commands; that differs from Lifecycle.Update,
// whose template guard does not apply here.
//
// VALIDATION RUNS BEFORE ANY TRANSACTION, and every refusal wraps
// ErrValidation: labels are trimmed, then must be non-empty and at most 255
// characters (the column); neither may carry the reserved "provides:" prefix
// (ErrReservedLabel — `bd ship` owns it); a rename's two labels must differ
// (ErrRenameLabelSameName); and the actor must be non-empty. The reservation
// is enforced HERE rather than only in the CLI so that a raw wire caller
// cannot get around `bd ship`.
//
// Hooks: the CLI's hook-firing decorator fires on_update once per touched
// issue for both methods, as the legacy rename and add paths did. As for every
// role, a network server (`bd serve`) peels that layer and fires nothing.
//
// Implementations never mutate caller-owned request values.
type LabelEditor interface {
	// RenameLabel renames OldLabel to NewLabel on every issue and wisp that
	// carries it, both planes, in one transaction.
	//
	// An issue that already carries NewLabel is a MERGE: its OldLabel row is
	// dropped and it keeps one NewLabel. Merged counts those, measured from
	// what the insert affected inside the transaction rather than predicted
	// from a prior read. No carriers is an honest no-op: zero counts, no rows,
	// no events, no history entry, and a nil error — never ErrNotFound.
	//
	// Every carrier, merged ones included, gets exactly one label_renamed
	// event (old value OldLabel, new value NewLabel, the request's Actor) in
	// its own plane's events table, one update journal record and, for a
	// durable issue, one version.
	RenameLabel(ctx context.Context, req RenameLabelRequest) (RenameLabelResult, error)

	// PropagateLabel adds Label to every CHILD of ParentID that lacks it, in
	// one transaction that also reads the children.
	//
	// The children are exactly what a ParentID search answers: every issue or
	// wisp with a parent-child edge to the parent, plus every one whose id
	// starts with "<ParentID>." at any depth and has no parent-child edge at
	// all; every status, both planes. It does not walk edges further. The
	// parent itself is not labeled and need not carry the label.
	//
	// A child that already carries Label is reported with Added=false and gets
	// NOTHING written — no row, no label_added event, no journal record, no
	// version — so a re-run writes nothing. A child that gained it gets one
	// label_added event ("Added label: <Label>"), one journal record and, if
	// durable, one version. Every child is returned, in the search's order.
	//
	// A ParentID that names no issue on either plane is ErrNotFound. A parent
	// with no children is a nil error and an empty Children.
	PropagateLabel(ctx context.Context, req PropagateLabelRequest) (PropagateLabelResult, error)
}

// RenameLabelRequest names the label to rename and what to rename it to.
type RenameLabelRequest struct {
	// OldLabel is the label to rename. Trimmed before use.
	OldLabel string
	// NewLabel is its new name. Trimmed before use; must differ from
	// OldLabel after trimming (ErrRenameLabelSameName).
	NewLabel string
	// Actor attributes every event, journal record and version the rename
	// writes. Required.
	Actor string
}

// RenameLabelResult reports what a rename touched.
type RenameLabelResult struct {
	// Renamed counts the carriers of OldLabel, both planes.
	Renamed int
	// Merged counts the subset of Renamed that already carried NewLabel.
	Merged int
	// IDs lists every touched id, durable plane first, then wisps. Its
	// length is Renamed.
	IDs []string
}

// PropagateLabelRequest names the parent whose children receive Label.
type PropagateLabelRequest struct {
	// ParentID is the exact canonical id of the parent, on either plane.
	// There is no partial-id resolution here.
	ParentID string
	// Label is the label to add. Trimmed before use.
	Label string
	// Actor attributes every event, journal record and version the call
	// writes. Required.
	Actor string
}

// PropagateLabelResult reports every child the parent has.
type PropagateLabelResult struct {
	// ParentID echoes the request's parent.
	ParentID string
	// Label is the label as applied, after trimming.
	Label string
	// Children lists every child, labeled now or already.
	Children []PropagatedChild
}

// PropagatedChild is one child of a propagate.
type PropagatedChild struct {
	// ID is the child's id.
	ID string
	// Added is true when this call gave the child the label, false when it
	// already carried it (and nothing was written for it).
	Added bool
}

// ErrRenameLabelSameName refuses a rename whose two labels are equal after
// trimming. Proceeding would not be a no-op: every carrier would already
// "carry the new label", so the merge branch would delete the label from
// every issue. A refusal matches both this sentinel and ErrValidation.
var ErrRenameLabelSameName = errors.New("rename label: old and new label are the same")

// ErrReservedLabel refuses a label carrying the reserved "provides:" prefix,
// which only `bd ship` may write. A refusal matches both this sentinel and
// ErrValidation.
var ErrReservedLabel = errors.New("label uses the reserved 'provides:' prefix")

// ReservedLabelPrefix is the label prefix only `bd ship` may write.
const ReservedLabelPrefix = "provides:"
