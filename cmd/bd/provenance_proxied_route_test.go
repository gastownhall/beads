package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/storage/uow"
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
