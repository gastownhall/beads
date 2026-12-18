// Package storage provides shared types for issue storage.
//
// The concrete storage implementation lives in the dolt sub-package.
// This package holds interface and value types that are referenced by
// both the dolt implementation and its consumers (cmd/bd, etc.).
package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
	"github.com/steveyegge/beads/journalops"
	"github.com/steveyegge/beads/memoryops"
)

// The guarded issue-operation error vocabulary is declared and documented by
// the public contract package, github.com/steveyegge/beads/issueops. These are
// the same values, so every storage.ErrX reference and every errors.Is site
// keeps matching the identical error.
var (
	ErrAlreadyClaimed    = issueops.ErrAlreadyClaimed
	ErrNotClaimable      = issueops.ErrNotClaimable
	ErrAssigneeMismatch  = issueops.ErrAssigneeMismatch
	ErrNotFound          = issueops.ErrNotFound
	ErrValidation        = issueops.ErrValidation
	ErrNotInitialized    = issueops.ErrNotInitialized
	ErrPrefixMismatch    = issueops.ErrPrefixMismatch
	ErrCloseBlocked      = issueops.ErrCloseBlocked
	ErrClaimBlocked      = issueops.ErrClaimBlocked
	ErrCloseOpenChildren = issueops.ErrCloseOpenChildren
	ErrAlreadyExists     = issueops.ErrAlreadyExists
	// ErrIdempotencyExpired matches a create refused because a retaining
	// retention sweep retired its id (issueops.IdempotencyExpiredError).
	ErrIdempotencyExpired = issueops.ErrIdempotencyExpired
	ErrAlreadyIdentified  = issueops.ErrAlreadyIdentified
	ErrVersionMismatch    = issueops.ErrVersionMismatch
	ErrStatusMismatch     = issueops.ErrStatusMismatch
	ErrNotesOverwrite     = issueops.ErrNotesOverwrite
)

// CloseOpenChildrenError reports the issue and open-child count that refused a
// guarded close. See issueops.CloseOpenChildrenError.
type CloseOpenChildrenError = issueops.CloseOpenChildrenError

// VersionMismatchError reports the expected and current row versions that
// refused a guarded write. See issueops.VersionMismatchError.
type VersionMismatchError = issueops.VersionMismatchError

// ErrNotOwner is returned when an actor tries to unclaim an issue that is claimed
// by a different actor. Releasing another actor's claim requires the force
// escape hatch (bd unclaim --force), reserved for admin/reaper use.
//
// It is an ALIAS of issueops.ErrNotOwner, which now declares it: a refusal the
// public Releaser role raises has to be classifiable by a caller that cannot
// import this package. The identity is preserved, so every errors.Is site in
// the tree keeps matching the same value.
var ErrNotOwner = issueops.ErrNotOwner

// ErrCommitIndeterminate marks a write error whose durable outcome may be
// unknown. Such errors must not be replayed because the write may already have
// landed; retry layers must check this sentinel before classifying a wrapped
// cause as transient.
var ErrCommitIndeterminate = errors.New("write commit result indeterminate")

// ClaimedByFragment and NotClaimableStatusFragment are the exact message
// fragments a claim refusal puts after the sentinel to carry the conflicting
// assignee/status: ErrAlreadyClaimed reads "<sentinel> by <assignee>" and
// ErrNotClaimable reads "<sentinel>: status <status>". They are the single
// source of truth for that format so producer and consumer
// (beads.ParseClaimConflict) cannot drift: the consumer reconstructs its marker
// as ErrAlreadyClaimed.Error()+ClaimedByFragment rather than hardcoding the
// literal.
//
// The producers are the two claim bodies —
// internal/storage/issueops.ClaimIssueInTx and
// internal/storage/domain.issueUseCaseImpl.claim — which compose the message
// before wrapping it in an issueops.ClaimConflictError. That type's Error() is
// a PASSTHROUGH, so the fragments must be in the wrapped error; a caller
// reading the type's FIELDS needs none of this. These stay for the parser, and
// the conformance suite's RunClaimRefusalMessagesCarryTheirFragments plus the
// root-package ParseClaimConflict tests are the tripwires that producer and
// consumer still agree character for character.
//
// One refusal deliberately omits the " by <assignee>" tail: an OPEN issue held
// by someone else answers with holder-steering copy instead (wy-yuclk), so its
// assignee is recovered from the typed field rather than the prose.
const (
	ClaimedByFragment          = " by "
	NotClaimableStatusFragment = ": status "
)

// ClaimHolderSteeringRefusal composes the refusal an OPEN issue held by
// someone else answers with - the copy that steers a losing claimant toward
// the holder rather than at a release command (wy-yuclk: refusal copy naming
// one gets pattern-matched by batch agents into an unclaim+claim steamroller
// of live claims, so NEITHER variant names a command). It deliberately omits
// the parseable " by <assignee>" tail, so beads.ParseClaimConflict recovers
// the holder from the ClaimConflictError field, never the prose (bd-at6rc).
//
// Both claim bodies produce this refusal through THIS function -
// issueops.ClaimIssueInTx (passing its ctx-resolved gate) and
// domain.issueUseCaseImpl.claim (passing the configuration gate) - so the
// twins cannot drift. The two variants report the state truthfully:
//
//   - heartbeat enabled: the claim carries a lease, so an abandoned holder's
//     claim goes stale and bd reclaim reverts it;
//   - heartbeat disabled (heartbeat.enabled=false, gastownhall/beads#7506):
//     no lease is armed, so promising lease expiry would be a lie - the copy
//     names the flag and says the claim is never recovered automatically.
func ClaimHolderSteeringRefusal(assignee string, heartbeatEnabled bool) error {
	if heartbeatEnabled {
		return fmt.Errorf("%w: already assigned to %q — coordinate with the holder; if their claim is abandoned (crashed agent), lease expiry will surface it for bd reclaim", ErrAlreadyClaimed, assignee)
	}
	return fmt.Errorf("%w: already assigned to %q — coordinate with the holder; this deployment runs with heartbeat.enabled=false, so the claim carries no lease and an abandoned holder’s claim is never recovered automatically", ErrAlreadyClaimed, assignee)
}

// ErrCredentialKeyMismatch is returned when a stored federation peer's password
// cannot be decrypted with the local credential key. federation_peers rows
// travel with the database, but the key file is machine-local and gitignored,
// so a database pulled from another machine carries peer passwords this
// machine's key cannot read. Callers errors.Is it to tell that local key
// problem apart from an unreachable peer.
var ErrCredentialKeyMismatch = errors.New("stored peer credentials cannot be decrypted with this machine's credential key")

// CredentialKeyMismatchError wraps a federation password decrypt failure with
// the ErrCredentialKeyMismatch sentinel, the machine-local nature of keyFile,
// and the command that re-stores the password on this machine. Both backends
// (dolt, embeddeddolt) call it with their own credentialKeyFile so the operator
// reads one wording whichever store answered.
//
// The machine-local key is context, not an asserted cause: an AES-GCM open also
// fails on a tampered or truncated blob and on a row still encrypted under the
// pre-migration legacy key. Re-adding the peer is the fix in every one of those
// cases, so the remediation holds even where the parenthetical does not.
//
// cause stays wrapped, so the raw cipher error remains readable and both the
// sentinel and cause are reachable through errors.Is / errors.As.
func CredentialKeyMismatchError(keyFile string, cause error) error {
	return fmt.Errorf("%w (the key file %s is machine-local and does not replicate with the database); re-run 'bd federation add-peer <name> <url> --user <user>' on this machine: %w",
		ErrCredentialKeyMismatch, keyFile, cause)
}

// CommentPageCursor is the resume position for a keyset page of an issue's
// comments: the (created_at, id) of the last comment already returned. The zero
// value starts a walk from the beginning of the thread.
//
// It lives in the storage package (rather than issueops) because issueops
// imports storage — the reverse would be an import cycle — so the shared cursor
// type is defined here and referenced from the issueops query layer.
type CommentPageCursor struct {
	CreatedAt time.Time
	ID        string
}

// Storage is the interface satisfied by *dolt.DoltStore.
// Consumers depend on this interface rather than on the concrete type so that
// alternative implementations (mocks, proxies, etc.) can be substituted.
//
// External implementers note: this contract includes the optimistic-concurrency
// helper UpdateIssueChecked and the atomic MergeMetadata method as required
// members. Adding a required method is a breaking change for out-of-tree
// implementations; such additions are called out in CHANGELOG.md and the
// examples/library-usage guide so implementers have a migration path.
type Storage interface {
	// IssueLifecycle returns the guarded issue-lifecycle surface for this
	// store. Every decorator in a store's chain answers for itself and layers
	// its own behavior onto the inner result, so the returned Lifecycle carries
	// the same hook and telemetry layers the store itself carries.
	//
	// A capability the lifecycle role does not cover gets its own role
	// interface and its own accessor here; it does not get appended to
	// issueops.Lifecycle.
	IssueLifecycle() (issueops.Lifecycle, error)

	// IssueReader returns the guarded issue-query surface for this store: the
	// read counterpart of IssueLifecycle, and its own role rather than four
	// more methods on that one. Like the lifecycle accessor, every decorator
	// in a store's chain answers for itself, so the returned Reader carries the
	// same layers the store itself carries.
	//
	// Reads fire no hooks, so the hook decorator's answer is its inner store's
	// unchanged. The accessor exists on it anyway: a seam a caller has to
	// reason about decorator-by-decorator is not a seam.
	IssueReader() (issueops.Reader, error)

	// IssueClaimer returns the guarded atomic-claim surface for this store:
	// its own role beside IssueLifecycle and IssueReader rather than a fifth
	// verb on the lifecycle. Like the other two accessors, every decorator in
	// a store's chain answers for itself and layers its own behavior onto the
	// inner result.
	IssueClaimer() (issueops.Claimer, error)

	// ReadyClaimer returns the guarded take-ready-work surface for this store.
	// It is its own role rather than a fifth verb on IssueLifecycle because
	// the caller names a question and the implementation picks the answer, so
	// selection is part of the operation and not a patch. Like the other
	// accessors, every decorator in a store's chain answers for itself.
	ReadyClaimer() (issueops.ReadyClaimer, error)

	// BatchCloser returns the guarded close-many surface for this store: the
	// role whose REQUEST is the transaction boundary, so N closes land as one
	// durable act instead of N. It is its own role rather than a Close
	// overload because a batch reports per-item outcomes that a single close
	// has nowhere to put.
	BatchCloser() (issueops.BatchCloser, error)

	// BatchCreator returns the guarded create-many surface for this store: the
	// other role whose REQUEST is the transaction boundary. It is its own role
	// rather than a Create overload because a batch is ALL OR NOTHING where a
	// batch close keeps its survivors.
	BatchCreator() (issueops.BatchCreator, error)

	// DependencyEditor returns the guarded dependency-edge surface for this
	// store. It is its own role rather than more IssueLifecycle verbs because
	// an edge has two endpoints and every refusal it raises is a statement
	// about the graph they sit in, which a patch has nowhere to put.
	DependencyEditor() (issueops.DependencyEditor, error)

	// Commenter returns the guarded add-comment surface for this store. It is
	// its own role because a comment appends to a thread the issue owns and
	// changes no field of the issue, so an IssuePatch has nothing to carry.
	Commenter() (issueops.Commenter, error)

	// Counter returns the guarded issue-count surface for this store. It is
	// its own role rather than a fourth IssueReader method because a count is
	// a NUMBER about a set where the reader answers with pages of issues:
	// there is no order, no page and no cursor in the question.
	//
	// Reads fire no hooks, as for IssueReader.
	Counter() (issueops.Counter, error)

	// StatsReporter returns the guarded summary-statistics surface for this
	// store — `bd status` and its `bd stats` alias. Its own role rather than a
	// sixth Counter dimension because its numbers are dependency-aware.
	StatsReporter() (issueops.StatsReporter, error)

	// IssueRelations returns the guarded neighbor-query surface for this
	// store: the read counterpart of DependencyEditor. It is its own role
	// rather than a fourth IssueReader method because it answers a question
	// about EDGES — anchored on one issue, directed, and carrying the edge
	// type — where the reader answers with pages of issues.
	//
	// Reads fire no hooks, so the hook decorator's answer is its inner store's
	// unchanged, as it is for IssueReader.
	IssueRelations() (issueops.Relations, error)

	// WorkspaceConfig returns the guarded workspace-settings surface for this
	// store: the durable key-value plane `bd config` reads and writes. It is
	// its own role rather than more verbs elsewhere because it answers about
	// the WORKSPACE rather than about an issue, and because a write here can
	// re-project a value into a normalized lookup table.
	WorkspaceConfig() (issueops.WorkspaceConfig, error)

	// Memories returns the guarded persistent-memory surface for this store:
	// the keyed notes `bd remember`, `bd recall`, `bd forget` and `bd memories`
	// work with, and that `bd prime` injects.
	//
	// IT IS NOT MORE WorkspaceConfig VERBS, and the rule forbidding that is the
	// least of the reasons. Memories ride in the config table but they are user
	// data in a reserved namespace, they are their own MERGE CLASS — a config
	// conflict auto-resolves with --theirs only when every conflicted key is a
	// memory — they have their own validation vocabulary (content, derived
	// keys) and they have a found/not-found user contract the settings plane
	// deliberately does not have. A settings enumeration that carried them
	// would be answering a different question in the same list.
	//
	// Its hook decorator recurses UNWRAPPED for the vocabulary reason Sweeper's
	// does: remembering is a write, but the hook vocabulary is on_create,
	// on_update and on_close and each hands a script an ISSUE. See
	// hook_memories.go.
	Memories() (memoryops.Memories, error)

	// VersionReconciler returns the clone-local version markers for this store:
	// the dolt-ignored pair recording which bd binary last opened this
	// workspace and the highest one that ever has. It is its own role rather
	// than two more keys on WorkspaceConfig because settings are durable and
	// travel with the database while these two are deliberately per-clone.
	VersionReconciler() (issueops.VersionReconciler, error)

	// CycleDetector returns the guarded cycle-report surface for this store: its
	// own role because it is asked of the WHOLE graph and answers with paths,
	// where every Relations request names one anchor and answers with that
	// anchor's neighbors. Reads fire no hooks, as for IssueReader.
	CycleDetector() (issueops.CycleDetector, error)
	// EdgeReader returns the guarded stored-edge surface for this store: raw
	// dependency rows for many anchors at once, keyed by source, with a
	// per-anchor miss. Its own role rather than a second IssueRelations method,
	// which is single-anchor, answers with hydrated issues, and refuses a
	// missing anchor outright. Reads fire no hooks, as for IssueReader.
	EdgeReader() (issueops.EdgeReader, error)
	// BlockingAnnotator returns the guarded blocking-decoration surface for this
	// store: the open blockers, the issues blocked and the parent of a page of
	// ids, which is what a listing prints beside each row. Its own role rather
	// than a second EdgeReader method because that one answers with STORED ROWS
	// where this one answers a DERIVED summary of two edge types with closed
	// blockers dropped. Reads fire no hooks, as for IssueReader.
	BlockingAnnotator() (issueops.BlockingAnnotator, error)
	// TreeWalker returns the guarded dependency-tree surface for this store: the
	// recursive walk from ONE root that `bd dep tree` renders. Its own role
	// rather than a mode of IssueRelations or EdgeReader because a recursive
	// walk has a depth, a cycle policy and a node shape of its own. Reads fire
	// no hooks, as for IssueReader.
	TreeWalker() (issueops.TreeWalker, error)
	// GraphCounter returns the guarded edge-count surface for this store: how
	// many dependency edges each of several anchors has, in one named
	// direction, spanning both dependency planes. Its own role rather than a
	// third Counter method (that one's predicate is a filter over the issues
	// table and says nothing about an edge) and rather than a counted
	// EdgeReader (that one answers with the stored ROWS, outbound only). Reads
	// fire no hooks, as for IssueReader.
	GraphCounter() (issueops.GraphCounter, error)
	// BatchGetter returns the guarded batch-read surface for this store: many
	// issues by id, hydrated, in ONE snapshot. Its own role rather than a mode
	// of IssueReader because a miss here is a RESULT FIELD (Missing) and not
	// ErrNotFound — a batch GET is a set read, not a precondition on every
	// member succeeding. Reads fire no hooks, as for IssueReader.
	BatchGetter() (issueops.BatchGetter, error)
	// ReadyCounter returns the guarded ready-count surface for this store: the
	// size of the ready set, which is the number `bd ready`'s pagination
	// publishes and which no other role answers. Counter's predicate is a
	// filter over one table where the ready predicate is blocker-aware.
	//
	// Reads fire no hooks, as for IssueReader.
	ReadyCounter() (issueops.ReadyCounter, error)
	// Querier returns the guarded boolean-query surface for this store: `bd
	// query`'s expression language, which has OR, NOT and parentheses. Its own
	// role rather than a mode of IssueReader because a ListRequest is a
	// CONJUNCTION and expresses no disjunction. Reads fire no hooks, as for
	// IssueReader.
	Querier() (issueops.Querier, error)
	// Sweeper returns the guarded bulk-clearance surface for this store —
	// `bd purge` and `bd prune`, which are one capability over two disjoint
	// tiers rather than two. Its own role because it describes a SET and then
	// acts on it: no Lifecycle patch names a set, and composing a count with a
	// delete would reopen the window this role exists to close.
	//
	// It is the one WRITE role whose hook decorator recurses UNWRAPPED: there
	// is no on_delete hook to fire (internal/hooks publishes create, update
	// and close), and the rows a sweep would name it with are gone. See
	// hook_sweeper.go.
	Sweeper() (issueops.Sweeper, error)
	// Deleter returns the named-row erasure surface for this store —
	// `bd delete`. Its own role rather than a Sweeper mode because Sweeper
	// erases a set the caller DESCRIBED and this one erases rows the caller
	// NAMED: a named row with a dependent the request did not name is refused
	// unless the caller says cascade or force.
	//
	// Its hook decorator recurses UNWRAPPED for the same reason Sweeper's
	// does: there is no on_delete hook to fire and the rows are gone. See
	// hook_deleter.go.
	Deleter() (issueops.Deleter, error)
	// Bootstrapper returns the guarded identity-seeding surface for this store:
	// the one-time write that turns a database bd can connect to into a
	// workspace bd can use. It is its own role rather than more keys on
	// WorkspaceConfig because it REFUSES an already-identified substrate, which
	// is a guard no settings write has anywhere to express.
	//
	// Its hook decorator recurses unwrapped for the vocabulary reason Sweeper's
	// does: a bootstrap names no issue, and on a workspace this new the hooks
	// are not installed yet. See hook_bootstrapper.go.
	Bootstrapper() (issueops.Bootstrapper, error)
	// InitVerifier returns the guarded identity-read surface for this store: the
	// prefix and project id `bd init` adopts, reconciles against, or refuses to
	// invent. It is NOT Bootstrapper's read half: bd reads this identity on
	// paths where it is forbidden to write one — a bts-provisioned team
	// database, a gateway whose credential may be read-only — and a caller that
	// must not write must not be handed the writer.
	//
	// Reads fire no hooks, as for IssueReader.
	InitVerifier() (issueops.InitVerifier, error)
	// MetadataCAS returns the conditional single-key metadata write for this
	// store: set metadata[key] only if it currently holds the value the caller
	// expected. It is its own role rather than another Lifecycle guard because
	// Lifecycle's ExpectedVersion/Assignee/Status gate an ordinary edit on the
	// row's LIFECYCLE, and coordination state that is not a claim lives on keys
	// the caller invented, which no lifecycle guard can name.
	//
	// It is a WRITE role and its hook decorator WRAPS: a swap that lands is an
	// update to an issue, which is a hook the vocabulary publishes. See
	// hook_metadata_cas.go.
	MetadataCAS() (issueops.MetadataCAS, error)
	// BatchApplier returns the guarded apply-many surface for this store:
	// a HETEROGENEOUS list of creates, updates, closes and edges applied in
	// declaration order as one durable act. It is its own role rather than a
	// fifth batch verb because its unit is a PLAN — create these, wire them,
	// close the step that spawned them — and each of BatchCreator, BatchCloser
	// and DependencyEditor is one verb repeated, so composing two of them means
	// two transactions with a window in between.
	//
	// It is a WRITE role and its hook decorator WRAPS: every landed item is an
	// event the hook vocabulary publishes. See hook_batch_applier.go.
	BatchApplier() (issueops.BatchApplier, error)
	// Releaser returns the claim-release surface for this store: give up the
	// claim on one issue, optionally only while a named holder still has it.
	// It is its own role beside IssueClaimer rather than a method on it,
	// because a caller entitled to release its own work is often not entitled
	// to take new work, and a surface carrying both hands it a capability it
	// should not be able to reach.
	//
	// It is a WRITE role and its hook decorator WRAPS: a release changes
	// assignee and status, which is on_update — the same event the journal
	// already records for it. See hook_releaser.go.
	Releaser() (issueops.Releaser, error)
	// LeaseReclaimer returns the lease-sweep surface for this store: revert
	// every lease that has been held past its deadline back to its
	// pre-claim state, for a caller that is a clock rather than a human or a
	// request.
	//
	// It is a WRITE role and its hook decorator WRAPS: a reclaim changes
	// assignee and status per reverted row, which is on_update, the same
	// event Releaser fires. See hook_lease_reclaimer.go.
	LeaseReclaimer() (issueops.LeaseReclaimer, error)
	// Heartbeater returns the lease-refresh surface for this store: push the
	// lease the caller holds on one issue forward by the store's TTL.
	//
	// It is a WRITE role and its hook decorator WRAPS: a refresh writes only
	// the ephemeral lease row and fires nothing, but a re-arm (a live claim
	// with no lease row, HeartbeatResult.Rearmed) is recorded as a mutation
	// and fires on_update once. That is why RoleFiresHooks answers true for
	// it, and a server must take it off a peeled store. See
	// hook_heartbeater.go.
	Heartbeater() (issueops.Heartbeater, error)
	// BlockedLister returns the blocked-listing surface for this store: what
	// `bd blocked` prints. It is a READ role and its hook decorator passes it
	// through (hook_blocked_lister.go); the external-dependency decorator
	// overrides it so the listing names unsatisfied external blockers, as its
	// GetBlockedIssues does.
	BlockedLister() (issueops.BlockedLister, error)

	// MoleculeStepper returns the advance-a-molecule surface for this store:
	// find a molecule's next ready step after one closed and, on request,
	// claim it — the operation behind `bd close --continue`. Every local
	// backend answers issueops.NewMoleculeStepper composed over its own
	// roles; a remote backend serves it over its wire.
	//
	// It is a WRITE role and its hook decorator WRAPS: a claimed step fires
	// on_update, as every claim does.
	MoleculeStepper() (issueops.MoleculeStepper, error)

	// Issue CRUD

	// CreateIssue and CreateIssues write back to the caller's structs the IDs
	// they fill: a minted issue.ID for an empty one and a fresh comment's ID.
	// CreateIssues also backfills each dependency's empty IssueID from its
	// owning issue; CreateIssue does not persist Dependencies. On success the
	// fields hold the created rows' IDs. When the create fails and its
	// transaction rolled back, every one of those fields the caller left
	// empty is empty again, so retrying the same struct mints afresh; an
	// error wrapping ErrCommitIndeterminate keeps them, since the rows may
	// exist. Caller-supplied IDs are never changed.
	CreateIssue(ctx context.Context, issue *types.Issue, actor string) error
	CreateIssues(ctx context.Context, issues []*types.Issue, actor string) error
	GetIssue(ctx context.Context, id string) (*types.Issue, error)
	GetIssueByExternalRef(ctx context.Context, externalRef string) (*types.Issue, error)
	GetIssuesByIDs(ctx context.Context, ids []string) ([]*types.Issue, error)
	UpdateIssue(ctx context.Context, id string, updates map[string]interface{}, actor string) error
	// UpdateIssueChecked applies the update like UpdateIssue, with an optional
	// optimistic-concurrency precondition: see UpdateIssueOptions.ExpectedVersion.
	// The version read and the update share one transaction (a true CAS).
	UpdateIssueChecked(ctx context.Context, id string, updates map[string]interface{}, actor string, opts UpdateIssueOptions) error
	ReopenIssue(ctx context.Context, id string, reason string, actor string) error
	UnclaimIssue(ctx context.Context, id string, actor string, force bool) error
	// UnclaimIssueIfAssignee releases a claim only while the issue is still
	// assigned to expectedAssignee (compare-and-swap, the inverse of
	// ClaimIssue). Returns ErrAssigneeMismatch, leaving the issue untouched,
	// when the current assignee differs.
	UnclaimIssueIfAssignee(ctx context.Context, id string, actor string, expectedAssignee string) error
	UpdateIssueType(ctx context.Context, id string, issueType string, actor string) error
	// CloseIssue is the raw close: it applies neither the close guards nor
	// close policy, except over HTTP, where it closes with force and a template
	// — the one guard force never bypasses — still refuses.
	CloseIssue(ctx context.Context, id string, reason string, actor string, session string) error
	// CloseIssueChecked closes an issue, but refuses with ErrCloseOpenChildren
	// when it has open parent-child dependents, or ErrCloseBlocked when it has a
	// live direct blocker (an open blocks/waits-for/
	// conditional-blocks edge) unless opts.Force is set — the historical
	// `bd close` guard. A bare is_blocked=1 with no live direct blocker (a purely
	// transitive parent-child block, or a stale column) is not refused. The
	// blocked-check and the close run in ONE transaction, so the guard is atomic
	// (no TOCTOU). When opts.ExpectedVersion is non-nil it adds an orthogonal
	// optimistic-concurrency precondition: the close proceeds only if the issue's
	// current RowVersion still equals *opts.ExpectedVersion, else it refuses with
	// ErrVersionMismatch atomically (Force does NOT bypass this check). After
	// the version check and before the child and blocker policy it applies the
	// close guards in the same transaction: a template refuses with
	// *issueops.TemplateReadOnlyError whatever Force says, and unless Force is
	// set a pinned issue refuses with *issueops.PinnedError and one assigned to
	// someone other than actor with *issueops.CloseNotAssigneeError. Already-
	// closed is an idempotent success with Unchanged=true and skips the guards;
	// a missing issue returns ErrNotFound. CloseIssue above is the raw close and
	// applies neither the guards nor the policy, except that over HTTP, where
	// the template guard has no bypass on the wire, a template still refuses.
	CloseIssueChecked(ctx context.Context, id string, actor string, opts CloseIssueOptions) (CloseIssueResult, error)
	DeleteIssue(ctx context.Context, id string) error
	SearchIssues(ctx context.Context, query string, filter types.IssueFilter) ([]*types.Issue, error)
	SearchIssuesWithCounts(ctx context.Context, query string, filter types.IssueFilter) ([]*types.IssueWithCounts, error)
	// SearchIssueIDs is a narrow-projection variant of SearchIssues that
	// returns only matching issue IDs. Use when full row hydration is wasted
	// (e.g., partial-ID resolution in internal/utils/id_parser.go).
	SearchIssueIDs(ctx context.Context, query string, filter types.IssueFilter) ([]string, error)
	// SearchIssueSummaries is a narrow-projection variant of SearchIssues that
	// returns []*types.IssueSummary instead of full issues, for list-shaped
	// rendering paths that never dereference TEXT/JSON columns. SortBy/SortDesc
	// are honored identically to SearchIssues — including SortBy=="id", which
	// both paths deliberately leave to the caller: sqlbuild.OrderBy emits no
	// ORDER BY for it (sqlbuild.IsGoSideSort), so storage orders id-sorted rows
	// only where the issues+wisps merge re-sorts them (sqlbuild.LessSummary,
	// mirroring sqlbuild.Less for SearchIssues). The user-facing id order is
	// cmd/bd's, applied post-call via utils.NaturalCompareIDs — numeric-aware
	// and intentionally different from the lexicographic storage comparator, so
	// a storage-side id sorter here would diverge from SearchIssues rather than
	// complete it.
	//
	// Two filter fields behave differently here than on SearchIssues, both
	// because types.IssueSummary has no Dependencies field to populate:
	// IncludeDependencies is a silent no-op (SearchIssues hydrates dependency
	// records; this path has nowhere to put them, so a caller that needs them
	// must use SearchIssues), while SkipLabels is honored exactly as it is
	// there. Wisps are NOT excluded: the issues+wisps merge runs for any filter
	// that does not set SkipWisps, and types.IssueSummary carries the four
	// wisp-plane markers so a merged wisp row serializes identically to the one
	// SearchIssues would return.
	SearchIssueSummaries(ctx context.Context, query string, filter types.IssueFilter) ([]*types.IssueSummary, error)

	// Dependencies
	AddDependency(ctx context.Context, dep *types.Dependency, actor string) error
	// AddDependencyWithOptions adds a dependency with explicit options. The
	// explicit dependency verbs (bd dep add / bd link) pass EmitEvent to record
	// a dependency_added history event; AddDependency is the no-event default
	// used by create-with-deps and structural callers.
	AddDependencyWithOptions(ctx context.Context, dep *types.Dependency, actor string, opts DependencyAddOptions) error
	RemoveDependency(ctx context.Context, issueID, dependsOnID string, actor string) error
	// RemoveDependencyWithOptions removes a dependency with explicit options. The
	// explicit dependency verb (bd dep remove) passes EmitEvent to record a
	// dependency_removed history event; RemoveDependency is the no-event default
	// used by structural callers (issue delete, reparent, batch, duplicate cleanup).
	RemoveDependencyWithOptions(ctx context.Context, issueID, dependsOnID string, actor string, opts DependencyRemoveOptions) error
	GetDependencies(ctx context.Context, issueID string) ([]*types.Issue, error)
	GetDependents(ctx context.Context, issueID string) ([]*types.Issue, error)
	GetDependenciesWithMetadata(ctx context.Context, issueID string) ([]*types.IssueWithDependencyMetadata, error)
	GetDependentsWithMetadata(ctx context.Context, issueID string) ([]*types.IssueWithDependencyMetadata, error)
	GetDependencyTree(ctx context.Context, issueID string, maxDepth int, showAllPaths bool, reverse bool) ([]*types.TreeNode, error)

	// Labels
	AddLabel(ctx context.Context, issueID, label, actor string) error
	RemoveLabel(ctx context.Context, issueID, label, actor string) error
	GetLabels(ctx context.Context, issueID string) ([]string, error)
	GetIssuesByLabel(ctx context.Context, label string) ([]*types.Issue, error)
	// RenameLabel renames a label across every issue and wisp that carries
	// it. An issue that already carries newLabel is a merge (the stale
	// oldLabel row is dropped, no error) rather than a duplicate-key
	// conflict. renamed is the count of issues and wisps that carried
	// oldLabel; merged is the subset that already had newLabel; ids lists
	// every touched id, both planes together. oldLabel carried by nothing is
	// an honest no-op: renamed and merged are 0, ids is nil, err is nil.
	// oldLabel and newLabel equal after trimming is refused with
	// issueops.ErrRenameLabelSameName instead of treated as a no-op - the
	// merge branch above would otherwise wipe the label instead of leaving
	// it alone (every carrier already "has newLabel", so the stale-row drop
	// removes every row).
	RenameLabel(ctx context.Context, oldLabel, newLabel, actor string) (renamed, merged int, ids []string, err error)

	// Work queries
	GetReadyWork(ctx context.Context, filter types.WorkFilter) ([]*types.Issue, error)
	GetReadyWorkWithCounts(ctx context.Context, filter types.WorkFilter) ([]*types.IssueWithCounts, error)
	// GetReadyWorkWithCountsAndTotal is GetReadyWorkWithCounts plus the size
	// of the whole ready set the page was cut from — the same number
	// ReadyWorkCounter.CountReadyWork(filter) answers — resolved in the same
	// read transaction and statements as the page. It is what lets
	// `bd ready --limit N` print "Showing N of M" without a second pass.
	GetReadyWorkWithCountsAndTotal(ctx context.Context, filter types.WorkFilter) ([]*types.IssueWithCounts, int, error)
	GetBlockedIssues(ctx context.Context, filter types.WorkFilter) ([]*types.BlockedIssue, error)
	// GetEpicsEligibleForClosure returns one EpicStatus per non-closed epic,
	// eligible or not (GH#5720): callers that close or report epics as done
	// must filter on EligibleForClose. Child counts come from parent-child
	// dependencies only; an issue whose ID merely extends the epic's ID
	// (<epic>.1) without that edge is not a child. An epic with no children is
	// {TotalChildren: 0, ClosedChildren: 0, EligibleForClose: false}: it is
	// eligible only with at least one child and every child closed with a
	// completing reason (not duplicate/wontfix/superseded).
	GetEpicsEligibleForClosure(ctx context.Context) ([]*types.EpicStatus, error)

	// Wisp queries
	// ListWisps returns ephemeral issues matching the filter.
	// It always restricts to Ephemeral=true; callers do not need to set that flag.
	ListWisps(ctx context.Context, filter types.WispFilter) ([]*types.Issue, error)

	// Comments and events
	AddIssueComment(ctx context.Context, issueID, author, text string) (*types.Comment, error)
	GetIssueComments(ctx context.Context, issueID string) ([]*types.Comment, error)
	// GetIssueCommentsPage returns one keyset page of an issue's comments in the
	// stable (created_at ASC, id ASC) total order, resuming strictly after the
	// after cursor (the zero cursor starts from the beginning of the thread).
	// id is the primary key, so the same-second tie-break is total: a thread
	// with several comments in the same created_at second still pages
	// completely, and concatenating every page of a full walk yields exactly the
	// same comments in the same order as GetIssueComments — no dropped or
	// duplicated comment. The resume predicate is sargable: it seeks the
	// (issue_id, created_at, id) index rather than scanning the whole thread.
	//
	// The after cursor MUST come from a comment previously returned by a read
	// (this method or GetIssueComments), whose CreatedAt matches the stored
	// DATETIME second. Feeding a cursor with a sub-second CreatedAt can skip
	// same-second rows (AddIssueComment already truncates its returned CreatedAt
	// for this reason).
	//
	// Keyset semantics, like an audit feed: a comment inserted with a backdated
	// created_at that lands behind an in-progress cursor is not seen by that
	// walk — the walk only moves forward. A whole-thread read or a fresh walk
	// still returns it.
	//
	// limit <= 0 uses a store default (100); a larger limit is capped at 500. A
	// caller that pages until len(page) < limit must therefore keep limit <= 500
	// or use empty-page termination instead: a request for limit > 500 always
	// returns at most 500 rows and would stop a len-based loop one page early.
	GetIssueCommentsPage(ctx context.Context, issueID string, after CommentPageCursor, limit int) ([]*types.Comment, error)
	GetEvents(ctx context.Context, issueID string, limit int) ([]*types.Event, error)
	GetAllEventsSince(ctx context.Context, since time.Time) ([]*types.Event, error)

	// Provenance is an append-only event log binding issues to opaque external
	// artifacts (git SHAs, PRs, work-ids). Record is idempotent on a
	// deterministic id; there is deliberately no update or delete operation.
	RecordProvenanceEvent(ctx context.Context, ev types.ProvenanceEvent) (id string, inserted bool, err error)
	GetProvenanceEvents(ctx context.Context, issueID string, kindFilter string) ([]types.ProvenanceEvent, error)
	GetProvenanceByRef(ctx context.Context, ref string) ([]types.ProvenanceEvent, error)

	// Aggregate counts — cheaper than materializing rows when only cardinality is needed.
	// Filter.Limit and Filter.Offset are ignored by CountIssues; all others apply.

	// CountIssues returns the number of issues matching query and filter.
	CountIssues(ctx context.Context, query string, filter types.IssueFilter) (int64, error)
	// CountIssuesByGroup returns per-group counts. groupBy is one of:
	// status, priority, type, assignee, label.
	CountIssuesByGroup(ctx context.Context, filter types.IssueFilter, groupBy string) (map[string]int, error)
	// CountDependents returns the number of issues that depend on issueID.
	CountDependents(ctx context.Context, issueID string) (int64, error)
	// CountDependencies returns the number of issues that issueID depends on.
	CountDependencies(ctx context.Context, issueID string) (int64, error)
	// CountIssueComments returns the number of comments on an issue.
	CountIssueComments(ctx context.Context, issueID string) (int64, error)
	// CountEvents returns the number of audit events for an issue, capped at limit
	// (or unbounded if limit == 0).
	CountEvents(ctx context.Context, issueID string, limit int) (int64, error)

	// Streaming iterators (be-jaavsb / be-yinl4d).
	//
	// IterIssues streams issues matching the filter. Use this in place of
	// SearchIssues when the result set is potentially unbounded
	// (filter.Limit == 0 or absent). For bounded queries SearchIssues
	// remains the right call.
	IterIssues(ctx context.Context, query string, filter types.IssueFilter) (Iter[types.Issue], error)
	// IterDependentsWithMetadata streams dependents (issues that depend on
	// issueID) with the relationship metadata attached. Replaces the slice
	// path for bd show --json --include-dependents on hub beads.
	IterDependentsWithMetadata(ctx context.Context, issueID string) (Iter[types.IssueWithDependencyMetadata], error)
	// IterDependenciesWithMetadata is the inverse direction — issues that
	// issueID depends on, with metadata.
	IterDependenciesWithMetadata(ctx context.Context, issueID string) (Iter[types.IssueWithDependencyMetadata], error)
	// IterIssueComments streams comments on an issue, ordered by created_at.
	IterIssueComments(ctx context.Context, issueID string) (Iter[types.Comment], error)
	// IterEvents streams the audit-trail events for an issue, ordered by
	// created_at descending. limit==0 means unbounded.
	IterEvents(ctx context.Context, issueID string, limit int) (Iter[types.Event], error)
	// IterAllEventsSince streams every audit-trail event in the rig newer
	// than `since`. There is no bounded variant — full-rig event scans are
	// inherently unbounded.
	IterAllEventsSince(ctx context.Context, since time.Time) (Iter[types.Event], error)
	// IterReadyWork streams issues that are ready for work (no open
	// blockers), matching the filter.
	IterReadyWork(ctx context.Context, filter types.WorkFilter) (Iter[types.Issue], error)
	// IterBlockedIssues streams blocked issues (with the blockers surfaced
	// in BlockedIssue), matching the filter.
	IterBlockedIssues(ctx context.Context, filter types.WorkFilter) (Iter[types.BlockedIssue], error)
	// IterWisps streams ephemeral issues matching the filter. Always
	// restricts to Ephemeral=true; callers do not need to set that flag.
	IterWisps(ctx context.Context, filter types.WispFilter) (Iter[types.Issue], error)

	// Statistics
	GetStatistics(ctx context.Context) (*types.Statistics, error)

	// Configuration
	SetConfig(ctx context.Context, key, value string) error
	GetConfig(ctx context.Context, key string) (string, error)
	GetAllConfig(ctx context.Context) (map[string]string, error)

	// Local metadata operations (dolt-ignored, clone-local state).
	// Used for tip timestamps, version stamps, tracker sync cursors, etc.
	// Data is ephemeral — callers must handle ("", nil) as the normal case.
	SetLocalMetadata(ctx context.Context, key, value string) error
	GetLocalMetadata(ctx context.Context, key string) (string, error)

	// RunInTransaction may retry setup failures before fn is entered. Once fn
	// starts, it is invoked at most once for this public call: callers retry
	// explicitly when repeating their work is safe. An error wrapping
	// ErrCommitIndeterminate means the durable outcome may be unknown and must
	// not be blindly replayed.
	RunInTransaction(ctx context.Context, commitMsg string, fn func(tx Transaction) error) error

	// MergeSlot — serialized conflict resolution primitive.
	// Each rig has one merge slot bead (<prefix>-merge-slot, labeled gt:slot).
	// The slot ID is derived from the issue_prefix config key.
	MergeSlotCreate(ctx context.Context, actor string) (*types.Issue, error)
	MergeSlotCheck(ctx context.Context) (*MergeSlotStatus, error)
	MergeSlotAcquire(ctx context.Context, holder, actor string, wait bool) (*MergeSlotResult, error)
	MergeSlotRelease(ctx context.Context, holder, actor string) error

	// Metadata slots — key-value pairs stored in issue metadata JSON.
	// Used by gt for delegation tracking, hook state, and other per-issue data.
	SlotSet(ctx context.Context, issueID, key, value, actor string) error
	SlotGet(ctx context.Context, issueID, key string) (string, error)
	SlotClear(ctx context.Context, issueID, key, actor string) error

	// MergeMetadata merges a single key into an issue's metadata JSON as a raw
	// JSON value (nested objects/arrays are preserved). The read-modify-write
	// runs in a single transaction, so two concurrent merges of DIFFERENT keys
	// both survive rather than clobbering each other. SlotSet is built on it.
	MergeMetadata(ctx context.Context, issueID, key string, value json.RawMessage, actor string) error

	// Lifecycle
	Close() error
}

// CloseIssueOptions carries the optional inputs to CloseIssueChecked.
type CloseIssueOptions struct {
	Reason  string
	Session string
	Force   bool // bypass close policy and the pin and assignee guards, never the template (mirrors `bd close --force`)
	// ExpectedVersion, when non-nil, gates the close on an optimistic-concurrency
	// check: the close proceeds only if the issue's current RowVersion (the
	// row_lock token) equals *ExpectedVersion, otherwise it refuses with
	// ErrVersionMismatch atomically (the version read and the close share one
	// transaction). nil disables the check, leaving behavior unchanged. It is a
	// pointer, not an int64, so nil ("no check") is distinct from a caller that
	// requires version 0. Force bypasses child and blocker policy, not this
	// version check.
	//
	// RowVersion tracks lifecycle/ownership writes only — it is rewritten by
	// status, assignee, and started_at changes (claim, close, reclaim, unclaim,
	// updateIssueInTx). So this is a "close only if the issue's lifecycle state
	// is unchanged" guard, NOT an all-columns check: concurrent label, dependency,
	// rename, is_blocked, or compaction-only writes intentionally do not bump
	// row_lock and are not caught here (see the freshRowLock invariant in
	// internal/storage/issueops/lease.go).
	ExpectedVersion *int64
}

// CloseIssueResult reports the outcome of CloseIssueChecked.
type CloseIssueResult struct {
	Unchanged    bool // true when the issue was ALREADY closed (idempotent no-op)
	OpenChildren int  // nonzero when Force encountered open children, including idempotent re-closes
}

// UpdateIssueOptions carries the optional inputs to UpdateIssueChecked.
type UpdateIssueOptions struct {
	// ExpectedVersion, when non-nil, makes the update a compare-and-swap: it
	// proceeds only if the issue's current RowVersion (row_lock) equals
	// *ExpectedVersion, else it refuses with ErrVersionMismatch atomically.
	// nil disables the check. A pointer so nil is distinct from requiring a
	// legacy version of 0.
	ExpectedVersion *int64

	// ExpectedAssignee and ExpectedStatus are semantic-field compare-and-swap
	// guards (bd-wsqvw, `bd update --if-assignee/--if-status`): when non-nil,
	// the update proceeds only if the issue's current assignee/status equals
	// the expected value, else it refuses atomically with
	// ErrAssigneeMismatch/ErrStatusMismatch naming the actual state. A non-nil
	// pointer to "" is a real guard meaning "expected unassigned" — nil, not
	// the empty string, disables a check. Guards present together must ALL
	// hold (conjunction), and compose with ExpectedVersion. The guard read and
	// the update share one transaction, so there is no internal TOCTOU; a
	// concurrent writer that commits mid-transaction collides on the row_lock
	// cell rewrite and is replayed by the store's retry loop, which re-reads
	// and refuses (the same invariant as ExpectedVersion).
	ExpectedAssignee *string
	ExpectedStatus   *string
}

// MergeSlotStatus is returned by MergeSlotCheck and describes the current
// state of the merge slot bead.
type MergeSlotStatus struct {
	SlotID    string
	Available bool
	Holder    string
	Waiters   []string
}

// MergeSlotResult is returned by MergeSlotAcquire.
type MergeSlotResult struct {
	// SlotID is the bead ID of the merge slot.
	SlotID string
	// Acquired is true when the slot was successfully acquired by the caller.
	Acquired bool
	// Waiting is true when --wait was passed and the caller was added to the
	// waiters queue (the slot was held by someone else).
	Waiting bool
	// Holder is the current holder of the slot. When Acquired is true this
	// is the caller; when Waiting is true this is the previous holder.
	Holder string
	// Position is the 1-based position in the waiters queue when Waiting is true.
	Position int
}

// FastStatisticsStore provides a statistics method that skips the blocked-count
// traversal for callers that don't need it (e.g. bd stats --no-blocked).
type FastStatisticsStore interface {
	// GetStatisticsNoBlocked returns aggregate counts without the blocked-set
	// computation (computeBlockedIDs). BlockedIssues is nil in the result.
	GetStatisticsNoBlocked(ctx context.Context) (*types.Statistics, error)
}

// DoltStorage is the full interface for Dolt-backed stores, composing the core
// Storage interface with all capability sub-interfaces. Both DoltStore and
// EmbeddedDoltStore satisfy this interface.
type DoltStorage interface {
	Storage
	IssueLifecycleStore
	VersionControl
	HistoryViewer
	RemoteStore
	SyncStore
	FederationStore
	BulkIssueStore
	DependencyQueryStore
	EventQueryStore
	AnnotationStore
	ConfigMetadataStore
	CompactionStore
	AdvancedQueryStore
	FastStatisticsStore
}

// RawDBAccessor provides raw *sql.DB access for diagnostics and migrations.
// Callers that need raw SQL should type-assert to this interface.
type RawDBAccessor interface {
	DB() *sql.DB
	UnderlyingDB() *sql.DB
}

// StoreLocator provides filesystem path information for the store.
// Callers that need the store's on-disk location should type-assert to this interface.
type StoreLocator interface {
	Path() string
	CLIDir() string
}

// ActiveDatabaseSizer reports the approximate on-disk size of the active
// database when the current store instance has authoritative local filesystem
// access. Implementations return *ErrUnsupported when that particular instance
// is backed by storage that is not locally measurable.
type ActiveDatabaseSizer interface {
	ActiveDatabaseSize(ctx context.Context) (int64, error)
}

// ExternalGCLocator supplies the authoritative local working directory for
// the active database's external garbage-collection tool. Implementations
// return *ErrUnsupported when this instance cannot authorize that operation.
// Neither a readable size nor a general store path grants this capability.
type ExternalGCLocator interface {
	ExternalGCPath(ctx context.Context) (string, error)
}

// GarbageCollector provides Dolt garbage collection capability.
// Callers that need to reclaim disk space should type-assert to this interface.
type GarbageCollector interface {
	DoltGC(ctx context.Context) error
}

// FullGarbageCollector provides a full Dolt garbage collection, which collects
// the old generation as well as the new one.
//
// Dolt GC is generational: each pass promotes the chunks reachable at that
// moment into the old generation, and DoltGC only visits the new generation.
// After a history rewrite (Flatten, Compact) the orphaned commit chain usually
// lives in the old generation, so DoltGC reclaims nothing and callers must use
// DoltGCFull. Prefer DoltGC for periodic hygiene, where a full pass costs
// minutes on large stores for no extra reclaim.
type FullGarbageCollector interface {
	DoltGCFull(ctx context.Context) error
}

// Flattener squashes all Dolt commit history into a single commit.
// Callers should type-assert to this interface for history compaction.
type Flattener interface {
	Flatten(ctx context.Context) error
}

// RemoteRefPruner manages the cached remote-tracking refs that anchor Dolt
// history. After a squash (Flatten/Compact) those refs still point at the
// pre-squash chain, making the follow-up GC a silent no-op on any workspace
// that has ever pushed or fetched (bd-agctw) — callers must prune them before
// GC. Pruning only touches the local cache; the next push/fetch re-creates
// the refs at the new tip. Tags anchor history the same way but are
// user-created, so they are listed for warning rather than deleted.
type RemoteRefPruner interface {
	ListRemoteRefs(ctx context.Context) ([]string, error)
	PruneRemoteRefs(ctx context.Context) ([]string, error)
	ListTags(ctx context.Context) ([]string, error)
}

type SchemaMigrator interface {
	ApplySchemaMigrations(ctx context.Context) (applied int, err error)
}

// Compactor squashes old Dolt commits while preserving recent ones.
// Callers should type-assert to this interface for selective history compaction.
// headHash is main's HEAD in the log the plan was read from; the replay is
// verified against it (see versioncontrolops.Compact).
type Compactor interface {
	Compact(ctx context.Context, initialHash, boundaryHash, headHash string, oldCommits int, recentHashes []string) error
}

// BlockedRecomputer recomputes the denormalized is_blocked column for every
// issue and wisp in one full pass and reports how many rows it corrected.
// Callers should type-assert to this interface for the is_blocked repair
// (bd-6dnrw.37): unlike the scoped post-pull recompute, it does not depend on a
// merge advancing HEAD, so it can recover a column a skipped recompute (a
// recompute that failed after its merge committed, or a hand-resolved
// conflicted pull) left stale. It is idempotent — a consistent database
// corrects nothing.
type BlockedRecomputer interface {
	RecomputeAllBlocked(ctx context.Context) (int, error)
}

// StateHasher returns a hash of the working root (DOLT_HASHOF_DB()). Unlike
// GetCurrentCommit (HEAD only), the hash moves on uncommitted writes, and it
// stays put across reads and across a commit that leaves the working data as
// it was. Change detection must use this when available: server mode runs
// with dolt auto-commit off, and embedded batch or off auto-commit leaves
// writes in the working set too, so HEAD does not advance. The server store
// falls back to HEAD on servers that predate DOLT_HASHOF_DB.
// Callers should type-assert to this interface and fall back to
// GetCurrentCommit when the store does not implement it.
type StateHasher interface {
	GetStateHash(ctx context.Context) (string, error)
}

// HeadHasher reads the hash of the HEAD commit and of the root value it
// records: DOLT_HASHOF('HEAD') and DOLT_HASHOF_DB('HEAD'). They are the two
// chunks of a push that a remote can report missing while it is still
// registering them, so the guidance for Dolt's "Found dangling references"
// push refusal prints them beside the hash the refusal names. Both Dolt
// stores implement it, the embedded one included, where bd sql does not run.
// Callers type-assert.
type HeadHasher interface {
	GetHeadHashes(ctx context.Context) (commit, root string, err error)
}

// The durable mutation journal's vocabulary lives in the journalops leaf, and
// these four names are ALIASES of it — not copies, and not a compatibility
// shim to be deleted later. The canon is journalops: what a record carries,
// what a page promises and what a truncation means are stated there, once, and
// every citation in this tree points at those symbols rather than repeating
// them here.
//
// THE ALIAS DIRECTION IS THE LOAD-BEARING PART. journalops imports context and
// fmt and nothing else, so it cannot name anything in this package; this
// package can name it. Declaring the canon down there and aliasing up here is
// what makes the leaf a leaf. And because a Go alias is the SAME TYPE, every
// existing implementation, every errors.As site and every caller compiles
// unchanged across the move — which is why the journal became a role without a
// line of behavior changing.
//
// The two interfaces BELOW these aliases stay declared here on purpose. They
// are the operator's half of the plane — retention and per-instance activation
// — and journalops states why they are deliberately not on the role.
type (
	// EventsJournalRow is journalops.Row: one raw bd_events_journal record.
	EventsJournalRow = journalops.Row
	// EventsJournalPage is journalops.Page: rows plus the journal head.
	EventsJournalPage = journalops.Page
	// EventsJournalTruncatedError is journalops.TruncatedError: a checkpoint
	// below the retained window, carrying the window that can still be served.
	EventsJournalTruncatedError = journalops.TruncatedError
	// EventsJournalCursor is journalops.Journal: the role a consumer holds to
	// page through the journal from a checkpoint.
	EventsJournalCursor = journalops.Journal
)

// EventsJournalTruncatedCode is journalops.TruncatedCode: the stable wire
// spelling of a truncation.
const EventsJournalTruncatedCode = journalops.TruncatedCode

// EventsJournalAccessor reads and prunes the durable events journal
// (bd_events_journal) through the store's own transaction machinery. Unlike
// RawDBAccessor — which only the server-mode store provides — this works on the
// embedded store too, which owns its connections and exposes no stable *sql.DB.
//
// IT IS THE OPERATOR SURFACE, and it is deliberately not the role. Retention is
// a decision the workspace makes, so a caller that only READS the journal asks
// for EventsJournalCursor — journalops.Journal — instead, and a surface
// documented never to retain then cannot prune rather than merely promising not
// to. journalops' package doc states the split; this is the half it excludes.
//
// ReadEventsJournal is also a SECOND read body, not a narrowing of the role's:
// it pays for the head read only in the cases where the truncation verdict is
// ambiguous, because `bd events tail --follow` runs it every second. The two
// share the row query and the verdict (issueops.ComputeEventsTruncation) and
// differ in exactly that, so they are pinned separately.
type EventsJournalAccessor interface {
	// ReadEventsJournal returns rows with seq greater than since, ordered by
	// seq ascending, optionally capped by limit (0 = no cap). It returns
	// *EventsJournalTruncatedError when since sits below the retained window,
	// on the terms journalops.Journal.ReadEventsJournalPage states.
	ReadEventsJournal(ctx context.Context, since int64, limit int) ([]EventsJournalRow, error)
	// PruneEventsJournal deletes rows with seq below before, honoring the
	// retain-days / retain-rows floors (0 = floor disabled), and returns the
	// number of rows deleted.
	PruneEventsJournal(ctx context.Context, before int64, retainDays, retainRows int) (int64, error)
}

// EventsJournalConfigurer controls durable events journal activation on ONE
// storage instance. Implementations must never use process-global state: a
// process can hold several stores at once (multiple projects, a test binary's
// parallel fixtures), and opening one with the journal enabled must not turn it
// on for any other. Callers type-assert; a store that does not implement it
// simply cannot journal.
//
// Activation is operator surface for the reason retention is: it is the
// workspace's answer to "do we record at all", read from the workspace's own
// config, and a consumer holding the read role has no business changing it.
type EventsJournalConfigurer interface {
	SetEventsJournalEnabled(enabled bool)
}

// EventsJournalShapeChecker reports whether the LAST SetEventsJournalEnabled
// call on this instance found a table shape the journal cannot run against.
//
// It exists because SetEventsJournalEnabled itself stays void: dozens of
// tests across three backends already call it as a bare statement, and
// adaptive I/O (PR A1) must not force every one of them to start checking an
// error it never had before. Instead, enabling the journal probes the table's
// shape internally and caches the verdict; this is the seam a factory's open
// path checks immediately afterward. Only a typed shape verdict
// (issueops.JournalShapeError: a missing required column, or a missing table)
// is reported. A probe that could not run at all says nothing about the
// table, so it degrades to the canonical shape with a warning and reports nil.
//
// The journal stays enabled either way, and an enabled store with an
// unsupported shape is NOT a no-op for writes: it writes with the canonical
// column list, so each journaled write fails loudly on its INSERT and rolls
// back with the mutation it records — never a mutation committed with no
// journal row. eventsjournal.Apply turns the verdict into a refused open for
// an open that is going to write beads, so that path fails once, at open,
// instead of on every write (the gci failure mode this interface exists to
// avoid); an open that writes no beads is not refused. Reads are never gated
// by the enabled flag: a table that cannot answer fails the read with a loud
// SQL error, never a silently wrong answer.
//
// A store that does not implement it is assumed never to fail activation
// (today, every implementation does).
type EventsJournalShapeChecker interface {
	EventsJournalActivationError() error
}

// VersionedHistoryConfigurer controls dual-write issue-version history
// activation on ONE storage instance. Implementations must never use
// process-global state, for the same reason as EventsJournalConfigurer:
// a process can hold several stores at once, and enabling history on one must
// not turn it on for any other. Callers type-assert; a store that does not
// implement it simply cannot record version history.
//
// SINGLE WRITER ONLY until the version_id primary-key swap lands.
// issue_versions is keyed PRIMARY KEY (issue_id, revision), and revision is
// a local ordinal (MAX(revision)+1 inside the writing transaction), so two
// disconnected writers that each mint the same ordinal for the same issue
// collide on merge — and TryAutoResolveMergeConflicts
// (versioncontrolops/mergesettle.go) fails the pull for a table it does not
// know. Enabling versioned history is therefore safe only with a SINGLE
// writer per store until migration 0068 steps 1-3 (UUID version_id primary
// key, ordinal demoted to an index) land; those steps follow as their own
// PR. "Single writer" means one writer at a time per store, not merely one
// clone: MAX(revision)+1 is not a safe allocator for two concurrent
// transactions in one store either (gastownhall/beads#6379, item 4). See
// issueops/version_history.go for why the ordinal is never an address.
type VersionedHistoryConfigurer interface {
	SetVersionedHistoryEnabled(enabled bool)
}

// VersionedHistoryDeferrer is a VersionedHistoryConfigurer that can take the
// store-plane half of the switch as a read to make later instead of an
// answer now (internal/versionedhistory's ActivateStore and
// ActivateProvider).
//
// It calls resolve inside the first write transaction it begins (a
// unit-of-work provider: its first unit of work, read or write), before that
// transaction's body runs, and then behaves as if
// SetVersionedHistoryEnabled(answer) had been called at that point. The answer
// is the row as that transaction reads it, not as it stood at open.
// Until then it records nothing, which is all a plumbing that has not written
// can have recorded. Asked this way, a plumbing that never writes never reads
// the row, and one that does pays one statement inside a transaction it
// opened anyway, rather than a transaction (on the embedded store, an engine
// open) of its own at every open.
//
// A resolve that returns an error has not answered: the transaction it ran in
// fails with that error before its body runs, so it writes nothing, and the
// next write asks again. Like Apply, DeferVersionedHistory never turns an
// enabled instance off; SetVersionedHistoryEnabled after it replaces the
// pending read.
type VersionedHistoryDeferrer interface {
	VersionedHistoryConfigurer
	DeferVersionedHistory(resolve VersionedHistoryResolver)
}

// VersionedHistoryResolver answers the versioned-history switch from the
// plumbing's own config table. readConfig reads one config row inside the
// transaction the answer first governs, returning "" and a nil error for a
// row that is not there.
type VersionedHistoryResolver func(ctx context.Context, readConfig func(ctx context.Context, key string) (string, error)) (enabled bool, err error)

// LifecycleManager provides lifecycle inspection beyond Close().
type LifecycleManager interface {
	IsClosed() bool
}

// PendingCommitter provides the ability to commit pending (dirty) changes.
// Used by auto-commit and auto-push flows.
type PendingCommitter interface {
	CommitPending(ctx context.Context, actor string) (bool, error)
}

// PendingChangeDetector reports whether the working set holds changes a
// commit would capture. Unlike VersionControl.Status, this excludes
// dolt_ignore'd tables (wisp and lease tables appear in dolt_status but
// cannot be staged), so it answers "would CommitPending mint a commit?"
// without committing. Callers that must refuse to act on a dirty working
// set (bd dolt remote reset-data) should type-assert to this interface.
type PendingChangeDetector interface {
	HasCommittablePending(ctx context.Context) (bool, error)
}

// BackupStore provides Dolt backup operations (CALL DOLT_BACKUP) for
// disaster recovery.
// Callers that need backup functionality should type-assert to this interface.
type BackupStore interface {
	BackupAdd(ctx context.Context, name, url string) error
	BackupSync(ctx context.Context, name string) error
	BackupRemove(ctx context.Context, name string) error
	// BackupDatabase registers dir as a file:// Dolt backup remote and syncs
	// the full database to it, preserving complete commit history.
	BackupDatabase(ctx context.Context, dir string) error
	// RestoreDatabase restores the database from a Dolt backup at dir.
	// When force is true, the existing database is dropped before restoring.
	// dir must be a directory on the caller's filesystem holding a Dolt
	// backup, at a path Dolt reads literally: anything else is refused before
	// the existing database is touched. A store served by a Dolt SQL server
	// hands the path to the server, which opens it on its own filesystem, so
	// that check speaks for the directory restored from only when the server
	// shares the caller's filesystem at that path.
	RestoreDatabase(ctx context.Context, dir string, force bool) error
}

// ReadyWorkCounter sizes the total ready-work count for a filter without
// materializing the counts mega-query. It is identical to
// len(GetReadyWorkWithCounts(filter with Limit=0)) but computed with cheap
// indexed COUNT(*)s over the ready predicate.
//
// THAT IDENTITY IS THIS INTERFACE'S WHOLE CONTRACT. issueops.ReadyCounter
// states it for every backend, and the store-backed body behind ReadyCounter()
// (internal/workapi/storereadycounter) is this method plus the shared filter
// builder. `bd ready`'s "Showing X of N" reaches it that way on both routes; it
// no longer type-asserts for the capability itself, so a store that cannot
// answer fails to compile rather than falling back to an unbounded query.
type ReadyWorkCounter interface {
	CountReadyWork(ctx context.Context, filter types.WorkFilter) (int, error)
}

// ExternalDependencyQueryStore returns the narrow set of explicit external
// blocking edges. Policy decorators use this instead of scanning every graph
// edge on each ready-work query.
type ExternalDependencyQueryStore interface {
	GetExternalBlockingDependencyRecords(ctx context.Context) (map[string][]*types.Dependency, error)
}

// BlockersBatchStore is IsBlocked for many ids in a bounded number of reads.
// The answer holds exactly the ids IsBlocked reports blocked, each mapped to
// the blocker list IsBlocked returns for it (nil when it has none); an id
// IsBlocked reports unblocked, or that names no row, is absent. Decorators
// that annotate a page of ids (the external-dependency policy's
// BlockingAnnotator) use it instead of one IsBlocked per id, and fall back to
// that loop on a store without it. It answers for the raw store alone, with no
// external-dependency policy applied (no `external:` blocker is ever in it), so
// it is meant to be called from inside that policy's decorator, not probed
// through UnwrapStore by a caller holding the decorated store.
type BlockersBatchStore interface {
	IsBlockedWithBlockersBatch(ctx context.Context, ids []string) (map[string][]string, error)
}

// RemoteBackendStore is implemented by a DoltStorage that is a pure network
// client of a remote bd serve process (a registered backend whose
// backends.Backend.Remote is true — see internal/storage/backends). It is
// metadata about the store's transport, not a policy decision. Such a store
// serves its ROLES natively and only a slice of the legacy DoltStorage
// method seam, so a decorator that builds role views must compose over the
// inner store's roles rather than rebuild them from that seam: the
// external-deps decorator consults it for exactly that (remote_roles.go).
// It never decides whether a policy runs — the decorator asks
// ExternalDependencyPolicyProber whether to skip its client-side enforcement.
type RemoteBackendStore interface {
	IsRemoteBackendStore() bool
}

// CallerAttributionLimitedStore is implemented by a DoltStorage whose write
// transport cannot carry a caller-authored history entry's Provenance label
// (UpdateRequest.Provenance, ReopenRequest.Provenance), because the serving
// process labels the entries it writes itself.
//
// Its role implementations refuse that member rather than drop it, since a
// library caller may mean it. A front door that knows its own value is
// derivable — `bd reopen`'s fixed "bd: reopen <id>" label — omits it for such
// a store instead of failing the write; cmd/bd/remote_backend.go records
// which members it omits and why. A patch's ClosedBySession is no longer
// part of this: it is negotiated per server (ClosedBySessionPatchProber).
type CallerAttributionLimitedStore interface {
	CallerAttributionLimited() bool
}

// Pinger is implemented by a DoltStorage whose cheapest honest liveness check
// is not an issue query. `bd ping` uses it when present and falls back to a
// one-row SearchIssues otherwise. A remote store implements it with its
// authenticated handshake read, which reaches the serving process and checks
// the credential and the workspace pin without touching an issue table its
// legacy method seam may not serve at all.
type Pinger interface {
	Ping(ctx context.Context) error
}

// ExternalDependencyPolicyProber is implemented by a DoltStorage that can
// answer whether the remote server it talks to already enforces bd's
// external-dependency policy itself (design 3.6, "External-dependency server
// policy": upstream's storage.ServerEnforcedPolicy / PolicyEnforcedByServer).
// The external-deps decorator consults this — never RemoteBackendStore, which
// only shapes how it composes its roles — before skipping its own client-side
// enforcement: a remote store whose
// server advertises the capability (httpapi's policy.external_dependencies)
// has already enforced the policy before answering, so a second client-side
// pass would be redundant. A store that does not implement this interface, or
// that implements it and reports false — including a remote store whose
// server is silent on the capability — gets the ordinary client-side
// enforcement. The policy is never silently skipped merely because the store
// is remote.
type ExternalDependencyPolicyProber interface {
	ServerEnforcesExternalDependencyPolicy(ctx context.Context) (bool, error)
}

type livePolicyProbeKey struct{}

// WithLivePolicyProbe marks ctx as carrying a claim or a close: an
// ExternalDependencyPolicyProber asked under it must answer from the server,
// never from a cache another process wrote. A read can tolerate a cached
// answer for its TTL; a write guard cannot, since a stale "the server
// enforces it" would skip the client-side refusal of externally blocked work.
func WithLivePolicyProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, livePolicyProbeKey{}, true)
}

// LivePolicyProbe reports whether ctx was marked by WithLivePolicyProbe.
func LivePolicyProbe(ctx context.Context) bool {
	live, _ := ctx.Value(livePolicyProbeKey{}).(bool)
	return live
}

// MoleculeAutoCloseProber is implemented by a DoltStorage whose closes may not
// accept issueops.CloseRequest.AutoCloseMolecule — today exactly
// httpclient.Store, whose server advertises it with
// issues.close.autoCloseMolecule. Every local backend runs the auto-close in
// the close's own transaction and does not implement this.
//
// A server that does not advertise it (an older bd serve, or a server whose
// orchestrator owns the molecule lifecycle, as gc does) is answered false, and
// the caller closes WITHOUT the flag: asking for it there is refused before
// dialing, and the molecule's auto-close is that server's to run.
type MoleculeAutoCloseProber interface {
	ServesMoleculeAutoClose(ctx context.Context) (bool, error)
}

// BlockedColumnProber is implemented by a DoltStorage whose blocked flag comes
// from a server: httpclient.Store, whose server advertises
// dependencies.blocking.isBlockedColumn when it can answer the stored
// is_blocked column (issueops.BlockingRequest.IsBlockedColumn) rather than the
// external-dependency policy's flag. Every local backend answers the column
// directly and does not implement this.
//
// It matters only against a server that applies the policy itself
// (ExternalDependencyPolicyProber): there the plain flag is the policy's, and
// a caller that wants the column asks for it, which a server answering false
// cannot serve.
type BlockedColumnProber interface {
	ServesBlockedColumn(ctx context.Context) (bool, error)
}

// ServesMoleculeAutoClose reports whether closes through s may set
// issueops.CloseRequest.AutoCloseMolecule (MoleculeAutoCloseProber, looked up
// through every decorator). A store that does not implement the prober runs
// the auto-close itself and is answered true. A probe that fails is answered
// true as well: the close dials the same handshake and reports its failure,
// so nothing is hidden by asking for the auto-close.
func ServesMoleculeAutoClose(ctx context.Context, s DoltStorage) bool {
	prober, ok := UnwrapStore(s).(MoleculeAutoCloseProber)
	if !ok {
		return true
	}
	served, err := prober.ServesMoleculeAutoClose(ctx)
	return err != nil || served
}

// MoleculeAdvanceProber is implemented by a DoltStorage whose MoleculeStepper
// may not be served — today exactly httpclient.Store, whose server advertises
// it with issues.advanceMolecule. Every local backend composes the stepper
// over its own roles and does not implement this.
type MoleculeAdvanceProber interface {
	ServesMoleculeAdvance(ctx context.Context) (bool, error)
}

// ServesMoleculeAdvance reports whether s's MoleculeStepper can run
// (MoleculeAdvanceProber, looked up through every decorator). A store that
// does not implement the prober runs the advance itself and is answered true.
// A probe that fails returns its error.
//
// `bd close --continue` asks BEFORE it closes: the advance is a second
// operation after the close commits, so refusing it only then would leave
// the step closed and the next step unclaimed. That is also why a failed
// probe is not answered true, as ServesMoleculeAutoClose answers it: the
// close would commit and only the advance, dialing the same handshake, would
// fail — the half-done state the question exists to avoid.
func ServesMoleculeAdvance(ctx context.Context, s DoltStorage) (bool, error) {
	prober, ok := UnwrapStore(s).(MoleculeAdvanceProber)
	if !ok {
		return true, nil
	}
	return prober.ServesMoleculeAdvance(ctx)
}

// LabelPrefixPatchProber is implemented by a DoltStorage whose updates may not
// accept issueops.LabelPatch.RemovePrefixes — today exactly httpclient.Store,
// whose server advertises it with issues.update.labelPrefixes. Every local
// backend evaluates the prefix removal in the update's own transaction and
// does not implement this.
type LabelPrefixPatchProber interface {
	ServesLabelPrefixPatch(ctx context.Context) (bool, error)
}

// ServesLabelPrefixPatch reports whether updates through s may carry
// issueops.LabelPatch.RemovePrefixes (LabelPrefixPatchProber, looked up
// through every decorator). A store that does not implement the prober
// evaluates it itself and is answered true. A probe that fails returns its
// error.
//
// `bd set-state` asks BEFORE it writes its state-change event: the label patch
// is a second write after the event commits, so a refusal learned only then
// would leave an event behind for a change that never happened. That is also
// why a failed probe is not answered true.
func ServesLabelPrefixPatch(ctx context.Context, s DoltStorage) (bool, error) {
	prober, ok := UnwrapStore(s).(LabelPrefixPatchProber)
	if !ok {
		return true, nil
	}
	return prober.ServesLabelPrefixPatch(ctx)
}

// ClosedBySessionPatchProber is implemented by a DoltStorage whose updates
// may not accept issueops.IssuePatch.ClosedBySession — today exactly
// httpclient.Store, whose server advertises it with
// issues.update.closedBySession. Every local backend writes the column in
// the update's own transaction and does not implement this.
type ClosedBySessionPatchProber interface {
	ServesClosedBySessionPatch(ctx context.Context) (bool, error)
}

// ServesClosedBySessionPatch reports whether updates through s may carry
// issueops.IssuePatch.ClosedBySession (ClosedBySessionPatchProber, looked up
// through every decorator). A store that does not implement the prober
// writes it itself and is answered true. A probe that fails returns its
// error.
//
// `bd update --status closed` asks before it builds the patch: told false,
// it omits the session (attribution only) and says so on stderr rather than
// sending a member an older server answers with a 400.
func ServesClosedBySessionPatch(ctx context.Context, s DoltStorage) (bool, error) {
	prober, ok := UnwrapStore(s).(ClosedBySessionPatchProber)
	if !ok {
		return true, nil
	}
	return prober.ServesClosedBySessionPatch(ctx)
}

// ExcludeIDsUnsupportedStore is implemented by a DoltStorage whose ready-work
// reads cannot express types.WorkFilter.ExcludeIDs over their own transport.
// Today that is exactly httpclient.Store: the v0 wire's listReadyWork and
// countReadyWork operations publish no id-exclusion parameter, so the http
// bridge refuses rather than silently widening the result set whenever a
// filter carries any (design 3.6 / L12, "every field it cannot express
// refuses").
//
// The external-deps decorator consults this before deciding how to apply its
// OWN additional exclusions (issues blocked by an unsatisfied
// external:<project>:<capability> dependency): a store that answers true here
// gets those exclusions applied client-side in Go instead of folded into the
// filter handed down, so the policy still runs — design 3.6 says it is never
// silently skipped — without tripping the wire's own refusal.
type ExcludeIDsUnsupportedStore interface {
	ExcludeIDsUnsupported() bool
}

// Transaction provides atomic multi-operation support within a single database transaction.
//
// The Transaction interface exposes a subset of storage methods that execute within
// a single database transaction. This enables atomic workflows where multiple operations
// must either all succeed or all fail (e.g., creating issues with dependencies and labels).
//
// # Transaction Semantics
//
//   - All operations within the transaction share the same database connection
//   - Changes are not visible to other connections until commit
//   - If any operation returns an error, the transaction is rolled back
//   - If the callback function panics, the transaction is rolled back
//   - On successful return from the callback, the transaction is committed
//
// # Compose surface (classic path)
//
// The transaction methods are implemented by the classic Dolt and
// embedded-Dolt stores. The domain/uow plumbing (internal/storage/domain) is a
// separate compose surface that does not implement storage.Transaction today;
// that asymmetry is pre-existing and out of scope for this surface.
//
// The read methods below let a caller assemble a whole composite view — a
// bd show-style assembly of counts and relations — inside ONE transaction, so
// everything it stitches together is read from a single snapshot and cannot
// tear across separate engine reads.
//
// TWO-SESSION WISP CAVEAT (server/Dolt backend only): the classic Dolt store
// runs durable tables and dolt-ignored wisp tables on two separate SQL sessions
// within one logical transaction. Reads that span both tiers in a single query
// (the ones flagged below) therefore see this transaction's own uncommitted
// DURABLE writes and all COMMITTED wisps, but NOT wisps written in the same
// still-open transaction — those become visible after commit. Single-tier reads
// (GetIssue, GetIssueComments, GetIssueCommentsPage, GetDependencyRecords,
// IsBlocked, IsBlockedBatch, GetLabels) route to the owning session and are
// read-your-writes on both tiers. The embedded-Dolt store has no session split,
// so every read there is read-your-writes on both tiers.
//
// # Example Usage
//
//	err := store.RunInTransaction(ctx, "bd: create parent and child", func(tx storage.Transaction) error {
//	    // Create parent issue
//	    if err := tx.CreateIssue(ctx, parentIssue, actor); err != nil {
//	        return err // Triggers rollback
//	    }
//	    // Create child issue
//	    if err := tx.CreateIssue(ctx, childIssue, actor); err != nil {
//	        return err // Triggers rollback
//	    }
//	    // Add dependency between them
//	    if err := tx.AddDependency(ctx, dep, actor); err != nil {
//	        return err // Triggers rollback
//	    }
//	    return nil // Triggers commit
//	})
type Transaction interface {
	// Issue operations
	CreateIssue(ctx context.Context, issue *types.Issue, actor string) error
	CreateIssues(ctx context.Context, issues []*types.Issue, actor string) error
	UpdateIssue(ctx context.Context, id string, updates map[string]interface{}, actor string) error
	CloseIssue(ctx context.Context, id string, reason string, actor string, session string) error
	DeleteIssue(ctx context.Context, id string) error
	GetIssue(ctx context.Context, id string) (*types.Issue, error)                                    // For read-your-writes within transaction
	SearchIssues(ctx context.Context, query string, filter types.IssueFilter) ([]*types.Issue, error) // For read-your-writes within transaction
	SearchIssueIDs(ctx context.Context, query string, filter types.IssueFilter) ([]string, error)     // Narrow projection: returns ids only

	// Dependency operations
	AddDependency(ctx context.Context, dep *types.Dependency, actor string) error
	AddDependencyWithOptions(ctx context.Context, dep *types.Dependency, actor string, opts DependencyAddOptions) error
	RemoveDependency(ctx context.Context, issueID, dependsOnID string, actor string) error
	// RemoveDependencyWithOptions removes a dependency with explicit options.
	// EmitEvent records a dependency_removed history event for the explicit
	// bd dep remove verb; RemoveDependency stays silent for structural teardown.
	RemoveDependencyWithOptions(ctx context.Context, issueID, dependsOnID string, actor string, opts DependencyRemoveOptions) error
	GetDependencyRecords(ctx context.Context, issueID string) ([]*types.Dependency, error)
	// CycleThroughEdges reports a rendered cycle in the static scheduling set
	// (blocks, conditional-blocks, parent-child; not waits-for) that traverses
	// one of the given new edges (issueID -> dependsOnID pairs), or
	// "" when none does. It sees the transaction's own uncommitted dependency
	// writes, which must already include the edges. Lets bulk paths that add
	// edges run one merged whole-graph check before commit and roll back instead
	// of committing cycles (bd-6dnrw.8); pre-existing
	// cycles not using any of the new edges never block (bd-578h9.9).
	CycleThroughEdges(ctx context.Context, edges [][2]string) (string, error)

	// Label operations
	AddLabel(ctx context.Context, issueID, label, actor string) error
	RemoveLabel(ctx context.Context, issueID, label, actor string) error
	GetLabels(ctx context.Context, issueID string) ([]string, error)

	// Config operations (for atomic config + issue workflows)
	SetConfig(ctx context.Context, key, value string) error
	GetConfig(ctx context.Context, key string) (string, error)

	// Metadata operations (for internal state like import hashes)
	SetMetadata(ctx context.Context, key, value string) error
	GetMetadata(ctx context.Context, key string) (string, error)

	// Local metadata operations (dolt-ignored, clone-local state).
	// Used for tip timestamps, version stamps, tracker sync cursors, etc.
	// Data is ephemeral — callers must handle ("", nil) as the normal case.
	SetLocalMetadata(ctx context.Context, key, value string) error
	GetLocalMetadata(ctx context.Context, key string) (string, error)

	// Comment operations
	AddComment(ctx context.Context, issueID, actor, comment string) error
	ImportIssueComment(ctx context.Context, issueID, author, text string, createdAt time.Time) (*types.Comment, error)
	GetIssueComments(ctx context.Context, issueID string) ([]*types.Comment, error) // For read-your-writes within transaction
	// GetIssueCommentsPage returns one keyset page of an issue's comments in the
	// stable (created_at ASC, id ASC) order, resuming strictly after the cursor
	// (the zero cursor starts at the beginning of the thread). Lets a composite
	// view page a comment thread off the same snapshot as its other reads. See
	// storage.Storage.GetIssueCommentsPage for the full ordering and
	// page-walk-equals-full-read contract.
	GetIssueCommentsPage(ctx context.Context, issueID string, after CommentPageCursor, limit int) ([]*types.Comment, error)

	// Composite-view reads.
	//
	// Each mirrors the Storage-level method of the same name; they add no new
	// query shape, only the ability to run the existing read on the
	// transaction's snapshot, so a bd show-style assembly can gather every count
	// and relation it needs inside one transaction. All see this transaction's
	// own uncommitted DURABLE writes; the wisp-tier visibility of the
	// both-tiers-spanning reads is governed by the TWO-SESSION WISP CAVEAT above.

	// CountIssuesByGroup returns per-group issue counts. groupBy is one of:
	// status, priority, type, assignee, label. SPANS BOTH TIERS (merges wisps):
	// subject to the two-session wisp caveat on the server backend. Note it merges
	// committed wisps into the buckets while the transaction's SearchIssues reads
	// the issues table only, so their totals need not agree when committed wisps
	// exist — a pre-existing count-vs-search wisp-scoping asymmetry, not a tear.
	CountIssuesByGroup(ctx context.Context, filter types.IssueFilter, groupBy string) (map[string]int, error)

	// GetDependentRecords returns the raw inbound dependency rows whose target is
	// targetID (its dependents), spanning the durable and wisp dependency tables,
	// filtered by depType ("" = all), bounded by limit and paged by afterID.
	// SPANS BOTH TIERS: subject to the two-session wisp caveat on the server backend.
	GetDependentRecords(ctx context.Context, targetID string, depType string, limit int, afterID string) ([]*types.Dependency, error)
	// GetDependentRecordsForIssues returns the raw inbound dependency rows for a
	// SET of target ids in one batched read, keyed by target id. SPANS BOTH TIERS:
	// subject to the two-session wisp caveat on the server backend.
	GetDependentRecordsForIssues(ctx context.Context, targetIDs []string) (map[string][]*types.Dependency, error)
	// CountDependentRecords returns the total inbound-edge count of targetID
	// across both dependency tables (same predicate/scope as GetDependentRecords).
	// SPANS BOTH TIERS: subject to the two-session wisp caveat on the server backend.
	CountDependentRecords(ctx context.Context, targetID string, depType string) (int, error)

	// IsBlocked reports the denormalized transitive is_blocked flag for one issue
	// plus its direct blocker ids. Single-tier (routes to the issue's own tier):
	// read-your-writes on both tiers.
	IsBlocked(ctx context.Context, issueID string) (bool, []string, error)
	// IsBlockedBatch reports the denormalized transitive is_blocked flag for a
	// page of ids in one batched read. ids present in neither the issues nor the
	// wisps table are absent from the map; callers treat absent as not-blocked.
	// Partitions ids by tier and reads each on its owning session, so it is
	// read-your-writes on both tiers even for a mixed durable/wisp batch.
	IsBlockedBatch(ctx context.Context, ids []string) (map[string]bool, error)

	// EventsSince returns durable events strictly after cursor, ordered by
	// (created_at ASC, id ASC) and bounded by limit; issueID scopes the feed to
	// one issue's history ("" = all issues). Durable events table only.
	EventsSince(ctx context.Context, cursor EventCursor, issueID string, limit int) ([]*types.Event, error)
}

// IssueLifecycleTransaction is the internal transaction lane for lifecycle
// transitions that must retain the backend's durable publication semantics.
// It deliberately extends neither Storage nor Transaction: ordinary callers
// continue to use the stable generic transaction contract.
type IssueLifecycleTransaction interface {
	Transaction
	ReopenIssueWithResult(ctx context.Context, id string, reason string, actor string) (bool, error)
}

// IssueLifecycleStore runs a lifecycle-aware transaction. It is an internal
// companion to Storage for code that must close or reopen within one durable
// operation and observe the result before committing.
type IssueLifecycleStore interface {
	RunInIssueLifecycleTransaction(ctx context.Context, commitMsg string, fn func(tx IssueLifecycleTransaction) error) error
}

// DependencyAddOptions controls dependency insertion for both the store-level
// AddDependencyWithOptions and the transaction-scoped AddDependencyWithOptions.
type DependencyAddOptions struct {
	// SkipCycleCheck bypasses the recursive pre-insert cycle check. Callers
	// that set it MUST run Transaction.CycleThroughEdges before commit and fail
	// on new blocks/conditional-blocks/parent-child cycles (waits-for is excluded) — skipping the per-edge check trades
	// per-edge cost for one whole-graph check, never graph integrity
	// (bd-6dnrw.8).
	SkipCycleCheck bool
	// EmitEvent records a dependency_added history event on the source's event
	// table for a genuine new edge. Only the explicit dependency verbs set it;
	// create-with-deps and structural edge wiring leave it unset so implicit
	// edges stay quiet, matching the proxied DepInsertOpts.EmitEvent gate.
	EmitEvent bool
}

// DependencyRemoveOptions controls dependency removal for both the store-level
// RemoveDependencyWithOptions and the transaction-scoped RemoveDependencyWithOptions.
type DependencyRemoveOptions struct {
	// EmitEvent records a dependency_removed history event on the source's event
	// table when a genuine edge is removed. Only the explicit bd dep remove verb
	// sets it; structural removals (issue delete, reparent, batch, duplicate
	// cleanup) leave it unset so they wire edges away quietly, matching the
	// proxied DepInsertOpts.EmitEvent gate so both backends record identical
	// history.
	EmitEvent bool
}
