package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// TestBlockedFlagsRefusesEveryListingFilter pins blockedFlagFilterFlags to the
// flags blockedCmd registers. --flags answers the ids read from stdin, so a
// listing filter it does not refuse is silently ignored: a filter added to
// blockedCmd but not to the refusal list would answer every id while the
// caller believes the answer was narrowed. The reverse direction catches an
// entry naming no registered flag, which Changed never reports as set.
//
// It walks Flags() and PersistentFlags() with VisitAll, not LocalFlags(),
// which would merge the root's persistent flags into blockedCmd for the rest
// of the process (see TestNoSubcommandShadowsRootJSONFlag). A root flag that
// an earlier in-process run already merged in is skipped by identity, and
// cobra's own --help by its annotation.
func TestBlockedFlagsRefusesEveryListingFilter(t *testing.T) {
	// The flags --flags itself reads: the mode switch and its qualifier.
	modeFlags := []string{"flags", "raw"}

	var registered []string
	visit := func(f *pflag.Flag) {
		if f == rootCmd.PersistentFlags().Lookup(f.Name) || len(f.Annotations[cobra.FlagSetByCobraAnnotation]) > 0 {
			return
		}
		if !slices.Contains(registered, f.Name) {
			registered = append(registered, f.Name)
		}
	}
	blockedCmd.PersistentFlags().VisitAll(visit)
	blockedCmd.Flags().VisitAll(visit)

	for _, name := range modeFlags {
		if !slices.Contains(registered, name) {
			t.Errorf("blockedCmd registers no --%s; this test's mode flags are stale", name)
		}
	}
	for _, name := range registered {
		if !slices.Contains(modeFlags, name) && !slices.Contains(blockedFlagFilterFlags, name) {
			t.Errorf("--%s is registered on blockedCmd but --flags does not refuse it: add it to blockedFlagFilterFlags, or to this test's mode flags if --flags reads it", name)
		}
	}
	for _, name := range blockedFlagFilterFlags {
		if slices.Contains(modeFlags, name) {
			t.Errorf("blockedFlagFilterFlags refuses --%s, which --flags itself reads", name)
		}
		if !slices.Contains(registered, name) {
			t.Errorf("blockedFlagFilterFlags names --%s, which blockedCmd does not register", name)
		}
	}
}

// rawFlagsStore is the innermost store --raw reads from: whether its server
// applies the external-dependency policy, whether it answers the stored
// column, and the annotator it hands out (which records what it was asked).
type rawFlagsStore struct {
	storage.DoltStorage
	enforced, column bool
	asked            []issueops.BlockingRequest
	// probes records, per policy probe, whether it was asked live.
	probes []bool
}

func (s *rawFlagsStore) ServerEnforcesExternalDependencyPolicy(ctx context.Context) (bool, error) {
	s.probes = append(s.probes, storage.LivePolicyProbe(ctx))
	return s.enforced, nil
}

func (s *rawFlagsStore) ServesBlockedColumn(context.Context) (bool, error) { return s.column, nil }

func (s *rawFlagsStore) BlockingAnnotator() (issueops.BlockingAnnotator, error) { return s, nil }

func (s *rawFlagsStore) AnnotateBlocking(_ context.Context, req issueops.BlockingRequest) (issueops.BlockingResult, error) {
	s.asked = append(s.asked, req)
	return issueops.BlockingResult{Items: []issueops.IssueBlocking{}}, nil
}

// TestRawBlockedFlagsAsksAPolicyServerForTheColumn pins --raw's route over a
// served store: a server that does not apply the external-dependency policy
// answers the column as its plain flag, so --raw asks it exactly as --flags
// does; a server that applies it is asked for the stored column
// (IsBlockedColumn, dependencies.blocking.isBlockedColumn on the wire) when it
// says it answers one, and is refused, before any annotation read, when it
// does not. The refusal's first clause is the one hosted conformance pins.
func TestRawBlockedFlagsAsksAPolicyServerForTheColumn(t *testing.T) {
	ctx := context.Background()
	ids := []string{"x-1"}

	for _, tc := range []struct {
		name               string
		enforced, column   bool
		wantColumnRequests bool
	}{
		{name: "no policy, no column token", wantColumnRequests: false},
		{name: "no policy, column token", column: true, wantColumnRequests: false},
		{name: "policy and column token", enforced: true, column: true, wantColumnRequests: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &rawFlagsStore{enforced: tc.enforced, column: tc.column}
			annotator, err := rawBlockedFlagsAnnotator(ctx, base)
			if err != nil {
				t.Fatalf("rawBlockedFlagsAnnotator: %v", err)
			}
			if _, err := issueops.BlockedFlags(ctx, annotator, ids); err != nil {
				t.Fatalf("BlockedFlags: %v", err)
			}
			if len(base.asked) != 1 || !base.asked[0].IncludeIsBlocked || base.asked[0].IsBlockedColumn != tc.wantColumnRequests {
				t.Errorf("asked %+v, want one IncludeIsBlocked request with IsBlockedColumn=%v", base.asked, tc.wantColumnRequests)
			}
			// The policy verdict decides whether the column is asked for, so
			// it is never the cached one.
			if len(base.probes) != 1 || !base.probes[0] {
				t.Errorf("policy probes (live?) = %v, want one live probe", base.probes)
			}
		})
	}

	t.Run("policy without the column token", func(t *testing.T) {
		base := &rawFlagsStore{enforced: true}
		_, err := rawBlockedFlagsAnnotator(ctx, base)
		if err == nil {
			t.Fatal("rawBlockedFlagsAnnotator against a policy server without the column token succeeded")
		}
		const prefix = "bd blocked --flags --raw is not served by this workspace's server: it applies the external-dependency policy (policy.external_dependencies)"
		if !strings.HasPrefix(err.Error(), prefix) || !strings.Contains(err.Error(), "dependencies.blocking.isBlockedColumn") {
			t.Errorf("refusal = %q, want it to start %q and name dependencies.blocking.isBlockedColumn", err, prefix)
		}
		if len(base.asked) != 0 {
			t.Errorf("a refused --raw read the annotation: %+v", base.asked)
		}
	})

	t.Run("a store that is not served", func(t *testing.T) {
		inner := &rawFlagsStore{}
		annotator, err := rawBlockedFlagsAnnotator(ctx, &plainRawStore{inner: inner})
		if err != nil {
			t.Fatalf("rawBlockedFlagsAnnotator: %v", err)
		}
		if _, err := issueops.BlockedFlags(ctx, annotator, ids); err != nil {
			t.Fatalf("BlockedFlags: %v", err)
		}
		if len(inner.asked) != 1 || inner.asked[0].IsBlockedColumn {
			t.Errorf("asked %+v, want one request without IsBlockedColumn", inner.asked)
		}
	})

	t.Run("a probe failure is reported", func(t *testing.T) {
		boom := errors.New("handshake failed")
		if _, err := rawBlockedFlagsAnnotator(ctx, &failingProbeStore{rawFlagsStore{enforced: true}, boom}); !errors.Is(err, boom) {
			t.Errorf("rawBlockedFlagsAnnotator = %v, want %v", err, boom)
		}
	})
}

// plainRawStore is a local store: it implements neither prober.
type plainRawStore struct {
	storage.DoltStorage
	inner *rawFlagsStore
}

func (s *plainRawStore) BlockingAnnotator() (issueops.BlockingAnnotator, error) {
	return s.inner.BlockingAnnotator()
}

type failingProbeStore struct {
	rawFlagsStore
	err error
}

func (s *failingProbeStore) ServesBlockedColumn(context.Context) (bool, error) { return false, s.err }
