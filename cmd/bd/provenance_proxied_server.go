package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
)

// proxiedResolveProvenanceIssue resolves the --issue argument the way every
// other proxied front door resolves its target: workapi.GetIssueOrWisp, which
// serves the issue plane and the wisp plane both, so `bd provenance` and
// `bd show` agree on what an id means. Not-found is normalized to the wording
// the direct route's resolver produces ("no issue found matching <id>",
// internal/utils/id_parser.go) instead of leaking the detail source's error
// shape.
func proxiedResolveProvenanceIssue(
	ctx context.Context, uw uow.UnitOfWork, raw string,
) (*types.Issue, error) {
	issue, _, err := workapi.GetIssueOrWisp(ctx, workapi.NewUOWDetailSource(uw), raw)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, fmt.Errorf("no issue found matching %q", raw)
		}
		return nil, err
	}
	return issue, nil
}

// proxiedProvenanceRecordResult carries what `provenance record` needs out of
// its transaction: the event's deterministic id, whether this run inserted it
// (a duplicate insert is a no-op that commits nothing), and the resolved
// issue's canonical id.
type proxiedProvenanceRecordResult struct {
	id       string
	inserted bool
	issueID  string
}

// runProvenanceRecordProxiedServer is the proxied-server route for `bd
// provenance record`: resolve the --issue argument through the unit of work
// (the same GetIssueOrWisp resolution `bd show` uses), record through the use
// case, and mint the same `bd: provenance <kind> <issue-id>` Dolt commit the
// direct route's store mints (internal/storage/dolt/provenance.go). A
// duplicate record returns a "" commit message so the transaction skips
// Commit entirely — idempotent, like the direct route.
func runProvenanceRecordProxiedServer(ctx context.Context) error {
	if uowProvider == nil {
		return HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}

	// Fail early with the flag rules before opening the transaction: a bogus
	// kind or a malformed --at refuses before anything is resolved.
	ev, err := provenanceEventFromFlags(provIssue)
	if err != nil {
		return err
	}

	res, err := uow.RunTxResult(ctx, uowProvider,
		func(ctx context.Context, uw uow.UnitOfWork) (proxiedProvenanceRecordResult, string, error) {
			issue, err := proxiedResolveProvenanceIssue(ctx, uw, provIssue)
			if err != nil {
				return proxiedProvenanceRecordResult{}, "", fmt.Errorf("resolving %s: %w", provIssue, err)
			}
			ev.IssueID = issue.ID
			id, inserted, err := uw.ProvenanceUseCase().RecordProvenanceEvent(ctx, ev)
			if err != nil {
				return proxiedProvenanceRecordResult{}, "", err
			}
			if !inserted {
				return proxiedProvenanceRecordResult{id: id, issueID: issue.ID}, "", nil
			}
			return proxiedProvenanceRecordResult{id: id, inserted: true, issueID: issue.ID},
				fmt.Sprintf("bd: provenance %s %s", ev.Kind, issue.ID), nil
		})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return printProvenanceRecordResult(res.id, res.inserted, res.issueID)
}

// runProvenanceLogProxiedServer is the proxied-server route for `bd
// provenance log`: resolve the argument through the same unit-of-work
// resolution record uses, read the events through the use case, and print
// them with the command's own output helper — so an issue with no events
// prints the same `[]` (JSON) or the same no-events line as the direct
// route, because it is the same helper.
func runProvenanceLogProxiedServer(ctx context.Context, raw string) error {
	if uowProvider == nil {
		return HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}

	events, err := uow.RunTxRead(ctx, uowProvider,
		func(ctx context.Context, uw uow.UnitOfWork) ([]types.ProvenanceEvent, error) {
			issue, err := proxiedResolveProvenanceIssue(ctx, uw, raw)
			if err != nil {
				return nil, fmt.Errorf("resolving %s: %w", raw, err)
			}
			return uw.ProvenanceUseCase().GetProvenanceEvents(ctx, issue.ID, provLogKind)
		})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return outputProvenanceEvents(events)
}

// runProvenanceByRefProxiedServer is the proxied-server route for `bd
// provenance by-ref <ref>`: the ref is an opaque string with no id to
// resolve, so the route reads the bound events through the use case and
// prints them with the command's own output helper — same `[]`/no-events
// empty case, same lines, because it is the same helper.
func runProvenanceByRefProxiedServer(ctx context.Context, ref string) error {
	if uowProvider == nil {
		return HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}

	events, err := uow.RunTxRead(ctx, uowProvider,
		func(ctx context.Context, uw uow.UnitOfWork) ([]types.ProvenanceEvent, error) {
			return uw.ProvenanceUseCase().GetProvenanceByRef(ctx, ref)
		})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return outputProvenanceEvents(events)
}
