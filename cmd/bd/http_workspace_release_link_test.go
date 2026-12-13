//go:build cgo

package main

// Repro for GH#8796 (bd-4u8sm6): on an http workspace (`bd connect`), bd
// unclaim, bd duplicate and bd supersede call raw storage methods
// (UnclaimIssue, AddDependency) that the http backend does not serve, though
// bd serve offers release and dependency/batch operations.

import (
	"strings"
	"testing"
)

func TestHTTPWorkspaceUnclaimDuplicateSupersede(t *testing.T) {
	bd := buildEmbeddedBD(t)
	upstream := holderGuardServe(t)
	const subject = "sp_alice-0001"
	alice := newHolderGuardClient(t, bd, upstream, "alice", subject, "local-alice")

	t.Run("unclaim", func(t *testing.T) {
		id := alice.create(t, bd, "held for unclaim")
		alice.mustRun(t, bd, "update", id, "--claim", "--json")
		if status, assignee := alice.row(t, bd, id); status != "in_progress" || assignee != subject {
			t.Fatalf("claimed %s = %s/%q, want in_progress/%q", id, status, assignee, subject)
		}
		stdout, stderr, err := alice.run(t, bd, "unclaim", id)
		if err != nil || strings.Contains(stderr, "not supported by the http backend") {
			t.Errorf("the holder's unclaim failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if status, assignee := alice.row(t, bd, id); status != "open" || assignee != "" {
			t.Errorf("after the holder's unclaim %s = %s/%q, want open/unassigned", id, status, assignee)
		}
	})

	for _, tc := range []struct {
		name string
		args func(b, c string) []string
	}{
		{"duplicate", func(b, c string) []string { return []string{"duplicate", b, "--of", c} }},
		{"supersede", func(b, c string) []string { return []string{"supersede", b, "--with", c} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := alice.create(t, bd, tc.name+" B")
			c := alice.create(t, bd, tc.name+" C")
			stdout, stderr, err := alice.run(t, bd, tc.args(b, c)...)
			if err != nil || strings.Contains(stderr, "not supported by the http backend") {
				t.Errorf("bd %s failed: %v\nstdout:\n%s\nstderr:\n%s", tc.name, err, stdout, stderr)
			}
			if status, _ := alice.row(t, bd, b); status != "closed" {
				t.Errorf("after bd %s, %s is %s, want closed", tc.name, b, status)
			}
			if status, _ := alice.row(t, bd, c); status != "open" {
				t.Errorf("after bd %s, %s is %s, want open", tc.name, c, status)
			}
		})
	}
}
