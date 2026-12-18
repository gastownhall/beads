//go:build cgo

package httpclient

import (
	"testing"

	"github.com/steveyegge/beads/backend/conformance"
)

// TestServedIssueHistoryContract runs the IssueHistory contract against a real
// bd serve through this client's own IssueHistory accessor: the audit trail
// dialed over listIssueEvents (paged through the server's cursor) and the
// snapshots over listIssueHistory must answer what the store legs answer.
// Exec seeds audit rows on the reference store, out of band, one handle per
// call (see served_graph_aux_test.go).
func TestServedIssueHistoryContract(t *testing.T) {
	e := newServedEnv(t, "hist")
	history, err := e.subject.IssueHistory()
	if err != nil {
		t.Fatalf("IssueHistory(): %v", err)
	}
	conformance.RunIssueHistory(t, t.Context(), conformance.IssueHistoryFixture{
		IssuePrefix:  "hist",
		IssueHistory: history,
		CreateIssue:  e.createIssue,
		CreateWisp:   e.createWisp,
		Exec:         e.exec,
	})
}
