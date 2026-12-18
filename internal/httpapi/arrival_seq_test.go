package httpapi

import (
	"net/http"
	"testing"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// arrival_seq on the wire (issues.arrivalSeq): the commit-ordered create
// sequence storage stamps on a wisp-plane row. These cases hold the handlers'
// half — the member travels out on every Issue-shaped answer when the role's
// row carries one and is absent when it does not. Whether a row is stamped,
// and that a supplied value is never stored, are the store's (the Journal
// role's arrival cases in backend/conformance, run on every leg).

// TestCreateAnswersTheStoredArrivalSeq pins that the create response carries
// the stamp of the row the role stored, so a caller has it without a second
// read, and omits it for a row that has none.
func TestCreateAnswersTheStoredArrivalSeq(t *testing.T) {
	stamped := createdIssue("bd-wisp")
	stamped.NoHistory = true
	stamped.ArrivalSeq = 77
	for _, tc := range []struct {
		name  string
		issue *types.Issue
		want  any
	}{
		{"a stamped wisp-plane row answers its stamp", stamped, float64(77)},
		{"an unstamped row answers none", createdIssue("bd-durable"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newCreateServer(t, &roleLifecycle{createResult: issueops.CreateResult{Issue: tc.issue}})
			resp := ts.createIssue(t, `{"actor":"alice","title":"t"}`)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
			}
			body := decodeBody(t, resp)
			if got, present := body["arrival_seq"]; got != tc.want || (tc.want == nil && present) {
				t.Errorf("arrival_seq = %v (present %v), want %v", got, present, tc.want)
			}
		})
	}
}

// TestImportAcceptsArrivalSeqAndLeavesItToTheStore pins the request half of
// the token: a row read from a server that publishes arrival_seq, and sent back
// as-is, is accepted rather than refused as an unknown member. The value is
// forwarded untouched and storage ignores it (PrepareIssueForInsert and the
// insert column list never bind it), which is what its description promises.
//
// Ported from bd-enterprise (internal/httpapi/arrival_seq_test.go@b5794e35),
// contributed by gascity under the MIT license.
func TestImportAcceptsArrivalSeqAndLeavesItToTheStore(t *testing.T) {
	importer := &roleImporter{result: issueops.ImportBatchResult{Created: 1}}
	ts := newImportServer(t, importer)

	resp := ts.claim(t, importPath, importBody(importRowJSON("bd-1", `"arrival_seq":999`)))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 — arrival_seq is a documented ImportIssue member: %s", resp.StatusCode, readAll(t, resp))
	}
	if len(importer.requests()) != 1 {
		t.Fatalf("the role was called %d times, want 1", len(importer.requests()))
	}
}
