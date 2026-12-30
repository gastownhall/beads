package httpclient

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// TestStoreDispatchLeavesTheUnforwardedResendToTheWire: a write the store's own
// dispatch sends (reclaimIssues here; advanceMolecule and the settings writes
// take the same path) is resent by the wire client after a hosted gateway's
// not_forwarded refusal, and by nothing else. A gateway that keeps refusing gets
// exactly wire.MaxReadAttempts sends: a second loop in the store's dispatch
// would multiply them.
func TestStoreDispatchLeavesTheUnforwardedResendToTheWire(t *testing.T) {
	var reclaims atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == wire.PathContext:
			ctx := v0Context("proj-not-forwarded")
			token, _ := wire.CapabilityFor(wire.OpReclaimIssues)
			ctx.Capabilities = []string{token}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ctx)
		case r.Method == http.MethodPost && r.URL.Path == wire.PathIssuesReclaim:
			reclaims.Add(1)
			w.Header().Set("Content-Type", "application/problem+json")
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"status":503,"title":"Service Unavailable","code":"unavailable","reason":"not_forwarded","request_id":"v0gw_t"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := wire.New(base, nil, wire.Options{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	store := New(Target{BaseURL: base}, client, nil)

	err = store.dispatch(t.Context(), wire.Request{Op: wire.OpReclaimIssues, Method: http.MethodPost, Path: wire.PathIssuesReclaim, Body: map[string]any{}}, nil)
	var prob *wire.ProblemError
	if !errors.As(err, &prob) || !prob.NotForwarded() {
		t.Fatalf("dispatch = %v, want the gateway's refusal once the resends are spent", err)
	}
	if n := reclaims.Load(); n != wire.MaxReadAttempts {
		t.Errorf("the gateway got %d sends of the write, want exactly %d", n, wire.MaxReadAttempts)
	}
}
