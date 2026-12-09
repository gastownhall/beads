package main

import (
	"context"
	"errors"

	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

// The proxied-server arms of `bd provenance`. A proxied-server workspace opens
// no direct store, so each verb reaches storage through uowProvider instead;
// everything else (flags, validation, output) stays in the shared bodies in
// provenance.go. Ids resolve as in `bd promote` and `bd mol`, so prefixes and
// the not-found text match the direct route. The writes go through the unit
// of work's ProvenanceUseCase and fire no hook, as on the direct route.

// errProvenanceNoProvider is returned unreported: the shared bodies report
// every storage error themselves.
var errProvenanceNoProvider = errors.New("proxied-server UOW provider not initialized")

func recordProvenanceProxiedServer(ctx context.Context, ev types.ProvenanceEvent) (string, bool, error) {
	if uowProvider == nil {
		return "", false, errProvenanceNoProvider
	}
	return uow.RecordProvenanceEvent(ctx, uowProvider, ev)
}

// provenanceResolveFailure reports an issue id that did not resolve, with the
// direct route's "resolving <arg>: ..." text. A proxied lookup that failed
// before it could run (the unit of work did not open) was already reported,
// so it is returned as-is rather than reported twice.
func provenanceResolveFailure(arg string, err error) error {
	var reported reportedResolveError
	if errors.As(err, &reported) {
		return reported.err
	}
	return HandleErrorRespectJSON("resolving %s: %v", arg, err)
}

func provenanceEventsProxiedServer(ctx context.Context, issueID, kindFilter string) ([]types.ProvenanceEvent, error) {
	if uowProvider == nil {
		return nil, errProvenanceNoProvider
	}
	return uow.GetProvenanceEvents(ctx, uowProvider, issueID, kindFilter)
}

func provenanceByRefProxiedServer(ctx context.Context, ref string) ([]types.ProvenanceEvent, error) {
	if uowProvider == nil {
		return nil, errProvenanceNoProvider
	}
	return uow.GetProvenanceByRef(ctx, uowProvider, ref)
}
