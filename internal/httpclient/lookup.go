package httpclient

import (
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/steveyegge/beads/internal/httpclient/encode"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// maxLookupIDs is how many ids one listIssues request names: the server's
// `id` bound (httpapi maxListIDs, the spec's maxItems), which it refuses past
// with a 400 rather than truncating.
const maxLookupIDs = 200

// GetIssuesByIDs serves the multi-id lookup over listIssues' repeatable `id`
// filter (issues.list.ids), the B15 read behind `bd import`'s stale pre-filter
// and dry-run classification, delete previews, epic status and the stale
// checks.
//
// The local method reads both tables with no suppression at all, so every
// request lifts them: `all` (every status, pinned rows included) and each
// include_* (templates, gates, infra types and the ephemeral plane). What
// differs is only the shape of the answer it was never specified to have: rows
// come back in the caller's order, each id once.
//
//   - The set is deduplicated, then sent in chunks of maxLookupIDs, each
//     chunk walked to exhaustion.
//   - An id that names no row is absent, never an error, as locally. That
//     includes an id no row can carry (blank, padded, comma-bearing, a control
//     character, over the column), which is dropped before the dial rather
//     than sent: the server answers one with a 400 that would fail the lookup
//     of every other id in its chunk.
//   - A server that does not advertise issues.list.ids is refused before any
//     dial with the typed capability error naming the token: sending `id`
//     would earn a 400 unknown_parameter, and dropping it would answer the
//     whole workspace.
func (s *Store) GetIssuesByIDs(ctx context.Context, ids []string) ([]*types.Issue, error) {
	want := lookupIDSet(ids)
	if len(want) == 0 {
		return nil, nil
	}
	snap, err := s.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if snap == nil || !slices.Contains(snap.Capabilities, wire.CapListIDs) {
		return nil, s.unsupportedCapability("GetIssuesByIDs", wire.CapListIDs)
	}

	found := make(map[string]*types.Issue, len(want))
	for chunk := range slices.Chunk(want, maxLookupIDs) {
		params, err := encode.ListParams(issueops.ListRequest{
			IDFilter:         strings.Join(chunk, ","),
			AllFlag:          true,
			IncludeTemplates: true,
			IncludeGates:     true,
			IncludeInfra:     true,
			IncludeEphemeral: true,
		})
		if err != nil {
			return nil, s.inexpressible("GetIssuesByIDs", err)
		}
		rows, err := s.fetchIssuePages(ctx, params, false, 0, 0, "", nil)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row != nil && row.Issue != nil {
				found[row.Issue.ID] = row.Issue
			}
		}
	}

	out := make([]*types.Issue, 0, len(found))
	for _, id := range want {
		if issue, ok := found[id]; ok {
			out = append(out, issue)
		}
	}
	return out, nil
}

// lookupIDSet is the caller's ids, each once and in first-seen order, less the
// ones no row can carry: the shapes listIssues refuses an `id` value for.
func lookupIDSet(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] || !addressableID(id) {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func addressableID(id string) bool {
	return strings.TrimSpace(id) != "" &&
		strings.TrimSpace(id) == id &&
		!strings.Contains(id, ",") &&
		!strings.ContainsFunc(id, func(r rune) bool {
			return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
		}) &&
		types.CheckFieldLen("id", id) == nil
}
