//go:build cgo

package bdhttp_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/externaldeps"
)

// startPolicyE2EServer is startE2EServerWithStore composed the way `bd serve`
// composes its store source: every role through the external-dependency
// policy decorator, and the handshake advertising policy.external_dependencies
// because the layer is really there.
func startPolicyE2EServer(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	reference, err := embeddeddolt.Open(ctx, t.TempDir(), e2eDatabase, "main")
	if err != nil {
		t.Fatalf("open the reference store: %v", err)
	}
	t.Cleanup(func() { _ = reference.Close() })
	if err := reference.SetConfig(ctx, "issue_prefix", "e2e"); err != nil {
		t.Fatalf("set the issue prefix: %v", err)
	}
	policied := externaldeps.New(reference, nil, nil)
	cfg := e2eServeConfig(t, policied, e2eProjectID, e2eDatabase)
	cfg.ExternalDependencyPolicy = externaldeps.Applied(policied)
	if !cfg.ExternalDependencyPolicy {
		t.Fatal("the policy layer is not applied")
	}
	srv, err := httpapi.Listen(cfg)
	if err != nil {
		t.Fatalf("bind the in-process server: %v", err)
	}
	serveCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(serveCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the in-process server did not shut down")
		}
	})
	return srv.Addr()
}

// TestE2E_BlockedFlagsRawAgainstAPolicyServer runs the real bd binary against
// a server that really applies the external-dependency policy (not a proxy
// that only advertises it), so the served --flags is the policy flag and
// --raw must be the column: child-x, blocked only by an unsatisfied external
// ref, reads true for --flags and false for --raw, each equal to the local
// command, and --raw asks with is_blocked_column.
func TestE2E_BlockedFlagsRawAgainstAPolicyServer(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr := startPolicyE2EServer(t)
	// A pass-through proxy, only to record what the client dials.
	proxyAddr, counter := startMaskingProxy(t, addr, func(map[string]any) {})

	local := newEmbeddedFixture(t, bin)
	local.seed()
	served := newHTTPFixture(t, bin, proxyAddr)
	served.seed()

	flagsOf := func(f *remoteRolesFixture, args ...string) map[string]bool {
		t.Helper()
		r := runBDStdin(t, f, flagStdin(f), append([]string{"blocked", "--flags", "--json"}, args...)...)
		if r.code != 0 {
			t.Fatalf("bd blocked --flags --json %v exited %d: %s %s", args, r.code, r.stdout, r.stderr)
		}
		titleOf := map[string]string{}
		for title, id := range f.ids {
			titleOf[id] = title
		}
		out := map[string]bool{}
		for _, row := range parseBlockedFlags(t, r.stdout) {
			key := row.ID
			if title, ok := titleOf[row.ID]; ok {
				key = title
			}
			out[key] = row.IsBlocked
		}
		return out
	}

	localRaw, localPolicy := flagsOf(local, "--raw"), flagsOf(local)
	counter.reset()
	servedRaw := flagsOf(served, "--raw")
	rawURIs := counter.uriSnapshot()
	servedPolicy := flagsOf(served)
	t.Logf("local --raw %v\nserved --raw %v\nlocal --flags %v\nserved --flags %v\nraw dialed %v", localRaw, servedRaw, localPolicy, servedPolicy, rawURIs)

	if !reflect.DeepEqual(localRaw, servedRaw) {
		t.Errorf("served --raw differs from local --raw:\nlocal:  %v\nserved: %v", localRaw, servedRaw)
	}
	if !reflect.DeepEqual(localPolicy, servedPolicy) {
		t.Errorf("served --flags differs from local --flags:\nlocal:  %v\nserved: %v", localPolicy, servedPolicy)
	}
	if !servedPolicy["child-x"] || servedRaw["child-x"] {
		t.Errorf("child-x: served --flags %v, served --raw %v; want true, false", servedPolicy["child-x"], servedRaw["child-x"])
	}
	var asked bool
	for _, uri := range rawURIs {
		if strings.Contains(uri, "/v0/beads/dependencies/blocking") {
			asked = true
			if !strings.Contains(uri, "is_blocked_column=true") {
				t.Errorf("--raw dialed %s without is_blocked_column", uri)
			}
		}
	}
	if !asked {
		t.Errorf("--raw never read the annotation: %v", rawURIs)
	}
}
