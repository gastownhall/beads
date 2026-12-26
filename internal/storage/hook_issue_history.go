package storage

import (
	"github.com/steveyegge/beads/issueops"
)

// IssueHistory returns the inner store's issue-history surface.
//
// It recurses and does not wrap the result: reading an issue's audit trail or
// snapshots fires no completion hook, because nothing completed.
func (h *HookFiringStore) IssueHistory() (issueops.IssueHistory, error) {
	return h.inner.IssueHistory()
}
