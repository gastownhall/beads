// Contributed by gascity from bd-enterprise (cmd/bd/import_chunks_wire_test.go@b5794e35)
// to OSS beads under the MIT license.
package main

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/types"
)

// TestImportPlannerSizesTheBytesTheRoleSends holds the untagged planner's row
// and request encodings (import_chunks.go) byte-identical to the generated wire
// types the http client Importer role (internal/httpclient) sends, so the size the planner budgets is
// the size that crosses the wire. A member added to either side, renamed, or
// reordered fails here.
func TestImportPlannerSizesTheBytesTheRoleSends(t *testing.T) {
	at := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	plane := true
	issue := &types.Issue{
		ID: "bd-1", Title: "a <title> & more", Description: "d", Status: types.StatusOpen, Priority: 1,
		IssueType: types.TypeTask, CreatedAt: at, UpdatedAt: at, Labels: []string{"l"},
		Comments:          []*types.Comment{{Author: "a", Text: "t", CreatedAt: at}},
		Dependencies:      []*types.Dependency{{IssueID: "bd-1", DependsOnID: "bd-2", Type: types.DepBlocks, CreatedAt: at}},
		WispPlaneOverride: &plane,
	}
	on, source := true, "export.jsonl"

	planned, err := json.Marshal(importRequestWire{
		Actor: "importer", AllowStale: &on, ConflictSkip: &on, DryRun: &on, Source: &source,
		Issues: []importRowWire{{Issue: issue, WispPlane: issue.WispPlaneOverride}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sent, err := json.Marshal(apigen.ImportIssuesRequest{
		Actor: "importer", AllowStale: &on, ConflictSkip: &on, DryRun: &on, Source: &source,
		Issues: []apigen.ImportRow{{Issue: *issue, WispPlane: issue.WispPlaneOverride}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(planned, sent) {
		t.Errorf("the planner sizes\n  %s\nbut the role sends\n  %s", planned, sent)
	}

	size, err := importRowWireBytes(issue)
	if err != nil {
		t.Fatal(err)
	}
	row, _ := json.Marshal(apigen.ImportRow{Issue: *issue, WispPlane: issue.WispPlaneOverride})
	if size != len(row) {
		t.Errorf("importRowWireBytes = %d, want the wire row's %d", size, len(row))
	}

	// The planner's row cap is within the role's: a chunk the planner cut at
	// its cap is one the role sends rather than refuses as over-cap. (The
	// planner's cap is the hosted gateway's tighter 100, founder decision D3.)
	if importHTTPChunkRowsMax > httpclient.MaxImportRows {
		t.Errorf("the planner cuts at %d rows per request, the Importer role admits only %d", importHTTPChunkRowsMax, httpclient.MaxImportRows)
	}
}
