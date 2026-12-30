//go:build cgo

package httpclient

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/externaldeps"
	"github.com/steveyegge/beads/issueops"
)

// lazyBlockingAnnotator defers building the server's blocking annotator until
// the first request, for the reason lazyBlockedLister does.
type lazyBlockingAnnotator struct {
	get func() (issueops.BlockingAnnotator, error)
}

func (l lazyBlockingAnnotator) AnnotateBlocking(ctx context.Context, req issueops.BlockingRequest) (issueops.BlockingResult, error) {
	annotator, err := l.get()
	if err != nil {
		return issueops.BlockingResult{}, err
	}
	return annotator.AnnotateBlocking(ctx, req)
}

// newPolicyAnnotatorServedEnv is a served workspace whose blocking annotator
// is composed the way `bd serve` composes its store-shaped source: through the
// external-dependency decorator over the reference store. On the provider
// source the served annotator is the policy-wrapped unit-of-work provider's
// (externaldeps.WrapUOWProvider), so the same case covers both serve arms.
func newPolicyAnnotatorServedEnv(t *testing.T, prefix string) *servedEnv {
	t.Helper()
	var env *servedEnv
	env = newServedEnv(t, prefix, func(cfg *httpapi.Config) {
		if cfg.Provider != nil {
			// Already the policy-wrapped provider, and httpapi takes exactly
			// one database source.
			return
		}
		cfg.ExternalDependencyPolicy = true
		cfg.BlockingAnnotator = lazyBlockingAnnotator{get: func() (issueops.BlockingAnnotator, error) {
			decorated := externaldeps.New(env.reference, nil, nil)
			if !externaldeps.Applied(decorated) {
				t.Errorf("the server's store is not composed through the external-dependency policy")
			}
			return decorated.BlockingAnnotator()
		}}
	})
	return env
}

func blockingFlagsByID(t *testing.T, result issueops.BlockingResult) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, item := range result.Items {
		got := "absent"
		if item.IsBlocked != nil {
			got = strconv.FormatBool(*item.IsBlocked)
		}
		out[item.ID] = got
	}
	return out
}

// TestServedBlockedColumnIsTheStoredFlagUnderThePolicy pins
// dependencies.blocking.isBlockedColumn end to end against a server that
// applies the external-dependency policy itself: asked with is_blocked, a row
// blocked only by an unsatisfied external: ref reads blocked (the policy
// flag); asked with is_blocked_column too, it reads the stored column, which
// knows nothing of other projects, while a row with a local blocker reads
// blocked either way. blocked_by stays the policy decoration in both answers.
// The client's own decorated chain, which stands down to such a server, gives
// the same column answer, which is what `bd blocked --flags --raw` reads.
func TestServedBlockedColumnIsTheStoredFlagUnderThePolicy(t *testing.T) {
	env := newPolicyAnnotatorServedEnv(t, "bcol")
	seedExternalBlocked(t, env)
	ctx := t.Context()
	p := env.prefix

	if enforced, err := env.subject.ServerEnforcesExternalDependencyPolicy(ctx); err != nil || !enforced {
		t.Fatalf("ServerEnforcesExternalDependencyPolicy = %v, %v; want true", enforced, err)
	}
	if ok, err := env.subject.ServesBlockedColumn(ctx); err != nil || !ok {
		t.Fatalf("ServesBlockedColumn = %v, %v; want true", ok, err)
	}

	ids := []string{p + "-blocker", p + "-mixed", p + "-extonly", p + "-free"}
	raw, err := env.subject.BlockingAnnotator()
	if err != nil {
		t.Fatalf("BlockingAnnotator: %v", err)
	}
	policy, err := raw.AnnotateBlocking(ctx, issueops.BlockingRequest{IDs: ids, IncludeIsBlocked: true})
	if err != nil {
		t.Fatalf("AnnotateBlocking(IncludeIsBlocked): %v", err)
	}
	column, err := raw.AnnotateBlocking(ctx, issueops.BlockingRequest{IDs: ids, IncludeIsBlocked: true, IsBlockedColumn: true})
	if err != nil {
		t.Fatalf("AnnotateBlocking(IsBlockedColumn): %v", err)
	}
	wantPolicy := map[string]string{p + "-blocker": "false", p + "-mixed": "true", p + "-extonly": "true", p + "-free": "false"}
	wantColumn := map[string]string{p + "-blocker": "false", p + "-mixed": "true", p + "-extonly": "false", p + "-free": "false"}
	if got := blockingFlagsByID(t, policy); !maps.Equal(got, wantPolicy) {
		t.Errorf("is_blocked (policy flag) = %v, want %v", got, wantPolicy)
	}
	if got := blockingFlagsByID(t, column); !maps.Equal(got, wantColumn) {
		t.Errorf("is_blocked with is_blocked_column = %v, want %v", got, wantColumn)
	}
	for _, item := range column.Items {
		if item.ID == p+"-extonly" && !slices.Contains(item.BlockedBy, "external:otherproj:payments") {
			t.Errorf("the column answer dropped the policy's blocked_by for %s: %v", item.ID, item.BlockedBy)
		}
	}

	decorated, err := externaldeps.New(env.subject, nil, nil).BlockingAnnotator()
	if err != nil {
		t.Fatalf("decorated BlockingAnnotator: %v", err)
	}
	flags, err := issueops.BlockedFlags(ctx, columnOnly{decorated}, ids)
	if err != nil {
		t.Fatalf("BlockedFlags over the column: %v", err)
	}
	if flags[p+"-extonly"] || !flags[p+"-mixed"] {
		t.Errorf("the client chain's column flags = %v, want extonly false and mixed true", flags)
	}
	policyFlags, err := env.subject.IsBlockedBatch(ctx, ids)
	if err != nil {
		t.Fatalf("IsBlockedBatch: %v", err)
	}
	if !policyFlags[p+"-extonly"] {
		t.Errorf("IsBlockedBatch (the policy flag) = %v, want extonly true", policyFlags)
	}
}

// columnOnly asks every request for the stored column, as `bd blocked --flags
// --raw` does.
type columnOnly struct{ inner issueops.BlockingAnnotator }

func (c columnOnly) AnnotateBlocking(ctx context.Context, req issueops.BlockingRequest) (issueops.BlockingResult, error) {
	req.IsBlockedColumn = true
	return c.inner.AnnotateBlocking(ctx, req)
}
