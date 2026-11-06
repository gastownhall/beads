package issueops

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// ChangedTables records durable tables changed by one guarded operation.
type ChangedTables map[string]bool

// Add records table names, ignoring empty names and wisp-only tables.
func (tables ChangedTables) Add(names ...string) {
	for _, name := range names {
		if name != "" && name != "wisps" && !strings.HasPrefix(name, "wisp_") {
			tables[name] = true
		}
	}
}

// Sorted returns the recorded tables in name order (nil when empty).
func (tables ChangedTables) Sorted() []string {
	if len(tables) == 0 {
		return nil
	}
	out := make([]string, 0, len(tables))
	for table := range tables {
		out = append(out, table)
	}
	sort.Strings(out)
	return out
}

// Merge records every table in other.
func (tables ChangedTables) Merge(other map[string]bool) {
	for table := range other {
		tables.Add(table)
	}
}

// UpdateFields converts the public scalar patch fields to storage updates.
func UpdateFields(patch publicops.IssuePatch) map[string]interface{} {
	updates := map[string]interface{}{}
	for _, field := range []struct {
		set bool
		key string
		val interface{}
	}{
		{patch.Title.Set, "title", patch.Title.Value},
		{patch.Description.Set, "description", patch.Description.Value},
		{patch.Design.Set, "design", patch.Design.Value},
		{patch.AcceptanceCriteria.Set, "acceptance_criteria", patch.AcceptanceCriteria.Value},
		{patch.Notes.Set, "notes", patch.Notes.Value},
		{patch.AppendNotes.Set, OpAppendNotes, patch.AppendNotes.Value},
		{patch.SpecID.Set, "spec_id", patch.SpecID.Value},
		{patch.AwaitID.Set, "await_id", patch.AwaitID.Value},
		{patch.Waiters.Set, "waiters", PatchWaiters(patch.Waiters)},
		{patch.Status.Set, "status", patch.Status.Value},
		{patch.Priority.Set, "priority", patch.Priority.Value},
		{patch.IssueType.Set, "issue_type", patch.IssueType.Value},
		{patch.Assignee.Set, "assignee", patch.Assignee.Value},
		{patch.Owner.Set, "owner", patch.Owner.Value},
		{patch.ClosedBySession.Set, "closed_by_session", patch.ClosedBySession.Value},
		{patch.EstimatedMinutes.Set, "estimated_minutes", patch.EstimatedMinutes.Value},
		{patch.ExternalRef.Set, "external_ref", patch.ExternalRef.Value},
		{patch.DueAt.Set, "due_at", patch.DueAt.Value},
		{patch.DeferUntil.Set, "defer_until", patch.DeferUntil.Value},
	} {
		if field.set {
			updates[field.key] = field.val
		}
	}
	return updates
}

// PatchWaiters is the storage value a set IssuePatch.Waiters writes: a copy of
// the list, with a nil list spelled empty so a clear stores the empty JSON
// array rather than JSON null. Both the issueops and the unit-of-work update
// bodies write through it.
func PatchWaiters(field publicops.Field[[]string]) []string {
	if len(field.Value) == 0 {
		return []string{}
	}
	return append([]string(nil), field.Value...)
}

// ValidateUpdateRequest checks mutually exclusive guarded-update options and
// the canonical field values every backend must reject identically. Backends
// call it before touching the row so an invalid patch cannot half-apply.
func ValidateUpdateRequest(request publicops.UpdateRequest) error {
	if request.Claim && (request.ExpectedAssignee != nil || request.ExpectedStatus != nil) {
		return fmt.Errorf("%w: claim cannot use expected assignee or status", storage.ErrValidation)
	}
	if request.ForceAssigneeTransfer && (request.Claim || !request.Patch.Assignee.Set || request.ExpectedAssignee != nil) {
		return fmt.Errorf("%w: invalid forced assignee transfer", storage.ErrValidation)
	}
	if request.ForceClaimBlocked && !request.Claim {
		return fmt.Errorf("%w: forced blocked claim requires claim", storage.ErrValidation)
	}
	if request.ForceNotesOverwrite && !request.Patch.Notes.Set {
		return fmt.Errorf("%w: invalid forced notes overwrite", storage.ErrValidation)
	}
	// Checked HERE, ahead of the notes-overwrite fence in ExecuteUpdate: a
	// patch setting both Notes and AppendNotes is an invalid REQUEST, not a
	// refused overwrite, and must report ErrValidation even when the notes
	// fence would independently refuse the same Notes value. The uow backend
	// reaches this same check through validateUpdateRequest, which both of
	// its update paths run before their own fence calls, for the same reason.
	if request.Patch.Notes.Set && request.Patch.AppendNotes.Set {
		return fmt.Errorf("%w: cannot combine a notes replacement with %s", storage.ErrValidation, OpAppendNotes)
	}
	patch := request.Patch
	if patch.Title.Set {
		if err := types.ValidateIssueTitle(patch.Title.Value); err != nil {
			return fmt.Errorf("%w: update title: %w", storage.ErrValidation, err)
		}
	}
	if patch.Priority.Set {
		if err := types.ValidateIssuePriority(patch.Priority.Value); err != nil {
			return fmt.Errorf("%w: update priority: %w", storage.ErrValidation, err)
		}
	}
	if patch.EstimatedMinutes.Set {
		if err := types.ValidateIssueEstimatedMinutes(patch.EstimatedMinutes.Value); err != nil {
			return fmt.Errorf("%w: update estimated_minutes: %w", storage.ErrValidation, err)
		}
	}
	if err := ValidateGatePatch(patch); err != nil {
		return err
	}
	if patch.Persistence.Set && !patch.Persistence.Value.IsValid() {
		return fmt.Errorf("%w: invalid persistence mode %q", storage.ErrValidation, patch.Persistence.Value)
	}
	// A prefix longer than the label column can never match a stored label;
	// refuse it with the same typed error an over-length label gets, before
	// any write.
	for _, prefix := range patch.Labels.RemovePrefixes {
		if err := types.CheckFieldLen("label", prefix); err != nil {
			return err
		}
	}
	return nil
}

// ValidateMetadataPatch checks mutually exclusive metadata edits.
func ValidateMetadataPatch(patch publicops.MetadataPatch) error {
	if patch.Replace.Set && (patch.Merge.Set || len(patch.Set) > 0 || len(patch.Unset) > 0) {
		return fmt.Errorf("%w: cannot combine metadata replacement with incremental metadata edits", storage.ErrValidation)
	}
	return nil
}

// ValidateScalarUpdates checks typed scalar values before they reach SQL.
func ValidateScalarUpdates(ctx context.Context, tx DBTX, updates map[string]interface{}) error {
	// The title answers to the same canonical rule create and import apply
	// (GH#8150): a map update that skipped it could store a row the store's
	// own export then cannot import. A non-string value is refused rather
	// than left to SQL coercion.
	if rawTitle, ok := updates["title"]; ok {
		title, isString := rawTitle.(string)
		if !isString {
			return fmt.Errorf("%w: update title: title must be a string (got %T)", storage.ErrValidation, rawTitle)
		}
		if err := types.ValidateIssueTitle(title); err != nil {
			return fmt.Errorf("%w: update title: %w", storage.ErrValidation, err)
		}
	}
	if rawType, ok := updates["issue_type"]; ok {
		var issueType types.IssueType
		switch value := rawType.(type) {
		case types.IssueType:
			issueType = value
		case string:
			issueType = types.IssueType(value)
		default:
			return fmt.Errorf("%w: invalid issue type %v", storage.ErrValidation, rawType)
		}
		customTypes, err := ResolveCustomTypesInTx(ctx, tx)
		if err != nil {
			return fmt.Errorf("resolve custom issue types: %w", err)
		}
		if !issueType.IsValidWithCustom(customTypes) {
			return fmt.Errorf("%w: invalid issue type %s", storage.ErrValidation, issueType)
		}
	}
	for _, field := range []string{"assignee", "owner"} {
		if raw, ok := updates[field]; ok {
			if value, ok := raw.(string); ok {
				if err := types.CheckFieldLen(field, value); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// AuthorizeAssigneeTransferWithPools is the assignee-transfer fence itself,
// with the pool aliases supplied rather than read. It is the single source of
// the predicate: the DBTX path below and the unit-of-work backend, which
// reaches config through a use case rather than a transaction, both evaluate
// it, so the two cannot drift into disagreeing about which transfers are
// fenced.
//
// The no-op and self-transfer exits (request.Patch.Assignee.Value against
// before.Assignee, and before.Assignee against request.Actor) are judged
// under actorMatches, not verbatim equality (ga-5ksp5): the same Gas Town
// identity arrives here spelled differently depending on which layer
// produced the string (a dotted alias vs its session-name form — see
// canonicalActor), and a byte-for-byte comparison would wrongly fence a
// holder editing its own claim, or reject an idempotent re-assert, just
// because the caller named the holder under a different layer's spelling.
//
// Passing nil pools answers every question except pool membership, so a caller
// that wants the config read only when it matters calls with nil first and
// re-evaluates with the loaded aliases on refusal.
func AuthorizeAssigneeTransferWithPools(before *types.Issue, request publicops.UpdateRequest, pools []string) error {
	if !request.Patch.Assignee.Set || actorMatches(request.Patch.Assignee.Value, before.Assignee) || request.ExpectedAssignee != nil || request.ForceAssigneeTransfer || before.Status != types.StatusInProgress || before.Assignee == "" || actorMatches(before.Assignee, request.Actor) {
		return nil
	}
	// Exact-string membership, deliberately not actorMatches (ga-v2k49, same
	// reason as claim.go's identical pool checks): a pool alias is a literal
	// claim.pools config value, not a Gas Town identity that gets respelled
	// per layer, so there is no cross-spelling variant to reconcile.
	for _, pool := range pools {
		if pool == before.Assignee {
			return nil
		}
	}
	return fmt.Errorf("%w: issue %s is assigned to %q", storage.ErrAlreadyClaimed, before.ID, before.Assignee)
}

// AuthorizeAssigneeTransfer protects an active assignment from unguarded transfer.
func AuthorizeAssigneeTransfer(ctx context.Context, tx DBTX, before *types.Issue, request publicops.UpdateRequest) error {
	if err := AuthorizeAssigneeTransferWithPools(before, request, nil); err == nil {
		return nil
	}
	pools, err := ClaimPoolAliasesInTx(ctx, tx)
	if err != nil {
		return err
	}
	return AuthorizeAssigneeTransferWithPools(before, request, pools)
}

// AuthorizeNotesOverwrite protects existing non-empty notes from an unforced
// replacement. It refuses when the patch sets Notes to a
// publicops.NotesReplacement of before.Notes (which exempts an explicit
// clear) and request.ForceNotesOverwrite is false.
//
// It applies REGARDLESS of request.ExpectedAssignee, deliberately: unlike the
// assignee fence, there is no compare-and-set that authorizes a notes
// overwrite the way a matching ExpectedAssignee authorizes an assignee
// transfer, so pairing a notes edit with an assignee guard does not exempt it.
// A STALE guard still outranks it, though — both backends check the
// compare-and-set preconditions before calling here, so a mismatch reports as
// the mismatch, never as this refusal.
//
// Enforcement boundary: this fences the issueops-contract surfaces
// (ExecuteUpdate, the uow update and batch legs). The map-based
// UpdateIssueInTx funnel does not consult it, and it has several
// notes-replacing callers, not one. They fall into classes that are all
// sighted or derived rather than blind: editor pre-fill that starts from the
// current notes (`bd edit`), read-combine-write that appends to them
// (`bd note`, `bd defer --reason`), mechanical ID rewrites of existing text
// (`bd rename`, delete-tombstoning), and explicit clears (`bd compact`). Each
// derives its new value from the current notes, so none is the blind clobber
// this fence exists to stop. `bd import` is exempt BY DESIGN (GH#6190), along with every
// other live-state fence: its contract is row replacement, guarded by its own
// staleness check (only strictly-newer rows rewrite local state; deliberate
// overwrites of newer state require --allow-stale) and reported field-by-field
// in updated_issues — the bulk-path analog of this fence's per-field --force.
func AuthorizeNotesOverwrite(before *types.Issue, request publicops.UpdateRequest) error {
	if !request.Patch.Notes.Set || !publicops.NotesReplacement(before.Notes, request.Patch.Notes.Value) || request.ForceNotesOverwrite {
		return nil
	}
	return fmt.Errorf("%w: issue %s", storage.ErrNotesOverwrite, before.ID)
}

// AuthorizeTemplateUpdate refuses an update of a template with
// *publicops.TemplateReadOnlyError. Templates are read-only — work comes out of
// one by pouring it — so every update naming one refuses, whatever its patch
// and whatever force flags it carries: no force flag waives it (only the
// caller's explicit AllowTemplate does).
//
// It is the guard `bd update` (and assign, and the proxied mutations) used to
// apply as a pre-read in cmd/bd, which left bd serve, BatchApplier update items
// and library callers writing to templates bd refused. It sits beside the
// other update fences and is called from the same three places — ExecuteUpdate,
// and the unit-of-work update and batch legs — over the same-transaction
// pre-image, after the compare-and-set preconditions, so a stale guard still
// reports as the mismatch.
//
// request.AllowTemplate is the caller saying it edits a template deliberately
// (bd label, bd set-state); the guard stands down for that request only.
func AuthorizeTemplateUpdate(before *types.Issue, request publicops.UpdateRequest) error {
	if before != nil && before.IsTemplate && !request.AllowTemplate {
		return &publicops.TemplateReadOnlyError{IssueID: before.ID}
	}
	return nil
}

// ApplyMetadataPatch returns the canonical metadata value and whether it changes.
func ApplyMetadataPatch(current json.RawMessage, patch publicops.MetadataPatch) (json.RawMessage, bool, error) {
	if !patch.Replace.Set && !patch.Merge.Set && len(patch.Set) == 0 && len(patch.Unset) == 0 {
		return current, false, nil
	}
	setKeys := make([]string, 0, len(patch.Set))
	for key := range patch.Set {
		setKeys = append(setKeys, key)
	}
	sort.Strings(setKeys)
	for _, key := range setKeys {
		if err := storage.ValidateMetadataKey(key); err != nil {
			return nil, false, fmt.Errorf("%w: %w", storage.ErrValidation, err)
		}
	}
	for _, key := range patch.Unset {
		if err := storage.ValidateMetadataKey(key); err != nil {
			return nil, false, fmt.Errorf("%w: %w", storage.ErrValidation, err)
		}
	}
	var next json.RawMessage
	if patch.Replace.Set {
		next = append(json.RawMessage(nil), patch.Replace.Value...)
		if len(next) == 0 {
			next = json.RawMessage(`{}`)
		}
		if !json.Valid(next) {
			return nil, false, fmt.Errorf("%w: metadata replacement is not valid JSON", storage.ErrValidation)
		}
	} else {
		next = append(json.RawMessage(nil), current...)
		if patch.Merge.Set {
			// A JSON null unmarshals into a nil overlay map, so the merge
			// below would silently accept it as "change nothing".
			if strings.TrimSpace(string(patch.Merge.Value)) == "null" {
				return nil, false, fmt.Errorf("%w: metadata merge must be a JSON object", storage.ErrValidation)
			}
			merged, err := storage.MergeMetadataJSON(next, patch.Merge.Value)
			if err != nil {
				return nil, false, fmt.Errorf("%w: metadata merge: %v", storage.ErrValidation, err)
			}
			next = merged
		}
		if len(patch.Set) > 0 || len(patch.Unset) > 0 {
			values := make(map[string]json.RawMessage)
			if len(next) > 0 && string(next) != "null" {
				if err := json.Unmarshal(next, &values); err != nil {
					return nil, false, fmt.Errorf("%w: metadata edits require an object: %v", storage.ErrValidation, err)
				}
			}
			for _, key := range setKeys {
				value := patch.Set[key]
				if !json.Valid(value) {
					return nil, false, fmt.Errorf("%w: metadata value for key %q is not valid JSON", storage.ErrValidation, key)
				}
				values[key] = append(json.RawMessage(nil), value...)
			}
			for _, key := range patch.Unset {
				delete(values, key)
			}
			encoded, err := json.Marshal(values)
			if err != nil {
				return nil, false, fmt.Errorf("%w: encode metadata edits: %v", storage.ErrValidation, err)
			}
			next = encoded
		}
	}
	if err := ValidateMetadataIfConfigured(next); err != nil {
		return nil, false, err
	}
	changed, err := metadataChanged(current, next)
	if err != nil {
		return nil, false, fmt.Errorf("%w: compare metadata: %v", storage.ErrValidation, err)
	}
	return next, changed, nil
}

func metadataChanged(current, next json.RawMessage) (bool, error) {
	canonical := func(raw json.RawMessage) (string, error) {
		if len(raw) == 0 || string(raw) == "null" {
			return "{}", nil
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", err
		}
		encoded, err := json.Marshal(value)
		return string(encoded), err
	}
	left, err := canonical(current)
	if err != nil {
		return false, err
	}
	right, err := canonical(next)
	if err != nil {
		return false, err
	}
	return left != right, nil
}

// ApplyLabelPatch applies ordered label edits and reports whether rows changed.
// A patch that changed the label set mints ONE version row for the issue,
// after every label row it wrote; a patch that leaves the set as it was mints
// nothing.
func ApplyLabelPatch(ctx context.Context, tx DBTX, current *types.Issue, patch publicops.LabelPatch, actor string) (bool, error) {
	return applyLabelPatch(ctx, tx, current, patch, actor, true)
}

// applyLabelPatch is the body of ApplyLabelPatch. mintVersion controls whether
// the patch mints its own version row; ExecuteUpdate passes false and mints
// once for the whole guarded update after its last patch.
func applyLabelPatch(ctx context.Context, tx DBTX, current *types.Issue, patch publicops.LabelPatch, actor string, mintVersion bool) (bool, error) {
	if !patch.Replace.Set && len(patch.Add) == 0 && len(patch.Remove) == 0 && len(patch.RemovePrefixes) == 0 {
		return false, nil
	}
	existing := stringSet(current.Labels)
	target := make(map[string]struct{}, len(existing)+len(patch.Add))
	if !patch.Replace.Set {
		for label := range existing {
			target[label] = struct{}{}
		}
	}
	// An empty-string entry is DROPPED rather than written or refused
	// (bd-yby99.29). A label row carrying '' is junk that renders as nothing
	// and matches nothing, so the two useful answers were dropping it and
	// refusing it; dropping keeps a stray empty entry from failing an
	// otherwise-good multi-label edit.
	//
	// Skipping here rather than at the insert is what makes it a no-op instead
	// of a silent partial write: an Add of only '' leaves target equal to
	// existing, so the sameStringSet check below reports Changed false and
	// writes nothing at all.
	//
	// Entries already in existing are deliberately untouched. A legacy '' row
	// survives an Add/Remove patch and is cleared by a Replace that omits it,
	// which is the ordinary set semantics rather than a migration.
	for _, label := range patch.Replace.Value {
		if label == "" {
			continue
		}
		target[label] = struct{}{}
	}
	// Prefix removal runs on the replaced-or-current set and before Add, so
	// "drop every state:* value, then add state:b" lands exactly state:b even
	// when the snapshot already held it, and the diff below writes nothing
	// for a set that comes out unchanged. Matching is literal HasPrefix,
	// never SQL LIKE, and an empty prefix matches nothing.
	for label := range target {
		if hasAnyLabelPrefix(label, patch.RemovePrefixes) {
			delete(target, label)
		}
	}
	for _, label := range patch.Add {
		if label == "" {
			continue
		}
		target[label] = struct{}{}
	}
	for _, label := range patch.Remove {
		delete(target, label)
	}
	if sameStringSet(existing, target) {
		return false, nil
	}
	sqlTx, ok := tx.(*sql.Tx)
	if !ok {
		return false, fmt.Errorf("apply labels: transaction must be *sql.Tx")
	}
	// A replacement or a prefix removal chose its deletions from the set read
	// above, so an overlapping one on this issue must conflict at commit and
	// replay against the labels it committed (GH#5657). Named adds and removes
	// read nothing they act on and leave the cell alone, so they never
	// conflict through it; see TouchLabelCoordinationInTx.
	if labelPatchReadsTheSet(patch) {
		_, labelTable, _, _ := WispTableRouting(IsActiveWispInTx(ctx, sqlTx, current.ID))
		if err := TouchLabelCoordinationInTx(ctx, sqlTx, current.ID, labelTable); err != nil {
			return false, fmt.Errorf("apply labels: %w", err)
		}
	}
	// The per-label helpers run without minting: the patch is one mutation
	// and is versioned once below, after the last row, so the version carries
	// the complete post-patch set rather than one row per label.
	for _, label := range stringSetDifference(existing, target) {
		if err := removeLabelInTx(ctx, sqlTx, "", "", current.ID, label, actor, false); err != nil {
			return false, err
		}
	}
	for _, label := range stringSetDifference(target, existing) {
		if err := addLabelInTx(ctx, sqlTx, "", "", current.ID, label, actor, false); err != nil {
			return false, err
		}
	}
	if mintVersion {
		if err := RecordVersionInTx(ctx, tx, current.ID, actor); err != nil {
			return false, err
		}
	}
	return true, nil
}

// hasAnyLabelPrefix reports whether label starts with one of the non-empty
// prefixes.
func hasAnyLabelPrefix(label string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if prefix != "" && strings.HasPrefix(label, prefix) {
			return true
		}
	}
	return false
}

// ParentPatchResult reports the concrete changes made by ApplyParentPatch.
type ParentPatchResult struct {
	Changed          bool
	IssueRowsChanged bool
	WispRowsChanged  bool
}

// ApplyParentPatch replaces the parent-child targets and reports concrete
// changes. A patch that rewired the parent edges mints ONE version row for the
// child (the referencing issue), after the last edge write; an unchanged
// parent set mints nothing.
func ApplyParentPatch(ctx context.Context, tx DBTX, current *types.Issue, parent publicops.Field[string], actor string) (ParentPatchResult, error) {
	return applyParentPatch(ctx, tx, current, parent, actor, true)
}

// applyParentPatch is the body of ApplyParentPatch; mintVersion is
// applyLabelPatch's, for the same reason.
func applyParentPatch(ctx context.Context, tx DBTX, current *types.Issue, parent publicops.Field[string], actor string, mintVersion bool) (ParentPatchResult, error) {
	if !parent.Set {
		return ParentPatchResult{}, nil
	}
	dependencies, err := GetDependencyRecordsForIssuesInTx(ctx, tx, []string{current.ID})
	if err != nil {
		return ParentPatchResult{}, err
	}
	existing := map[string]struct{}{}
	for _, dependency := range dependencies[current.ID] {
		if dependency.Type == types.DepParentChild {
			existing[dependency.DependsOnID] = struct{}{}
		}
	}
	target := map[string]struct{}{}
	if parent.Value != "" {
		target[parent.Value] = struct{}{}
	}
	if sameStringSet(existing, target) {
		return ParentPatchResult{}, nil
	}
	sqlTx, ok := tx.(*sql.Tx)
	if !ok {
		return ParentPatchResult{}, fmt.Errorf("apply parent: transaction must be *sql.Tx")
	}
	// The edge helpers run without minting: the patch is one mutation of the
	// child's edge set and is versioned once below, after the last edge.
	var recomputed RecomputeIsBlockedResult
	for _, parentID := range stringSetDifference(existing, target) {
		if _, err := removeDependencyInTx(ctx, sqlTx, current.ID, parentID, actor, false, &recomputed, false); err != nil {
			return ParentPatchResult{}, err
		}
	}
	for _, parentID := range stringSetDifference(target, existing) {
		if _, err := addDependencyInTx(ctx, sqlTx, &types.Dependency{IssueID: current.ID, DependsOnID: parentID, Type: types.DepParentChild}, actor, AddDependencyOpts{}, &recomputed, false); err != nil {
			return ParentPatchResult{}, err
		}
	}
	if mintVersion {
		if err := RecordVersionInTx(ctx, tx, current.ID, actor); err != nil {
			return ParentPatchResult{}, err
		}
	}
	return ParentPatchResult{Changed: true, IssueRowsChanged: recomputed.IssueRowsChanged, WispRowsChanged: recomputed.WispRowsChanged}, nil
}

func stringSet(values []string) map[string]struct{} {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		set[value] = struct{}{}
	}
	return set
}

func sameStringSet(left, right map[string]struct{}) bool {
	if len(left) != len(right) {
		return false
	}
	for value := range left {
		if _, ok := right[value]; !ok {
			return false
		}
	}
	return true
}

func stringSetDifference(left, right map[string]struct{}) []string {
	values := make([]string, 0)
	for value := range left {
		if _, ok := right[value]; !ok {
			values = append(values, value)
		}
	}
	sort.Strings(values)
	return values
}
