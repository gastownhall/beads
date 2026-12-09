//go:build cgo

package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// GH#8695: `bd where` reported the issue prefix in embedded mode and omitted
// it in proxied-server mode, where the prefix lives only in the database.
func TestProxiedServerWhere(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)
	p := newSharedProxiedProject(t, bd, "whr")

	t.Run("json_prefix", func(t *testing.T) {
		t.Parallel()
		stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "where", "--json")
		if err != nil {
			t.Fatalf("bd where --json failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		var result map[string]any
		if jerr := json.Unmarshal([]byte(stdout), &result); jerr != nil {
			t.Fatalf("decoding where JSON: %v\noutput:\n%s", jerr, stdout)
		}
		if got, ok := result["prefix"]; !ok || got != "whr" {
			t.Errorf("prefix = %v (present=%v), want %q\n%s", got, ok, "whr", stdout)
		}
	})

	t.Run("text_prefix", func(t *testing.T) {
		t.Parallel()
		stdout, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "where")
		if err != nil {
			t.Fatalf("bd where failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stdout, "  prefix: whr\n") {
			t.Errorf("expected prefix line in where output:\n%s", stdout)
		}
	})
}
