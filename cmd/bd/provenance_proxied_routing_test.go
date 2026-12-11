package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/steveyegge/beads/internal/storage/uow"
)

// countingRefusingProvider records that a command reached the proxied-server
// unit-of-work provider and refuses the unit of work, so no storage is needed.
type countingRefusingProvider struct{ calls *atomic.Int32 }

func (p countingRefusingProvider) NewUOW(context.Context) (uow.UnitOfWork, error) {
	p.calls.Add(1)
	return nil, errors.New("stub provider reached")
}

func (p countingRefusingProvider) Close(context.Context) error { return nil }

// TestProvenanceProxiedServerRoutesReachTheProvider: a proxied-server
// workspace opens no direct store (store == nil), so `bd provenance record`,
// `log` and `by-ref` must go through uowProvider (GH#8694). On the defect they
// use the nil store: record/log fail with "storage is nil", by-ref panics.
func TestProvenanceProxiedServerRoutesReachTheProvider(t *testing.T) {
	oldStore, oldProvider, oldCtx, oldJSON := store, uowProvider, rootCtx, jsonOutput
	oldIssue, oldKind, oldSource, oldAt, oldWrote := provIssue, provKind, provSource, provAt, commandDidWrite.Load()
	t.Cleanup(func() {
		store, uowProvider, rootCtx, jsonOutput = oldStore, oldProvider, oldCtx, oldJSON
		provIssue, provKind, provSource, provAt = oldIssue, oldKind, oldSource, oldAt
		commandDidWrite.Store(oldWrote)
	})

	cases := []struct {
		name string
		run  func() error
	}{
		{"record", func() error {
			provIssue, provKind, provSource, provAt = "bd-abc", "created", "test", "2026-06-19T12:00:00Z"
			return provenanceRecordCmd.RunE(provenanceRecordCmd, nil)
		}},
		{"log", func() error { return provenanceLogCmd.RunE(provenanceLogCmd, []string{"bd-abc"}) }},
		{"by-ref", func() error { return provenanceByRefCmd.RunE(provenanceByRefCmd, []string{"gh:1"}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			store = nil
			uowProvider = countingRefusingProvider{calls: &calls}
			rootCtx = context.Background()
			jsonOutput = false

			var runErr error
			func() {
				defer func() {
					if r := recover(); r != nil {
						runErr = fmt.Errorf("panic: %v", r)
					}
				}()
				runErr = inProxiedRoute(tc.run)
			}()
			if calls.Load() == 0 {
				t.Fatalf("bd provenance %s never reached the proxied-server provider (err: %v)", tc.name, runErr)
			}
		})
	}
}
