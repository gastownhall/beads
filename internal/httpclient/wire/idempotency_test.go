// Contributed by gascity from bd-enterprise (internal/httpclient/wire/ent_idempotency_test.go@b5794e35)
// to OSS beads under the MIT license.
package wire

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// A context carrying an Idempotency-Key stamps it on a mutation and never on a
// read; a context carrying none stamps nothing; a key no header can carry is
// refused before anything is sent.
func TestIdempotencyKeyRidesMutationsOnly(t *testing.T) {
	c, rec := newTestClient(t, Options{}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	keyed := WithIdempotencyKey(ctx(t), "inv-1:rows:3")

	if err := c.Do(keyed, Request{Op: OpImportIssues, Method: http.MethodPost, Path: PathIssuesImport, Body: map[string]any{}}, nil); err != nil {
		t.Fatalf("POST: %v", err)
	}
	if got := rec.at(t, 0).header.Get(IdempotencyKeyHeader); got != "inv-1:rows:3" {
		t.Errorf("POST carried Idempotency-Key %q, want %q", got, "inv-1:rows:3")
	}

	if err := c.Do(keyed, Request{Op: OpGetContext, Method: http.MethodGet, Path: PathContext}, nil); err != nil {
		t.Fatalf("GET: %v", err)
	}
	if got := rec.at(t, 1).header.Values(IdempotencyKeyHeader); len(got) != 0 {
		t.Errorf("GET carried Idempotency-Key %q, want none", got)
	}

	if err := c.Do(ctx(t), Request{Op: OpImportIssues, Method: http.MethodPost, Path: PathIssuesImport, Body: map[string]any{}}, nil); err != nil {
		t.Fatalf("unkeyed POST: %v", err)
	}
	if got := rec.at(t, 2).header.Values(IdempotencyKeyHeader); len(got) != 0 {
		t.Errorf("unkeyed POST carried Idempotency-Key %q, want none", got)
	}

	// A newline no header carries, and a space, a tab and a byte past 0x7E,
	// which a header carries and the gateway refuses (visible ASCII only).
	for _, bad := range []string{"has\nnewline", "has space", "has\ttab", "caf\u00e9", strings.Repeat("k", maxIdempotencyKeyLen+1)} {
		err := c.Do(WithIdempotencyKey(context.Background(), bad), Request{Op: OpImportIssues, Method: http.MethodPost, Path: PathIssuesImport, Body: map[string]any{}}, nil)
		if err == nil || !strings.Contains(err.Error(), "Idempotency-Key") {
			t.Errorf("key %q: err = %v, want a refusal naming the header", bad, err)
		}
	}
	if got := rec.count(); got != 3 {
		t.Errorf("%d requests reached the server, want 3 (the bad keys send nothing)", got)
	}
}
