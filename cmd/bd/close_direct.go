package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/steveyegge/beads/internal/storage"
	storeissueops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// closeDirectItem is one argument that survived `bd close`'s own close policy,
// paired with the store that actually owns it. arg is the argument position, so
// an outcome can be folded back onto the list the caller typed.
type closeDirectItem struct {
	arg    int
	id     string
	reason string
	store  storage.DoltStorage
}

// closeDirectPlan is the argument list after the CLI's own close policy has
// run: the items the batch is handed, and the refusal each rejected argument
// earned.
//
// refusals is indexed by ARGUMENT position rather than by item so a refusal
// decided here and one decided by the batch still print in the order the ids
// were typed. An entry is non-empty exactly when that argument never became an
// item.
type closeDirectPlan struct {
	items    []closeDirectItem
	refusals []string
}

// closeDirectPreflight applies `bd close`'s own close policy to every resolved
// argument, and hands the batch only the items that survived.
//
// The one check left here is gate satisfaction. It is closeProxiedRunPreflight's
// job on this route.
//
// The close guards — template, pin, assignee — are NOT here: they are the
// role's (issueops.Lifecycle.Close), enforced inside the close's own
// transaction on every route to a close, and they come back as the item's
// typed refusal, which closeDirectRefusal prints as the sentence this route
// always printed.
//
// The open-children guard is NOT here either, and that is the point: the engine
// enforces it inside the close's own transaction, refusing with a
// CloseOpenChildrenError whose message is the one this route used to compose
// by hand. Keeping a copy here would be a second implementation of a rule the
// role already states, and a read-then-write window besides — one that made
// `bd close <child> <parent>` depend on argument order.
func closeDirectPreflight(results []*RoutedResult, resolvedIDs, reasons []string, force bool) closeDirectPlan {
	plan := closeDirectPlan{refusals: make([]string, len(resolvedIDs))}
	for i, id := range resolvedIDs {
		if refusal := closeDirectCheckOne(id, results[i].Issue, results[i].Store, force); refusal != "" {
			plan.refusals[i] = refusal
			continue
		}
		plan.items = append(plan.items, closeDirectItem{
			arg:    i,
			id:     id,
			reason: reasonForCloseIndex(reasons, i),
			store:  results[i].Store,
		})
	}
	return plan
}

// closeDirectCheckOne returns one argument's refusal, or "" when it may go to
// the batch. st is the store that owns the issue.
func closeDirectCheckOne(id string, issue *types.Issue, st storage.DoltStorage, force bool) string {
	// The close guards' own rule (storeissueops.CheckClosable), applied to the
	// resolved pre-image ahead of gate satisfaction so a refusal that trips both
	// reads the guard's sentence, as it always has. The role applies the same
	// rule inside the close transaction, which stays the authority. A row
	// already at literal StatusClosed has no state change to guard: the re-close
	// reaches the engine as the idempotent no-op it has always been
	// (ga-ktn9pe.4.8) — a forced close of a pinned bead leaves pinned=true, and
	// the plain retry must not then refuse. Mirrored in closeProxiedCheckOne.
	if issue == nil || issue.Status != types.StatusClosed {
		if err := closeDirectGuard(id, issue, st, force); err != nil {
			return err.Error()
		}
	}

	// Gate satisfaction for machine-checkable gates (GH#1467).
	if !force {
		if err := checkGateSatisfaction(issue, st); err != nil {
			return fmt.Sprintf("cannot close %s: %s", id, err)
		}
	}

	return ""
}

// closeDirectGuard is the close guards' pre-read rule for an issue on st.
//
// On a store that is a network client of a remote bd serve (`bd connect`) the
// assignee half is left to the server. The server compares the holder with
// the actor IT resolves for the request, and a hosted gateway stamps that actor
// with the caller's verified subject (the subject a claim stamped as the
// assignee), which this process cannot know: comparing the holder with the
// local actor instead (BEADS_ACTOR, git, $USER, "unknown") refused the
// holder's own close. The server's refusal names the holder and prints it
// (closeServedNotAssigneeRefusal). Only a serve that enforces the guard
// inside the close gets this (closeAssigneeGuardIsServers); an older one keeps
// the local check. Template and pin are not identity questions and are still
// answered here.
func closeDirectGuard(id string, issue *types.Issue, st storage.DoltStorage, force bool) error {
	err := storeissueops.CheckClosable(id, issue, currentActor(), force)
	var notAssignee *issueops.CloseNotAssigneeError
	if errors.As(err, &notAssignee) && closeAssigneeGuardIsServers(st) {
		return nil
	}
	return err
}

// closeAssigneeGuardIsServers reports whether the close assignee guard on st is
// the server's alone: st is a network client of a remote bd serve AND that
// serve enforces the guard inside the close (#7425). No capability names the
// guard, so this reads issues.close.autoCloseMolecule (#7513), which every
// guarded serve advertises and no unguarded one does (bd serve <= 1.3.x,
// bd-enterprise 5464806e); the gateway relays it. Fails closed.
func closeAssigneeGuardIsServers(st storage.DoltStorage) bool {
	if !storeIsRemoteBackend(st) {
		return false
	}
	prober, ok := storage.UnwrapStore(st).(storage.MoleculeAutoCloseProber)
	if !ok {
		return false
	}
	ctx := rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	served, err := prober.ServesMoleculeAutoClose(ctx)
	return err == nil && served
}

// closeServedNotAssigneeRefusal prints a served not_assignee refusal without
// the actor: the wire names the holder but not the actor the server compared,
// and behind a gateway that stamps the caller's subject the request's own actor
// is not it ("assignee is X, actor is X" was printed for a refused close).
func closeServedNotAssigneeRefusal(st storage.DoltStorage, err error) (string, bool) {
	var notAssignee *issueops.CloseNotAssigneeError
	if !storeIsRemoteBackend(st) || !errors.As(err, &notAssignee) {
		return "", false
	}
	return fmt.Sprintf("cannot close %s: assignee is %q, and the server did not accept this caller as the assignee; reclaim or use --force to override", notAssignee.IssueID, notAssignee.Assignee), true
}

// closeDirectBatch is one store's slice of the argument list.
type closeDirectBatch struct {
	store storage.DoltStorage
	items []closeDirectItem
}

// closeDirectBatches groups the surviving items by the store that owns them,
// keeping both the order the stores first appear and the argument order within
// each store.
//
// One request per store rather than one per id is the whole point of the role:
// the REQUEST is the transaction boundary, so N ids on one store land as one
// transaction with one Dolt commit and one history entry instead of N. A second
// store is a second boundary because a transaction cannot span two databases —
// `bd close` reaches one only when its ids route to another repo.
func closeDirectBatches(items []closeDirectItem) []closeDirectBatch {
	var batches []closeDirectBatch
	at := make(map[storage.DoltStorage]int, len(items))
	for _, item := range items {
		i, ok := at[item.store]
		if !ok {
			i = len(batches)
			at[item.store] = i
			batches = append(batches, closeDirectBatch{store: item.store})
		}
		batches[i].items = append(batches[i].items, item)
	}
	return batches
}

// closeDirectRequest is one store's slice as the BatchCloser role expresses it.
// It is the same request closeProxiedServer builds from the same flags: the
// per-item reasons `bd close a b c -r x -r y -r z` has always mapped
// positionally, one request-wide session, one request-wide --force.
//
// claimNext rides on the batch of claimStore and no other, because --claim-next
// hands out ONE claim however many stores the ids spanned.
func closeDirectRequest(ctx context.Context, batch closeDirectBatch, session string, force bool, claimStore storage.DoltStorage, claimNext *issueops.ReadyRequest) issueops.CloseBatchRequest {
	request := issueops.CloseBatchRequest{
		Actor:   currentActor(),
		Items:   make([]issueops.BatchCloseItem, 0, len(batch.items)),
		Session: session,
		Force:   force,
		// bd closes a molecule's root when its last step closes; the library
		// does it inside the batch's transaction. Opt-in at the library so an
		// orchestrator with its own molecule lifecycle is not doubled, and
		// asked for only where the store serves it (a remote server that does
		// not advertise it owns the molecule's auto-close).
		AutoCloseMolecule: storage.ServesMoleculeAutoClose(ctx, batch.store),
	}
	if claimNext != nil && batch.store == claimStore {
		request.ClaimNext = claimNext
	}
	for _, item := range batch.items {
		request.Items = append(request.Items, issueops.BatchCloseItem{IssueID: item.id, Reason: item.reason})
	}
	return request
}

// closeDirectRun hands each store's slice to that store's BatchCloser and folds
// the outcomes back onto the argument list. A nil entry in the returned slice is
// an argument the batch never saw, either because the CLI's own policy refused
// it or because it was never an argument at all.
//
// slotCount sizes the outcome slice: one slot per typed argument plus, under
// --cascade, one per discovered descendant, whose items carry slots numbered
// after the typed ones.
//
// A batch-level error means the batch never ran — request validation,
// cancellation or infrastructure — so every id in it is reported the way a
// single failed close has always been reported here, and the remaining stores'
// batches still run. That is the same skip-and-continue the per-id loop had:
// one store's outage does not silently drop another store's closes.
func closeDirectRun(ctx context.Context, batches []closeDirectBatch, slotCount int, session string, force bool, claimStore storage.DoltStorage, claimNext *issueops.ReadyRequest) ([]*issueops.CloseOutcome, *types.IssueWithCounts) {
	outcomes := make([]*issueops.CloseOutcome, slotCount)
	var claimed *types.IssueWithCounts

	for _, batch := range batches {
		result, err := closeDirectCloseBatch(ctx, batch.store, closeDirectRequest(ctx, batch, session, force, claimStore, claimNext))
		if err != nil {
			for _, item := range batch.items {
				refused := issueops.CloseOutcome{IssueID: item.id, Err: err}
				outcomes[item.arg] = &refused
			}
			continue
		}
		// Outcomes mirror Items index for index, which is what lets a per-id
		// report be walked against the caller's own argument list.
		for j := range result.Outcomes {
			outcome := result.Outcomes[j]
			outcomes[batch.items[j].arg] = &outcome
		}
		if result.ClaimedNext != nil {
			claimed = result.ClaimedNext
		}
	}

	return outcomes, claimed
}

// closeDirectCloseBatch reaches the role through the store's OWN accessor, the
// same two-step proxiedBatchCloser performs on the other route and for the same
// reason: the accessor is where each storage decorator adds its layer, so a
// closer built any other way would be missing the hooks and telemetry the store
// itself carries.
func closeDirectCloseBatch(ctx context.Context, st storage.DoltStorage, request issueops.CloseBatchRequest) (issueops.CloseBatchResult, error) {
	closer, err := st.BatchCloser()
	if err != nil {
		return issueops.CloseBatchResult{}, err
	}
	return closer.CloseBatch(ctx, request)
}

// closeDirectRefusal spells one item's typed refusal the way this route has
// always spelled it. The vocabulary is matched with errors.Is rather than by
// reading the message, which is the point of the outcome carrying a typed error
// at all.
//
// Both close-policy refusals print BARE, because each error already names its
// own subject: ErrCloseBlocked names the blockers and gets the --force hint
// appended, and CloseOpenChildrenError's message is character for character the
// line this route used to compose before the guard moved into the transaction.
// Everything else is an unexpected failure and is reported against the id.
func closeDirectRefusal(id string, err error) string {
	if guard, ok := closeGuardRefusal(err); ok {
		return guard
	}
	switch {
	case errors.Is(err, storage.ErrCloseBlocked):
		return fmt.Sprintf("%v (use --force to override)", err)
	case errors.Is(err, storage.ErrCloseOpenChildren):
		return err.Error()
	default:
		return fmt.Sprintf("Error closing %s: %v", id, err)
	}
}

// closeGuardRefusal returns a close guard's own sentence when err is one of the
// three refusals the role raises before close policy — a template, a pin, or a
// bead someone else holds — and reports whether it was.
//
// The sentence is the typed error's, found with errors.As rather than taken
// from err itself, because err may have traveled: the unit-of-work route wraps
// it in the use case's and repository's prefixes, and a served one in the
// problem envelope. Each guard's message already names its subject and its
// --force hint, so it prints bare — the line `bd close` printed when the guard
// was a CLI pre-read, on every route.
func closeGuardRefusal(err error) (string, bool) {
	var (
		template    *issueops.TemplateReadOnlyError
		pinned      *issueops.PinnedError
		notAssignee *issueops.CloseNotAssigneeError
	)
	switch {
	case errors.As(err, &template):
		return template.Error(), true
	case errors.As(err, &pinned):
		return pinned.Error(), true
	case errors.As(err, &notAssignee):
		return notAssignee.Error(), true
	}
	return "", false
}

// closeDirectTypedRefusal is the reason a --json consumer reads for one refused
// id on this route: the typed error, with a close guard's sentence taken from
// the guard itself so a served refusal reads as a local one does.
func closeDirectTypedRefusal(err error) string {
	if guard, ok := closeGuardRefusal(err); ok {
		return guard
	}
	return err.Error()
}
