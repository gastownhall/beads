//go:build cgo

package bdhttp_test

import (
	"strings"
	"testing"
)

// TestE2E_UnclaimDuplicateSupersedeCapabilityFloor pins the compat floor of
// the served bd unclaim, bd duplicate and bd supersede (gastownhall/beads#8796):
// unclaim releases through issues.release and duplicate/supersede apply one
// issues:batchApply, neither of which is a baseline operation. Against a
// server whose handshake does not advertise the token the command is refused
// before any write is sent, naming the token: only the handshake and the id
// resolution reach the server, as reads, and nothing is written. The
// MC production server's capability list carries both, so all three work
// against it.
func TestE2E_UnclaimDuplicateSupersedeCapabilityFloor(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr := startE2EServer(t)
	seed := newHTTPFixture(t, bin, addr)

	without := func(token string) func(map[string]any) {
		return func(body map[string]any) {
			caps, _ := body["capabilities"].([]any)
			kept := make([]any, 0, len(caps))
			for _, c := range caps {
				if c != token {
					kept = append(kept, c)
				}
			}
			body["capabilities"] = kept
		}
	}
	statusOf := func(id string) string {
		t.Helper()
		return firstJSONField(t, seed.mustRun(nil, "show", id, "--json").stdout, "status")
	}
	onlyReads := func(t *testing.T, counter *requestCounter, cmd string) {
		t.Helper()
		for _, p := range counter.snapshot() {
			if !strings.HasPrefix(p, "GET ") {
				t.Errorf("a refused bd %s sent %s; the refusal must come before any write", cmd, p)
			}
		}
	}

	t.Run("unclaim without issues.release", func(t *testing.T) {
		id := seed.create("floor unclaim")
		seed.mustRun(nil, "update", id, "--claim", "--json")
		proxyAddr, counter := startMaskingProxy(t, addr, without("issues.release"))
		f := newHTTPFixture(t, bin, proxyAddr)
		counter.reset()
		r := f.run(nil, "unclaim", id)
		if r.code != 1 {
			t.Fatalf("bd unclaim against a server without issues.release exited %d, want 1: stdout=%s stderr=%s", r.code, r.stdout, r.stderr)
		}
		if !strings.Contains(r.stdout+r.stderr, "issues.release") {
			t.Errorf("the refusal does not name issues.release: stdout=%s stderr=%s", r.stdout, r.stderr)
		}
		onlyReads(t, counter, "unclaim")
		if got := statusOf(id); got != "in_progress" {
			t.Errorf("after the refused unclaim %s is %s, want in_progress", id, got)
		}
	})

	for _, tc := range []struct{ cmd, flag string }{
		{"duplicate", "--of"},
		{"supersede", "--with"},
	} {
		t.Run(tc.cmd+" without issues.batchApply", func(t *testing.T) {
			src := seed.create("floor " + tc.cmd + " source")
			dst := seed.create("floor " + tc.cmd + " target")
			proxyAddr, counter := startMaskingProxy(t, addr, without("issues.batchApply"))
			f := newHTTPFixture(t, bin, proxyAddr)
			counter.reset()
			r := f.run(nil, tc.cmd, src, tc.flag, dst)
			if r.code != 1 {
				t.Fatalf("bd %s against a server without issues.batchApply exited %d, want 1: stdout=%s stderr=%s", tc.cmd, r.code, r.stdout, r.stderr)
			}
			if !strings.Contains(r.stdout+r.stderr, "issues.batchApply") {
				t.Errorf("the refusal does not name issues.batchApply: stdout=%s stderr=%s", r.stdout, r.stderr)
			}
			onlyReads(t, counter, tc.cmd)
			if got := statusOf(src); got != "open" {
				t.Errorf("after the refused bd %s, %s is %s, want open", tc.cmd, src, got)
			}
		})
	}

	t.Run("MC server capability list", func(t *testing.T) {
		proxyAddr, _ := startMaskingProxy(t, addr, mcContextMask)
		f := newHTTPFixture(t, bin, proxyAddr)

		id := f.create("mc unclaim")
		f.mustRun(nil, "update", id, "--claim", "--json")
		f.mustRun(nil, "unclaim", id)
		if got := statusOf(id); got != "open" {
			t.Errorf("after bd unclaim against the MC capability list %s is %s, want open", id, got)
		}

		src := f.create("mc duplicate source")
		dst := f.create("mc duplicate target")
		f.mustRun(nil, "duplicate", src, "--of", dst)
		if got := statusOf(src); got != "closed" {
			t.Errorf("after bd duplicate against the MC capability list %s is %s, want closed", src, got)
		}
	})
}
