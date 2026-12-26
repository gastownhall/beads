package main

import (
	"context"
	"encoding/json"
	"maps"
	"net/url"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// labelPagesWire answers listIssues from a fixed sequence of page bodies and
// records every request. Methods it does not override are the embedded nil
// interface's and would panic, which is the verdict for a path that should not
// reach them.
type labelPagesWire struct {
	httpclient.WireClient
	pages []string
	sent  []wire.Request
}

func (w *labelPagesWire) Preflight(context.Context, string) error { return nil }

func (w *labelPagesWire) Do(_ context.Context, req wire.Request, out any) error {
	// The pager reuses one url.Values across pages: keep a copy.
	req.Query = maps.Clone(req.Query)
	w.sent = append(w.sent, req)
	i := min(len(w.sent)-1, len(w.pages)-1)
	return json.Unmarshal([]byte(w.pages[i]), out)
}

// TestLabelListAllOverHTTPWalksTheWholeWorkspace pins `bd label list-all` on an
// http workspace (ledger row L-label-list-all): one listIssues walk to
// exhaustion with every default exclusion lifted — every status, templates,
// gates, infra types and the wisps table — so the count is over the row set the
// local SearchIssues("", {}) reads. Brief rows suffice: only labels are read.
func TestLabelListAllOverHTTPWalksTheWholeWorkspace(t *testing.T) {
	base, err := url.Parse("https://beads.example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	w := &labelPagesWire{pages: []string{
		`{"items":[{"id":"bd-1","title":"one","labels":["a","b"]},{"id":"bd-2","title":"two","labels":["a"]}],"has_more":true,"next_cursor":"next"}`,
		`{"items":[{"id":"bd-w","title":"wisp","ephemeral":true,"labels":["b","c"]}],"has_more":false}`,
	}}
	prev := store
	store = httpclient.New(httpclient.Target{BaseURL: base}, w, &apigen.ContextResponse{})
	t.Cleanup(func() { store = prev })

	if !usesHTTPStore() {
		t.Fatal("usesHTTPStore() = false for an http store")
	}
	counts, err := countLabelsAcrossIssuesHTTP(context.Background())
	if err != nil {
		t.Fatalf("countLabelsAcrossIssuesHTTP: %v", err)
	}
	if want := map[string]int{"a": 2, "b": 2, "c": 1}; !maps.Equal(counts, want) {
		t.Errorf("counts = %v, want %v", counts, want)
	}
	if len(w.sent) != 2 {
		t.Fatalf("sent %d requests, want the walk's 2", len(w.sent))
	}
	if got := w.sent[1].Query.Get("cursor"); got != "next" {
		t.Errorf("second page cursor = %q, want next", got)
	}
	for i, req := range w.sent {
		if req.Op != wire.OpListIssues {
			t.Errorf("request %d dialed %q, want %q", i, req.Op, wire.OpListIssues)
		}
		q := req.Query
		for _, key := range []string{"all", "include_templates", "include_gates", "include_infra", "include_ephemeral", "brief"} {
			if got := q.Get(key); got != "true" {
				t.Errorf("request %d: %s = %q, want true (query %v)", i, key, got, q)
			}
		}
		for _, key := range []string{"label", "label_any", "parent", "status", "type"} {
			if q.Has(key) {
				t.Errorf("request %d narrows the walk with %s=%v", i, key, q[key])
			}
		}
	}
}
