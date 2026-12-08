package main

import (
	"github.com/steveyegge/beads/internal/storage"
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
// notice) only against a server that does not advertise it. The first still
// spends no token — the wire publishes no reopen provenance member — and
// stays on the store's CallerAttributionLimited answer below.

// storeCarriesCallerAttribution reports whether s can record the caller's own
// history label and closed_by_session.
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
