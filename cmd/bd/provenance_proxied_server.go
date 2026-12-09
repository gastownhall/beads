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

// provenanceResolveError marks an issue-lookup failure inside a provenance
// unit of work, so the caller reports it with the direct route's
// "resolving <id>: …" prefix rather than as a storage error.
type provenanceResolveError struct {
	raw string
	err error
}

func (e *provenanceResolveError) Error() string { return e.err.Error() }
func (e *provenanceResolveError) Unwrap() error { return e.err }

// proxiedResolveProvenanceIssue is the proxied-server stand-in for the direct
// route's utils.ResolvePartialID: it looks the id up with the same
// issue-then-wisp lookup proxied `bd show` uses, so an id `bd show` resolves
// resolves here too. Exact canonical ids only — proxied mode does no
// partial-id resolution, matching every other proxied verb. Not-found keeps
// the direct route's wording (id_parser.go).
func proxiedResolveProvenanceIssue(ctx context.Context, uw uow.UnitOfWork, raw string) (*types.Issue, error) {
	issue, _, err := workapi.GetIssueOrWisp(ctx, workapi.NewUOWDetailSource(uw), raw)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, &provenanceResolveError{raw: raw, err: fmt.Errorf("no issue found matching %q", raw)}
		}
		return nil, &provenanceResolveError{raw: raw, err: err}
	}
	return issue, nil
}

// reportProvenanceProxiedError formats a proxied provenance failure the way
// the direct route does: lookup failures carry the "resolving <id>:" prefix,
// everything else is reported as-is.
func reportProvenanceProxiedError(err error) error {
	var rerr *provenanceResolveError
	if errors.As(err, &rerr) {
		return HandleErrorRespectJSON("resolving %s: %v", rerr.raw, rerr.err)
	}
	return HandleErrorRespectJSON("%v", err)
}

type provenanceRecordOutcome struct {
	id       string
	inserted bool
	issueID  string
}

// runProvenanceRecordProxiedServer is the proxied-server twin of
// `bd provenance record`. The lookup and the insert ride one unit of work. A
// new event commits under the message the direct DoltStore route mints; a
// duplicate (INSERT IGNORE on the deterministic id) returns an empty commit
// message, so it mints no Dolt commit, as on the direct route. A
// serialization retry replays the whole closure, which is safe for the same
// reason: the insert is idempotent.
func runProvenanceRecordProxiedServer(ctx context.Context) error {
	if uowProvider == nil {
		return HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}

	// Validate the flags before opening a transaction, like the direct route.
	ev, err := provenanceEventFromFlags(provIssue)
	if err != nil {
		return err
	}

	out, err := uow.RunTxResult(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) (provenanceRecordOutcome, string, error) {
		issue, err := proxiedResolveProvenanceIssue(ctx, uw, provIssue)
		if err != nil {
			return provenanceRecordOutcome{}, "", err
		}
		rec := ev
		rec.IssueID = issue.ID
		id, inserted, err := uw.ProvenanceUseCase().RecordProvenanceEvent(ctx, rec)
		if err != nil {
			return provenanceRecordOutcome{}, "", err
		}
		res := provenanceRecordOutcome{id: id, inserted: inserted, issueID: issue.ID}
		if !inserted {
			return res, "", nil
		}
		return res, fmt.Sprintf("bd: provenance %s %s", rec.Kind, rec.IssueID), nil
	})
	if err != nil {
		return reportProvenanceProxiedError(err)
	}
	return printProvenanceRecordResult(out.id, out.inserted, out.issueID)
}

// runProvenanceLogProxiedServer is the proxied-server twin of
// `bd provenance log`: a read-only unit of work resolves the issue and lists
// its events (optionally filtered by --kind).
func runProvenanceLogProxiedServer(ctx context.Context, raw string) error {
	if uowProvider == nil {
		return HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}
	events, err := uow.RunTxRead(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) ([]types.ProvenanceEvent, error) {
		issue, err := proxiedResolveProvenanceIssue(ctx, uw, raw)
		if err != nil {
			return nil, err
		}
		return uw.ProvenanceUseCase().GetProvenanceEvents(ctx, issue.ID, provLogKind)
	})
	if err != nil {
		return reportProvenanceProxiedError(err)
	}
	return outputProvenanceEvents(events)
}

// runProvenanceByRefProxiedServer is the proxied-server twin of
// `bd provenance by-ref`. Like the direct route it does no issue lookup: the
// ref is opaque and an unknown ref lists nothing.
func runProvenanceByRefProxiedServer(ctx context.Context, ref string) error {
	if uowProvider == nil {
		return HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}
	events, err := uow.RunTxRead(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) ([]types.ProvenanceEvent, error) {
		return uw.ProvenanceUseCase().GetProvenanceByRef(ctx, ref)
	})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return outputProvenanceEvents(events)
}
