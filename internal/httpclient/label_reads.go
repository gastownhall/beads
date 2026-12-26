// Contributed by gascity from bd-enterprise (cmd/bd/label_http.go@b5794e35)
// to OSS beads under the MIT license.
package httpclient

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// GetIssuesByLabel serves the raw label read (`bd label rename --dry-run`,
// `bd ship`, `bd template list`) as a listIssues walk.
//
// The local read unions the issues and wisps tables with no status, type or
// plane suppression. listIssues answers exactly that row set once every
// default exclusion is lifted: `all` for status, the four include_* intents for
// templates, gates, infra types and the wisps table (ephemeral and no-history
// rows). Limit 0 pages to exhaustion. The rows are whole issues, not brief
// ones: a caller of this method cannot learn a body was withheld.
//
// The order is the local route's, which is not a sort anyone chose but what
// its two reads produce; see orderLabelCarriersLikeLocal.
func (s *Store) GetIssuesByLabel(ctx context.Context, label string) ([]*types.Issue, error) {
	unlimited := 0
	page, err := httpReader{store: s}.List(ctx, issueops.ListRequest{
		Labels:           []string{label},
		AllFlag:          true,
		IncludeTemplates: true,
		IncludeGates:     true,
		IncludeInfra:     true,
		IncludeEphemeral: true,
		SkipCounts:       true,
		Limit:            &unlimited,
	})
	if err != nil {
		return nil, err
	}
	out := make([]*types.Issue, 0, len(page.Items))
	for _, row := range page.Items {
		if row != nil && row.Issue != nil {
			out = append(out, row.Issue)
		}
	}
	return orderLabelCarriersLikeLocal(out), nil
}

// labelLocalHydrationBatch is how many ids the local route reads back per
// query when it hydrates a label's carriers: GetIssuesByLabel selects the ids
// and hands them to GetIssuesByIDs, whose `id IN (...)` lookups take 200 at a
// time (internal/storage/issueops queryBatchSize). It shapes the local order
// past its 200th durable row, and nothing else here reads it.
const labelLocalHydrationBatch = 200

// orderLabelCarriersLikeLocal orders a label's carriers the way the local
// route (GetIssuesByLabelInTx, then GetIssuesByIDsInTx) returns them, so
// `bd label rename --dry-run` previews the same rows in the same order as a
// local workspace.
//
//   - The issues table first, then the wisps table. A row lives in the wisps
//     table when it is ephemeral OR no-history — a no-history row is stored
//     there with ephemeral = 0, so the Ephemeral bit alone would file it with
//     the durable rows.
//   - The durable carriers' ids are selected by priority, then newest first,
//     and read back in batches of labelLocalHydrationBatch, each of which the
//     engine answers in primary-key order. So the list is the first 200 in
//     that priority order, listed by id; then the next 200, listed by id; and
//     so on. (The local query has no tie-break inside one priority and
//     created_at, so a tie straddling a batch boundary is the one place the
//     local order is itself arbitrary; the id breaks it here.)
//   - The wisps-table carriers come from the label rows, keyed (issue_id,
//     label), and are read back the same way: listed by id.
func orderLabelCarriersLikeLocal(issues []*types.Issue) []*types.Issue {
	durable := make([]*types.Issue, 0, len(issues))
	var wisps []*types.Issue
	for _, issue := range issues {
		if issue.Ephemeral || issue.NoHistory {
			wisps = append(wisps, issue)
		} else {
			durable = append(durable, issue)
		}
	}
	byID := func(a, b *types.Issue) int { return strings.Compare(a.ID, b.ID) }
	slices.SortStableFunc(durable, func(a, b *types.Issue) int {
		if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
			return c
		}
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return byID(a, b)
	})
	// slices.Chunk yields sub-slices of durable, so each batch sorts in place.
	for batch := range slices.Chunk(durable, labelLocalHydrationBatch) {
		slices.SortFunc(batch, byID)
	}
	slices.SortFunc(wisps, byID)
	return append(durable, wisps...)
}
