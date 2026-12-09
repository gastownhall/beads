package main

import (
	"context"
	"errors"

	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

// Proxied-server arms for the provenance route helpers (GH#8694). A
// proxied-server workspace opens no direct store — the root pre-run wires only
// uowProvider — so each arm reaches the log through the provider, the way
// `bd promote` and `bd mol` do. Ids resolve with the same resolver the direct
// route uses, over a read unit of work; writes run the same issueops SQL as
// the store backends, through uow's provenance functions, so both routes
// accept and refuse the same events and an inserted event makes exactly the
// same Dolt commit.

// resolveProvenanceIssueProxied resolves input through the provider. The
// not-found text is the resolver's own, wrapped exactly as the direct route
// wraps it; a provider that could not be opened reports itself, so that
// failure is returned as it was printed (reportedResolveError), not reworded
// as "resolving …".
func resolveProvenanceIssueProxied(ctx context.Context, input string) (string, error) {
	if uowProvider == nil {
		return "", HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}
	issueID, err := proxiedResolvePartialID(ctx, input)
	if err != nil {
		var reported reportedResolveError
		if errors.As(err, &reported) {
			return "", reported.err
		}
		return "", HandleErrorRespectJSON("resolving %s: %v", input, err)
	}
	return issueID, nil
}

// recordProvenanceProxied appends ev in one write unit of work. Only an
// inserted event makes a Dolt commit, under the same message the direct route
// commits (uow.RecordProvenanceEvent). A failed write reports itself, the way
// the direct route's "%v" line does.
func recordProvenanceProxied(ctx context.Context, ev types.ProvenanceEvent) (string, bool, error) {
	if uowProvider == nil {
		return "", false, HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}
	id, inserted, err := uow.RecordProvenanceEvent(ctx, uowProvider, ev)
	if err != nil {
		return "", false, HandleErrorRespectJSON("%v", err)
	}
	return id, inserted, nil
}

// provenanceEventsProxied reads the issue's events in one read unit of work,
// reporting a failed read itself.
func provenanceEventsProxied(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	if uowProvider == nil {
		return nil, HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}
	events, err := uow.GetProvenanceEvents(ctx, uowProvider, issueID, kindFilter)
	if err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	return events, nil
}

// provenanceByRefProxied reads the ref's events in one read unit of work,
// reporting a failed read itself.
func provenanceByRefProxied(ctx context.Context, ref string) ([]types.ProvenanceEvent, error) {
	if uowProvider == nil {
		return nil, HandleErrorRespectJSON("proxied-server UOW provider not initialized")
	}
	events, err := uow.GetProvenanceByRef(ctx, uowProvider, ref)
	if err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	return events, nil
}
