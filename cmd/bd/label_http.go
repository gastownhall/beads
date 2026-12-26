// Contributed by gascity from bd-enterprise (cmd/bd/label_http.go@b5794e35)
// to OSS beads under the MIT license.
package main

import (
	"context"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// `bd label list-all` over an http workspace: a read-only composition over
// issueops.Reader.List (listIssues). The local body counts labels over
// SearchIssues("", {}), a shape the http bridge cannot express, so the row set
// is read here with EVERY default exclusion lifted — AllFlag plus the four
// include_* intents — which is the row set the local body reads: every status,
// templates, gates, infra types and the wisps table (ephemeral and no-history
// rows). Limit 0 pages to exhaustion client-side, so the cost is one walk of
// the whole workspace (ledger row L-label-list-all).
//
// The write half (`bd label rename`, `bd label propagate`) is NOT composed
// here: it rides the labels:rename / labels:propagate server operations, or
// refuses when the server does not advertise them.

// usesHTTPStore reports whether the open store is an http workspace. It reads
// the open store rather than re-probing the workspace configuration, because by
// RunE time the store already exists and unwrapping it is one type assertion.
func usesHTTPStore() bool {
	_, ok := storage.UnwrapStore(store).(*httpclient.Store)
	return ok
}

// labelHTTPListAll is every row, on every plane, with nothing hidden by
// default. filter adjusts it (a label, a parent) without changing what is
// lifted.
func labelHTTPListAll(ctx context.Context, filter func(*issueops.ListRequest)) ([]*types.Issue, error) {
	reader, err := store.IssueReader()
	if err != nil {
		return nil, err
	}
	unlimited := 0
	req := issueops.ListRequest{
		AllFlag:          true,
		IncludeTemplates: true,
		IncludeGates:     true,
		IncludeInfra:     true,
		IncludeEphemeral: true,
		// Brief keeps id, title and labels — everything list-all reads — and
		// skips the free-form text columns the server would otherwise marshal
		// for every row in the workspace.
		Brief:      true,
		SkipCounts: true,
		Limit:      &unlimited,
	}
	if filter != nil {
		filter(&req)
	}
	page, err := reader.List(ctx, req)
	if err != nil {
		return nil, err
	}
	out := make([]*types.Issue, 0, len(page.Items))
	for _, row := range page.Items {
		if row != nil && row.Issue != nil {
			out = append(out, row.Issue)
		}
	}
	return out, nil
}

// countLabelsAcrossIssuesHTTP is `bd label list-all` over http: the same
// count countLabelsAcrossIssues takes locally, over the same row set.
func countLabelsAcrossIssuesHTTP(ctx context.Context) (map[string]int, error) {
	issues, err := labelHTTPListAll(ctx, nil)
	if err != nil {
		return nil, err
	}
	labelCounts := make(map[string]int)
	for _, issue := range issues {
		for _, label := range issue.Labels {
			labelCounts[label]++
		}
	}
	return labelCounts, nil
}
