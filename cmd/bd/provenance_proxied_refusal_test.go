package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

// Provenance refusals on the proxied-server route (GH#8694): the route must
// refuse exactly like the direct one — the same texts, from the same issueops
// validation the store boundary runs — and a refusal must write nothing.

// provenanceRefusalUC counts Record calls; every case in the refusal table
// must leave the count at zero.
type provenanceRefusalUC struct {
	domain.ProvenanceUseCase
	calls atomic.Int32
}

func (u *provenanceRefusalUC) Record(context.Context, types.ProvenanceEvent) (string, bool, error) {
	u.calls.Add(1)
	return "", false, errors.New("record reached storage on a refusal")
}

// provenanceRefusalUOW resolves exactly pv-1 (provenanceHitUC) and serves the
// counting provenance use case; no other accessor is reached. The empty
// config use case answers the prefix lookups the resolver makes on a miss.
type provenanceRefusalUOW struct {
	uow.UnitOfWork
	uc *provenanceRefusalUC
}

func (u *provenanceRefusalUOW) Close(context.Context)                {}
func (u *provenanceRefusalUOW) Commit(context.Context, string) error { return nil }
func (u *provenanceRefusalUOW) IssueUseCase() domain.IssueUseCase {
	return provenanceHitUC{id: "pv-1"}
}
func (u *provenanceRefusalUOW) ProvenanceUseCase() domain.ProvenanceUseCase { return u.uc }
func (u *provenanceRefusalUOW) ConfigUseCase() domain.ConfigUseCase {
	return provenanceEmptyConfigUC{}
}

// provenanceEmptyConfigUC has no configuration: every lookup misses.
type provenanceEmptyConfigUC struct{ domain.ConfigUseCase }

func (provenanceEmptyConfigUC) GetConfig(context.Context, string) (string, error) {
	return "", nil
}

// TestProvenanceProxiedServerRefusalsMatchTheDirectRoute pins the refusal
// texts on the proxied route: an id that does not resolve, an unknown kind,
// the reserved ingest-backfill source and a ref-less event without --at are
// all refused with the direct route's wording, and none of them reaches
// Record or marks the command as a write.
func TestProvenanceProxiedServerRefusalsMatchTheDirectRoute(t *testing.T) {
	oldMode, oldStore, oldProvider, oldCtx, oldJSON := proxiedServerMode, store, uowProvider, rootCtx, jsonOutput
	oldIssue, oldKind, oldSource, oldAt, oldRef := provIssue, provKind, provSource, provAt, provRef
	oldWrote := commandDidWrite.Load()
	t.Cleanup(func() {
		proxiedServerMode, store, uowProvider, rootCtx, jsonOutput = oldMode, oldStore, oldProvider, oldCtx, oldJSON
		provIssue, provKind, provSource, provAt, provRef = oldIssue, oldKind, oldSource, oldAt, oldRef
		commandDidWrite.Store(oldWrote)
	})

	for _, tc := range []struct {
		name      string
		issue     string
		kind      string
		source    string
		at        string
		wantInErr string
	}{
		{"unresolvable issue", "bd-missing", "claim", "test", "2026-01-01T00:00:00Z",
			`resolving bd-missing: no issue found matching "bd-missing"`},
		{"unknown kind", "pv-1", "bogus", "test", "2026-01-01T00:00:00Z",
			`provenance: unknown kind "bogus"`},
		{"reserved source", "pv-1", "claim", "ingest-backfill", "2026-01-01T00:00:00Z",
			`source "ingest-backfill" is reserved for ingest backfill`},
		{"ref-less event without --at", "pv-1", "claim", "test", "",
			"requires occurred_at (--at) for a stable id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uc := &provenanceRefusalUC{}
			proxiedServerMode, store = true, nil
			uowProvider = provenanceScriptedProvider{uw: &provenanceRefusalUOW{uc: uc}}
			rootCtx, jsonOutput = context.Background(), false
			provIssue, provKind, provSource, provAt, provRef = tc.issue, tc.kind, tc.source, tc.at, ""
			commandDidWrite.Store(false)

			var runErr error
			stderr := captureStderrDuring(t, func() {
				runErr = inProxiedRoute(func() error {
					return provenanceRecordCmd.RunE(provenanceRecordCmd, nil)
				})
			})
			if runErr == nil {
				t.Fatalf("%s: record did not refuse (stderr %q)", tc.name, stderr)
			}
			if !strings.Contains(stderr, tc.wantInErr) {
				t.Errorf("%s: stderr = %q, want it to contain %q", tc.name, stderr, tc.wantInErr)
			}
			if n := uc.calls.Load(); n != 0 {
				t.Errorf("%s: Record ran %d times; a refusal must write nothing", tc.name, n)
			}
			if commandDidWrite.Load() {
				t.Errorf("%s: a refusal marked the command as a write", tc.name)
			}
		})
	}
}

// TestProvenanceProxiedServerNilProviderRefuses: with no provider wired, all
// three verbs refuse with the shared text instead of touching the nil store
// (the defect reached the store and panicked or reported "storage is nil").
func TestProvenanceProxiedServerNilProviderRefuses(t *testing.T) {
	oldMode, oldStore, oldProvider, oldCtx, oldJSON := proxiedServerMode, store, uowProvider, rootCtx, jsonOutput
	t.Cleanup(func() {
		proxiedServerMode, store, uowProvider, rootCtx, jsonOutput = oldMode, oldStore, oldProvider, oldCtx, oldJSON
	})
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"record", func() error { return provenanceRecordCmd.RunE(provenanceRecordCmd, nil) }},
		{"log", func() error { return provenanceLogCmd.RunE(provenanceLogCmd, []string{"pv-1"}) }},
		{"by-ref", func() error { return provenanceByRefCmd.RunE(provenanceByRefCmd, []string{"gh:1"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxiedServerMode, store, uowProvider, rootCtx, jsonOutput = true, nil, nil, context.Background(), false

			var runErr error
			stderr := captureStderrDuring(t, func() {
				runErr = inProxiedRoute(tc.run)
			})
			if runErr == nil {
				t.Fatalf("provenance %s with no provider did not refuse (stderr %q)", tc.name, stderr)
			}
			if !strings.Contains(stderr, "proxied-server UOW provider not initialized") {
				t.Errorf("provenance %s with no provider: stderr = %q, want the nil-provider refusal", tc.name, stderr)
			}
		})
	}
}
