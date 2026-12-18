package main

import (
	"context"
	"strings"
	"testing"
)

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
