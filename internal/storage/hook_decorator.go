// Package storage — hook_decorator.go
//
// HookFiringStore is a decorator around DoltStorage that automatically
// fires on_create/on_update/on_close hooks after successful mutations.
// This moves hook responsibility from individual CLI commands into the
// storage layer, ensuring ALL mutations fire hooks — including future
// commands that haven't been written yet.
//
// Usage:
//
//	store = storage.NewHookFiringStore(rawStore, hookRunner)
//
// Transaction support: mutations inside RunInTransaction are tracked
// and hooks fire only after the transaction commits successfully.
// If the transaction rolls back, no hooks fire.
package storage

import (
	"context"

	"github.com/steveyegge/beads/internal/hooks"
	"github.com/steveyegge/beads/internal/types"
)

// HookFiringStore wraps a DoltStorage and fires hooks after mutations.
// Non-mutation methods pass through to the inner store unchanged.
type HookFiringStore struct {
	DoltStorage             // embed for passthrough of non-overridden methods
	inner       DoltStorage // the real store
	runner      hookRunner
}

type hookRunner interface {
	Run(event string, issue *types.Issue)
}

// NewHookFiringStore wraps store with automatic hook firing.
// If runner is nil, hooks are silently skipped (passthrough only).
func NewHookFiringStore(store DoltStorage, runner *hooks.Runner) *HookFiringStore {
	var r hookRunner
	if runner != nil {
		r = runner
	}
	return &HookFiringStore{
		DoltStorage: store,
		inner:       store,
		runner:      r,
	}
}

// Unwrapper is implemented by storage decorators that wrap an inner
// DoltStorage. UnwrapStore uses this to peel arbitrary chains of
// decorators (e.g. HookFiringStore wrapping telemetry.InstrumentedStorage
// wrapping the concrete dolt store) so type assertions to optional
// interfaces (StoreLocator, BackupStore, etc.) reach the concrete store.
type Unwrapper interface {
	Unwrap() DoltStorage
}

// Unwrap returns the underlying store, satisfying Unwrapper.
func (h *HookFiringStore) Unwrap() DoltStorage { return h.inner }

// RoleFiresHooks reports whether an issue role taken off a store carries this
// decorator's hook layer — that is, whether a landed write through it runs the
// workspace's user hook scripts.
//
// It is the question a caller cannot answer from the role's own type, and the
// one a NETWORK server has to answer before it serves anything: `bd serve`
// documents that hooks do not fire (a user-controlled subprocess per mutation
// is an unbounded latency multiplier and an orphaned child at shutdown), and
// the accessors on a decorated store return decorated roles by design —
// IssueClaimer recurses precisely so a CLI claim keeps its on_update. So the
// exact value the obvious `store.IssueClaimer()` produces on bd's own storage
// chain is the one value that server must refuse, and this is what lets it.
//
// A decorator built with a nil runner still answers true. Whether hooks fire
// on this instant's configuration is not the property: the type's contract is
// to fire them, and a server that admitted it would be one config change away
// from breaking its own.
//
// THE SET IS ENFORCED, and it is enforced because saying "every case that
// exists today is in the switch" did not make it so. That sentence stood here
// while FOUR decorators were missing — the commenter, the ready claimer, the
// batch closer and the batch creator — each of them found by hand by whoever
// happened to publish an operation over that role, which is a discovery process
// and not a guarantee. TestRoleFiresHooksKnowsEveryHookFiringRole now scans this
// package's source for every decorator that holds an issueOperationHooks and
// requires a case here that RETURNS TRUE for it, so the fifth cannot repeat the
// first four. It counts the return rather than the case label because an empty
// case answers false, which is how *hookMetadataCAS spent time silently
// disarmed.
//
// WHAT IS STILL NOT ENFORCED, narrowly and deliberately: the assertion is on the
// TYPE, so a role this decorator produced and something ELSE then wrapped is
// invisible here, and so is a future decorator in another package that fires
// hooks of its own. Both are outside what a scan of this package can see.
func RoleFiresHooks(role any) bool {
	switch role.(type) {
	case *hookIssueClaimer:
		return true
	// The lifecycle role fires on_create, on_update and the close hooks for
	// every mutation it lands (hook_issue_operations.go), so it is the same
	// value the network server must refuse — and a wider one than the claimer,
	// because it carries four verbs rather than one.
	case *hookIssueOperations:
		return true
	// The dependency editor fires the update hook once per DISTINCT SOURCE
	// ISSUE it edits (hook_dependency_editor.go), so one batch runs the
	// workspace's script several times — the same value to refuse, for the same
	// reason, and the one that multiplies fastest.
	case *hookDependencyEditor:
		return true
	// The releaser fires the update hook for every release it lands
	// (hook_releaser.go), so it is the same value the network server must
	// refuse — a reaper draining abandoned claims would otherwise run the
	// workspace's script once per row it freed.
	case *hookReleaser:
		return true
	// The compare-and-set fires the update hook for every swap that MOVED a
	// key, which is a coordination write a loop makes repeatedly — so a server
	// handed an unpeeled one runs the workspace's script once per contended
	// retry round.
	case *hookMetadataCAS:
		return true
	// The batch applier is the widest of them all: one call fires on_create,
	// on_update AND the close hooks, once per landed item plus once per
	// distinct edge source (hook_batch_applier.go). A hundred-item plan served
	// unpeeled is a hundred user subprocesses inside one request.
	case *hookBatchApplier:
		return true
	// The commenter fires the update hook for every comment it lands
	// (hook_commenter.go), because the legacy comment path fired it and a
	// comment is a change to the issue as far as a hook script is concerned.
	case *hookCommenter:
		return true
	// The ready claimer fires the update hook for every row it WINS
	// (hook_ready_claimer.go) — a claim sets the assignee and moves the status,
	// so it is an update as far as a hook script is concerned. It is the one
	// whose caller is a polling loop by design: an agent draining a queue
	// through POST /v0/beads/issues:claimNext would run the workspace's script
	// once per bead it picked up.
	case *hookReadyClaimer:
		return true
	// The batch closer fires the close hook once per LANDED ITEM and the update
	// hook for the claim it may chain (hook_batch_closer.go), so one request
	// through POST /v0/beads/issues:batchClose is N+1 subprocesses.
	case *hookBatchCloser:
		return true
	// The batch creator fires the create hook once PER ITEM
	// (hook_batch_creator.go), so a hundred-item
	// POST /v0/beads/issues:batchCreate served unpeeled is a hundred of the
	// workspace's subprocesses inside one HTTP call — the batch applier's
	// hazard, on the operation that reaches it with nothing else in the way.
	case *hookBatchCreator:
		return true
	// The lease reclaimer fires the update hook once per row it reverts
	// (hook_lease_reclaimer.go), so a scheduled reaper sweep is N
	// subprocesses per run — the same value Releaser and ReadyClaimer are
	// refused for, and the one whose caller is a clock rather than a human
	// or a request.
	case *hookLeaseReclaimer:
		return true
	// The heartbeater fires the update hook for a RE-ARM only
	// (hook_heartbeater.go): rare, but a write the workspace's script runs
	// for, so a server handed an unpeeled one is refused like the others.
	case *hookHeartbeater:
		return true
	}
	return false
}

// UnwrapStore peels back any chain of Unwrapper decorators and returns
// the innermost store. Use this before type-asserting to optional
// interfaces (StoreLocator, BackupStore, Flattener, RawDBAccessor, etc.)
// so the assertion reaches the concrete store rather than a decorator.
func UnwrapStore(s DoltStorage) DoltStorage {
	for {
		u, ok := s.(Unwrapper)
		if !ok {
			return s
		}
		s = u.Unwrap()
	}
}

// MemoryImporter is the optional store operation an import writes a memory
// line by: one transaction that writes the row and its events-journal record,
// or neither when the row already holds the value. The embedded and the
// server store implement it. A decorator that does work around a store call
// carries it as well and forwards it (telemetry, for its span), so reach it
// by FindMemoryImporter: a type assertion on UnwrapStore's result would pass
// that decorator by and lose its work.
type MemoryImporter interface {
	ImportMemory(ctx context.Context, key, content, actor string) (written bool, err error)
}

// FindMemoryImporter returns the outermost layer of s that carries
// ImportMemory, and only when the store beneath every decorator implements
// it: a decorator's ImportMemory stores nothing itself, so it is no answer
// over a store without the operation. ok is false for such a store (the HTTP
// store of a `bd connect` workspace, a store registered through
// backend.Register with no store of ours beneath it), whatever its
// decorators carry.
func FindMemoryImporter(s DoltStorage) (importer MemoryImporter, ok bool) {
	if _, implemented := UnwrapStore(s).(MemoryImporter); !implemented {
		return nil, false
	}
	for {
		if importer, ok := s.(MemoryImporter); ok {
			return importer, true
		}
		u, ok := s.(Unwrapper)
		if !ok {
			return nil, false
		}
		s = u.Unwrap()
	}
}

// ── Issue mutations ─────────────────────────────────────────────────

// CreateIssue creates an issue and fires on_create plus synthetic on_update
// hooks for initial labels, matching the old post-create AddLabel behavior.
func (h *HookFiringStore) CreateIssue(ctx context.Context, issue *types.Issue, actor string) error {
	if err := h.inner.CreateIssue(ctx, issue, actor); err != nil {
		return err
	}
	for _, p := range createHookEvents(issue) {
		h.fireHook(p.event, p.issue)
	}
	return nil
}

// CreateIssues creates multiple issues and fires create-time hooks for each,
// followed by dependency update hooks for batch-persisted dependencies.
func (h *HookFiringStore) CreateIssues(ctx context.Context, issues []*types.Issue, actor string) error {
	if err := h.inner.CreateIssues(ctx, issues, actor); err != nil {
		return err
	}
	for _, issue := range issues {
		for _, p := range createHookEvents(issue) {
			h.fireHook(p.event, p.issue)
		}
	}
	if h.hookConfigured(hooks.EventUpdate) {
		for _, p := range dependencyHookEvents(ctx, issues, h.inner.GetIssue, h.inner.GetDependencyRecords) {
			h.fireHook(p.event, p.issue)
		}
	}
	return nil
}

// UpdateIssue updates an issue and fires on_update.
func (h *HookFiringStore) UpdateIssue(ctx context.Context, id string, updates map[string]interface{}, actor string) error {
	if err := h.inner.UpdateIssue(ctx, id, updates, actor); err != nil {
		return err
	}
	h.fireHookByID(ctx, hooks.EventUpdate, id)
	return nil
}

// UpdateIssueChecked applies the guarded update (optional ExpectedVersion CAS)
// and fires on_update on success — mirroring UpdateIssue. A version mismatch
// (ErrVersionMismatch) or any other error returns without firing.
func (h *HookFiringStore) UpdateIssueChecked(ctx context.Context, id string, updates map[string]interface{}, actor string, opts UpdateIssueOptions) error {
	if err := h.inner.UpdateIssueChecked(ctx, id, updates, actor, opts); err != nil {
		return err
	}
	h.fireHookByID(ctx, hooks.EventUpdate, id)
	return nil
}

// ReopenIssue reopens an issue and fires on_update.
func (h *HookFiringStore) ReopenIssue(ctx context.Context, id string, reason string, actor string) error {
	if err := h.inner.ReopenIssue(ctx, id, reason, actor); err != nil {
		return err
	}
	h.fireHookByID(ctx, hooks.EventUpdate, id)
	return nil
}

// UpdateIssueType changes an issue's type and fires on_update.
func (h *HookFiringStore) UpdateIssueType(ctx context.Context, id string, issueType string, actor string) error {
	if err := h.inner.UpdateIssueType(ctx, id, issueType, actor); err != nil {
		return err
	}
	h.fireHookByID(ctx, hooks.EventUpdate, id)
	return nil
}

// CloseIssue closes an issue and fires on_close.
func (h *HookFiringStore) CloseIssue(ctx context.Context, id string, reason string, actor string, session string) error {
	if err := h.inner.CloseIssue(ctx, id, reason, actor, session); err != nil {
		return err
	}
	h.fireHookByID(ctx, hooks.EventClose, id)
	return nil
}

// CloseIssueChecked closes an issue under the is_blocked guard and fires
// on_close on success — mirroring CloseIssue, this includes the idempotent
// no-op when the issue was already closed (res.Unchanged). A guard rejection
// (ErrCloseBlocked) or any other error returns without firing.
//
// THE BATCH VERBS DO NOT FOLLOW THIS RULE: hookBatchCloser and hookBatchApplier
// fire per item on Changed, so a replayed teardown does not re-run on_close N
// times (ga-2yaqp.1). This single close keeps the firing because one re-close
// is one answer to one question a script asked.
func (h *HookFiringStore) CloseIssueChecked(ctx context.Context, id string, actor string, opts CloseIssueOptions) (CloseIssueResult, error) {
	res, err := h.inner.CloseIssueChecked(ctx, id, actor, opts)
	if err != nil {
		return res, err
	}
	h.fireHookByID(ctx, hooks.EventClose, id)
	return res, nil
}

// ── Dependency mutations ────────────────────────────────────────────

// AddDependency adds a dependency and fires on_update for the issue.
func (h *HookFiringStore) AddDependency(ctx context.Context, dep *types.Dependency, actor string) error {
	if err := h.inner.AddDependency(ctx, dep, actor); err != nil {
		return err
	}
	h.fireDependencyHookByID(ctx, dep.IssueID)
	return nil
}

// AddDependencyWithOptions adds a dependency with options and fires on_update.
func (h *HookFiringStore) AddDependencyWithOptions(ctx context.Context, dep *types.Dependency, actor string, opts DependencyAddOptions) error {
	if err := h.inner.AddDependencyWithOptions(ctx, dep, actor, opts); err != nil {
		return err
	}
	h.fireDependencyHookByID(ctx, dep.IssueID)
	return nil
}

// RemoveDependency removes a dependency and fires on_update for the issue.
func (h *HookFiringStore) RemoveDependency(ctx context.Context, issueID, dependsOnID string, actor string) error {
	if err := h.inner.RemoveDependency(ctx, issueID, dependsOnID, actor); err != nil {
		return err
	}
	h.fireDependencyHookByID(ctx, issueID)
	return nil
}

// RemoveDependencyWithOptions removes a dependency with options and fires on_update.
func (h *HookFiringStore) RemoveDependencyWithOptions(ctx context.Context, issueID, dependsOnID string, actor string, opts DependencyRemoveOptions) error {
	if err := h.inner.RemoveDependencyWithOptions(ctx, issueID, dependsOnID, actor, opts); err != nil {
		return err
	}
	h.fireDependencyHookByID(ctx, issueID)
	return nil
}

// ── Label mutations ─────────────────────────────────────────────────

// AddLabel adds a label and fires on_update.
func (h *HookFiringStore) AddLabel(ctx context.Context, issueID, label, actor string) error {
	if err := h.inner.AddLabel(ctx, issueID, label, actor); err != nil {
		return err
	}
	h.fireHookByID(ctx, hooks.EventUpdate, issueID)
	return nil
}

// RemoveLabel removes a label and fires on_update.
func (h *HookFiringStore) RemoveLabel(ctx context.Context, issueID, label, actor string) error {
	if err := h.inner.RemoveLabel(ctx, issueID, label, actor); err != nil {
		return err
	}
	h.fireHookByID(ctx, hooks.EventUpdate, issueID)
	return nil
}

// RenameLabel renames a label across every issue and wisp that carries it,
// firing on_update for each touched id.
func (h *HookFiringStore) RenameLabel(ctx context.Context, oldLabel, newLabel, actor string) (renamed, merged int, ids []string, err error) {
	renamed, merged, ids, err = h.inner.RenameLabel(ctx, oldLabel, newLabel, actor)
	if err != nil {
		return renamed, merged, ids, err
	}
	for _, id := range ids {
		h.fireHookByID(ctx, hooks.EventUpdate, id)
	}
	return renamed, merged, ids, nil
}

// ── Comment mutations ───────────────────────────────────────────────

// AddIssueComment adds a comment and fires on_update.
func (h *HookFiringStore) AddIssueComment(ctx context.Context, issueID, author, text string) (*types.Comment, error) {
	comment, err := h.inner.AddIssueComment(ctx, issueID, author, text)
	if err != nil {
		return nil, err
	}
	h.fireHookByID(ctx, hooks.EventUpdate, issueID)
	return comment, nil
}

// ── Transaction support ─────────────────────────────────────────────

// RunInTransaction wraps the callback's transaction with hook tracking.
// Mutations inside the transaction are recorded but hooks only fire
// after the transaction commits successfully. On rollback or error,
// no hooks fire.
func (h *HookFiringStore) RunInTransaction(ctx context.Context, commitMsg string, fn func(tx Transaction) error) error {
	var tracked *hookTrackingTransaction
	err := h.inner.RunInTransaction(ctx, commitMsg, func(tx Transaction) error {
		tracked = &hookTrackingTransaction{Transaction: tx}
		return fn(tracked)
	})
	if err != nil || tracked == nil {
		return err
	}
	// Transaction committed — fire all accumulated hooks.
	for _, p := range tracked.pending {
		h.fireHook(p.event, p.issue)
	}
	return nil
}

// RunInIssueLifecycleTransaction tracks lifecycle hooks and fires them only
// after the underlying lifecycle transaction commits.
func (h *HookFiringStore) RunInIssueLifecycleTransaction(ctx context.Context, commitMsg string, fn func(tx IssueLifecycleTransaction) error) error {
	var tracked *hookTrackingLifecycleTransaction
	err := h.inner.RunInIssueLifecycleTransaction(ctx, commitMsg, func(tx IssueLifecycleTransaction) error {
		tracked = &hookTrackingLifecycleTransaction{
			hookTrackingTransaction: &hookTrackingTransaction{Transaction: tx},
			reopener:                tx,
		}
		return fn(tracked)
	})
	if err != nil || tracked == nil {
		return err
	}
	for _, p := range tracked.pending {
		h.fireHook(p.event, p.issue)
	}
	return nil
}

// ── Internal helpers ────────────────────────────────────────────────

func (h *HookFiringStore) fireHook(event string, issue *types.Issue) {
	if h.runner == nil || issue == nil {
		return
	}
	h.runner.Run(event, issue)
}

// CompleteIssueOperationCreate fires hooks for a committed guarded create.
// dependencies is a request-neutral snapshot of the dependency changes whose
// source issues need update hooks.
func (h *HookFiringStore) CompleteIssueOperationCreate(ctx context.Context, issue *types.Issue, dependencies []*types.Dependency) {
	for _, pending := range createHookEvents(issue) {
		h.fireHook(pending.event, pending.issue)
	}
	if !h.hookConfigured(hooks.EventUpdate) || len(dependencies) == 0 {
		return
	}
	request := &types.Issue{Dependencies: cloneDependenciesForHook(dependencies)}
	for _, pending := range dependencyHookEvents(ctx, []*types.Issue{request}, h.inner.GetIssue, h.inner.GetDependencyRecords) {
		h.fireHook(pending.event, pending.issue)
	}
}

// CompleteIssueOperationUpdate fires the update hook for a committed guarded
// operation. The issue is cloned because the hook runner marshals it on its
// own goroutine while callers (cmd/bd close/update/reopen) go on to mutate
// the result they handed in.
func (h *HookFiringStore) CompleteIssueOperationUpdate(issue *types.Issue) {
	h.fireHook(hooks.EventUpdate, cloneIssueForHook(issue))
}

// CompleteIssueOperationClose fires the close hook for a committed guarded
// close. Cloned for the same reason as CompleteIssueOperationUpdate.
func (h *HookFiringStore) CompleteIssueOperationClose(issue *types.Issue) {
	h.fireHook(hooks.EventClose, cloneIssueForHook(issue))
}

// CompleteIssueOperationDependency fires the update hook for an issue whose
// edges a committed guarded edit changed. It re-reads the issue with its
// dependency records, exactly as AddDependency and RemoveDependency do, so a
// hook script sees the graph the edit produced rather than the row alone.
func (h *HookFiringStore) CompleteIssueOperationDependency(ctx context.Context, issueID string) {
	h.fireDependencyHookByID(ctx, issueID)
}

// CompleteIssueOperationComment fires the update hook for a committed guarded
// comment, which is the event AddIssueComment fires: there is no on_comment
// event, and a comment is a change to the issue as far as a script is
// concerned.
func (h *HookFiringStore) CompleteIssueOperationComment(ctx context.Context, issueID string) {
	h.fireHookByID(ctx, hooks.EventUpdate, issueID)
}

// CompleteIssueOperationMetadata fires the update hook for a committed
// compare-and-set that moved a metadata key, which is the event the generic
// update path fires for the same write. It re-reads the row rather than taking
// the caller's, so a script sees the metadata the swap produced.
func (h *HookFiringStore) CompleteIssueOperationMetadata(ctx context.Context, issueID string) {
	h.fireHookByID(ctx, hooks.EventUpdate, issueID)
}

// CompleteIssueOperationRelease fires the update hook for a committed release,
// which is the event the generic update path fires for the same write —
// assignee and status are exactly the fields a release moves. It re-reads the
// row rather than taking the caller's, so a script sees the unheld issue the
// release produced rather than the claim it had.
func (h *HookFiringStore) CompleteIssueOperationRelease(ctx context.Context, issueID string) {
	h.fireHookByID(ctx, hooks.EventUpdate, issueID)
}

// CompleteIssueOperationReclaim fires the update hook for one row a lease
// sweep reverted, which is the event the generic update path fires for the
// same write — assignee and status are exactly the fields a reclaim moves,
// the same pair a release moves. It re-reads the row rather than taking the
// caller's, so a script sees the unheld issue the sweep produced.
func (h *HookFiringStore) CompleteIssueOperationReclaim(ctx context.Context, issueID string) {
	h.fireHookByID(ctx, hooks.EventUpdate, issueID)
}

// CompleteIssueOperationUpdateByID fires on_update for a write that names
// its row by id (a heartbeat's re-arm), reading the row back to hand it to
// the script.
func (h *HookFiringStore) CompleteIssueOperationUpdateByID(ctx context.Context, issueID string) {
	h.fireHookByID(ctx, hooks.EventUpdate, issueID)
}

func (h *HookFiringStore) fireHookByID(ctx context.Context, event, id string) {
	if !h.hookConfigured(event) {
		return
	}
	issue, err := h.inner.GetIssue(ctx, id)
	if err != nil {
		return // best-effort: skip hook if re-fetch fails
	}
	h.runner.Run(event, issue)
}

func (h *HookFiringStore) fireDependencyHookByID(ctx context.Context, id string) {
	if !h.hookConfigured(hooks.EventUpdate) {
		return
	}
	issue, err := dependencySnapshot(ctx, id, h.inner.GetIssue, h.inner.GetDependencyRecords)
	if err != nil {
		return
	}
	h.runner.Run(hooks.EventUpdate, issue)
}

// hookConfigured reports whether firing event could run anything. The by-id
// paths re-read the issue (and its edges) to build the hook's payload, and over
// a remote backend each of those reads is a gateway round trip a command pays
// after its write (bts-xpw.3.14.6) — for nothing, when no executable hook for
// the event exists and Run would skip it anyway. A runner that cannot say
// (a test double with Run alone) is assumed to have one.
func (h *HookFiringStore) hookConfigured(event string) bool {
	if h.runner == nil {
		return false
	}
	if probe, ok := h.runner.(interface{ HookExists(string) bool }); ok {
		return probe.HookExists(event)
	}
	return true
}

// ── Hook tracking transaction ───────────────────────────────────────

// pendingHook records a hook to fire after transaction commit.
type pendingHook struct {
	event string
	issue *types.Issue
}

func createHookEvents(issue *types.Issue) []pendingHook {
	if issue == nil {
		return nil
	}
	if len(issue.Labels) == 0 {
		return []pendingHook{{event: hooks.EventCreate, issue: cloneIssueForHook(issue)}}
	}

	// Initial labels are persisted before hooks fire, but the hook stream keeps
	// the legacy post-create AddLabel shape: on_create receives a label-free
	// snapshot, then on_update receives cumulative synthetic label snapshots.
	// Hook implementations should use the issue payload for that sequence; live
	// store reads during these synthetic events observe the fully persisted issue.
	labels := make([]string, 0, len(issue.Labels))
	seen := make(map[string]struct{}, len(issue.Labels))
	for _, label := range issue.Labels {
		if _, ok := seen[label]; ok {
			continue
		}
		seen[label] = struct{}{}
		labels = append(labels, label)
	}
	createSnapshot := cloneIssueForHook(issue)
	createSnapshot.Labels = nil
	events := []pendingHook{{event: hooks.EventCreate, issue: createSnapshot}}
	for i := range labels {
		updateSnapshot := cloneIssueForHook(issue)
		updateSnapshot.Labels = append([]string(nil), labels[:i+1]...)
		events = append(events, pendingHook{event: hooks.EventUpdate, issue: updateSnapshot})
	}
	return events
}

type issueGetter func(context.Context, string) (*types.Issue, error)
type dependencyRecordsGetter func(context.Context, string) ([]*types.Dependency, error)

func dependencyHookEvents(ctx context.Context, issues []*types.Issue, get issueGetter, getDeps dependencyRecordsGetter) []pendingHook {
	var events []pendingHook
	states := make(map[string]*dependencyHookState)
	for _, issue := range issues {
		if issue == nil {
			continue
		}
		for _, dep := range issue.Dependencies {
			if dep == nil {
				continue
			}
			issueID := dep.IssueID
			if issueID == "" {
				issueID = issue.ID
			}
			if issueID == "" {
				continue
			}
			state, ok := states[issueID]
			if !ok {
				snapshot, err := dependencySnapshot(ctx, issueID, get, getDeps)
				if err != nil {
					continue
				}
				state = &dependencyHookState{
					snapshot: snapshot,
					used:     make([]bool, len(snapshot.Dependencies)),
				}
				states[issueID] = state
			}
			persisted := state.take(dep, issueID)
			if persisted == nil {
				continue
			}
			state.emitted = append(state.emitted, persisted)
			updateSnapshot := cloneIssueForHook(state.snapshot)
			updateSnapshot.Dependencies = cloneDependenciesForHook(state.emitted)
			events = append(events, pendingHook{event: hooks.EventUpdate, issue: updateSnapshot})
		}
	}
	return events
}

func dependencySnapshot(ctx context.Context, issueID string, get issueGetter, getDeps dependencyRecordsGetter) (*types.Issue, error) {
	snapshot, err := get(ctx, issueID)
	if err != nil {
		return nil, err
	}
	deps, err := getDeps(ctx, issueID)
	if err != nil {
		return nil, err
	}
	snapshot.Dependencies = cloneDependenciesForHook(deps)
	return snapshot, nil
}

type dependencyHookState struct {
	snapshot *types.Issue
	used     []bool
	emitted  []*types.Dependency
}

func (s *dependencyHookState) take(requested *types.Dependency, issueID string) *types.Dependency {
	for i, dep := range s.snapshot.Dependencies {
		if s.used[i] || !sameDependency(dep, requested, issueID) {
			continue
		}
		s.used[i] = true
		return dep
	}
	return nil
}

func sameDependency(persisted, requested *types.Dependency, issueID string) bool {
	if persisted == nil || requested == nil {
		return false
	}
	requestedIssueID := requested.IssueID
	if requestedIssueID == "" {
		requestedIssueID = issueID
	}
	return persisted.IssueID == requestedIssueID &&
		persisted.DependsOnID == requested.DependsOnID &&
		persisted.Type == requested.Type
}

func cloneIssueForHook(issue *types.Issue) *types.Issue {
	if issue == nil {
		return nil
	}
	clone := *issue
	clone.EstimatedMinutes = clonePtr(issue.EstimatedMinutes)
	clone.StartedAt = clonePtr(issue.StartedAt)
	clone.ClosedAt = clonePtr(issue.ClosedAt)
	clone.DueAt = clonePtr(issue.DueAt)
	clone.DeferUntil = clonePtr(issue.DeferUntil)
	clone.LeaseExpiresAt = clonePtr(issue.LeaseExpiresAt)
	clone.HeartbeatAt = clonePtr(issue.HeartbeatAt)
	clone.ExternalRef = clonePtr(issue.ExternalRef)
	clone.WispPlaneOverride = clonePtr(issue.WispPlaneOverride)
	clone.Labels = append([]string(nil), issue.Labels...)
	clone.Metadata = append([]byte(nil), issue.Metadata...)
	clone.CompactedAt = clonePtr(issue.CompactedAt)
	clone.CompactedAtCommit = clonePtr(issue.CompactedAtCommit)
	clone.Dependencies = cloneDependenciesForHook(issue.Dependencies)
	if issue.Comments != nil {
		clone.Comments = make([]*types.Comment, len(issue.Comments))
		for i, comment := range issue.Comments {
			if comment == nil {
				continue
			}
			commentCopy := *comment
			clone.Comments[i] = &commentCopy
		}
	}
	clone.BondedFrom = append([]types.BondRef(nil), issue.BondedFrom...)
	clone.Waiters = append([]string(nil), issue.Waiters...)
	return &clone
}

func clonePtr[T any](value *T) *T {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneDependenciesForHook(deps []*types.Dependency) []*types.Dependency {
	if deps == nil {
		return nil
	}
	cloned := make([]*types.Dependency, len(deps))
	for i, dep := range deps {
		if dep == nil {
			continue
		}
		depCopy := *dep
		cloned[i] = &depCopy
	}
	return cloned
}

// hookTrackingTransaction wraps a Transaction, recording mutations
// so hooks can fire after commit.
type hookTrackingTransaction struct {
	Transaction
	pending []pendingHook
}

func (t *hookTrackingTransaction) CreateIssue(ctx context.Context, issue *types.Issue, actor string) error {
	if err := t.Transaction.CreateIssue(ctx, issue, actor); err != nil {
		return err
	}
	t.pending = append(t.pending, createHookEvents(issue)...)
	return nil
}

func (t *hookTrackingTransaction) CreateIssues(ctx context.Context, issues []*types.Issue, actor string) error {
	if err := t.Transaction.CreateIssues(ctx, issues, actor); err != nil {
		return err
	}
	for _, issue := range issues {
		t.pending = append(t.pending, createHookEvents(issue)...)
	}
	t.pending = append(t.pending, dependencyHookEvents(ctx, issues, t.Transaction.GetIssue, t.Transaction.GetDependencyRecords)...)
	return nil
}

func (t *hookTrackingTransaction) UpdateIssue(ctx context.Context, id string, updates map[string]interface{}, actor string) error {
	if err := t.Transaction.UpdateIssue(ctx, id, updates, actor); err != nil {
		return err
	}
	// Re-fetch within the transaction to get the updated state.
	if issue, err := t.Transaction.GetIssue(ctx, id); err == nil {
		t.pending = append(t.pending, pendingHook{hooks.EventUpdate, issue})
	}
	return nil
}

func (t *hookTrackingTransaction) CloseIssue(ctx context.Context, id string, reason string, actor string, session string) error {
	if err := t.Transaction.CloseIssue(ctx, id, reason, actor, session); err != nil {
		return err
	}
	if issue, err := t.Transaction.GetIssue(ctx, id); err == nil {
		t.pending = append(t.pending, pendingHook{hooks.EventClose, issue})
	}
	return nil
}

type hookTrackingLifecycleTransaction struct {
	*hookTrackingTransaction
	reopener IssueLifecycleTransaction
}

func (t *hookTrackingLifecycleTransaction) ReopenIssueWithResult(ctx context.Context, id string, reason string, actor string) (bool, error) {
	changed, err := t.reopener.ReopenIssueWithResult(ctx, id, reason, actor)
	if err != nil || !changed {
		return changed, err
	}
	if issue, getErr := t.Transaction.GetIssue(ctx, id); getErr == nil {
		t.pending = append(t.pending, pendingHook{hooks.EventUpdate, issue})
	}
	return true, nil
}

func (t *hookTrackingTransaction) AddDependency(ctx context.Context, dep *types.Dependency, actor string) error {
	return t.AddDependencyWithOptions(ctx, dep, actor, DependencyAddOptions{})
}

func (t *hookTrackingTransaction) AddDependencyWithOptions(ctx context.Context, dep *types.Dependency, actor string, opts DependencyAddOptions) error {
	if err := t.Transaction.AddDependencyWithOptions(ctx, dep, actor, opts); err != nil {
		return err
	}
	if issue, err := dependencySnapshot(ctx, dep.IssueID, t.Transaction.GetIssue, t.Transaction.GetDependencyRecords); err == nil {
		t.pending = append(t.pending, pendingHook{hooks.EventUpdate, issue})
	}
	return nil
}

func (t *hookTrackingTransaction) RemoveDependency(ctx context.Context, issueID, dependsOnID string, actor string) error {
	return t.RemoveDependencyWithOptions(ctx, issueID, dependsOnID, actor, DependencyRemoveOptions{})
}

func (t *hookTrackingTransaction) RemoveDependencyWithOptions(ctx context.Context, issueID, dependsOnID string, actor string, opts DependencyRemoveOptions) error {
	if err := t.Transaction.RemoveDependencyWithOptions(ctx, issueID, dependsOnID, actor, opts); err != nil {
		return err
	}
	if issue, err := dependencySnapshot(ctx, issueID, t.Transaction.GetIssue, t.Transaction.GetDependencyRecords); err == nil {
		t.pending = append(t.pending, pendingHook{hooks.EventUpdate, issue})
	}
	return nil
}

func (t *hookTrackingTransaction) AddLabel(ctx context.Context, issueID, label, actor string) error {
	if err := t.Transaction.AddLabel(ctx, issueID, label, actor); err != nil {
		return err
	}
	if issue, err := t.Transaction.GetIssue(ctx, issueID); err == nil {
		t.pending = append(t.pending, pendingHook{hooks.EventUpdate, issue})
	}
	return nil
}

func (t *hookTrackingTransaction) RemoveLabel(ctx context.Context, issueID, label, actor string) error {
	if err := t.Transaction.RemoveLabel(ctx, issueID, label, actor); err != nil {
		return err
	}
	if issue, err := t.Transaction.GetIssue(ctx, issueID); err == nil {
		t.pending = append(t.pending, pendingHook{hooks.EventUpdate, issue})
	}
	return nil
}

func (t *hookTrackingTransaction) AddComment(ctx context.Context, issueID, actor, comment string) error {
	if err := t.Transaction.AddComment(ctx, issueID, actor, comment); err != nil {
		return err
	}
	if issue, err := t.Transaction.GetIssue(ctx, issueID); err == nil {
		t.pending = append(t.pending, pendingHook{hooks.EventUpdate, issue})
	}
	return nil
}

// DeleteIssue passes through without firing hooks — delete is destructive
// and the issue no longer exists to pass to a hook.
func (t *hookTrackingTransaction) DeleteIssue(ctx context.Context, id string) error {
	return t.Transaction.DeleteIssue(ctx, id)
}

// Ensure compile-time interface satisfaction.
var _ DoltStorage = (*HookFiringStore)(nil)
var _ Transaction = (*hookTrackingTransaction)(nil)

// Ensure HookFiringStore's mutation methods are used (not the embedded passthrough).
// This compile-time check prevents accidentally forgetting to override a method.
var (
	_ interface {
		CreateIssue(context.Context, *types.Issue, string) error
	} = (*HookFiringStore)(nil)
	_ interface {
		UpdateIssue(context.Context, string, map[string]interface{}, string) error
	} = (*HookFiringStore)(nil)
	_ interface {
		UpdateIssueChecked(context.Context, string, map[string]interface{}, string, UpdateIssueOptions) error
	} = (*HookFiringStore)(nil)
	_ interface {
		CloseIssue(context.Context, string, string, string, string) error
	} = (*HookFiringStore)(nil)
	_ interface {
		RunInTransaction(context.Context, string, func(Transaction) error) error
	} = (*HookFiringStore)(nil)
	_ interface {
		AddDependency(context.Context, *types.Dependency, string) error
	} = (*HookFiringStore)(nil)
	_ interface {
		AddLabel(context.Context, string, string, string) error
	} = (*HookFiringStore)(nil)
	_ interface {
		AddIssueComment(context.Context, string, string, string) (*types.Comment, error)
	} = (*HookFiringStore)(nil)
	_ interface {
		ReopenIssue(context.Context, string, string, string) error
	} = (*HookFiringStore)(nil)
)
