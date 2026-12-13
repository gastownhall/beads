//go:build cgo

package bdhttp_test

import (
	"slices"
	"strings"
	"testing"
)

// dropCapabilities rewrites the handshake into an older server's: the same
// capability list minus the named tokens, so a test can age a server by
// exactly one operation.
func dropCapabilities(tokens ...string) func(map[string]any) {
	return func(body map[string]any) {
		caps, _ := body["capabilities"].([]any)
		kept := make([]any, 0, len(caps))
		for _, c := range caps {
			if name, ok := c.(string); ok && slices.Contains(tokens, name) {
				continue
			}
			kept = append(kept, c)
		}
		body["capabilities"] = kept
	}
}

// TestE2E_UnclaimCompat pins the compat floor for `bd unclaim` on an http
// workspace: the release is not a baseline operation, so the per-dispatch
// preflight is the whole floor. Against a server that does not advertise
// issues.release (an older bd serve), the command refuses before the dial,
// naming the token; against the MC production capability list, which carries
// it, the release succeeds.
func TestE2E_UnclaimCompat(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr := startE2EServer(t)

	t.Run("older server without issues.release", func(t *testing.T) {
		proxyAddr, counter := startMaskingProxy(t, addr, dropCapabilities("issues.release"))
		f := newHTTPFixture(t, bin, proxyAddr)
		id := f.create("held on an older server", "-t", "task")
		f.mustRun(nil, "update", id, "--claim")

		counter.reset()
		r := f.run(nil, "unclaim", id)
		if r.code != 1 {
			t.Fatalf("bd unclaim against a server without issues.release exited %d, want 1: %s", r.code, r.stdout)
		}
		if !strings.Contains(r.stdout+r.stderr, "issues.release") {
			t.Errorf("the refusal does not name the missing capability: stdout=%s stderr=%s", r.stdout, r.stderr)
		}
		for _, p := range counter.snapshot() {
			if !strings.HasPrefix(p, "GET ") {
				t.Errorf("the refused unclaim sent %s; the refusal must come before any write", p)
			}
		}
	})

	t.Run("mc production capability list", func(t *testing.T) {
		proxyAddr, _ := startMaskingProxy(t, addr, mcContextMask)
		f := newHTTPFixture(t, bin, proxyAddr)
		id := f.create("held behind the MC list", "-t", "task")
		f.mustRun(nil, "update", id, "--claim")

		f.mustRun(nil, "unclaim", id)
		rows := jsonRows(t, f.mustRun(nil, "show", id, "--json").stdout)
		assignee, _ := rows[0]["assignee"].(string)
		if len(rows) != 1 || rows[0]["status"] != "open" || assignee != "" {
			t.Fatalf("after the unclaim %s = %v, want open/unassigned", id, rows)
		}
	})
}

// TestE2E_DuplicateSupersedeCompat is the same floor for `bd duplicate` and
// `bd supersede`: both write through issues:batchApply, so an older server
// without the token refuses them before the dial, and the MC production
// capability list — which carries it — closes the source with its edge.
func TestE2E_DuplicateSupersedeCompat(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr := startE2EServer(t)

	t.Run("older server without issues.batchApply", func(t *testing.T) {
		for _, cmd := range []struct {
			name string
			args func(src, dst string) []string
		}{
			{"duplicate", func(src, dst string) []string { return []string{"duplicate", src, "--of", dst} }},
			{"supersede", func(src, dst string) []string { return []string{"supersede", src, "--with", dst} }},
		} {
			t.Run(cmd.name, func(t *testing.T) {
				proxyAddr, counter := startMaskingProxy(t, addr, dropCapabilities("issues.batchApply"))
				f := newHTTPFixture(t, bin, proxyAddr)
				src := f.create("aged-out "+cmd.name+" source", "-t", "task")
				dst := f.create("aged-out "+cmd.name+" target", "-t", "task")

				counter.reset()
				r := f.run(nil, cmd.args(src, dst)...)
				if r.code != 1 {
					t.Fatalf("bd %s against a server without issues.batchApply exited %d, want 1: %s",
						cmd.name, r.code, r.stdout)
				}
				if !strings.Contains(r.stdout+r.stderr, "issues.batchApply") {
					t.Errorf("the refusal does not name the missing capability: stdout=%s stderr=%s", r.stdout, r.stderr)
				}
				for _, p := range counter.snapshot() {
					if !strings.HasPrefix(p, "GET ") {
						t.Errorf("the refused bd %s sent %s; the refusal must come before any write", cmd.name, p)
					}
				}
			})
		}
	})

	t.Run("mc production capability list", func(t *testing.T) {
		proxyAddr, _ := startMaskingProxy(t, addr, mcContextMask)
		f := newHTTPFixture(t, bin, proxyAddr)
		dup, canonical := f.create("MC duplicate", "-t", "task"), f.create("MC canonical", "-t", "task")
		f.mustRun(nil, "duplicate", dup, "--of", canonical)

		sup, replacement := f.create("MC superseded", "-t", "task"), f.create("MC replacement", "-t", "task")
		f.mustRun(nil, "supersede", sup, "--with", replacement)

		for _, tc := range []struct{ src, dst string }{{dup, canonical}, {sup, replacement}} {
			rows := jsonRows(t, f.mustRun(nil, "show", tc.src, "--json").stdout)
			if len(rows) != 1 || rows[0]["status"] != "closed" {
				t.Fatalf("after the batch %s = %v, want closed", tc.src, rows)
			}
			if out := f.mustRun(nil, "show", tc.src, "--json").stdout; !strings.Contains(out, tc.dst) {
				t.Errorf("after the batch %s carries no edge to %s:\n%s", tc.src, tc.dst, out)
			}
		}
	})
}
