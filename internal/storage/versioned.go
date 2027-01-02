// Package storage provides shared types for issue storage.
package storage

import (
	"slices"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// HistoryEntry represents an issue at a specific point in history.
type HistoryEntry struct {
	CommitHash string       // The commit hash at this point
	Committer  string       // Who made the commit
	CommitDate time.Time    // When the commit was made
	Issue      *types.Issue // The issue state at that commit
}

// DiffEntry represents a change between two commits.
type DiffEntry struct {
	IssueID  string       // The ID of the affected issue
	DiffType string       // "added", "modified", or "removed"
	OldValue *types.Issue // State before (nil for "added")
	NewValue *types.Issue // State after (nil for "removed")
}

// Conflict represents a merge conflict.
type Conflict struct {
	IssueID     string      // The ID of the conflicting issue
	Field       string      // Which field has the conflict (empty for table-level)
	OursValue   interface{} // Value on current branch
	TheirsValue interface{} // Value on merged branch
	// Count is how many rows of the table are conflicted, as reported by
	// dolt_conflicts.num_conflicts. Meaningful for table-level conflicts
	// (the shape GetConflicts returns); zero otherwise.
	Count int
	// IssueIDs are the issues this conflict leaves to an operator, sorted. Set
	// only on the conflicts of a refused merge, not by GetConflicts.
	IssueIDs []string `json:",omitempty"`
}

// ConflictIssueIDs returns the distinct IssueIDs of conflicts, sorted.
func ConflictIssueIDs(conflicts []Conflict) []string {
	var ids []string
	for _, c := range conflicts {
		ids = append(ids, c.IssueIDs...)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// RemoteInfo describes a configured remote.
type RemoteInfo struct {
	Name string `json:"name"` // Remote name (e.g., "town-beta")
	URL  string `json:"url"`  // Remote URL (e.g., "dolthub://org/repo")
	// Ref is the git ref a git-backed remote keeps its Dolt data on, when the
	// remote was added with one. Empty means DefaultGitDataRef; always empty
	// for remotes that are not git-backed.
	Ref string `json:"ref,omitempty"`
	// CLIOnlyParams names, sorted, the remote's recorded parameters other
	// than GitRefParam: the dolt CLI's aws-* and oss-* options, which
	// DOLT_REMOTE('add') over SQL cannot set (it takes --ref alone), so a
	// remote re-added over SQL loses them. Only the on-disk read
	// (doltutil.PersistedRemotes) fills it.
	CLIOnlyParams []string `json:"-"`
}

// SyncStatus describes the synchronization state with a peer.
type SyncStatus struct {
	Peer         string    // Peer name
	LastSync     time.Time // When last synced
	LocalAhead   int       // Commits ahead of peer
	LocalBehind  int       // Commits behind peer
	HasConflicts bool      // Whether there are unresolved conflicts
}

// FederationPeer represents a remote peer with authentication credentials.
// Used for peer-to-peer Dolt remotes between workspaces with SQL user auth.
type FederationPeer struct {
	Name        string     // Unique name for this peer (used as remote name)
	RemoteURL   string     // Dolt remote URL (e.g., http://host:port/org/db)
	Username    string     // SQL username for authentication
	Password    string     // Password (decrypted, not stored directly)
	Sovereignty string     // Sovereignty tier: T1, T2, T3, T4
	LastSync    *time.Time // Last successful sync time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}
