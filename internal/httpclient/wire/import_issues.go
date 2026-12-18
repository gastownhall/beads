// Contributed by gascity from bd-enterprise (internal/httpclient/wire/ent_import_issues.go@b5794e35)
// to OSS beads under the MIT license.
package wire

import (
	"context"
	"net/http"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
)

// ImportIssues upserts interchange rows — the write half of `bd import` — as
// ONE transaction.
//
// Like ApplyBatch it carries no IssueID: the request names as many rows as it
// has entries, so a refusal rebuilt from one of them would name an arbitrary
// row. A row the server refuses travels in the problem document's `item_*`
// members (item_kind "import"), which the role rebuilds into an
// *issueops.ImportRowError.
func (c *Client) ImportIssues(ctx context.Context, body apigen.ImportIssuesRequest) (*apigen.ImportIssuesResponse, error) {
	var out apigen.ImportIssuesResponse
	// The server takes the same large-apply slot and budget for an import over
	// its threshold that it does for batchApply (httpapi/import.go). `bd
	// import` cuts every request to 100 rows, so it never takes it.
	r := Request{Op: OpImportIssues, Method: http.MethodPost, Path: PathIssuesImport, Body: body, Actor: body.Actor,
		Timeout: largeApplyTimeout(len(body.Issues))}
	if err := c.dispatch(ctx, r, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
