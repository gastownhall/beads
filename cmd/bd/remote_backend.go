package main

import (
	"context"
	"strings"
	"unicode"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/backends"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// THE ATTRIBUTION OMISSIONS (S6d).
//
// A store that reports storage.CallerAttributionLimitedStore (today the http
// backend) refuses two caller-authored members its wire cannot carry, and
// would otherwise refuse two everyday commands outright. The CLI omits them
// for such a store only where the omission loses nothing a reader relies on:
//
//   - `bd reopen`'s Provenance. The CLI's label is the fixed "bd: reopen <id>",
//     fully derivable from the operation and the id; the server records its
//     own reopen entry for the same issue and the same actor. Nothing is lost.
//
//   - `bd update -s closed`'s closed_by_session. It is attribution only: no
//     bd or gc behavior (ready, close guards, claims) reads it, and the status
//     change, its close-policy guards and the atomicity with every other field
//     in the same update are all kept. It is also usually AMBIENT — Claude
//     Code exports CLAUDE_CODE_SESSION_ID to every command it runs, and bd
//     reads it after its own CLAUDE_SESSION_ID (ambientSession, close.go) — so
//     refusing the close would break the command for an input the caller
//     never typed. The close still happens, and a one-line notice on stderr
//     says the session was not recorded — for an explicit --session and for
//     an ambient variable alike, named in the notice, so the omission is
//     never silent — pointing at `bd close`, whose wire operation does carry
//     the session.
//
// The second is negotiated since OSS-4: updateIssue's patch publishes
// `closed_by_session` behind issues.update.closedBySession, so `bd update`
// asks storage.ServesClosedBySessionPatch and omits the session (with the
// notice) against a server that does not advertise it, and against one that
// does when the value is outside the member's bounds (sessionFitsWire): the
// server would answer that with a 400 and the close would fail for an input
// the caller usually never typed. The first still spends no token — the wire
// publishes no reopen provenance member — and stays on the store's
// CallerAttributionLimited answer below.

// sessionFitsWire reports whether session is within IssuePatchBody's
// closed_by_session bounds, the same as close's `session`: at most
// types.MaxFieldLen characters and no control character (C0, C1, U+2028 and
// U+2029, httpapi's isControlChar). bd serve refuses anything else with a 400.
func sessionFitsWire(session string) bool {
	if types.CheckFieldLen("closed_by_session", session) != nil {
		return false
	}
	return !strings.ContainsFunc(session, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	})
}

// sessionCrossesTheWire reports whether s sends closed_by_session over a wire
// whose bounds sessionFitsWire states: exactly the stores that negotiate the
// member (storage.ClosedBySessionPatchProber, today the http client). A local
// backend writes the column itself and keeps its own rules.
func sessionCrossesTheWire(s storage.DoltStorage) bool {
	if s == nil {
		return false
	}
	_, ok := storage.UnwrapStore(s).(storage.ClosedBySessionPatchProber)
	return ok
}

// storeCarriesCallerAttribution reports whether s can record the caller's own
// history label. closed_by_session is negotiated separately
// (storage.ServesClosedBySessionPatch); see above.
func storeCarriesCallerAttribution(s storage.DoltStorage) bool {
	if s == nil {
		return true
	}
	limited, ok := storage.UnwrapStore(s).(storage.CallerAttributionLimitedStore)
	return !ok || !limited.CallerAttributionLimited()
}

// reopenProvenance is `bd reopen`'s history label for store, or "" (the
// backend's own label) where the store cannot carry one.
func reopenProvenance(store storage.DoltStorage, id string) string {
	if !storeCarriesCallerAttribution(store) {
		return ""
	}
	return "bd: reopen " + id
}

// storeIsRemoteBackend reports whether s is a pure network client of a remote
// bd serve (storage.RemoteBackendStore), seen through the decorator chain.
func storeIsRemoteBackend(s storage.DoltStorage) bool {
	if s == nil {
		return false
	}
	remote, ok := storage.UnwrapStore(s).(storage.RemoteBackendStore)
	return ok && remote.IsRemoteBackendStore()
}

// workspaceIsConnected reports whether the workspace bd discovers from the
// current directory selects a remote backend (`bd connect`), from its
// metadata.json alone: a command that never opens the store can still ask.
func workspaceIsConnected() bool {
	return workspaceIsConnectedAt(beads.FindBeadsDir())
}

// workspaceIsConnectedAt is workspaceIsConnected for a resolved .beads.
func workspaceIsConnectedAt(beadsDir string) bool {
	if beadsDir == "" {
		return false
	}
	cfg, err := configfile.LoadForDiscovery(beadsDir)
	return err == nil && cfg != nil && backends.IsRemote(cfg.GetBackend())
}

// updateOnRemoteBackend writes one issue's patch through s's Lifecycle role,
// for a store storeIsRemoteBackend reports. There that role is the server's
// updateIssue, the operation bd update already sends; the store's own
// UpdateIssue is not served on such a store (#8919). bd defer, bd undefer and
// bd note call this on a remote backend only: their local routes keep their
// UpdateIssue write.
func updateOnRemoteBackend(ctx context.Context, s storage.DoltStorage, id string, patch issueops.IssuePatch) error {
	ops, err := writeOps(s)
	if err != nil {
		return err
	}
	_, err = ops.Update(ctx, issueops.UpdateRequest{Actor: currentActor(), IssueID: id, Patch: patch})
	return err
}
