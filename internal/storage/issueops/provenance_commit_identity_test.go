package issueops

import (
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// TestProvenanceCommitIdentity pins the Dolt commit a recorded provenance
// event makes: the table it stages and the message it carries. Both plumbings
// (the DoltStore and the unit of work behind a proxied-server workspace) take
// them from here, so neither can drift from the classic
// "bd: provenance <kind> <issue>" commit.
func TestProvenanceCommitIdentity(t *testing.T) {
	if ProvenanceTable != "provenance_events" {
		t.Errorf("ProvenanceTable = %q, want provenance_events", ProvenanceTable)
	}
	ev := types.ProvenanceEvent{IssueID: "bd-abc", Kind: types.ProvCommit, Source: "git-hook"}
	if got, want := ProvenanceCommitMessage(ev), "bd: provenance commit bd-abc"; got != want {
		t.Errorf("ProvenanceCommitMessage = %q, want %q", got, want)
	}
}
