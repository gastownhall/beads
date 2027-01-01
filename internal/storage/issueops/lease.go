package issueops

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/sqlbuild"
	"github.com/steveyegge/beads/internal/types"
)

// DefaultLeaseTTL is how long a fresh claim stays valid without a heartbeat.
// A worker is expected to call HeartbeatIssueInTx well within this window
// (heartbeat cadence ≫ claim cadence; see the commit-bloat note on bd heartbeat)
// so a live claim's lease_expires_at always sits in the future. A worker that
// dies stops heartbeating, its lease_expires_at goes stale, and bd reclaim
// reverts the issue to ready. Tunable per-claim via WithLeaseTTL on the
// context, falling back to this default.
const DefaultLeaseTTL = 5 * time.Minute

// leaseTTLContextKey overrides DefaultLeaseTTL for a single claim. Used by tests
// (short TTLs) and callers that know their work cadence; unset in normal use.
type leaseTTLContextKey struct{}

// WithLeaseTTL returns a context whose claims use ttl instead of DefaultLeaseTTL.
func WithLeaseTTL(ctx context.Context, ttl time.Duration) context.Context {
	return context.WithValue(ctx, leaseTTLContextKey{}, ttl)
}

// leaseTTL resolves the lease TTL for the current claim/heartbeat.
func leaseTTL(ctx context.Context) time.Duration {
	if ttl, ok := ctx.Value(leaseTTLContextKey{}).(time.Duration); ok && ttl > 0 {
		return ttl
	}
	return DefaultLeaseTTL
}

// heartbeatEnabledContextKey overrides the heartbeat.enabled configuration
// for a single call chain. Set by tests that exercise lease semantics and by
// embedders that manage their own liveness protocol; unset in normal use.
type heartbeatEnabledContextKey struct{}

// WithHeartbeatEnabled returns a context whose lease machinery obeys enabled
// instead of the heartbeat.enabled configuration default. Tests that pin the
// disabled path use it to turn the machinery off without mutating global
// config; embedders that run their own liveness protocol use it the other
// way. It wins over the configuration for the whole call chain.
func WithHeartbeatEnabled(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, heartbeatEnabledContextKey{}, enabled)
}

// HeartbeatEnabled reports whether lease heartbeat behavior is active for the
// current call: the context override (WithHeartbeatEnabled) if present, else
// the heartbeat.enabled configuration, which is on by default
// (gastownhall/beads#7506). While disabled no lease is ever armed on claim, a
// heartbeat keeps its holder validation but refreshes nothing, and reclaim
// reverts nothing.
func HeartbeatEnabled(ctx context.Context) bool {
	if enabled, ok := ctx.Value(heartbeatEnabledContextKey{}).(bool); ok {
		return enabled
	}
	return config.HeartbeatEnabled()
}

// freshRowLock returns a random non-zero int64 for the row_lock cell.
//
// row_lock is the keystone of dead-worker recovery on Dolt. Dolt has no real
// row locking and merges concurrent commits cell-by-cell, so two transactions
// that touch DIFFERENT cells of the same issue row (a reclaim writing status,
// a close writing closed_at) merge silently instead of conflicting — which
// would let a reclaim quietly revert an issue the owner just closed. By having
// every status/ownership-mutating path rewrite this one shared cell to a fresh
// random value, those writers always collide on row_lock, surfacing the
// 1213/1205 serialization conflict that withRetryTx replays. The value's only
// job is to differ from whatever a concurrent writer wrote, so any source of
// entropy works; we use crypto/rand to avoid seeding concerns. Never 0 (the
// column default) so a freshly-claimed row is always distinguishable from a
// never-touched one.
//
// INVARIANT: any path that mutates status, assignee, or started_at on an
// in_progress issue MUST rewrite row_lock — that is the set the reclaim/close
// races care about (claim, close, updateIssueInTx, reclaim, unclaim all do).
// Reopen rewrites it too (reopen.go): it acts on a closed row, so no reclaim
// races it, but it is a status change, and a caller holding the closed row's
// RowVersion must see its guard go stale. Paths that touch only orthogonal
// cells (is_blocked, compaction_level, dependency metadata, labels, rename)
// are safe to merge with a reclaim and intentionally do NOT rewrite it;
// backend/conformance/row_version_contract.go pins each kind's answer on every
// backend. A heartbeat
// REFRESH does not touch the issues row (bd-lrgn1): the lease lives in the
// ephemeral leases table, where a racing heartbeat and reclaim contend on the
// SAME lease row and conflict without any help. A heartbeat RE-ARM (a lease
// granted to a live claim that has none) is the one deliberate remint that
// changes no lifecycle field, and it is load-bearing: its lease INSERT shares
// no row with a concurrent release or close, so the remint is what makes the
// two collide (see RenewLeaseInTx). Adding a new path that sets
// status/assignee outside updateIssueInTx without rewriting row_lock would
// silently reintroduce the zombie-merge bug.
//
// The exemptions are load-bearing in the OTHER direction too (analysis
// absorbed from gastownhall/beads#4682, Julian Knutsen): row_lock doubles as
// the RowVersion optimistic-concurrency token (types.Issue.RowVersion), so a
// path that reminted it WITHOUT changing the content a CAS holder cares about
// would spuriously fail honest ExpectedVersion checks. The is_blocked
// recompute is the canonical case: it is a denormalized aux-marker refresh
// that already goes out of its way to preserve updated_at
// (blocked_state.go), and bumping the token there would clobber a concurrent
// whole-row CAS over a cell derived from OTHER rows. (The PR's second
// exemption of this kind, the lease heartbeat, no longer arises here: since
// bd-lrgn1 a refresh never touches the issues row, and a re-arm remints on
// purpose, accepting that a guarded write composed before it fails once and
// re-reads.) So the invariant cuts both ways: status/ownership writes MUST
// remint, aux-marker writes MUST NOT. The remint direction is enforced at build time by
// TestAllIssueRowWritesStampRowLock (row_lock_guard_test.go), whose exemption
// markers are the machine-readable form of this list — widen the stamping
// policy there first, not by ad-hoc stamps.
func freshRowLock() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is catastrophic and ~never happens; fall back to a
		// timestamp so the row_lock still changes rather than wedging the write.
		return time.Now().UnixNano() | 1
	}
	v := int64(binary.LittleEndian.Uint64(b[:]))
	if v == 0 {
		v = 1
	}
	return v
}

// RowLockClause returns the SET-clause fragment and arg that rewrite row_lock
// to a fresh value. Append to any UPDATE that mutates status/assignee/
// started_at on an issues row (see the freshRowLock invariant). Exported for
// the proxied-server (uow) claim path in internal/storage/domain/db, which
// builds its own claim UPDATE rather than calling ClaimIssueInTx.
func RowLockClause() (string, []interface{}) {
	return "row_lock = ?", []interface{}{freshRowLock()}
}

// FreshRowLock returns a fresh non-zero row_lock token for an INSERT column
// list. Exported for the proxied-server (uow) create path in
// internal/storage/domain/db, which builds its own INSERT rather than calling
// InsertIssueIntoTable. Every create must stamp a non-zero row_lock so the
// RowVersion optimistic-concurrency token is live from the first write, exactly
// like the classic insert (see the freshRowLock invariant and types.Issue.RowVersion).
func FreshRowLock() int64 {
	return freshRowLock()
}

// LeaseTTL is the exported form of leaseTTL: it resolves the lease TTL for the
// current claim from the context (WithLeaseTTL) or falls back to
// DefaultLeaseTTL.
func LeaseTTL(ctx context.Context) time.Duration {
	return leaseTTL(ctx)
}

// nodeIDContextKey overrides config.NodeID() for a single call. Used by tests
// that have to be two replicas at once (one process, one database, two
// granting nodes); unset in normal use, where every call resolves the real
// machine identity.
type nodeIDContextKey struct{}

// WithNodeID returns a context whose lease writes and reclaim guard treat node
// as this replica's identity instead of config.NodeID().
func WithNodeID(ctx context.Context, node string) context.Context {
	return context.WithValue(ctx, nodeIDContextKey{}, node)
}

// NodeID resolves the granting-replica identity for the current lease
// operation: the context override (WithNodeID) if present, else the
// deployment's node identity (config.NodeID()). "" means the provenance of a
// lease granted here is unknown — see ReclaimExpiredLeasesInTx for how the
// guard degrades.
func NodeID(ctx context.Context) string {
	if node, ok := ctx.Value(nodeIDContextKey{}).(string); ok {
		return node
	}
	return config.NodeID()
}

// UpsertLeaseInTx grants or re-grants the lease on an issue to holder: a
// future expiry, a now heartbeat. The lease row lives in the ephemeral leases
// table (dolt_ignored on the Dolt backend, bd-lrgn1), NOT on the issues row,
// so granting or renewing it mints no Dolt commit and no history. Leases are
// deliberately node-local: they are only enforceable on the replica that
// granted them; cross-machine claim VISIBILITY rides status/assignee on the
// issues row, which still commits.
//
// granted_node records WHICH replica that is (config.NodeID(), wy-jpd3.7).
// A re-grant through this node makes this node the granting replica, so the
// value is rewritten unconditionally alongside holder/granted_at.
//
// INVARIANT: a leases row exists if and only if its issue is a live claim
// (in_progress with the row's holder as assignee) on this node. Every path
// that ends or transfers a claim — close, unclaim, reclaim, delete, a generic
// update that changes status/assignee, an import that accepts a newer
// non-claimed snapshot — must delete the lease row (DeleteLeaseInTx). Wisps
// are never leased (see testHeartbeatWisp) and never get a row here.
func UpsertLeaseInTx(ctx context.Context, tx DBTX, id, holder string, now time.Time, ttl time.Duration) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO leases (issue_id, holder, granted_at, lease_expires_at, heartbeat_at, granted_node)
		VALUES (?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			holder = VALUES(holder),
			granted_at = VALUES(granted_at),
			lease_expires_at = VALUES(lease_expires_at),
			heartbeat_at = VALUES(heartbeat_at),
			granted_node = VALUES(granted_node)
	`, id, holder, now, now.Add(ttl), now, NodeID(ctx))
	if err != nil {
		return fmt.Errorf("upsert lease for %s: %w", id, err)
	}
	return nil
}

// GrantMissingLeaseInTx leases the live claim actor already holds on an issue
// when no lease row of actor's exists, and reports whether it did. A generic
// update that hands a claim over deletes the old holder's lease and grants none
// (bd-9hpgf), so the new holder's idempotent re-claim is where its lease
// starts. A lease actor already holds is left alone: only a heartbeat renews.
//
// It writes the lease row alone. The re-claim promises Changed false and no
// persisted mutation (issueops.Claimer), so unlike a heartbeat's re-arm it does
// not remint row_lock, and a release or handoff committing concurrently can
// leave this row behind. RenewLeaseInTx refuses and deletes such an orphan.
// After a handoff, the next holder's claim or heartbeat replaces it; until one
// of them runs, an expired orphan lets reclaim reopen the issue.
//
// The caller has verified the live claim in this transaction, and that the
// issue is not a wisp.
func GrantMissingLeaseInTx(ctx context.Context, tx DBTX, id, actor string, now time.Time) (bool, error) {
	var holder string
	err := tx.QueryRowContext(ctx, `SELECT holder FROM leases WHERE issue_id = ?`, id).Scan(&holder)
	switch {
	case err == nil && actorMatches(holder, actor):
		return false, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, fmt.Errorf("read lease for %s: %w", id, err)
	}
	if err := UpsertLeaseInTx(ctx, tx, id, actor, now, leaseTTL(ctx)); err != nil {
		return false, err
	}
	return true, nil
}

// DeleteLeaseInTx removes the lease row for an issue, if any. Call from every
// path that ends or transfers a claim (see the UpsertLeaseInTx invariant).
// Deleting a lease that does not exist is a no-op, so callers may invoke it
// unconditionally — including for wisp IDs, which never have lease rows.
func DeleteLeaseInTx(ctx context.Context, tx DBTX, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM leases WHERE issue_id = ?`, id); err != nil {
		return fmt.Errorf("delete lease for %s: %w", id, err)
	}
	return nil
}

// RestoreLeaseOnImportInTx reconciles an issue's lease row after an
// import/upsert wrote the issue row (protocol L1.2: lease fields round-trip
// the JSONL interchange, wy-urlct — bd-lrgn1 moved them from issues columns
// to the ephemeral leases table).
//
// Two duties, both keyed off the STORED row (the winner after any stale-guard
// merge), never the snapshot alone:
//
//   - restore: when the snapshot carried a lease and the stored row is a live
//     claim, upsert the lease row — but NEVER clobber a live (unexpired) local
//     lease with snapshot data. Leases are node-local; the local grant is
//     always more authoritative than a replicated timestamp.
//   - reconcile: when the accepted state ended or transferred the claim, drop
//     any now-orphaned local lease row so the UpsertLeaseInTx invariant
//     (lease row ⇔ live claim) holds.
//
// A restored lease keeps the granting replica the SNAPSHOT names
// (issue.LeaseGrantedNode), never this node — this is the one path that can
// materialize a foreign lease row locally, and mislabelling it as local is
// exactly the cross-replica reclaim hazard (wy-jpd3.7). A snapshot written by
// a pre-wy-jpd3.7 binary carries no node, which restores as "" (unknown) and
// therefore behaves exactly as it did before this change.
//
// Wisps are never leased; callers route them away before calling this.
func RestoreLeaseOnImportInTx(ctx context.Context, tx DBTX, issue *types.Issue, isNew bool) error {
	now := time.Now().UTC()

	if issue.LeaseExpiresAt != nil {
		var status, assignee string
		err := tx.QueryRowContext(ctx,
			"SELECT status, COALESCE(assignee, '') FROM issues WHERE id = ?", issue.ID,
		).Scan(&status, &assignee)
		if err != nil {
			return fmt.Errorf("read stored row for lease restore of %s: %w", issue.ID, err)
		}
		if status == string(types.StatusInProgress) && assignee != "" {
			grantedAt := now
			heartbeatAt := now
			if issue.HeartbeatAt != nil {
				grantedAt = *issue.HeartbeatAt
				heartbeatAt = *issue.HeartbeatAt
			}
			// Assignment order matters: lease_expires_at is the liveness
			// comparison column and ON DUPLICATE KEY UPDATE assignments are
			// evaluated in order, so it must be reassigned LAST.
			_, err := tx.ExecContext(ctx, `
				INSERT INTO leases (issue_id, holder, granted_at, lease_expires_at, heartbeat_at, granted_node)
				VALUES (?, ?, ?, ?, ?, ?)
				ON DUPLICATE KEY UPDATE
					holder = IF(leases.lease_expires_at >= ?, leases.holder, VALUES(holder)),
					granted_at = IF(leases.lease_expires_at >= ?, leases.granted_at, VALUES(granted_at)),
					heartbeat_at = IF(leases.lease_expires_at >= ?, leases.heartbeat_at, VALUES(heartbeat_at)),
					granted_node = IF(leases.lease_expires_at >= ?, leases.granted_node, VALUES(granted_node)),
					lease_expires_at = IF(leases.lease_expires_at >= ?, leases.lease_expires_at, VALUES(lease_expires_at))
			`, issue.ID, assignee, grantedAt, *issue.LeaseExpiresAt, heartbeatAt, issue.LeaseGrantedNode,
				now, now, now, now, now)
			if err != nil {
				return fmt.Errorf("restore lease for %s: %w", issue.ID, err)
			}
		}
	}

	// An upsert over an existing row may have ended or transferred the claim
	// (e.g. a newer snapshot closed the issue): drop a lease row that no
	// longer matches a live claim by its holder.
	//
	// This join is a SQL equality (i.assignee = leases.holder), not
	// actorMatches — a query predicate can't canonicalize across a join the
	// way Go code can, so a lease granted under one spelling of an identity
	// can be dropped here if the issue's stored assignee is later written
	// under a different, equivalent spelling (ga-v2k49). Bounded and
	// self-healing: HeartbeatIssueInTx's disambiguation fallback re-arms the
	// lease under the caller's current spelling on the next beat, so the gap
	// is one issue briefly in_progress with no lease row (visible to
	// stale/reclaim reads), never a stuck state.
	if !isNew {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM leases WHERE issue_id = ?
			  AND NOT EXISTS (
				SELECT 1 FROM issues i
				WHERE i.id = ? AND i.status = 'in_progress' AND i.assignee = leases.holder
			  )
		`, issue.ID, issue.ID)
		if err != nil {
			return fmt.Errorf("reconcile lease for %s: %w", issue.ID, err)
		}
	}
	return nil
}

// HeartbeatIssueInTx proves the lease owner is still alive: it pushes
// lease_expires_at forward by the TTL and stamps heartbeat_at = now on the
// issue's lease row. Only the current holder may heartbeat — a heartbeat from
// anyone else, or on an issue whose lease is gone (closed, unclaimed,
// reclaimed, or never leased — wisps), affects no rows and returns
// storage.ErrNotClaimable / ErrAlreadyClaimed so the caller learns its lease
// is gone.
//
// A refresh touches ONLY the leases table (ephemeral, dolt_ignored): a
// heartbeat mints no Dolt commit and no history, and deliberately does NOT
// stamp issues.updated_at — updated_at keeps its merge/LWW meaning and bd
// stale consults leases.heartbeat_at for in_progress rows instead (bd-lrgn1).
//
// A RE-ARM (a live claim with no lease row the caller holds, which the
// heartbeat grants) is the exception: it is recorded as a mutation (row_lock,
// updated_at, event, journal, version); see RenewLeaseInTx. A caller that runs
// this in a transaction must make the version-control commit
// LeaseRearmVersionCommit names when it re-arms.
//
// It is RenewLeaseInTx with the renewal's report dropped: the legacy
// HeartbeatIssue legs answer only whether the lease was refreshed.
func HeartbeatIssueInTx(ctx context.Context, tx DBTX, id, actor string) error {
	_, err := RenewLeaseInTx(ctx, tx, id, actor)
	return err
}

// LeaseRenewal reports one lease RenewLeaseInTx refreshed or re-armed. Both
// times are computed in Go from the same clock reading and TTL the statement
// binds, rounded to whole seconds as the lease columns round them on store,
// so they are what the lease row now holds.
type LeaseRenewal struct {
	HeartbeatAt time.Time
	ExpiresAt   time.Time
	// Rearmed is true only when the slow path CREATED the caller's lease row:
	// the caller held a live claim with no lease row for it (a hand-doled
	// claim), or the issue's lease row named a holder that is not the caller.
	// A refresh of the caller's own row is never a re-arm, even when it
	// changed no value (two heartbeats in one second).
	Rearmed bool
}

// LeaseRearmVersionCommit is the version-control commit a leg makes after a
// heartbeat: none for a refresh or a refusal (the leases table is
// dolt_ignored), and the release's staged set, issues and events, for a
// re-arm, which is recorded as a mutation. One helper for every leg so the
// message cannot drift.
func LeaseRearmVersionCommit(id string, rearmed bool) (ChangedTables, string) {
	if !rearmed {
		return nil, ""
	}
	tables := ChangedTables{}
	tables.Add("issues", "events")
	return tables, fmt.Sprintf("bd: re-arm lease %s", id)
}

// LeaseRenewalRefusal is the refusal RenewLeaseInTx answers when no lease row
// matched the caller and the slow path could not re-arm one. It carries the
// issue row the slow path read so a typed front door (ExecuteHeartbeatInTx)
// can classify the refusal without a second read, and it reads and unwraps as
// Err — the exact error HeartbeatIssueInTx has always returned — so the
// legacy legs' text and errors.Is behavior are unchanged.
type LeaseRenewalRefusal struct {
	IssueID string
	// Found is false when the issue row could not be read.
	Found bool
	// ReadErr is the error the issue-row read failed with when Found is false.
	ReadErr  error
	Wisp     bool
	Assignee string
	Status   string
	// Err is the wrapped refusal: storage.ErrAlreadyClaimed or
	// storage.ErrNotClaimable.
	Err error
	// OrphanDeleted is true when the refusal deleted a lease row the caller
	// held on an issue it no longer holds a live claim on (see
	// RenewLeaseInTx). The deletion is part of the refusing transaction: a
	// caller that wants it kept must COMMIT that transaction and report the
	// refusal afterwards (HeartbeatRefusalCommits).
	OrphanDeleted bool
}

func (e *LeaseRenewalRefusal) Error() string { return e.Err.Error() }

// Unwrap makes LeaseRenewalRefusal match the refusal it carries.
func (e *LeaseRenewalRefusal) Unwrap() error { return e.Err }

// LeaseRenewalRefusalCommits reports whether err is a RenewLeaseInTx refusal
// whose transaction a legacy HeartbeatIssue leg must COMMIT rather than roll
// back: one that read the issue row (Found), the only refusal that can carry a
// write, the orphaned lease row it deletes. A refusal whose issue read failed
// deletes nothing, and may follow a fast-path UPDATE that already extended an
// orphan row's expiry, so its transaction rolls back — the rule the role's
// HeartbeatRefusalCommits applies to the same refusal.
func LeaseRenewalRefusalCommits(err error) bool {
	var refused *LeaseRenewalRefusal
	return errors.As(err, &refused) && refused.Found
}

// RenewLeaseInTx is the body of HeartbeatIssueInTx, reporting the renewal:
// see that function for what it writes and, above all, what it must never
// write. Its SQL text is the heartbeat's own and must stay so: the Postgres
// dialect rewrites the one IF() in it keyed on its `update leases set`
// prefix.
//
//nolint:gosec // G201: table names come from WispTableRouting (hardcoded constants)
func RenewLeaseInTx(ctx context.Context, tx DBTX, id, actor string) (LeaseRenewal, error) {
	// THE BOUND CLOCK IS UNROUNDED; THE REPORTED ONE IS ROUNDED. The lease
	// columns are DATETIME (whole seconds), which round a sub-second value on
	// store, so the result reports now rounded to the second: exactly what
	// the row now holds. The binds stay unrounded on purpose: Dolt counts a
	// value-identical UPDATE as 0 rows affected even under CLIENT_FOUND_ROWS,
	// and binding the rounded value would make every same-second refresh look
	// like a miss and take the slow path (several extra reads on the hottest
	// write in the fleet).
	now := time.Now().UTC()
	reported := now.Round(time.Second)
	ttl := leaseTTL(ctx)
	// heartbeat.enabled=false (gastownhall/beads#7506): a disabled deployment
	// arms NO lease on claim (see ClaimIssueInTx), so there is nothing here to
	// refresh. Only the WRITES below are gated; every read still runs, because
	// the reads are what tell a caller the issue is gone or no longer theirs,
	// and the verb keeps that error contract either way.
	enabled := HeartbeatEnabled(ctx)
	// granted_node is backfilled, never overwritten: a lease row whose
	// provenance is unknown (granted before ignored migration 0016, or before
	// this replica was named) is being kept alive through THIS node's store,
	// which is the node that can enforce it. A row that already names a
	// replica keeps it — a heartbeat proves the holder is alive, not that the
	// lease moved. NodeID is "" unless an operator configured it, so on an
	// unnamed deployment this backfill writes '' over '' and changes nothing:
	// the fail-open default cannot be silently converted to fail-closed.
	//
	// THE TRAP THIS INVARIANT COSTS (wy-sp2l4 F4), reviewed and KEPT. A
	// heartbeat that affects 1 row is proof the holder is alive on THIS store,
	// yet a row positively naming another node keeps that name forever, so the
	// replica guard in ReclaimExpiredLeasesInTx declines it and only
	// `bd reclaim --any-replica` can ever recover it. Two states reach that:
	//
	//   (a) a replica RENAMED (node_id mini -> mini2) keeps heartbeating its
	//       own leases, which now read foreign forever;
	//   (b) a foreign lease materialized by RestoreLeaseOnImportInTx whose
	//       holder name also exists locally is kept alive here but stays
	//       labeled with the remote node.
	//
	// Re-homing on heartbeat would clear both — and the branch below already
	// says "heartbeat => this node grants it" (a heartbeat that matches no
	// lease row calls UpsertLeaseInTx, which stamps the local node). It is NOT
	// done on THIS path because the two are not the same claim: UpsertLeaseInTx
	// is MINTING a lease row through this store, while this UPDATE is refreshing
	// one whose provenance is already recorded. Re-homing here would mean a
	// heartbeat arriving at this store — including one whose only path here is
	// the JSONL import that materialized case (b) — silently reassigns
	// enforcement of a lease another replica granted, which is precisely the
	// robbery the guard exists to prevent (a remote view is stale by up to one
	// sync interval). Keeping it makes the failure mode LOUD and recoverable
	// (reportForeignSkips summarizes it every run; --any-replica reverts it)
	// rather than silent. The escape hatches are documented in
	// `bd reclaim --help` and docs/multi-agent/federation.md; the fix for (a)
	// is to reap on the old name, or `bd reclaim --any-replica --id <id>` /
	// `bd unclaim --force <id>` for a single stranded unit once that replica is
	// gone for good.
	//
	// SCOPE, precisely: the no-re-home invariant holds on every REFRESH — this
	// fast path and the slow path's in-place refresh of a row the caller
	// already holds (same second, or the same identity spelled differently,
	// ga-v2k49/ga-wzl83), which keeps granted_at and granted_node. Only a
	// RE-ARM re-homes: when the caller holds a live claim and no lease row the
	// caller holds exists, UpsertLeaseInTx mints one and stamps the LOCAL node.
	// RestoreLeaseOnImportInTx can relabel in the other direction (it takes
	// granted_node from the snapshot when the local row is expired); that is a
	// pre-existing path with its own rationale.
	//
	// THE LIVE-CLAIM PREDICATE. The fast path refreshes the caller's row only
	// while the issue is still in_progress under the caller (verbatim, the
	// holder predicate's own rule). "A lease row exists only while its claim
	// is live" is an invariant every claim-ending path maintains by deleting
	// the row, and the slow path's re-arm keeps it against a concurrent ender
	// by reminting row_lock (see below). The predicate is the second line: a
	// lease row orphaned any other way (a binary without that remint, a
	// hand-edited table) fails the fast path, and the slow path refuses AND
	// deletes it, instead of every later heartbeat refreshing it and answering
	// success for a claim that no longer exists. The `update leases set`
	// prefix and the one IF() the Postgres dialect rewrites are unchanged.
	//
	// THE COMPARISON IS VERBATIM (assignee = the holder as sent), deliberately,
	// as the holder predicate is: a holder whose lease row and assignee are
	// spelled differently (ga-v2k49's separator case) misses here on every
	// beat and takes the slow path, which judges under actorMatches and
	// refreshes the row in place. Correct, a few reads slower, and only for
	// that spelling mismatch; the common case pays one indexed count read.
	//
	// FOR A POSTGRES PORT: the refresh now READS the issues row. Under
	// SERIALIZABLE that is a read-write dependency on every concurrent write
	// to the same issue (the holder's own edits racing its heartbeat), so
	// expect more serialization failures on this statement, and keep it inside
	// the retrying write transaction.
	var rows int64
	if enabled {
		// THE STATEMENT'S TEXT IS BYTE-IDENTICAL EITHER WAY, deliberately: the
		// Postgres dialect keys its rewrite on this statement's `update leases
		// set` prefix, so the disabled path must not fork the text it matches.
		result, err := tx.ExecContext(ctx, `
		UPDATE leases SET lease_expires_at = ?, heartbeat_at = ?,
			granted_node = IF(COALESCE(granted_node, '') = '', ?, granted_node)
		WHERE issue_id = ? AND holder = ?
	`, now.Add(ttl), now, NodeID(ctx), id, actor)
		if err != nil {
			return LeaseRenewal{}, fmt.Errorf("failed to heartbeat issue: %w", err)
		}
		rows, err = result.RowsAffected()
		if err != nil {
			return LeaseRenewal{}, fmt.Errorf("failed to get rows affected: %w", err)
		}
	}
	if rows > 0 {
		// The live-claim check, in the same transaction as the UPDATE (so on
		// the same snapshot, and atomically with it: a refusal below commits
		// nothing the caller keeps but the orphan delete). It is a separate
		// read rather than an EXISTS in the UPDATE because Dolt reports a
		// value-identical UPDATE that carries a subquery as 0 rows affected
		// even under CLIENT_FOUND_ROWS, which would send every same-second
		// refresh down the slow path.
		var live int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM issues WHERE id = ? AND status = 'in_progress' AND assignee = ?`, id, actor,
		).Scan(&live); err != nil {
			return LeaseRenewal{}, fmt.Errorf("failed to heartbeat issue: %w", err)
		}
		if live == 0 {
			rows = 0 // an orphan or a spelling mismatch: the slow path decides
		}
	}
	if rows == 0 {
		// No lease row refreshed: the UPDATE matched none, or the heartbeat
		// machinery is off (heartbeat.enabled=false, gastownhall/beads#7506).
		// Disambiguate from the issue row: gone (closed/reopened/reclaimed),
		// not-found, owned by someone else, or a wisp (never leased).
		isWisp := IsActiveWispInTx(ctx, tx, id)
		issueTable, _, _, _ := WispTableRouting(isWisp)
		var assignee, status string
		qerr := tx.QueryRowContext(ctx,
			fmt.Sprintf("SELECT COALESCE(assignee, ''), status FROM %s WHERE id = ?", issueTable), id,
		).Scan(&assignee, &status)
		if qerr != nil {
			return LeaseRenewal{}, &LeaseRenewalRefusal{
				IssueID: id, ReadErr: qerr, Wisp: isWisp,
				Err: fmt.Errorf("%w: %s", storage.ErrNotClaimable, id),
			}
		}
		// A refusal deletes the caller's own lease row, if one survives on an
		// issue the caller no longer holds a live claim on: that row is an
		// orphan (the re-arm race above), and leaving it would keep a stale
		// lease on an issue that is open, closed or someone else's. The holder
		// fence keeps it to the caller's own row; a live holder's lease is
		// never touched. The fence is judged under actorMatches, as the
		// in-place refresh below judges it: a row held under another spelling
		// of the caller (ga-v2k49) is the caller's orphan too, so its holder
		// is read and bound back, the refresh's own lookup, on this cold path
		// only. The delete is judged in this transaction's snapshot, which is
		// the snapshot that just found no live claim for the caller.
		refused := func(err error) error {
			refusal := &LeaseRenewalRefusal{
				IssueID: id, Found: true, Wisp: isWisp, Assignee: assignee, Status: status, Err: err,
			}
			if isWisp {
				return refusal
			}
			var leaseHolder string
			lerr := tx.QueryRowContext(ctx, `SELECT holder FROM leases WHERE issue_id = ?`, id).Scan(&leaseHolder)
			switch {
			case errors.Is(lerr, sql.ErrNoRows):
				return refusal
			case lerr != nil:
				return fmt.Errorf("read lease for %s: %w", id, lerr)
			case !actorMatches(leaseHolder, actor):
				return refusal
			}
			res, derr := tx.ExecContext(ctx, `DELETE FROM leases WHERE issue_id = ? AND holder = ?`, id, leaseHolder)
			if derr != nil {
				return fmt.Errorf("delete orphaned lease for %s: %w", id, derr)
			}
			if n, nerr := res.RowsAffected(); nerr == nil && n > 0 {
				refusal.OrphanDeleted = true
			}
			return refusal
		}
		// Judged under actorMatches, not verbatim (ga-v2k49): the primary
		// UPDATE's own `holder = ?` predicate above stays a verbatim SQL
		// comparison deliberately — fixing it would mean pre-reading the
		// lease row on every heartbeat (the hottest write in the fleet, see
		// above) just to bind back its own holder value. A spelling
		// difference across layers (ga-wzl83) already makes that predicate
		// affect 0 rows and fall here; fixing the disambiguation instead
		// means the caller still self-heals correctly (its row is refreshed in
		// place below, under its current spelling) at the cost of the slow
		// path on a spelling mismatch, never on the byte-identical common case.
		if assignee != "" && !actorMatches(assignee, actor) {
			return LeaseRenewal{}, refused(fmt.Errorf("%w by %s", storage.ErrAlreadyClaimed, assignee))
		}
		if !isWisp && actorMatches(assignee, actor) && status == string(types.StatusInProgress) {
			if !enabled {
				// THE MACHINERY IS OFF AND THE CALLER IS A LIVE HOLDER — that is
				// the whole of a disabled heartbeat: nothing to refresh, and
				// deliberately nothing minted (UpsertLeaseInTx below is the one
				// write "disabled" forbids, and the in-place refresh above is
				// another lease write, so neither runs). This sits INSIDE the
				// holder test on purpose: the reads above have already resolved
				// the issue and judged the holder, so every other state
				// (missing, unassigned, closed, reclaimed, someone else's, a
				// wisp) fails exactly as it does with the machinery on, and a
				// worker whose unit died stops instead of looping on success
				// forever. A zero LeaseRenewal is reported rather than a
				// plausible-looking timestamp, because nothing was written for
				// the caller to read back.
				return LeaseRenewal{}, nil
			}
			// The caller genuinely holds the claim but has no lease row — e.g.
			// the claim was hand-doled through a generic update (which never
			// arms a lease, bd-9hpgf), the worker is now opting into lease
			// semantics, or (ga-v2k49) the existing lease row's holder is a
			// different spelling of the same identity (ga-wzl83) and the
			// primary UPDATE's verbatim predicate above missed it. A real
			// worker's heartbeat recovers under actor's current spelling: a
			// lease row the caller already holds is refreshed in place (its
			// holder rewritten to that spelling, which the next heartbeat's
			// UPDATE matches), and a missing one is re-armed. An ASSIGNEE
			// spelled differently from actor still fails the verbatim
			// live-claim check, so that holder takes this path on every beat.
			//
			// FIRST, is there a lease row for this issue the caller already
			// holds? Then this is a refresh the fast path missed without
			// anything being wrong: on embedded Dolt an UPDATE that changes no
			// value (a second heartbeat in the same second) reports 0 rows, and
			// a holder spelled differently from the assignee misses the
			// verbatim live-claim predicate. Refresh that row in place, keeping
			// its granted_at and granted_node (the fast path's no-re-home rule,
			// with the same backfill), and report no re-arm.
			var leaseHolder string
			lerr := tx.QueryRowContext(ctx, `SELECT holder FROM leases WHERE issue_id = ?`, id).Scan(&leaseHolder)
			switch {
			case lerr == nil && actorMatches(leaseHolder, actor):
				if _, err := tx.ExecContext(ctx, `
					UPDATE leases SET lease_expires_at = ?, heartbeat_at = ?, holder = ?,
						granted_node = IF(COALESCE(granted_node, '') = '', ?, granted_node)
					WHERE issue_id = ? AND holder = ?
				`, now.Add(ttl), now, actor, NodeID(ctx), id, leaseHolder); err != nil {
					return LeaseRenewal{}, fmt.Errorf("failed to heartbeat issue: %w", err)
				}
				return LeaseRenewal{HeartbeatAt: reported, ExpiresAt: reported.Add(ttl)}, nil
			case lerr != nil && !errors.Is(lerr, sql.ErrNoRows):
				return LeaseRenewal{}, fmt.Errorf("read lease for %s: %w", id, lerr)
			}
			// No lease row the caller holds: grant one. THIS IS A MUTATION,
			// recorded as every bead mutator records one: row_lock reminted,
			// updated_at stamped, a lease_rearmed event, a journal entry and a
			// version row (the legs then make the version-control commit and
			// fire the update hook, keyed on LeaseRenewal.Rearmed). Why the
			// remint is load-bearing: The live claim this branch acts on was read in
			// THIS transaction's snapshot, but a snapshot cannot see a release
			// or close committing concurrently, and a lease INSERT shares no
			// row with such an ender (its DELETE FROM leases matched nothing in
			// its own snapshot): Dolt would commit both and leave an orphaned
			// lease on an open or closed issue. Every claim-ending path
			// rewrites row_lock (the freshRowLock invariant), so reminting it
			// here makes the grant COLLIDE with any concurrent ender, and the
			// loser is replayed against the winner's state: either the ender
			// sees and deletes this lease, or this heartbeat sees the ended
			// claim and is refused. Concurrent re-arms collide with each other
			// the same way, so exactly one reports Rearmed.
			//
			// THE COST, accepted: a re-arm (a hand-doled claim's first
			// heartbeat, once) remints the holder's revision token, so a
			// guarded write composed before it fails once and re-reads. A
			// REFRESH never touches the issue row and records nothing.
			if _, err := tx.ExecContext(ctx, `UPDATE issues SET row_lock = ?, updated_at = ? WHERE id = ?`,
				freshRowLock(), now, id); err != nil {
				return LeaseRenewal{}, fmt.Errorf("remint row_lock for %s: %w", id, err)
			}
			if err := UpsertLeaseInTx(ctx, tx, id, actor, now, ttl); err != nil {
				return LeaseRenewal{}, err
			}
			if err := RecordFullEventInTable(ctx, tx, "events", id, types.EventLeaseRearmed, actor, "", actor); err != nil {
				return LeaseRenewal{}, fmt.Errorf("record lease re-arm event for %s: %w", id, err)
			}
			if err := RecordEventInTx(ctx, tx, EventUpdate, id, actor); err != nil {
				return LeaseRenewal{}, err
			}
			if err := RecordVersionInTx(ctx, tx, id, actor); err != nil {
				return LeaseRenewal{}, err
			}
			return LeaseRenewal{HeartbeatAt: reported, ExpiresAt: reported.Add(ttl), Rearmed: true}, nil
		}
		return LeaseRenewal{}, refused(fmt.Errorf("%w: %s status %s", storage.ErrNotClaimable, id, status))
	}
	// A REFRESH IS DELIBERATELY NOT JOURNALED — do not add an emit here (the
	// re-arm above is the one heartbeat path recorded as a mutation). A heartbeat is a
	// high-frequency lease keepalive: it writes only the clone-local `leases`
	// table (lease-liveness state), never a durable bead field. Journaling it
	// would put a full-snapshot write plus the shared seq-counter serialization
	// on the hottest write in the fleet, and a replay consumer gains nothing —
	// lease state lives on the working-set plane and expires on its own. Lease
	// RECLAIM is the opposite case and does journal: it clears assignee and
	// reverts status, which is durable bead state. The decision is pinned by
	// mutationEntryPoints' heartbeat note in journal_completeness_test.go.
	return LeaseRenewal{HeartbeatAt: reported, ExpiresAt: reported.Add(ttl)}, nil
}

// warnReplica writes a replica-guard audit line to STDERR (never stdout —
// bd reclaim --json owns stdout and a stray line there breaks every machine
// consumer), suppressed only by quiet mode.
func warnReplica(format string, args ...any) {
	if debug.IsQuiet() {
		return
	}
	fmt.Fprintf(os.Stderr, format, args...)
}

// Output bounds for the foreign-skip audit (wy-sp2l4). A foreign stale lease is
// by construction NEVER reclaimed, so this report is not a one-off: it repeats
// identically on every reclaim run, forever. The original shape — one stderr
// line per foreign ROW — meant a supervisor on a 1-minute timer against a
// federated store with N stranded remote leases printed N lines/minute
// indefinitely. So the default is ONE summary line per run, and the per-issue
// naming moved behind verbose (`bd -v` / BD_DEBUG), itself capped.
const (
	// foreignSkipNamedNodes is how many granting replicas the summary line
	// names before collapsing the rest into a count.
	foreignSkipNamedNodes = 3
	// foreignSkipDetailRows caps the verbose per-issue expansion; the tail is
	// collapsed into a count rather than printed.
	foreignSkipDetailRows = 20
)

// foreignSkipGroup is the stale-lease count the replica guard declined for one
// granting replica.
type foreignSkipGroup struct {
	node  string
	count int
}

// reportForeignSkips audits the stale leases the replica guard declined.
// Best-effort and never fatal: this is an audit courtesy on the reclaim path,
// not a correctness step, so a failed query is swallowed rather than allowed
// to abort a reclaim that is otherwise fine.
//
// Emits ONE summary line (see the bounds above); `bd -v` / BD_DEBUG=1 adds the
// per-issue detail. Under --quiet it does no work at all — warnReplica would
// discard every line it produced, so the queries are skipped too.
func reportForeignSkips(ctx context.Context, tx DBTX, cutoff time.Time, filter types.ReclaimFilter, localNode string) {
	if debug.IsQuiet() {
		return
	}
	groups, total := foreignSkipGroups(ctx, tx, cutoff, filter, localNode)
	if total == 0 {
		return
	}
	warnReplica("%s", formatForeignSkipSummary(groups, total, localNode))
	if !debug.Enabled() {
		return
	}
	reportForeignSkipDetail(ctx, tx, cutoff, filter, localNode, total)
}

// foreignSkipGroups counts the declined stale leases per granting replica,
// most-affected first, and returns their total.
//
// One row per granting REPLICA, not per stale lease: the row count is bounded
// by the deployment's topology (peers whose leases ever landed in this store
// via RestoreLeaseOnImportInTx), not by the amount of stranded work — which is
// exactly the unboundedness this replaced. A query error yields no groups and
// a zero total, so the caller stays silent.
func foreignSkipGroups(ctx context.Context, tx DBTX, cutoff time.Time, filter types.ReclaimFilter, localNode string) ([]foreignSkipGroup, int) {
	scopeSQL, scopeArgs := sqlbuild.ReclaimScopeSQL(filter, sqlbuild.IssuesFilterTables, "i")
	args := append([]any{cutoff, localNode}, scopeArgs...)
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(l.granted_node, ''), COUNT(*) FROM leases l
		JOIN issues i ON i.id = l.issue_id
		WHERE i.status = 'in_progress'
		  AND l.lease_expires_at < ?
		  AND COALESCE(l.granted_node, '') NOT IN ('', ?)
	`+scopeSQL+`
		GROUP BY COALESCE(l.granted_node, '')
		ORDER BY COUNT(*) DESC, COALESCE(l.granted_node, '')
	`, args...)
	if err != nil {
		return nil, 0
	}
	defer func() { _ = rows.Close() }()
	var groups []foreignSkipGroup
	total := 0
	for rows.Next() {
		var g foreignSkipGroup
		if err := rows.Scan(&g.node, &g.count); err != nil {
			return nil, 0
		}
		groups = append(groups, g)
		total += g.count
	}
	if err := rows.Err(); err != nil {
		return nil, 0
	}
	return groups, total
}

// formatForeignSkipSummary renders the one-line audit. Pure so its bounds are
// testable without a store: the named-replica list is capped at
// foreignSkipNamedNodes and the tail collapsed, so the line's length is set by
// the constant and not by the deployment.
func formatForeignSkipSummary(groups []foreignSkipGroup, total int, localNode string) string {
	named := groups
	rest := 0
	restCount := 0
	if len(named) > foreignSkipNamedNodes {
		named = groups[:foreignSkipNamedNodes]
		for _, g := range groups[foreignSkipNamedNodes:] {
			rest++
			restCount += g.count
		}
	}
	var b strings.Builder
	for i, g := range named {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%q (%d)", g.node, g.count)
	}
	if rest > 0 {
		fmt.Fprintf(&b, ", and %d more %s (%d)", rest, pluralWord(rest, "replica", "replicas"), restCount)
	}
	// --any-replica is named with --id: the bare form reverts EVERY foreign
	// stale lease, live peers included, which is the wrong lever for the
	// one-stranded-unit case an operator reading this line usually has.
	return fmt.Sprintf("reclaim: skipped %d stale %s granted by %s — %s, not this node (%q). "+
		"Reap %s on the granting replica, or pass --any-replica --id <id> if that replica is gone. "+
		"(bd -v lists up to %d of them.)\n",
		total, pluralWord(total, "lease", "leases"),
		pluralWord(len(groups), "another replica", "other replicas"), b.String(), localNode,
		pluralWord(total, "it", "them"), foreignSkipDetailRows)
}

// reportForeignSkipDetail names the declined leases one per line, capped at
// foreignSkipDetailRows with the tail collapsed into a count. total is the
// figure foreignSkipGroups already computed, so the tail is exact without a
// second counting pass.
func reportForeignSkipDetail(ctx context.Context, tx DBTX, cutoff time.Time, filter types.ReclaimFilter, localNode string, total int) {
	scopeSQL, scopeArgs := sqlbuild.ReclaimScopeSQL(filter, sqlbuild.IssuesFilterTables, "i")
	args := append([]any{cutoff, localNode}, scopeArgs...)
	args = append(args, foreignSkipDetailRows)
	rows, err := tx.QueryContext(ctx, `
		SELECT l.issue_id, COALESCE(l.granted_node, ''), COALESCE(i.assignee, '') FROM leases l
		JOIN issues i ON i.id = l.issue_id
		WHERE i.status = 'in_progress'
		  AND l.lease_expires_at < ?
		  AND COALESCE(l.granted_node, '') NOT IN ('', ?)
	`+scopeSQL+`
		ORDER BY l.issue_id
		LIMIT ?
	`, args...)
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()
	shown := 0
	for rows.Next() {
		var id, grantedNode, holder string
		if err := rows.Scan(&id, &grantedNode, &holder); err != nil {
			return
		}
		shown++
		warnReplica("reclaim:   %s (held by %s) — lease granted by replica %q, not this node (%q).\n",
			id, holder, grantedNode, localNode)
	}
	if err := rows.Err(); err != nil {
		return
	}
	if remaining := total - shown; remaining > 0 {
		warnReplica("reclaim:   ... and %d more.\n", remaining)
	}
}

// pluralWord picks between two spellings by count. (issueops already has a
// plural() for the "s"/"" case; this one carries whole words.)
func pluralWord(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// reclaimReplicaSQL returns the granting-replica predicate for the reclaim
// snapshot and the per-row DELETE, plus its args. Both sites must apply the
// SAME predicate: the DELETE re-checks by id, and skipping the guard there
// would let a foreign lease slip through on the re-check path.
//
// Empty when the guard is disarmed — either explicitly (filter.AnyReplica) or
// because this deployment cannot name itself (localNode == ""), where every
// comparison would be against "" and the guard would degenerate to "reclaim
// only unknown-provenance leases", stranding this node's own work.
func reclaimReplicaSQL(filter types.ReclaimFilter, localNode string) (string, []any) {
	if filter.AnyReplica || localNode == "" {
		return "", nil
	}
	// granted_node '' is unknown provenance and stays eligible (fail-open);
	// only a lease that positively names a different replica is protected.
	//
	// granted_node is deliberately UNQUALIFIED: the snapshot splices this into
	// a `leases l JOIN issues i` (where it resolves to l, since issues has no
	// such column) but the DELETE site splices it into a bare
	// `DELETE FROM leases`, which has no alias to qualify with. Adding a
	// leases-only column to `issues` would make the snapshot ambiguous — give
	// this an alias parameter then, and pass "" from the DELETE.
	return "\n\t\t  AND (COALESCE(granted_node, '') = '' OR granted_node = ?)", []any{localNode}
}

// ReclaimExpiredLeasesInTx reverts in_progress issues whose lease has gone stale
// back to ready: the lease row is deleted, then status → open, assignee cleared,
// started_at cleared, and a fresh row_lock so the reclaim conflicts with a
// racing close/update on the same issues row (see freshRowLock). An issue is
// stale when its lease row's lease_expires_at is strictly before cutoff.
// Callers pass cutoff = now - graceWindow (the supervisor uses graceWindow =
// 2×TTL) so only leases that expired a safe margin ago — i.e. workers that are
// almost certainly dead — are reclaimed.
//
// Leases are node-local (the leases table is dolt_ignored and does not
// replicate), so a reclaim can only recover claims granted through this node —
// which is the only place the lease was ever enforceable anyway.
//
// REPLICA GUARD (wy-jpd3.7). "Through this node" is now enforced, not merely
// implied by the transport. The one path that can materialize a foreign lease
// row locally is RestoreLeaseOnImportInTx (lease fields round-trip the JSONL
// interchange), and a lease imported from another replica carries a liveness
// view that is stale by up to one sync interval — reverting on it can rob a
// worker that is very much alive over there. So a lease whose granted_node
// POSITIVELY names another replica is skipped, and only an explicit
// filter.AnyReplica (bd reclaim --any-replica) reverts it.
//
// The guard is OPT-IN and deliberately fail-open. An empty granted_node (a lease
// row predating ignored migration 0016, or the default state of any
// deployment that has not set config.NodeID()) is treated as local, so an
// upgrade can never strand a stale lease the reaper could previously recover,
// and a single-store deployment — including many hosts sharing one dolt
// sql-server, where there is no sync interval to defend against — keeps
// exactly its old behavior. See config.NodeID for why there is no hostname
// fallback. The invariant the guard cannot enforce, and that every federated
// deployment still owes:
//
//	grace window > sync interval  (and TTL > sync interval)
//
// A TTL or grace shorter than the cadence at which replicas exchange state is
// meaningless across the bridge — the remote view is stale by a full interval
// by construction, so a reaper on the far side decides on liveness data older
// than the lease it is judging. bd reclaim's default grace is 2× the lease
// TTL; raise the TTL (or the grace) above the sync interval, not the other way
// round.
//
// Reclaim only ever touches the permanent issues table: wisps are ephemeral and
// are never leased work. Returns the issues it reverted (id + the owner it took
// the lease from) so the caller can log/emit recovery events. The caller owns
// Dolt versioning.
//
// This is the one place a reclaimed row's revision token is minted: the row's
// freshRowLock() value is captured off the revert UPDATE and published on
// each types.ReclaimedLease as types.RevisionToken(newLock), the same
// encoding IssueDetails.Revision uses.
//
// filter narrows which stale leases are eligible (see types.ReclaimFilter); the
// zero filter keeps the historical global behavior. Scoping is applied to the
// snapshot SELECT only — the per-row DELETE/UPDATE re-checks staleness by id,
// and the ids it re-checks all came from the already-scoped snapshot, so a
// label removed mid-reclaim cannot smuggle an out-of-scope issue into the
// revert.
func ReclaimExpiredLeasesInTx(ctx context.Context, tx DBTX, cutoff time.Time, filter types.ReclaimFilter, actor string) ([]types.ReclaimedLease, error) {
	return reclaimExpiredLeasesInTx(ctx, tx, cutoff, filter, actor, false)
}

// previewExpiredLeasesInTx answers what ReclaimExpiredLeasesInTx would revert
// for the same cutoff and filter, and changes nothing. It is the dry-run
// sibling ExecuteReclaimInTx calls for a request with DryRun set: the same
// scoped snapshot SELECT, the same replica guard and the same foreign-replica
// skip summary, then it stops. No lease row is deleted, no issue is updated,
// and no event, journal row or version row is recorded, so the rows it returns
// carry no Revision.
func previewExpiredLeasesInTx(ctx context.Context, tx DBTX, cutoff time.Time, filter types.ReclaimFilter) ([]types.ReclaimedLease, error) {
	return reclaimExpiredLeasesInTx(ctx, tx, cutoff, filter, "", true)
}

// reclaimExpiredLeasesInTx is the one body behind both. dryRun stops it after
// the snapshot and the skip summary, which are the only reads it makes.
func reclaimExpiredLeasesInTx(ctx context.Context, tx DBTX, cutoff time.Time, filter types.ReclaimFilter, actor string, dryRun bool) ([]types.ReclaimedLease, error) {
	// heartbeat.enabled=false (gastownhall/beads#7506): no lease is armed, so
	// there is nothing stale to reap. Return the empty result rather than
	// erroring so `bd reclaim` on a supervisor timer exits 0 with "No stale
	// leases to reclaim". A deployment that flips the flag off mid-flight
	// leaves any previously armed lease un-reaped BY DESIGN; bd unclaim
	// --force is the manual escape hatch for those rows. This sits ahead of the
	// snapshot, so a --dry-run preview reports nothing too: with the machinery
	// off a real sweep would revert nothing, and the preview must match it.
	if !HeartbeatEnabled(ctx) {
		return nil, nil
	}
	// Snapshot the stale set first so we can report exactly which issues we
	// reverted and record per-issue recovery events. The DELETE below repeats
	// the expiry predicate, so an issue that a concurrent heartbeat rescued
	// between the SELECT and the DELETE is simply skipped (0 rows) — it never
	// appears as reclaimed.
	scopeSQL, scopeArgs := sqlbuild.ReclaimScopeSQL(filter, sqlbuild.IssuesFilterTables, "i")
	localNode := NodeID(ctx)
	replicaSQL, replicaArgs := reclaimReplicaSQL(filter, localNode)
	args := append([]any{cutoff}, replicaArgs...)
	args = append(args, scopeArgs...)
	rows, err := tx.QueryContext(ctx, `
		SELECT l.issue_id, COALESCE(i.assignee, ''), COALESCE(l.granted_node, '') FROM leases l
		JOIN issues i ON i.id = l.issue_id
		WHERE i.status = 'in_progress'
		  AND l.lease_expires_at < ?
	`+replicaSQL+scopeSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("scan for stale leases: %w", err)
	}
	var stale []types.ReclaimedLease
	// Provenance of each snapshot row, parallel to stale, for the
	// --any-replica audit line below. Kept beside the slice rather than on
	// types.ReclaimedLease: it is a reclaim-time diagnostic, not part of the
	// recovery record every backend returns to callers.
	staleNodes := map[string]string{}
	for rows.Next() {
		var r types.ReclaimedLease
		var grantedNode string
		if err := rows.Scan(&r.ID, &r.PreviousOwner, &grantedNode); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan stale lease row: %w", err)
		}
		staleNodes[r.ID] = grantedNode
		stale = append(stale, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate stale leases: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close stale lease rows: %w", err)
	}
	// Audit the other side of the guard: a stale lease this reaper declined
	// because another replica granted it. Silence here would look identical to
	// "nothing to recover" while a genuinely dead remote worker's unit sits
	// in_progress forever, so name it (the operator's remedy is to reap on the
	// granting replica, or --any-replica once that replica is gone for good).
	if replicaSQL != "" {
		reportForeignSkips(ctx, tx, cutoff, filter, localNode)
	}

	if len(stale) == 0 {
		return nil, nil
	}
	if dryRun {
		// The snapshot is the preview: every write below is what a real sweep
		// adds to it, and none of them may run here.
		return stale, nil
	}

	var reclaimed []types.ReclaimedLease
	for _, r := range stale {
		// Re-check the expiry inside the DELETE so a heartbeat that landed
		// after the snapshot (pushing lease_expires_at back into the future)
		// cannot be clobbered: heartbeat and reclaim contend on this same lease
		// row, so one of a racing pair is forced to retry, and a winning
		// rescuer's pushed-out expiry makes this DELETE match nothing.
		delArgs := append([]any{r.ID, cutoff}, replicaArgs...)
		res, err := tx.ExecContext(ctx, `
			DELETE FROM leases WHERE issue_id = ? AND lease_expires_at < ?
		`+replicaSQL, delArgs...)
		if err != nil {
			return nil, fmt.Errorf("reclaim %s: %w", r.ID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("reclaim %s rows affected: %w", r.ID, err)
		}
		if n == 0 {
			continue // rescued by a concurrent heartbeat — leave it be
		}
		// Revert the issue itself. status is re-checked so a row that stopped
		// being in_progress under us (closed) is left alone; row_lock makes a
		// concurrent close/update conflict at commit time rather than
		// cell-merge with this write.
		newLock := freshRowLock()
		res, err = tx.ExecContext(ctx, `
			UPDATE issues
			SET status = 'open', assignee = NULL, started_at = NULL,
			    updated_at = ?, row_lock = ?
			WHERE id = ? AND status = 'in_progress'
		`, time.Now().UTC(), newLock, r.ID)
		if err != nil {
			return nil, fmt.Errorf("reclaim %s: %w", r.ID, err)
		}
		n, err = res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("reclaim %s rows affected: %w", r.ID, err)
		}
		if n == 0 {
			continue // no longer in_progress — its lease row was stale anyway
		}
		r.Revision = types.RevisionToken(newLock)
		if err := RecordFullEventInTable(ctx, tx, "events", r.ID, types.EventLeaseReclaimed, actor,
			r.PreviousOwner, ""); err != nil {
			return nil, fmt.Errorf("record reclaim event for %s: %w", r.ID, err)
		}
		// Journal the lease reclaim as an update (assignee cleared, status
		// reverted to open) so a replayer sees the claim released. Emitted past
		// both re-checks, so only reverts that actually happened are recorded.
		if err := RecordEventInTx(ctx, tx, EventUpdate, r.ID, actor); err != nil {
			return nil, err
		}
		// The revert rewrote assignee, status and started_at — durable state —
		// so the reclaimed issue gets a version row beside its journal entry,
		// past the same two re-checks.
		if err := RecordVersionInTx(ctx, tx, r.ID, actor); err != nil {
			return nil, err
		}
		// Logged HERE, past both re-checks, so the audit trail records reverts
		// that actually happened: a heartbeat landing after the snapshot makes
		// the DELETE match nothing, and a "reverting X" line printed up there
		// would be a lie the operator has no way to catch.
		// localNode "" is skipped, not printed as `not this node ("")`: on an
		// unnamed deployment the guard was never armed, so there is no
		// override to audit — every lease was already eligible.
		if node := staleNodes[r.ID]; filter.AnyReplica && localNode != "" && node != "" && node != localNode {
			warnReplica("reclaim: --any-replica reverted %s (held by %s) — lease was granted by replica %q, not this node (%q)\n",
				r.ID, r.PreviousOwner, node, localNode)
		}
		reclaimed = append(reclaimed, r)
	}
	return reclaimed, nil
}
