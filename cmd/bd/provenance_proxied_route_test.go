package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

// provenanceRouteProbe is a proxied-server provider whose every unit of work is
// refused with a marker, so a provenance route that reaches the provider prints
// the marker, and one that still calls the (nil) direct store does not.
type provenanceRouteProbe struct{}

const provenanceRouteMarker = "provenance-reached-the-proxied-provider"

func (provenanceRouteProbe) NewUOW(context.Context) (uow.UnitOfWork, error) {
	return nil, errors.New(provenanceRouteMarker)
}

func (provenanceRouteProbe) Close(context.Context) error { return nil }

// TestProvenanceProxiedServerRoutesUseTheProvider is the GH#8694 regression. A
// proxied-server workspace has no direct store (the pre-run opens only the
// unit-of-work provider), so `bd provenance record`, `log` and `by-ref` must
// route to the provider. Before the fix, record and log resolved the id
// against the nil store ("cannot resolve issue ID ...: storage is nil") and
// by-ref called a method on it and panicked.
//
// From PR #8712 (kyoto-bonsai); rootCtx is pinned to a live context because
// the test drives the proxied routes without the CLI pre-run that normally
// sets it, and a nil context reaches the unit-of-work retry plumbing.
func TestProvenanceProxiedServerRoutesUseTheProvider(t *testing.T) {
	oldMode, oldStore, oldProvider, oldCtx, oldJSON := proxiedServerMode, store, uowProvider, rootCtx, jsonOutput
	oldIssue, oldKind, oldSource, oldAt := provIssue, provKind, provSource, provAt
	t.Cleanup(func() {
		proxiedServerMode, store, uowProvider, rootCtx, jsonOutput = oldMode, oldStore, oldProvider, oldCtx, oldJSON
		provIssue, provKind, provSource, provAt = oldIssue, oldKind, oldSource, oldAt
	})
	proxiedServerMode, store, uowProvider, rootCtx, jsonOutput = true, nil, provenanceRouteProbe{}, context.Background(), false
	provIssue, provKind, provSource, provAt = "pv-1", "claim", "test", "2026-01-01T00:00:00Z"

	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
		args []string
	}{
		{"record", provenanceRecordCmd, nil},
		{"log", provenanceLogCmd, []string{"pv-1"}},
		{"by-ref", provenanceByRefCmd, []string{"0123456789abcdef0123456789abcdef01234567"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			stderr := captureStderrDuring(t, func() {
				defer func() {
					if r := recover(); r != nil {
						err = fmt.Errorf("panicked: %v", r)
					}
				}()
				err = tc.cmd.RunE(tc.cmd, tc.args)
			})
			if err == nil {
				t.Fatalf("provenance %s succeeded against a provider that refuses every unit of work; stderr=%q", tc.name, stderr)
			}
			if strings.Contains(stderr, "storage is nil") {
				t.Errorf("provenance %s resolved against the nil direct store: %q", tc.name, stderr)
			}
			if !strings.Contains(stderr, provenanceRouteMarker) {
				t.Errorf("provenance %s did not reach the proxied-server provider: err=%v stderr=%q", tc.name, err, stderr)
			}
		})
	}
}

// scriptedProvenanceUC answers Record from a canned sequence, so the CLI's
// idempotent-output path runs without storage.
type scriptedProvenanceUC struct {
	domain.ProvenanceUseCase
	calls   int
	results []struct {
		id       string
		inserted bool
	}
}

func (s *scriptedProvenanceUC) Record(context.Context, types.ProvenanceEvent) (string, bool, error) {
	r := s.results[min(s.calls, len(s.results)-1)]
	s.calls++
	return r.id, r.inserted, nil
}

// provenanceHitUC answers the exact-id lookup ResolvePartialID makes over
// uowMolReader for the one issue the scripted records target.
type provenanceHitUC struct {
	domain.IssueUseCase
	id string
}

func (u provenanceHitUC) SearchIssues(_ context.Context, _ string, f types.IssueFilter) (domain.SearchPage, error) {
	for _, id := range f.IDs {
		if id == u.id {
			return domain.SearchPage{Items: []*types.Issue{{ID: u.id}}}, nil
		}
	}
	return domain.SearchPage{}, nil
}

func (u provenanceHitUC) SearchIssueIDs(context.Context, string, types.IssueFilter) ([]string, error) {
	return nil, nil
}

func (u provenanceHitUC) GetConfig(context.Context, string) (string, error) {
	return "", nil
}

// provenanceScriptedUOW serves the issue lookup and the scripted provenance
// use case; every other accessor is the embedded nil interface, which is the
// assertion: the record path reaches nothing else.
type provenanceScriptedUOW struct {
	uow.UnitOfWork
	uc domain.ProvenanceUseCase
}

func (u *provenanceScriptedUOW) Close(context.Context)                {}
func (u *provenanceScriptedUOW) Commit(context.Context, string) error { return nil }
func (u *provenanceScriptedUOW) IssueUseCase() domain.IssueUseCase {
	return provenanceHitUC{id: "pv-1"}
}
func (u *provenanceScriptedUOW) ProvenanceUseCase() domain.ProvenanceUseCase { return u.uc }

type provenanceScriptedProvider struct{ uw uow.UnitOfWork }

func (p provenanceScriptedProvider) NewUOW(context.Context) (uow.UnitOfWork, error) {
	return p.uw, nil
}

func (p provenanceScriptedProvider) Close(context.Context) error { return nil }

// TestProvenanceRecordProxiedServerIdempotentOutput pins the second half of
// idempotent record on the proxied route (GH#8694): the event that was
// already recorded reports the SAME id with inserted=false, exits 0, prints
// the "already recorded" line (JSON: inserted:false), and does not mark the
// command as a write.
func TestProvenanceRecordProxiedServerIdempotentOutput(t *testing.T) {
	oldMode, oldStore, oldProvider, oldCtx, oldJSON := proxiedServerMode, store, uowProvider, rootCtx, jsonOutput
	oldIssue, oldKind, oldSource, oldAt, oldWrote := provIssue, provKind, provSource, provAt, commandDidWrite.Load()
	t.Cleanup(func() {
		proxiedServerMode, store, uowProvider, rootCtx, jsonOutput = oldMode, oldStore, oldProvider, oldCtx, oldJSON
		provIssue, provKind, provSource, provAt = oldIssue, oldKind, oldSource, oldAt
		commandDidWrite.Store(oldWrote)
	})
	proxiedServerMode, store, rootCtx = true, nil, context.Background()
	provIssue, provKind, provSource, provAt = "pv-1", "commit", "test", "2026-01-01T00:00:00Z"
	uc := &scriptedProvenanceUC{results: []struct {
		id       string
		inserted bool
	}{{id: "pv-ev-1", inserted: true}, {id: "pv-ev-1", inserted: false}}}
	uowProvider = provenanceScriptedProvider{uw: &provenanceScriptedUOW{uc: uc}}

	run := func() (string, error) {
		commandDidWrite.Store(false)
		jsonOutput = true
		return captureStdoutWithError(t, func() error {
			return inProxiedRoute(func() error {
				return provenanceRecordCmd.RunE(provenanceRecordCmd, nil)
			})
		})
	}

	first, err := run()
	if err != nil {
		t.Fatalf("first record: %v (stdout %q)", err, first)
	}
	if !strings.Contains(first, `"inserted": true`) || !strings.Contains(first, `"id": "pv-ev-1"`) {
		t.Errorf("first record JSON = %q, want inserted:true with the recorded id", first)
	}
	if !commandDidWrite.Load() {
		t.Error("an inserted event did not mark the command as a write")
	}

	second, err := run()
	if err != nil {
		t.Fatalf("re-record: %v (stdout %q)", err, second)
	}
	if !strings.Contains(second, `"inserted": false`) || !strings.Contains(second, `"id": "pv-ev-1"`) {
		t.Errorf("re-record JSON = %q, want the SAME id with inserted:false", second)
	}
	if commandDidWrite.Load() {
		t.Error("an already-recorded event marked the command as a write")
	}
	if uc.calls != 2 {
		t.Errorf("Record ran %d times, want 2", uc.calls)
	}

	// The text route prints the "already recorded" line for the same case.
	jsonOutput = false
	text, err := captureStdoutWithError(t, func() error {
		return inProxiedRoute(func() error {
			return provenanceRecordCmd.RunE(provenanceRecordCmd, nil)
		})
	})
	if err != nil {
		t.Fatalf("re-record (text): %v (stdout %q)", err, text)
	}
	if !strings.Contains(text, "Provenance commit already recorded (id pv-ev-1)") {
		t.Errorf("re-record text = %q, want the already-recorded line with the same id", text)
	}
}
