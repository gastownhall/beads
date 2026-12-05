package main

import (
	"context"
	"fmt"

	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/utils"
)

// Proxied-server routes for `bd provenance` (GH#8694). The pre-run opens no
// store on a proxied-server workspace, so the direct route had nothing to call:
// record and log failed resolving the id ("storage is nil") and by-ref
// dereferenced the nil store. These resolve the id with the resolver the direct
// route uses, over a unit of work (as `bd promote` does), and record and read
// through uow's provenance functions, which run the same issueops SQL as the
// store backends. Event building, validation and output are the direct route's
// own helpers, so the two routes cannot drift.

// runProvenanceRecordProxiedServer resolves the issue in a read unit of work,
// then records the event in one write unit of work. As on the direct route
// (DoltStore.RecordProvenanceEvent), only an insert makes a Dolt commit, under
// the same "bd: provenance <kind> <id>" message; an event that was already
// recorded commits nothing.
func runProvenanceRecordProxiedServer(ctx context.Context) error {
	issueID, err := proxiedResolveProvenanceIssue(ctx, provIssue)
	if err != nil {
		return err
	}
	ev, err := provenanceEventFromFlags(issueID)
	if err != nil {
		return err
	}

	type recorded struct {
		id       string
		inserted bool
	}
	res, err := uow.RunTxResult(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) (recorded, string, error) {
		id, inserted, err := uow.RecordProvenanceEventInUOW(ctx, uw, ev)
		if err != nil || !inserted {
			return recorded{id: id}, "", err
		}
		return recorded{id: id, inserted: true}, fmt.Sprintf("bd: provenance %s %s", ev.Kind, ev.IssueID), nil
	})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return reportProvenanceRecorded(res.id, res.inserted, issueID)
}

// runProvenanceLogProxiedServer resolves the issue and reads its events in one
// read unit of work.
func runProvenanceLogProxiedServer(ctx context.Context, input, kindFilter string) error {
	ruw, err := proxiedOpenReadUOW(ctx)
	if err != nil {
		return err
	}
	defer ruw.Close(ctx)

	issueID, err := utils.ResolvePartialID(ctx, uowMolReader{uw: ruw}, input)
	if err != nil {
		return HandleErrorRespectJSON("resolving %s: %v", input, err)
	}
	events, err := uow.GetProvenanceEventsInUOW(ctx, ruw, issueID, kindFilter)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return outputProvenanceEvents(events)
}

// runProvenanceByRefProxiedServer reads the events bound to ref in one read
// unit of work.
func runProvenanceByRefProxiedServer(ctx context.Context, ref string) error {
	ruw, err := proxiedOpenReadUOW(ctx)
	if err != nil {
		return err
	}
	defer ruw.Close(ctx)

	events, err := uow.GetProvenanceByRefInUOW(ctx, ruw, ref)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return outputProvenanceEvents(events)
}

// proxiedResolveProvenanceIssue resolves input to a full issue id in its own
// read unit of work, closed before the caller opens its write.
func proxiedResolveProvenanceIssue(ctx context.Context, input string) (string, error) {
	ruw, err := proxiedOpenReadUOW(ctx)
	if err != nil {
		return "", err
	}
	defer ruw.Close(ctx)

	issueID, err := utils.ResolvePartialID(ctx, uowMolReader{uw: ruw}, input)
	if err != nil {
		return "", HandleErrorRespectJSON("resolving %s: %v", input, err)
	}
	return issueID, nil
}
