package domain

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/idgen"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dberrors"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/validation"
	publicops "github.com/steveyegge/beads/issueops"
)

type InsertIssueOpts struct {
	UseWispsTable bool
	CreateOnly    bool
	// ExplicitID reports that the caller named the id (createIDNamedByCaller)
	// rather than a generator minting it. The upsert Insert guards only such
	// an id against retirement: the generators already skip retired ids, so
	// coordinating and probing a minted one is a cell write, a probe and, on
	// a Dolt server, a commit-conflict surface for no safety.
	ExplicitID bool
}

type IssueTableOpts struct {
	UseWispsTable bool
	// RefuseBlocked asks Claim to refuse, after its compare-and-set wins and
	// before any claim bookkeeping, an issue with a live local blocker
	// (issueops.EnforceClaimPolicyInTx). Only the lifecycle update's claim
	// sets it; other readers and writers ignore it.
	RefuseBlocked bool
}

type ClaimRowResult struct {
	Updated bool
	// CurrentAssignee is the assignee found on the 0-row disambiguation
	// read; CurrentAssigneeIsPool marks it as a claim.pools alias, so the
	// caller reports a status conflict instead of a held-by-someone
	// refusal (a pool alias never "holds" a claim).
	CurrentAssignee       string
	CurrentAssigneeIsPool bool
	CurrentStatus         types.Status
	StartedAtWasZero      bool
	OldIssue              *types.Issue
	// LeaseGranted reports that a re-claim by the holder granted the lease
	// its claim did not have. Updated is false: the issue row is untouched.
	LeaseGranted bool
}

type IssueSQLRepository interface {
	// CoordinateGuardedLabels makes a guarded label patch conflict with a
	// concurrent lifecycle write or upsert without advancing the issue revision.
	CoordinateGuardedLabels(ctx context.Context, id string) error
	Insert(ctx context.Context, issue *types.Issue, actor string, opts InsertIssueOpts) error
	InsertBatch(ctx context.Context, issues []*types.Issue, actor string, opts InsertIssueOpts) error
	MovePersistence(ctx context.Context, id string, mode types.PersistenceMode, actor string) (changed bool, err error)
	PromoteFromEphemeral(ctx context.Context, id, actor string) error
	Update(ctx context.Context, id string, updates map[string]any, actor string, opts IssueTableOpts) error
	// CompareAndSetMetadataKey runs the SHARED compare-and-set body on this
	// repository's transaction, which is how the unit-of-work provider reaches
	// the same function the two store backends wrap. It takes no table option:
	// the body routes both planes itself, the way the metadata merge does.
	//
	// The bool reports whether a row change actually LANDED, which the caller
	// needs and the result does not carry — a swap can hold its precondition
	// and write nothing (see issueops.MetadataCAS.CompareAndSetKey).
	CompareAndSetMetadataKey(ctx context.Context, plan storage.CompareAndSetKeyPlan) (publicops.CompareAndSetKeyResult, bool, error)
	// ReleaseIssue runs the SHARED claim-release body on this repository's
	// transaction, which is how the unit-of-work provider reaches the same
	// function the two store backends wrap. It takes no table option: the body
	// routes both planes itself, the way the compare-and-set above does.
	//
	// The bool reports whether a row write actually LANDED, which the caller
	// needs and the result does not carry in the shape it needs it: an
	// ephemeral release writes a row and versions nothing, and a caller whose
	// commit message is also what commits its SQL transaction must compose one
	// either way (see issueops.Releaser.Release).
	ReleaseIssue(ctx context.Context, req publicops.ReleaseRequest) (publicops.ReleaseResult, bool, error)
	Claim(ctx context.Context, id, actor string, opts IssueTableOpts) (ClaimRowResult, error)
	Get(ctx context.Context, id string, opts IssueTableOpts) (*types.Issue, error)
	AsOf(ctx context.Context, id, ref string) (*types.Issue, error)
	GetByIDs(ctx context.Context, ids []string, opts IssueTableOpts) ([]*types.Issue, error)
	// GetMany runs the SHARED batch-read body (issueops.ExecuteGetMany) on this
	// repository's transaction, which is how the unit-of-work provider reaches
	// the same function the two store backends wrap. It takes no table option:
	// the body routes both planes itself, the way CompareAndSetMetadataKey's
	// does.
	GetMany(ctx context.Context, request publicops.GetManyRequest) (publicops.GetManyResult, error)
	Exists(ctx context.Context, id string, opts IssueTableOpts) (bool, error)
	// Taken reports whether id is unavailable to a fresh create in either
	// plane, whichever one it is minted for (issues and wisps share one id
	// space): a live row of either table holds it, or a retaining retention
	// sweep retired it (either tombstone table). One statement.
	Taken(ctx context.Context, id string) (bool, error)
	// RetiredIDs returns which of ids a retaining retention sweep retired
	// (either tombstone table), with the closed_at each tombstone recorded
	// (issueops.RetiredIDsInTx).
	RetiredIDs(ctx context.Context, ids []string) (map[string]time.Time, error)
	// RetireIDs writes one permanent tombstone per id, with the closed_at it
	// maps to, into the tombstone table of the plane opts names
	// (issueops.RetireIDsInTx). It runs in the unit of work that deletes the
	// rows, so a failure rolls the delete back with it.
	RetireIDs(ctx context.Context, ids map[string]time.Time, opts IssueTableOpts) error
	// CoordinateCreates writes the create coordination cell of every id's
	// shard (issueops.CoordinateIDCreatesInTx): the lock that orders a create
	// of an id against a retaining delete of it. A retaining delete takes it
	// before it deletes anything.
	CoordinateCreates(ctx context.Context, ids []string) error
	// CoordinateGeneratedID orders a newly minted ID against guarded label
	// edits on a previous occupant, without another occupancy probe.
	CoordinateGeneratedID(ctx context.Context, id string) error
	CountForPrefix(ctx context.Context, prefix string, opts IssueTableOpts) (int, error)
	NextCounterID(ctx context.Context, prefix string) (int, error)
	// AdvanceCounterPastHeld moves prefix's issue counter over the run of held
	// values right above it, in one read however long the run
	// (issueops.AdvanceCounterPastHeldIDsTx): its next value is then the first
	// number above the current one that Taken reports free and claimed does
	// not name.
	AdvanceCounterPastHeld(ctx context.Context, prefix string, claimed map[string]bool) error
	SearchAcrossIssuesAndWisps(ctx context.Context, query string, filter types.IssueFilter) (SearchPage, error)
	SearchAcrossIssuesAndWispsWithCounts(ctx context.Context, query string, filter types.IssueFilter) (SearchCountsPage, error)
	SearchIssueIDs(ctx context.Context, query string, filter types.IssueFilter) ([]string, error)
	// SearchWispsPlane searches the wisps table ALONE, whatever each row's
	// ephemeral, no_history or wisp_type values, and never the issues table
	// (issueops.SearchWispsPlaneInTx).
	SearchWispsPlane(ctx context.Context, query string, filter types.IssueFilter) ([]*types.Issue, error)
	GetReadyWork(ctx context.Context, filter types.WorkFilter) (SearchPage, error)
	GetReadyWorkWithCounts(ctx context.Context, filter types.WorkFilter) (SearchCountsPage, error)
	GetDescendants(ctx context.Context, rootID string, filter types.IssueFilter) ([]*types.Issue, error)
	// Delete and DeleteByIDs take actor for the reason Close/Reopen/Claim do:
	// the events journal records one row per removed bead and the identity that
	// asked for the removal is only known above this seam. A caller with no
	// request behind it passes "" (system/unknown), never a placeholder.
	Delete(ctx context.Context, id string, opts IssueTableOpts, actor string) error
	DeleteByIDs(ctx context.Context, ids []string, opts IssueTableOpts, actor string) (int, error)
	PartitionWispIDs(ctx context.Context, ids []string) (wispIDs, regularIDs []string, err error)
	FindCascadeClosure(ctx context.Context, ids []string) ([]string, error)
	FindWispDependentsRecursive(ctx context.Context, ids []string) (map[string]bool, error)
	AffectedByDeletion(ctx context.Context, issueIDs, wispIDs []string) (affectedIssues, affectedWisps []string, err error)
	// RecomputeIsBlockedAfterDelete recomputes the blocked state of the
	// dependents a delete of deletedIDs affected, and records them for the
	// post-commit recheck the unit of work runs (gastownhall/beads#6716).
	// actor is the delete's acting identity, which the derived is_blocked
	// records the recompute journals carry.
	RecomputeIsBlockedAfterDelete(ctx context.Context, deletedIDs, issueIDs, wispIDs []string, actor string) error
	Close(ctx context.Context, id string, params CloseRowParams, actor string, opts IssueTableOpts) (CloseRowResult, error)
	CloseChecked(ctx context.Context, id string, params CloseRowParams, actor string, force bool) (CloseRowResult, error)
	Reopen(ctx context.Context, id string, params ReopenRowParams, actor string, opts IssueTableOpts) (ReopenRowResult, error)
	GetNewlyUnblockedByClose(ctx context.Context, closedID string) ([]*types.Issue, error)
	ClaimReadyIssue(ctx context.Context, filter types.WorkFilter, actor string) (*types.Issue, error)
	ClaimReadyWisp(ctx context.Context, filter types.WorkFilter, actor string) (*types.Issue, error)
	GetBlockedIssues(ctx context.Context, filter types.WorkFilter) ([]*types.BlockedIssue, error)
	GetStatistics(ctx context.Context) (*types.Statistics, error)
	CountIssues(ctx context.Context, query string, filter types.IssueFilter) (int64, error)
	CountIssuesByGroup(ctx context.Context, filter types.IssueFilter, groupBy string) (map[string]int, error)
	History(ctx context.Context, id string) ([]*storage.HistoryEntry, error)
	IterEvents(ctx context.Context, id string, limit int) (storage.Iter[types.Event], error)
	GetStaleIssues(ctx context.Context, filter types.StaleFilter) ([]*types.Issue, error)
	GetEpicsEligibleForClosure(ctx context.Context) ([]*types.EpicStatus, error)
	UnclaimIssue(ctx context.Context, id, actor string, force bool) error
	UnclaimIssueIfAssignee(ctx context.Context, id, actor, expectedAssignee string) error
	HeartbeatIssue(ctx context.Context, id, actor string) error
	ReclaimExpiredLeases(ctx context.Context, olderThan time.Duration, filter types.ReclaimFilter, actor string) ([]types.ReclaimedLease, error)
	// Reclaim runs the SHARED sweep body (issueops.ExecuteReclaimInTx) on this
	// repository's transaction, which is how the unit-of-work provider reaches
	// the same function the two store backends wrap. It is the publicops-typed
	// counterpart to ReclaimExpiredLeases above, the way GetMany is to GetByIDs.
	Reclaim(ctx context.Context, request publicops.ReclaimRequest) (publicops.ReclaimResult, error)
	// RenewLease runs the SHARED heartbeat body (issueops.ExecuteHeartbeatInTx)
	// on this repository's transaction, which is how the unit-of-work provider
	// reaches the same function the two store backends wrap. It is the
	// publicops-typed counterpart to HeartbeatIssue above, the way Reclaim is
	// to ReclaimExpiredLeases.
	RenewLease(ctx context.Context, request publicops.HeartbeatRequest) (publicops.HeartbeatResult, error)
	WakeExpiredDefers(ctx context.Context) (issues, wisps int, err error)
	// ParticipatingIssueIDs runs issueops.ParticipatingIssueIDsInTx on this
	// repository's transaction: which of ids name an issues-table row whose
	// participation_generation is set. It is the unit-of-work route's answer to
	// storage.HistoryParticipation, which the two store backends implement.
	ParticipatingIssueIDs(ctx context.Context, ids []string) (map[string]struct{}, error)
}

type CloseRowParams struct {
	Reason  string
	Session string
}

type CloseRowResult struct {
	Updated       bool
	AlreadyClosed bool
	IsWisp        bool
	OpenChildren  int
}

type ReopenRowParams struct {
	Reason string
}

type ReopenRowResult struct {
	Updated     bool
	AlreadyOpen bool
	IsWisp      bool
}

type DeleteIssuesParams struct {
	IDs                  []string
	Cascade              bool
	DryRun               bool
	UpdateTextReferences bool

	// EnforceCascadePolicy selects embedded-parity dependent handling
	// (issueops.DeleteIssuesInTx). When false — the legacy default kept for the
	// wisp/mol/gc/purge proxied paths and the single-ID convenience wrappers —
	// cascade expansion follows params.Cascade alone and Force is ignored. When
	// true, Cascade/Force choose the behavior:
	//   Cascade=true               → delete the parent-child closure and orphan
	//                                every other external dependent
	//   Cascade=false, Force=false → refuse if any external dependent exists
	//                                (*DeleteBlockedError, naming the blockers)
	//   Cascade=false, Force=true  → orphan external dependents (delete only IDs)
	// One deliberate divergence from embedded: a wisp NAMED in IDs counts like
	// any other issue here and can trip the refusal, where embedded partitions
	// wisps out before the dependent check. Strictly safer; kept on purpose.
	EnforceCascadePolicy bool
	Force                bool

	// Retire, when non-nil, retires every id the delete removes: after the
	// rows are gone, each deleted id gets a permanent tombstone carrying the
	// closed_at it maps to, in the tombstone table of the plane it was stored
	// in (issueops.SweepRequest.RetainIDs). A deleted id missing from the map
	// is an error, so the set deleted is the set retired. A DryRun retires
	// nothing.
	Retire map[string]time.Time
}

type DeleteIssuesResult struct {
	DeletedCount      int
	DependenciesCount int
	LabelsCount       int
	EventsCount       int
	ReferencesUpdated int
	// OrphanedIssues names, in ascending id order, the surviving rows that
	// depended directly on a deleted row. A Cascade fills it (the closure is
	// containment only, so rows joined to it by any other edge survive), and
	// so does EnforceCascadePolicy with Force; the uncascaded legacy path
	// leaves it empty. `bd wisp gc --json` publishes it.
	OrphanedIssues []string
	// DeletedIDs names, in ascending id order without duplicates, the rows
	// DeletedCount counts (under Cascade, the whole parent-child closure). A
	// DryRun names the rows the deletion would remove.
	DeletedIDs []string
}

type DeletePreview struct {
	Issues          map[string]*types.Issue
	ConnectedIssues map[string]*types.Issue
	DepRecords      map[string][]*types.Dependency
	NotFound        []string
}

type SearchPage struct {
	Items   []*types.Issue
	HasMore bool
}

type SearchCountsPage struct {
	Items   []*types.IssueWithCounts
	HasMore bool
}

type CreateIssueParams struct {
	Issue                   *types.Issue
	ExplicitID              string
	ParentID                string
	Labels                  []string
	InheritLabelsFromParent bool
	Dependencies            []DependencySpec
	WaitsFor                *WaitsForSpec
	DiscoveredFromParent    string
	ForcePrefix             bool
	CreateOnly              bool
	Comments                []*types.Comment
	// ClaimedIDs are the ids the caller's batch has spoken for: every explicit
	// id its items name and every id it has created so far. A mint passes over
	// them as it passes over a held id, in both modes. What it adds over the
	// row probe is the explicit ids of LATER items, which no table holds yet;
	// minting one would refuse that later item as occupied by its own batch.
	// Only a mint reads it; nil claims nothing.
	ClaimedIDs map[string]bool
}

type DependencySpec struct {
	Type          types.DependencyType
	TargetID      string
	SwapDirection bool
	Metadata      string
	ThreadID      string
}

type WaitsForSpec struct {
	SpawnerID string
	Gate      string
}

type CreateIssueResult struct {
	Issue            *types.Issue
	InheritedLabels  []string
	PostCreateWrites bool
}

type CreateIssuesResult struct {
	Issues []*types.Issue
}

type GraphPlan struct {
	Nodes []GraphNode
	Edges []GraphEdge
}

type GraphNode struct {
	Key               string
	Issue             *types.Issue
	ParentKey         string
	ParentID          string
	Assignee          string
	AssignAfterCreate bool
	MetadataRefs      map[string]string
	Labels            []string
	Deps              []GraphNodeDep
}

// GraphNodeDep is an inline dependency on a single graph node. Target is
// resolved as a plan-local key first, then treated as a literal issue ID.
type GraphNodeDep struct {
	Type   types.DependencyType
	Target string
}

type GraphEdge struct {
	FromKey string
	FromID  string
	ToKey   string
	ToID    string
	Type    types.DependencyType
	// Gate and spawner describe fanout-gate metadata for waits-for edges;
	// SpawnerKey references a plan-local node and is resolved after IDs mint.
	Gate       string
	SpawnerKey string
	SpawnerID  string
	// ThreadID threads conversation edges (replies-to).
	ThreadID string
}

type GraphApplyResult struct {
	IDs map[string]string
}

type ClaimResult struct {
	AlreadyClaimed bool
	PriorAssignee  string
	// LeaseGranted is set only beside AlreadyClaimed, when the claim had no
	// lease and this call granted one. The caller must commit the unit of
	// work, with no history entry, or the lease is lost.
	LeaseGranted bool
}

type ClaimReadyResult struct {
	Issue   *types.Issue
	Claimed bool
}

type UpdateSpec struct {
	Fields map[string]any
	Claim  bool
	// ForceClaimBlocked lets Claim take an issue that still has a live local
	// blocker; without it a claim of such an issue refuses with a
	// publicops.BlockedError wrapping storage.ErrClaimBlocked and nothing is
	// written. It has no meaning without Claim.
	ForceClaimBlocked bool
	// ExpectedVersion requires the current row version to match before any
	// claim or field writes.
	ExpectedVersion *int64
	Persistence     *types.PersistenceMode
	AddLabels       []string
	RemoveLabels    []string
	SetLabels       *[]string
	// RemoveLabelPrefixes drops every current (or SetLabels) label starting
	// with one of these literal prefixes before AddLabels and RemoveLabels
	// apply, the uow twin of publicops.LabelPatch.RemovePrefixes. ApplyUpdate
	// resolves it against the labels it reads inside its own transaction.
	RemoveLabelPrefixes []string
	Reparent            *string

	// ExpectedAssignee and ExpectedStatus are the bd-wsqvw compare-and-set
	// guards (`bd update --if-assignee/--if-status`): when non-nil, the whole
	// update applies only if the issue's current assignee/status equals the
	// expected value, else ApplyUpdate refuses with
	// storage.ErrAssigneeMismatch/ErrStatusMismatch and nothing is written. A
	// non-nil pointer to "" means "expected unassigned". The guard read shares
	// the unit of work's transaction; a writer that commits mid-flight
	// collides on row_lock or a coordination cell and the caller's
	// whole-attempt retry re-checks the guards on the redo.
	ExpectedAssignee *string
	ExpectedStatus   *string
}

type IssueUseCase interface {
	GetIssue(ctx context.Context, id string) (*types.Issue, error)
	GetIssuesByIDs(ctx context.Context, ids []string) ([]*types.Issue, error)
	// RetiredIssueIDs returns which of ids a retaining retention sweep
	// retired, with the closed_at each tombstone recorded. It does not consult
	// the row tables (a live row wins over its tombstone; the caller combines
	// this with its own presence read). The import dry run asks it so its
	// preview agrees with the real import, which skips a retired row.
	RetiredIssueIDs(ctx context.Context, ids []string) (map[string]time.Time, error)
	// GetMany is the shape issueops.BatchGetter publishes; see
	// IssueSQLRepository.GetMany for why it takes no table option.
	GetMany(ctx context.Context, request publicops.GetManyRequest) (publicops.GetManyResult, error)
	FindWispDependentsRecursive(ctx context.Context, ids []string) (map[string]bool, error)
	SearchIssues(ctx context.Context, query string, filter types.IssueFilter) (SearchPage, error)
	SearchIssuesWithCounts(ctx context.Context, query string, filter types.IssueFilter) (SearchCountsPage, error)
	SearchIssueIDs(ctx context.Context, query string, filter types.IssueFilter) ([]string, error)
	// SearchWispsPlane searches the wisps table ALONE, whatever each row's
	// ephemeral, no_history or wisp_type values, and never the issues table
	// (issueops.SearchWispsPlaneInTx).
	SearchWispsPlane(ctx context.Context, query string, filter types.IssueFilter) ([]*types.Issue, error)
	GetReadyWork(ctx context.Context, filter types.WorkFilter) (SearchPage, error)
	GetReadyWorkWithCounts(ctx context.Context, filter types.WorkFilter) (SearchCountsPage, error)
	GetDescendants(ctx context.Context, rootID string, filter types.IssueFilter) ([]*types.Issue, error)
	ClaimReadyIssue(ctx context.Context, filter types.WorkFilter, actor string) (ClaimReadyResult, error)
	GetBlockedIssues(ctx context.Context, filter types.WorkFilter) ([]*types.BlockedIssue, error)
	GetStatistics(ctx context.Context) (*types.Statistics, error)
	CountIssues(ctx context.Context, query string, filter types.IssueFilter) (int64, error)
	CountIssuesByGroup(ctx context.Context, filter types.IssueFilter, groupBy string) (map[string]int, error)
	History(ctx context.Context, id string) ([]*storage.HistoryEntry, error)
	IterEvents(ctx context.Context, id string, limit int) (storage.Iter[types.Event], error)
	GetStaleIssues(ctx context.Context, filter types.StaleFilter) ([]*types.Issue, error)
	GetEpicsEligibleForClosure(ctx context.Context) ([]*types.EpicStatus, error)
	Unclaim(ctx context.Context, id, actor string, force bool) error
	UnclaimIfAssignee(ctx context.Context, id, actor, expectedAssignee string) error
	Heartbeat(ctx context.Context, id, actor string) error
	ReclaimExpiredLeases(ctx context.Context, olderThan time.Duration, filter types.ReclaimFilter, actor string) ([]types.ReclaimedLease, error)
	// Reclaim is the shape issueops.LeaseReclaimer publishes; see
	// IssueRepository.Reclaim for why it is a separate method from
	// ReclaimExpiredLeases rather than a replacement for it.
	Reclaim(ctx context.Context, request publicops.ReclaimRequest) (publicops.ReclaimResult, error)
	// RenewLease is the shape issueops.Heartbeater publishes; see
	// IssueSQLRepository.RenewLease for why it is a separate method from
	// Heartbeat rather than a replacement for it. A refresh writes only the
	// ephemeral leases table, but a re-arm (HeartbeatResult.Rearmed) writes
	// versioned rows, so the caller commits with uow.RunTxScoped and the
	// tables issueops.LeaseRearmVersionCommit names, as the uow Heartbeater
	// does — never with uow.RunTxEphemeral.
	RenewLease(ctx context.Context, request publicops.HeartbeatRequest) (publicops.HeartbeatResult, error)
	WakeExpiredDefers(ctx context.Context) (issues, wisps int, err error)
	// ParticipatingIssueIDs is IssueSQLRepository.ParticipatingIssueIDs: the
	// pre-enable scan's participation read on the unit-of-work route.
	ParticipatingIssueIDs(ctx context.Context, ids []string) (map[string]struct{}, error)

	CreateIssue(ctx context.Context, params CreateIssueParams, actor string) (CreateIssueResult, error)
	CreateIssues(ctx context.Context, params []CreateIssueParams, actor string) (CreateIssuesResult, error)
	UpdateIssue(ctx context.Context, id string, updates map[string]any, actor string) error
	// CompareAndSetMetadataKey is the shape issueops.MetadataCAS publishes; see
	// IssueSQLRepository.CompareAndSetMetadataKey for what the bool carries.
	CompareAndSetMetadataKey(ctx context.Context, plan storage.CompareAndSetKeyPlan) (publicops.CompareAndSetKeyResult, bool, error)
	// ReleaseIssue is the shape issueops.Releaser publishes; see
	// IssueSQLRepository.ReleaseIssue for what the bool carries.
	ReleaseIssue(ctx context.Context, req publicops.ReleaseRequest) (publicops.ReleaseResult, bool, error)
	ClaimIssue(ctx context.Context, id, actor string) (ClaimResult, error)
	ClaimIssueIfOpen(ctx context.Context, id, actor string) (ClaimResult, error)
	CloseIssue(ctx context.Context, id string, params CloseIssueParams, actor string) (CloseIssueResult, error)
	CloseIssueChecked(ctx context.Context, id string, params CloseIssueParams, actor string, force bool) (CloseIssueResult, error)
	ReopenIssue(ctx context.Context, id string, params ReopenIssueParams, actor string) (ReopenIssueResult, error)
	CountOpenChildren(ctx context.Context, id string) (int, error)
	GetNewlyUnblockedByClose(ctx context.Context, closedID string) ([]*types.Issue, error)
	ApplyUpdate(ctx context.Context, id string, spec UpdateSpec, actor string) (*types.Issue, error)
	ApplyIssueGraph(ctx context.Context, plan GraphPlan, actor string) (GraphApplyResult, error)
	AsOf(ctx context.Context, id, ref string) (*types.Issue, error)
	DeleteIssue(ctx context.Context, id, actor string) (DeleteIssuesResult, error)
	DeleteIssues(ctx context.Context, params DeleteIssuesParams, actor string) (DeleteIssuesResult, error)
	PreviewDelete(ctx context.Context, ids []string) (DeletePreview, error)
	DeleteWisp(ctx context.Context, id, actor string) (DeleteIssuesResult, error)
	DeleteWisps(ctx context.Context, params DeleteIssuesParams, actor string) (DeleteIssuesResult, error)
	PreviewDeleteWisp(ctx context.Context, ids []string) (DeletePreview, error)

	GetWisp(ctx context.Context, id string) (*types.Issue, error)
	GetWispsByIDs(ctx context.Context, ids []string) ([]*types.Issue, error)
	CreateWisp(ctx context.Context, params CreateIssueParams, actor string) (CreateIssueResult, error)
	CreateWisps(ctx context.Context, params []CreateIssueParams, actor string) (CreateIssuesResult, error)
	UpdateWisp(ctx context.Context, id string, updates map[string]any, actor string) error
	ClaimWisp(ctx context.Context, id, actor string) (ClaimResult, error)
	ClaimWispIfOpen(ctx context.Context, id, actor string) (ClaimResult, error)
	CloseWisp(ctx context.Context, id string, params CloseIssueParams, actor string) (CloseIssueResult, error)
	CloseWispChecked(ctx context.Context, id string, params CloseIssueParams, actor string, force bool) (CloseIssueResult, error)
	ReopenWisp(ctx context.Context, id string, params ReopenIssueParams, actor string) (ReopenIssueResult, error)
	CountOpenWispChildren(ctx context.Context, id string) (int, error)
	GetNewlyUnblockedByCloseWisp(ctx context.Context, closedID string) ([]*types.Issue, error)
	ApplyWispGraph(ctx context.Context, plan GraphPlan, actor string) (GraphApplyResult, error)
	ClaimReadyWisp(ctx context.Context, filter types.WorkFilter, actor string) (ClaimReadyResult, error)
	PromoteWisp(ctx context.Context, id, actor string) error
}

type CloseIssueParams struct {
	Reason  string
	Session string
}

type CloseIssueResult struct {
	Issue        *types.Issue
	Closed       bool
	OpenChildren int
}

type ReopenIssueParams struct {
	Reason string
}

type ReopenIssueResult struct {
	Issue    *types.Issue
	Reopened bool
}

func NewIssueUseCase(
	issueRepo IssueSQLRepository,
	depRepo DependencySQLRepository,
	labelRepo LabelSQLRepository,
	counterRepo ChildCounterSQLRepository,
	commentRepo CommentSQLRepository,
	cfgRepo ConfigSQLRepository,
	eventsRepo EventsSQLRepository,
	labelUC LabelUseCase,
	depUC DependencyUseCase,
) IssueUseCase {
	return &issueUseCaseImpl{
		issueRepo:   issueRepo,
		depRepo:     depRepo,
		labelRepo:   labelRepo,
		counterRepo: counterRepo,
		commentRepo: commentRepo,
		cfgRepo:     cfgRepo,
		eventsRepo:  eventsRepo,
		labelUC:     labelUC,
		depUC:       depUC,
	}
}

type issueUseCaseImpl struct {
	issueRepo   IssueSQLRepository
	depRepo     DependencySQLRepository
	labelRepo   LabelSQLRepository
	counterRepo ChildCounterSQLRepository
	commentRepo CommentSQLRepository
	cfgRepo     ConfigSQLRepository
	eventsRepo  EventsSQLRepository
	labelUC     LabelUseCase
	depUC       DependencyUseCase
}

var _ IssueUseCase = (*issueUseCaseImpl)(nil)

func (u *issueUseCaseImpl) GetIssue(ctx context.Context, id string) (*types.Issue, error) {
	return u.get(ctx, id, false)
}

func (u *issueUseCaseImpl) AsOf(ctx context.Context, id, ref string) (*types.Issue, error) {
	if id == "" {
		return nil, fmt.Errorf("as of: id must not be empty")
	}
	issue, err := u.issueRepo.AsOf(ctx, id, ref)
	if err != nil {
		return nil, fmt.Errorf("as of %s @ %s: %w", id, ref, err)
	}
	return issue, nil
}

func (u *issueUseCaseImpl) GetWisp(ctx context.Context, id string) (*types.Issue, error) {
	return u.get(ctx, id, true)
}

func (u *issueUseCaseImpl) get(ctx context.Context, id string, useWisp bool) (*types.Issue, error) {
	if id == "" {
		return nil, fmt.Errorf("get: id must not be empty")
	}
	issue, err := u.issueRepo.Get(ctx, id, IssueTableOpts{UseWispsTable: useWisp})
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", id, err)
	}
	return issue, nil
}

func (u *issueUseCaseImpl) GetIssuesByIDs(ctx context.Context, ids []string) ([]*types.Issue, error) {
	return u.getByIDs(ctx, ids, false)
}

func (u *issueUseCaseImpl) RetiredIssueIDs(ctx context.Context, ids []string) (map[string]time.Time, error) {
	retired, err := u.issueRepo.RetiredIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("retired issue ids: %w", err)
	}
	return retired, nil
}

// GetMany passes straight through to the repository with no pre-check and no
// error wrapping, CountEdges's reason: the request's whole vocabulary is
// validated inside the shared body (issueops.ExecuteGetMany), and there is no
// second implementation for a wrapper here to protect.
func (u *issueUseCaseImpl) GetMany(ctx context.Context, request publicops.GetManyRequest) (publicops.GetManyResult, error) {
	return u.issueRepo.GetMany(ctx, request)
}

func (u *issueUseCaseImpl) FindWispDependentsRecursive(ctx context.Context, ids []string) (map[string]bool, error) {
	return u.issueRepo.FindWispDependentsRecursive(ctx, ids)
}

// ParticipatingIssueIDs passes straight through, FindWispDependentsRecursive's
// shape: an empty request reads nothing, and there is no vocabulary to check.
func (u *issueUseCaseImpl) ParticipatingIssueIDs(ctx context.Context, ids []string) (map[string]struct{}, error) {
	return u.issueRepo.ParticipatingIssueIDs(ctx, ids)
}

func (u *issueUseCaseImpl) GetWispsByIDs(ctx context.Context, ids []string) ([]*types.Issue, error) {
	return u.getByIDs(ctx, ids, true)
}

func (u *issueUseCaseImpl) getByIDs(ctx context.Context, ids []string, useWisp bool) ([]*types.Issue, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out, err := u.issueRepo.GetByIDs(ctx, ids, IssueTableOpts{UseWispsTable: useWisp})
	if err != nil {
		return nil, fmt.Errorf("getByIDs: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) UpdateIssue(ctx context.Context, id string, updates map[string]any, actor string) error {
	return u.update(ctx, id, updates, actor, false)
}

func (u *issueUseCaseImpl) UpdateWisp(ctx context.Context, id string, updates map[string]any, actor string) error {
	return u.update(ctx, id, updates, actor, true)
}

// CompareAndSetMetadataKey passes the plan straight through.
//
// No pre-check and no error wrapping, for the reason WalkDependencyTree gives:
// the request's whole vocabulary was validated before the transaction opened,
// and the refusals the body raises — storage.ErrNotFound for an id on neither
// plane — are typed sentinels both front doors classify.
func (u *issueUseCaseImpl) CompareAndSetMetadataKey(ctx context.Context, plan storage.CompareAndSetKeyPlan) (publicops.CompareAndSetKeyResult, bool, error) {
	return u.issueRepo.CompareAndSetMetadataKey(ctx, plan)
}

// ReleaseIssue passes the request straight through.
//
// No pre-check and no error wrapping, for the reason CompareAndSetMetadataKey
// gives: the request's whole vocabulary was validated before the transaction
// opened, and every refusal the body raises is a typed sentinel both front
// doors classify.
func (u *issueUseCaseImpl) ReleaseIssue(ctx context.Context, req publicops.ReleaseRequest) (publicops.ReleaseResult, bool, error) {
	return u.issueRepo.ReleaseIssue(ctx, req)
}

func (u *issueUseCaseImpl) update(ctx context.Context, id string, updates map[string]any, actor string, useWisp bool) error {
	if id == "" {
		return fmt.Errorf("update: id must not be empty")
	}
	if len(updates) == 0 {
		return nil
	}
	if err := validateCanonicalIssueUpdates(updates); err != nil {
		return err
	}
	if err := u.validateIssueTypeUpdate(ctx, updates); err != nil {
		return err
	}
	return u.issueRepo.Update(ctx, id, updates, actor, IssueTableOpts{UseWispsTable: useWisp})
}

// validateIssueTypeUpdate rejects an issue_type the configuration does not
// define. It reads the configured custom types, so unlike
// validateCanonicalIssueUpdates it needs the use case and a context.
func (u *issueUseCaseImpl) validateIssueTypeUpdate(ctx context.Context, updates map[string]any) error {
	rawType, ok := updates["issue_type"]
	if !ok {
		return nil
	}
	issueType, ok := rawType.(string)
	if !ok {
		return nil
	}
	customTypes, err := u.cfgRepo.GetCustomTypes(ctx)
	if err != nil {
		return fmt.Errorf("update: read custom types: %w", err)
	}
	if !types.IssueType(issueType).IsValidWithCustom(customTypes) {
		return fmt.Errorf("%w: invalid issue type: %s", storage.ErrValidation, issueType)
	}
	return nil
}

// validateCanonicalIssueUpdates rejects out-of-range values for the canonical
// scalar columns, and rejects values whose Go type the column cannot carry. An
// unsupported type used to fall through unvalidated and reach the SQL layer,
// which coerced it silently -- a title of 7 was stored as "7", and an int64
// priority or estimate skipped its range check entirely.
func validateCanonicalIssueUpdates(updates map[string]any) error {
	if value, ok := updates["title"]; ok {
		title, isString := value.(string)
		if !isString {
			return canonicalIssueUpdateTypeError("title", value, "string")
		}
		if err := types.ValidateIssueTitle(title); err != nil {
			return canonicalIssueUpdateValidationError("title", err)
		}
	}
	if value, ok := updates["priority"]; ok {
		priority, isInt := value.(int)
		if !isInt {
			return canonicalIssueUpdateTypeError("priority", value, "int")
		}
		if err := types.ValidateIssuePriority(priority); err != nil {
			return canonicalIssueUpdateValidationError("priority", err)
		}
	}
	if value, ok := updates["estimated_minutes"]; ok {
		var estimatedMinutes *int
		switch value := value.(type) {
		case int:
			estimatedMinutes = &value
		case *int:
			estimatedMinutes = value
		case nil:
			// Clearing the estimate; a nil estimate validates.
		default:
			return canonicalIssueUpdateTypeError("estimated_minutes", value, "int or *int")
		}
		if err := types.ValidateIssueEstimatedMinutes(estimatedMinutes); err != nil {
			return canonicalIssueUpdateValidationError("estimated_minutes", err)
		}
	}
	return nil
}

func canonicalIssueUpdateValidationError(field string, err error) error {
	return fmt.Errorf("%w: update field %q: %w", storage.ErrValidation, field, err)
}

func canonicalIssueUpdateTypeError(field string, value any, want string) error {
	return fmt.Errorf("%w: update field %q: expected %s, got %T", storage.ErrValidation, field, want, value)
}

func (u *issueUseCaseImpl) ClaimIssue(ctx context.Context, id, actor string) (ClaimResult, error) {
	return u.claim(ctx, id, actor, false, false)
}

func (u *issueUseCaseImpl) ClaimWisp(ctx context.Context, id, actor string) (ClaimResult, error) {
	return u.claim(ctx, id, actor, true, false)
}

// claim is the body of ClaimIssue and ClaimWisp. refuseBlocked is the
// lifecycle update's opt-in to the blocked-claim refusal (see
// IssueTableOpts.RefuseBlocked); the public claim methods never set it.
func (u *issueUseCaseImpl) claim(ctx context.Context, id, actor string, useWisp, refuseBlocked bool) (ClaimResult, error) {
	if id == "" {
		return ClaimResult{}, fmt.Errorf("claim: id must not be empty")
	}
	if actor == "" {
		return ClaimResult{}, fmt.Errorf("claim: actor must not be empty")
	}
	row, err := u.issueRepo.Claim(ctx, id, actor, IssueTableOpts{UseWispsTable: useWisp, RefuseBlocked: refuseBlocked})
	if err != nil {
		// The blocked-claim refusal already names the issue and its blockers,
		// and must read the same on every route, so it is not prefixed.
		var blocked *publicops.BlockedError
		if errors.As(err, &blocked) {
			return ClaimResult{}, err
		}
		return ClaimResult{}, fmt.Errorf("claim %s: %w", id, err)
	}
	if row.Updated {
		return ClaimResult{}, nil
	}
	if validation.ActorMatches(row.CurrentAssignee, actor) && row.CurrentStatus == types.StatusInProgress {
		return ClaimResult{AlreadyClaimed: true, PriorAssignee: actor, LeaseGranted: row.LeaseGranted}, nil
	}
	// The refusal carries the assignee and status the repository read back in
	// THIS transaction, so a caller reports who won without parsing the
	// message. The copy lives on the typed error, shared with the twin
	// (issueops.ClaimIssueInTx) that used to restate it — that is what bd-at6rc
	// asked for. The sentinel stays matchable through Unwrap, which the proxied
	// batch exit code keys on.
	//
	// A pool-assigned issue only loses the CAS for a non-assignee reason
	// (status changed underneath us), so it refuses on the status rather than
	// with a misleading held-by refusal.
	// Composed here rather than on the typed error, for the reason
	// issueops.ClaimIssueInTx gives: ClaimConflictError passes its wrapped
	// refusal through unchanged, so the fragments have to be in the wrapped
	// error or beads.ParseClaimConflict recovers nothing. This is the
	// domain-stack twin of that producer and must answer the same three ways
	// (bd-at6rc).
	refusal := fmt.Errorf("%w%s%s", storage.ErrNotClaimable, storage.NotClaimableStatusFragment, row.CurrentStatus)
	if row.CurrentAssignee != "" && !validation.ActorMatches(row.CurrentAssignee, actor) {
		switch {
		// Pool aliases refuse on the STATUS, checked first so a pool never
		// reaches the holder-steering copy below.
		case row.CurrentAssigneeIsPool:
			// refusal already names the status.
		case row.CurrentStatus == types.StatusOpen:
			// Never name a release command here (wy-yuclk): copy that names
			// one gets pattern-matched by batch agents into an unclaim+claim
			// steamroller of live claims. bd reclaim is safe to name because
			// it only recovers claims whose lease has already expired. The
			// parseable " by <assignee>" tail is deliberately absent, so the
			// holder is recovered from the typed field instead.
			refusal = fmt.Errorf("%w: already assigned to %q — coordinate with the holder; if their claim is abandoned (crashed agent), lease expiry will surface it for bd reclaim", storage.ErrAlreadyClaimed, row.CurrentAssignee)
		default:
			refusal = fmt.Errorf("%w%s%s", storage.ErrAlreadyClaimed, storage.ClaimedByFragment, row.CurrentAssignee)
		}
	}
	return ClaimResult{}, &publicops.ClaimConflictError{
		IssueID:  id,
		Assignee: row.CurrentAssignee,
		Status:   row.CurrentStatus,
		Err:      refusal,
	}
}

// labelPrefixPatchTarget evaluates a label patch that carries a replacement in
// LabelPatch order (the replacement, then RemoveLabelPrefixes, then AddLabels,
// then RemoveLabels) and returns the final set. An empty label in the
// replacement or the adds is dropped and an empty prefix matches nothing, as
// on the direct route.
func labelPrefixPatchTarget(replace []string, spec UpdateSpec) []string {
	target := make(map[string]struct{}, len(replace)+len(spec.AddLabels))
	for _, label := range replace {
		if label != "" && !hasAnyLabelPrefix(label, spec.RemoveLabelPrefixes) {
			target[label] = struct{}{}
		}
	}
	for _, label := range spec.AddLabels {
		if label != "" {
			target[label] = struct{}{}
		}
	}
	for _, label := range spec.RemoveLabels {
		delete(target, label)
	}
	out := make([]string, 0, len(target))
	for label := range target {
		out = append(out, label)
	}
	sort.Strings(out)
	return out
}

// labelPrefixRemovals resolves spec's RemoveLabelPrefixes, for a patch with no
// replacement, into the exact labels the Remove path drops: every label the
// issue holds in this transaction that a prefix matches, except one AddLabels
// puts back, plus spec's own RemoveLabels, which win over an add. ApplyUpdate
// writes AddLabels before RemoveLabels, so the pair lands LabelPatch order.
// A legacy empty-string label row matches no prefix and is left alone, as
// the direct route leaves it.
//
// changed reports whether the edit leaves a different set than the one read:
// a label it removes is held, or a label it adds is new and not removed again.
// ApplyUpdate rewrites the label coordination cell only then, as the direct
// route does only for a patch that changes the set.
func (u *issueUseCaseImpl) labelPrefixRemovals(ctx context.Context, id string, spec UpdateSpec, useWisp bool) (remove []string, changed bool, err error) {
	var current []string
	if useWisp {
		current, err = u.labelUC.GetWispLabels(ctx, id)
	} else {
		current, err = u.labelUC.GetLabels(ctx, id)
	}
	if err != nil {
		return nil, false, fmt.Errorf("ApplyUpdate: read labels of %s: %w", id, err)
	}
	added := make(map[string]bool, len(spec.AddLabels))
	for _, label := range spec.AddLabels {
		added[label] = true
	}
	remove = append([]string(nil), spec.RemoveLabels...)
	for _, label := range current {
		if !added[label] && hasAnyLabelPrefix(label, spec.RemoveLabelPrefixes) {
			remove = append(remove, label)
		}
	}
	held := make(map[string]bool, len(current))
	for _, label := range current {
		held[label] = true
	}
	removed := make(map[string]bool, len(remove))
	for _, label := range remove {
		removed[label] = true
		if held[label] {
			changed = true
		}
	}
	for _, label := range spec.AddLabels {
		if label != "" && !held[label] && !removed[label] {
			changed = true
		}
	}
	return remove, changed, nil
}

func hasAnyLabelPrefix(label string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if prefix != "" && strings.HasPrefix(label, prefix) {
			return true
		}
	}
	return false
}

// hasNonEmptyLabelPrefix reports whether prefixes names one that can match a
// label (an empty prefix matches nothing): only then did the edit choose its
// deletions from the set it read, issueops' labelPatchReadsTheSet rule.
func hasNonEmptyLabelPrefix(prefixes []string) bool {
	for _, prefix := range prefixes {
		if prefix != "" {
			return true
		}
	}
	return false
}

// ApplyUpdate applies spec's guarded field updates and returns the resulting
// issue. When ExpectedAssignee is set, the guard compares under
// validation.ActorMatches, not verbatim ==, so two spellings of the same
// identity (ga-wzl83) don't false-mismatch — the unit-of-work twin of
// issueops.CheckExpectedFieldsInTx's SQL-CAS guard; both paths of
// AuthorizeAssigneeTransferWithPools already made this fix, this was the
// third, previously-split verbatim-comparison surface (ga-5ksp5, gate review
// on #5439).
func (u *issueUseCaseImpl) ApplyUpdate(ctx context.Context, id string, spec UpdateSpec, actor string) (*types.Issue, error) {
	if id == "" {
		return nil, fmt.Errorf("ApplyUpdate: id must not be empty")
	}

	useWisp, err := u.isWispID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("ApplyUpdate %s: %w", id, err)
	}

	if spec.ExpectedVersion != nil || spec.ExpectedAssignee != nil || spec.ExpectedStatus != nil {
		var current *types.Issue
		if useWisp {
			current, err = u.GetWisp(ctx, id)
		} else {
			current, err = u.GetIssue(ctx, id)
		}
		if err != nil {
			return nil, fmt.Errorf("ApplyUpdate: read %s for guards: %w", id, err)
		}
		if current == nil {
			return nil, fmt.Errorf("%w: issue %s", storage.ErrNotFound, id)
		}
		if spec.ExpectedVersion != nil && current.RowVersion != *spec.ExpectedVersion {
			return nil, &storage.VersionMismatchError{Expected: *spec.ExpectedVersion, Current: current.RowVersion}
		}
		if spec.ExpectedAssignee != nil && !validation.ActorMatches(current.Assignee, *spec.ExpectedAssignee) {
			return nil, fmt.Errorf("%w: %s is held by %q, expected %q",
				storage.ErrAssigneeMismatch, id, current.Assignee, *spec.ExpectedAssignee)
		}
		if spec.ExpectedStatus != nil && string(current.Status) != *spec.ExpectedStatus {
			return nil, fmt.Errorf("%w: %s has status %q, expected %q",
				storage.ErrStatusMismatch, id, current.Status, *spec.ExpectedStatus)
		}
		// Even with fields present, a no-op field patch can leave only
		// the label changes. They do not rewrite row_lock.
		if spec.SetLabels != nil || len(spec.AddLabels)+len(spec.RemoveLabels)+len(spec.RemoveLabelPrefixes) > 0 {
			if err := u.issueRepo.CoordinateGuardedLabels(ctx, id); err != nil {
				return nil, fmt.Errorf("ApplyUpdate: %w", err)
			}
		}
	}

	// Validate the requested field values before anything mutates. The claim
	// below writes assignee and status, so a spec that pairs Claim with an
	// invalid field used to leave the issue claimed by an update that never
	// applied.
	if err := validateCanonicalIssueUpdates(spec.Fields); err != nil {
		return nil, err
	}
	if err := u.validateIssueTypeUpdate(ctx, spec.Fields); err != nil {
		return nil, err
	}

	if spec.Claim {
		if _, err := u.claim(ctx, id, actor, useWisp, !spec.ForceClaimBlocked); err != nil {
			return nil, err
		}
	}

	if len(spec.Fields) > 0 {
		if useWisp {
			if err := u.UpdateWisp(ctx, id, spec.Fields, actor); err != nil {
				return nil, err
			}
		} else {
			if err := u.UpdateIssue(ctx, id, spec.Fields, actor); err != nil {
				return nil, err
			}
		}
	}

	if len(spec.RemoveLabelPrefixes) > 0 {
		if spec.SetLabels != nil {
			// A replacement is a whole-set write already: resolve the patch
			// to its final set and let the diffing SetLabels path write only
			// what differs.
			target := labelPrefixPatchTarget(*spec.SetLabels, spec)
			spec.SetLabels = &target
			spec.AddLabels = nil
			spec.RemoveLabels = nil
		} else {
			// Without one the patch stays an Add/Remove edit, as on the
			// direct route: the prefixes resolve, against this transaction's
			// labels, into the exact labels they drop, and the Add and Remove
			// paths below write only rows that change. Clearing and re-adding
			// the dimension's one existing value is then a true no-op that
			// writes no row, event or coordination cell.
			remove, changed, err := u.labelPrefixRemovals(ctx, id, spec, useWisp)
			if err != nil {
				return nil, err
			}
			spec.RemoveLabels = remove
			// The removals came from the set just read, so an overlapping
			// set-reading edit of this issue must conflict at commit and
			// replay against the set this one commits (GH#5657). A
			// replacement goes through SetLabels below, which touches the
			// cell itself.
			if changed && hasNonEmptyLabelPrefix(spec.RemoveLabelPrefixes) {
				if err := u.labelRepo.TouchCoordination(ctx, id, LabelOpts{UseWispsTable: useWisp}); err != nil {
					return nil, fmt.Errorf("ApplyUpdate: %w", err)
				}
			}
		}
	}

	if spec.SetLabels != nil {
		if useWisp {
			if err := u.labelUC.SetWispLabels(ctx, id, *spec.SetLabels, actor); err != nil {
				return nil, err
			}
		} else {
			if err := u.labelUC.SetLabels(ctx, id, *spec.SetLabels, actor); err != nil {
				return nil, err
			}
		}
	}
	if len(spec.AddLabels) > 0 {
		if useWisp {
			if err := u.labelUC.AddWispLabels(ctx, id, spec.AddLabels, actor); err != nil {
				return nil, err
			}
		} else {
			if err := u.labelUC.AddLabels(ctx, id, spec.AddLabels, actor); err != nil {
				return nil, err
			}
		}
	}
	if len(spec.RemoveLabels) > 0 {
		if useWisp {
			if err := u.labelUC.RemoveWispLabels(ctx, id, spec.RemoveLabels, actor); err != nil {
				return nil, err
			}
		} else {
			if err := u.labelUC.RemoveLabels(ctx, id, spec.RemoveLabels, actor); err != nil {
				return nil, err
			}
		}
	}

	if spec.Reparent != nil {
		if useWisp {
			if err := u.depUC.ReparentWisp(ctx, id, *spec.Reparent, actor); err != nil {
				return nil, err
			}
		} else {
			if err := u.depUC.Reparent(ctx, id, *spec.Reparent, actor); err != nil {
				return nil, err
			}
		}
	}

	if spec.Persistence != nil {
		if _, err := u.issueRepo.MovePersistence(ctx, id, *spec.Persistence, actor); err != nil {
			return nil, fmt.Errorf("ApplyUpdate: move persistence for %s: %w", id, err)
		}
		useWisp, err = u.isWispID(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("ApplyUpdate: re-locate %s after persistence move: %w", id, err)
		}
	}

	var issue *types.Issue
	if useWisp {
		issue, err = u.GetWisp(ctx, id)
	} else {
		issue, err = u.GetIssue(ctx, id)
	}
	if err != nil {
		return nil, fmt.Errorf("ApplyUpdate: re-fetch %s: %w", id, err)
	}
	return issue, nil
}

func (u *issueUseCaseImpl) isWispID(ctx context.Context, id string) (bool, error) {
	found, err := u.issueRepo.Exists(ctx, id, IssueTableOpts{UseWispsTable: true})
	if err != nil {
		if dberrors.IsTableNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("probe wisps table: %w", err)
	}
	return found, nil
}

// PromoteWisp moves an active wisp to the Dolt-versioned issues plane,
// preserving its id, wisp_type, labels, dependencies, events, and comments.
// One-way: the promoted row is no longer ephemeral, so purge won't reclaim
// it. The repository error passes through unwrapped. `bd promote` does not
// call it: the proxied-server route runs issueops.Promote, whose move is
// ApplyUpdate's persistence branch (MovePersistence), which also carries the
// child counter.
func (u *issueUseCaseImpl) PromoteWisp(ctx context.Context, id, actor string) error {
	if id == "" {
		return fmt.Errorf("promote wisp: id must not be empty")
	}
	return u.issueRepo.PromoteFromEphemeral(ctx, id, actor)
}

func (u *issueUseCaseImpl) SearchIssues(ctx context.Context, query string, filter types.IssueFilter) (SearchPage, error) {
	out, err := u.issueRepo.SearchAcrossIssuesAndWisps(ctx, query, filter)
	if err != nil {
		return SearchPage{}, fmt.Errorf("SearchIssues: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) SearchWispsPlane(ctx context.Context, query string, filter types.IssueFilter) ([]*types.Issue, error) {
	out, err := u.issueRepo.SearchWispsPlane(ctx, query, filter)
	if err != nil {
		return nil, fmt.Errorf("SearchWispsPlane: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) SearchIssueIDs(ctx context.Context, query string, filter types.IssueFilter) ([]string, error) {
	out, err := u.issueRepo.SearchIssueIDs(ctx, query, filter)
	if err != nil {
		return nil, fmt.Errorf("SearchIssueIDs: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) SearchIssuesWithCounts(ctx context.Context, query string, filter types.IssueFilter) (SearchCountsPage, error) {
	out, err := u.issueRepo.SearchAcrossIssuesAndWispsWithCounts(ctx, query, filter)
	if err != nil {
		return SearchCountsPage{}, fmt.Errorf("SearchIssuesWithCounts: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) GetReadyWork(ctx context.Context, filter types.WorkFilter) (SearchPage, error) {
	out, err := u.issueRepo.GetReadyWork(ctx, filter)
	if err != nil {
		return SearchPage{}, fmt.Errorf("GetReadyWork: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) GetReadyWorkWithCounts(ctx context.Context, filter types.WorkFilter) (SearchCountsPage, error) {
	out, err := u.issueRepo.GetReadyWorkWithCounts(ctx, filter)
	if err != nil {
		return SearchCountsPage{}, fmt.Errorf("GetReadyWorkWithCounts: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) GetDescendants(ctx context.Context, rootID string, filter types.IssueFilter) ([]*types.Issue, error) {
	if rootID == "" {
		return nil, fmt.Errorf("GetDescendants: rootID must not be empty")
	}
	out, err := u.issueRepo.GetDescendants(ctx, rootID, filter)
	if err != nil {
		return nil, fmt.Errorf("GetDescendants: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) CreateIssue(ctx context.Context, params CreateIssueParams, actor string) (CreateIssueResult, error) {
	return u.create(ctx, params, actor, false)
}

func (u *issueUseCaseImpl) CreateWisp(ctx context.Context, params CreateIssueParams, actor string) (CreateIssueResult, error) {
	return u.create(ctx, params, actor, true)
}

func (u *issueUseCaseImpl) create(ctx context.Context, params CreateIssueParams, actor string, useWisp bool) (CreateIssueResult, error) {
	if params.Issue == nil {
		return CreateIssueResult{}, fmt.Errorf("create: Issue must not be nil")
	}
	issue := params.Issue

	if issue.Status == "" {
		issue.Status = types.StatusOpen
	}

	// Set CreatedAt before the mint path: GenerateHashID hashes timestamp,
	// so it must be stable across the candidate loop and the eventual
	// db.Insert (which would otherwise normalize a zero value to a later
	// time and break candidate reproducibility on retry).
	if issue.CreatedAt.IsZero() {
		issue.CreatedAt = time.Now().UTC()
	}

	explicitID := createIDNamedByCaller(params)
	switch {
	case params.ExplicitID != "":
		issue.ID = params.ExplicitID
	case params.ParentID != "":
		childID, err := u.counterRepo.NextChildID(ctx, params.ParentID, ChildCounterOpts{UseWispsTable: useWisp})
		if err != nil {
			return CreateIssueResult{}, fmt.Errorf("create: next child ID for %s: %w", params.ParentID, err)
		}
		issue.ID = childID
	case issue.ID == "":
		minted, err := u.mintTopLevelID(ctx, issue, actor, useWisp, params.ClaimedIDs)
		if err != nil {
			return CreateIssueResult{}, fmt.Errorf("create: mint top-level ID: %w", err)
		}
		issue.ID = minted
	}

	if params.CreateOnly && params.ExplicitID != "" && !params.ForcePrefix {
		configuredPrefix, err := u.cfgRepo.GetConfig(ctx, "issue_prefix")
		if err != nil {
			return CreateIssueResult{}, fmt.Errorf("create: read issue prefix: %w", err)
		}
		allowedPrefixes, err := u.cfgRepo.GetConfig(ctx, "allowed_prefixes")
		if err != nil {
			return CreateIssueResult{}, fmt.Errorf("create: read allowed prefixes: %w", err)
		}
		if err := validateExplicitIDPrefix(issue.ID, strings.TrimSuffix(configuredPrefix, "-"), allowedPrefixes); err != nil {
			return CreateIssueResult{}, fmt.Errorf("create: explicit ID prefix: %w", err)
		}
	}

	if params.DiscoveredFromParent != "" {
		if parent, err := u.GetIssue(ctx, params.DiscoveredFromParent); err == nil && parent.SourceRepo != "" {
			issue.SourceRepo = parent.SourceRepo
		}
	}

	// Strict inserts and explicit upserts already take the ID cell in
	// Insert. A generated ID can be reused after a non-retaining delete.
	if !params.CreateOnly && !explicitID {
		if err := u.issueRepo.CoordinateGeneratedID(ctx, issue.ID); err != nil {
			return CreateIssueResult{}, fmt.Errorf("create: coordinate generated ID: %w", err)
		}
	}
	insertOpts := InsertIssueOpts{UseWispsTable: useWisp, CreateOnly: params.CreateOnly, ExplicitID: explicitID}
	if err := u.issueRepo.Insert(ctx, issue, actor, insertOpts); err != nil {
		return CreateIssueResult{}, fmt.Errorf("create: insert: %w", err)
	}

	if len(params.Comments) > 0 {
		issue.Comments = make([]*types.Comment, 0, len(params.Comments))
		for _, comment := range params.Comments {
			if comment == nil {
				return CreateIssueResult{}, fmt.Errorf("create: comment must not be nil")
			}
			copy := *comment
			copy.IssueID = issue.ID
			if copy.Author == "" {
				copy.Author = actor
			}
			inserted, err := u.commentRepo.InsertRecord(ctx, &copy, CommentOpts{UseWispsTable: useWisp})
			if err != nil {
				return CreateIssueResult{}, fmt.Errorf("create: insert comment: %w", err)
			}
			issue.Comments = append(issue.Comments, inserted)
		}
	}

	result := CreateIssueResult{Issue: issue}

	if params.ParentID != "" {
		pcDep := &types.Dependency{
			IssueID:     issue.ID,
			DependsOnID: params.ParentID,
			Type:        types.DepParentChild,
		}
		if err := u.depRepo.Insert(ctx, pcDep, actor, DepInsertOpts{UseWispsTable: useWisp}); err != nil {
			return result, fmt.Errorf("create: add parent-child dep: %w", err)
		}
		result.PostCreateWrites = true
	}

	if params.InheritLabelsFromParent && params.ParentID != "" {
		parentIsWisp, err := u.isWispID(ctx, params.ParentID)
		if err != nil {
			return result, fmt.Errorf("create: determine parent tier for label inheritance from %s: %w", params.ParentID, err)
		}
		parentLabels, err := u.labelRepo.List(ctx, params.ParentID, LabelOpts{UseWispsTable: parentIsWisp})
		switch {
		case dberrors.IsTableNotExist(err):
			// Older schemas may lack the wisp label table; nothing to inherit.
		case err != nil:
			// Swallowing this silently created children missing their
			// inherited labels (bd-6dnrw.44 P3); the create is transactional,
			// so failing loud is safe.
			return result, fmt.Errorf("create: read parent labels for inheritance from %s: %w", params.ParentID, err)
		default:
			existing := make(map[string]bool, len(params.Labels))
			for _, l := range params.Labels {
				existing[l] = true
			}
			for _, l := range parentLabels {
				if !existing[l] {
					result.InheritedLabels = append(result.InheritedLabels, l)
				}
			}
		}
	}

	for _, label := range params.Labels {
		if err := u.labelRepo.Insert(ctx, issue.ID, label, actor, LabelOpts{UseWispsTable: useWisp}); err != nil {
			return result, fmt.Errorf("create: add label %s: %w", label, err)
		}
		result.PostCreateWrites = true
	}
	for _, label := range result.InheritedLabels {
		if err := u.labelRepo.Insert(ctx, issue.ID, label, actor, LabelOpts{UseWispsTable: useWisp}); err != nil {
			return result, fmt.Errorf("create: add inherited label %s: %w", label, err)
		}
		result.PostCreateWrites = true
	}

	for _, spec := range params.Dependencies {
		dep := &types.Dependency{
			IssueID:     issue.ID,
			DependsOnID: spec.TargetID,
			Type:        spec.Type,
			Metadata:    spec.Metadata,
			ThreadID:    spec.ThreadID,
		}
		if spec.SwapDirection {
			dep.IssueID, dep.DependsOnID = dep.DependsOnID, dep.IssueID
		}
		depSourceIsWisp, err := u.isWispID(ctx, dep.IssueID)
		if err != nil {
			return result, fmt.Errorf("create: determine dep source tier for %s: %w", dep.IssueID, err)
		}
		if err := u.depRepo.Insert(ctx, dep, actor, DepInsertOpts{UseWispsTable: depSourceIsWisp}); err != nil {
			return result, fmt.Errorf("create: add dep %s -> %s: %w", dep.IssueID, dep.DependsOnID, err)
		}
		result.PostCreateWrites = true
	}

	if params.WaitsFor != nil {
		// Spawner identity is the depends_on_id; metadata carries the gate.
		dep, err := types.NewWaitsForDependency(issue.ID, params.WaitsFor.SpawnerID, params.WaitsFor.Gate)
		if err != nil {
			return result, fmt.Errorf("create: marshal waits-for meta: %w", err)
		}
		if err := u.depRepo.Insert(ctx, dep, actor, DepInsertOpts{UseWispsTable: useWisp}); err != nil {
			return result, fmt.Errorf("create: add waits-for: %w", err)
		}
		result.PostCreateWrites = true
	}

	return result, nil
}

func validateExplicitIDPrefix(id, prefix, allowedPrefixes string) error {
	if strings.HasPrefix(id, prefix+"-") {
		return nil
	}
	for _, allowed := range strings.Split(allowedPrefixes, ",") {
		allowed = strings.TrimSpace(allowed)
		if allowed != "" && strings.HasPrefix(id, allowed+"-") {
			return nil
		}
	}
	return fmt.Errorf("%w: issue ID %s does not match configured prefix %s", storage.ErrPrefixMismatch, id, prefix)
}

func (u *issueUseCaseImpl) CreateIssues(ctx context.Context, params []CreateIssueParams, actor string) (CreateIssuesResult, error) {
	return u.createMany(ctx, params, actor, false)
}

func (u *issueUseCaseImpl) CreateWisps(ctx context.Context, params []CreateIssueParams, actor string) (CreateIssuesResult, error) {
	return u.createMany(ctx, params, actor, true)
}

func (u *issueUseCaseImpl) createMany(ctx context.Context, params []CreateIssueParams, actor string, useWisp bool) (CreateIssuesResult, error) {
	result := CreateIssuesResult{}
	for i := range params {
		r, err := u.create(ctx, params[i], actor, useWisp)
		if err != nil {
			return result, fmt.Errorf("createMany[%d]: %w", i, err)
		}
		result.Issues = append(result.Issues, r.Issue)
	}
	return result, nil
}

func (u *issueUseCaseImpl) ApplyIssueGraph(ctx context.Context, plan GraphPlan, actor string) (GraphApplyResult, error) {
	return u.applyGraph(ctx, plan, actor, false)
}

func (u *issueUseCaseImpl) ApplyWispGraph(ctx context.Context, plan GraphPlan, actor string) (GraphApplyResult, error) {
	return u.applyGraph(ctx, plan, actor, true)
}

func (u *issueUseCaseImpl) applyGraph(ctx context.Context, plan GraphPlan, actor string, useWisp bool) (GraphApplyResult, error) {
	keyToID := make(map[string]string, len(plan.Nodes))
	pendingAssignees := make(map[int]string, len(plan.Nodes))

	// Pass 1 — create every node as a top-level issue. We deliberately do
	// not pass ParentID to u.create: graph nodes with parent_key/parent_id
	// receive top-level hash (or counter) IDs and have their parent linkage
	// added as a separate parent-child dep below. This matches embedded
	// executeGraphApply (cmd/bd/graph_apply.go) and lets children precede
	// parents in plan order — keyToID is only consulted after every node
	// has minted its ID.
	for i, node := range plan.Nodes {
		if node.Issue == nil {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: node %d (key=%q) has nil Issue", i, node.Key)
		}
		// The whole plan routes to one table, so every node's storage class
		// must match. The CLI pre-validates this; guard here too so other
		// callers cannot route wisp-flagged issues into the durable table.
		if nodeWisp := node.Issue.Ephemeral || node.Issue.NoHistory; nodeWisp != useWisp {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: node %q storage class (ephemeral=%t, no_history=%t) does not match plan routing (wisp=%t)", node.Key, node.Issue.Ephemeral, node.Issue.NoHistory, useWisp)
		}

		if node.AssignAfterCreate {
			pendingAssignees[i] = node.Assignee
			node.Issue.Assignee = ""
		} else if node.Assignee != "" {
			node.Issue.Assignee = node.Assignee
		}

		params := CreateIssueParams{
			Issue:  node.Issue,
			Labels: node.Labels,
		}
		r, err := u.create(ctx, params, actor, useWisp)
		if err != nil {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: node %q: %w", node.Key, err)
		}
		keyToID[node.Key] = r.Issue.ID
	}

	// Pass 2 — resolve MetadataRefs now that every node has a minted ID.
	// Merges the resolved IDs into the issue's existing metadata JSON and
	// writes the result back via Update. Kept inside applyGraph so the CLI
	// cannot bypass this step; the proxied caller used to do it post-call.
	for _, node := range plan.Nodes {
		if len(node.MetadataRefs) == 0 {
			continue
		}
		metaJSON, err := types.MergeMetadataRefs(node.Issue.Metadata, node.MetadataRefs, keyToID)
		if err != nil {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: node %q: %w", node.Key, err)
		}
		updates := map[string]any{"metadata": metaJSON}
		if err := u.issueRepo.Update(ctx, keyToID[node.Key], updates, actor, IssueTableOpts{UseWispsTable: useWisp}); err != nil {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: node %q: updating metadata refs: %w", node.Key, err)
		}
	}

	// Build the (childID, parentID) pair set and validate that any planned
	// parent-child link does not close a cycle through planned edges or
	// already-existing dependencies in the store. This must run before any
	// dep inserts to catch the violation before we've written anything.
	parentDepPairs := graphParentDepPairs(plan.Nodes, keyToID)
	newSchedulingEdges := make([][2]string, 0, len(plan.Nodes)+len(plan.Edges))
	if err := u.validatePlannedBlockingPaths(ctx, plan, keyToID, parentDepPairs); err != nil {
		return GraphApplyResult{}, err
	}
	if err := u.validatePlannedBlockingCycles(ctx, plan, keyToID); err != nil {
		return GraphApplyResult{}, err
	}
	// Preserve failure-before-write for explicit edges that conflict directly
	// with an implicit node parent relationship. Parent-first mutation below is
	// for transitive hierarchy visibility, not for deferring structural errors.
	for i, edge := range plan.Edges {
		fromID := resolveEdgeRef(edge.FromKey, edge.FromID, keyToID)
		if fromID == "" {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d references undefined from_key %q", i, edge.FromKey)
		}
		toID := resolveEdgeRef(edge.ToKey, edge.ToID, keyToID)
		if toID == "" {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d references undefined to_key %q", i, edge.ToKey)
		}
		depType := edge.Type
		if depType == "" {
			depType = types.DepBlocks
		}
		if parentDepPairs[depPairKey(fromID, toID)] && depType != types.DepParentChild {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d %s->%s duplicates a parent-child relationship with dependency type %q", i, fromID, toID, depType)
		}
		if parentDepPairs[depPairKey(toID, fromID)] && cycleRelevantDepType(depType) {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d %s->%s creates a blocking reverse of a parent-child relationship", i, fromID, toID)
		}
	}

	// Pass 3 — insert node parent-child deps now that all IDs are known. These
	// must be visible before any blocking edge in the same plan so the storage
	// hierarchy guard evaluates existing + planned ancestry.
	for _, node := range plan.Nodes {
		parentID := node.ParentID
		if node.ParentKey != "" {
			parentID = keyToID[node.ParentKey]
		}
		if parentID == "" {
			continue
		}
		childID := keyToID[node.Key]
		dep := &types.Dependency{
			IssueID:     childID,
			DependsOnID: parentID,
			Type:        types.DepParentChild,
		}
		if err := u.depRepo.Insert(ctx, dep, actor, DepInsertOpts{UseWispsTable: useWisp}); err != nil {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: node %q: parent-child dep %s->%s: %w", node.Key, childID, parentID, err)
		}
		newSchedulingEdges = append(newSchedulingEdges, [2]string{childID, parentID})
	}

	// Pass 4 — insert explicit edge deps in two stable phases: all additional
	// parent-child edges first, then every other type. Deduplicate against the
	// node parent-child pairs:
	//   - Same pair, parent-child type → skip (pass 3 already inserted it).
	//   - Same pair, different type   → error (conflicting edge over a parent-child link).
	//   - Reverse pair, blocking type → error (creates a parent → child blocking cycle).
	//
	// The blocking-only whole-graph preflight above gives early, edge-specific
	// errors. Repository Insert remains the defensive authority for the broader
	// blocks + conditional-blocks + parent-child scheduling graph.
	for phase := 0; phase < 2; phase++ {
		parentPhase := phase == 0
		for i, edge := range plan.Edges {
			fromID := resolveEdgeRef(edge.FromKey, edge.FromID, keyToID)
			if fromID == "" {
				return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d references undefined from_key %q", i, edge.FromKey)
			}
			toID := resolveEdgeRef(edge.ToKey, edge.ToID, keyToID)
			if toID == "" {
				return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d references undefined to_key %q", i, edge.ToKey)
			}
			depType := edge.Type
			if depType == "" {
				depType = types.DepBlocks
			}
			if (depType == types.DepParentChild) != parentPhase {
				continue
			}

			if parentDepPairs[depPairKey(fromID, toID)] {
				if depType == types.DepParentChild {
					continue
				}
				return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d %s->%s duplicates a parent-child relationship with dependency type %q", i, fromID, toID, depType)
			}
			if parentDepPairs[depPairKey(toID, fromID)] && cycleRelevantDepType(depType) {
				return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d %s->%s creates a blocking reverse of a parent-child relationship", i, fromID, toID)
			}

			dep, err := types.NewGraphEdgeDependency(fromID, toID, depType, edge.Gate, edge.SpawnerKey, edge.SpawnerID, edge.ThreadID, keyToID)
			if err != nil {
				return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d: %w", i, err)
			}
			if err := u.depRepo.Insert(ctx, dep, actor, DepInsertOpts{UseWispsTable: useWisp}); err != nil {
				return GraphApplyResult{}, fmt.Errorf("applyGraph: edge %d (%s -> %s): %w", i, fromID, toID, err)
			}
			if types.IsSchedulingEdge(depType) {
				newSchedulingEdges = append(newSchedulingEdges, [2]string{fromID, toID})
			}
		}

		// Per-node inline deps in stable order for this phase, resolved by the
		// same shared builder as the embedded executeGraphApply (cmd/bd/graph_apply.go).
		for _, node := range plan.Nodes {
			for _, nd := range node.Deps {
				dep, err := types.NewGraphNodeDependency(keyToID[node.Key], nd.Type, nd.Target, keyToID)
				if err != nil {
					return GraphApplyResult{}, fmt.Errorf("applyGraph: node %q: %w", node.Key, err)
				}
				if (dep.Type == types.DepParentChild) != parentPhase {
					continue
				}
				if err := u.depRepo.Insert(ctx, dep, actor, DepInsertOpts{UseWispsTable: useWisp}); err != nil {
					return GraphApplyResult{}, fmt.Errorf("applyGraph: node %q: adding dep to %q: %w", node.Key, nd.Target, err)
				}
				if types.IsSchedulingEdge(dep.Type) {
					newSchedulingEdges = append(newSchedulingEdges, [2]string{dep.IssueID, dep.DependsOnID})
				}
			}
		}
	}
	if cyclePath, err := u.depRepo.CycleThroughEdges(ctx, newSchedulingEdges); err != nil {
		return GraphApplyResult{}, fmt.Errorf("applyGraph: final cycle check: %w", err)
	} else if cyclePath != "" {
		return GraphApplyResult{}, fmt.Errorf("applyGraph: dependency cycle would be created: %s", cyclePath)
	}

	// Pass 5 — apply deferred assignees.
	for i, assignee := range pendingAssignees {
		if assignee == "" {
			continue
		}
		id := keyToID[plan.Nodes[i].Key]
		if err := u.issueRepo.Update(ctx, id, map[string]any{"assignee": assignee}, actor, IssueTableOpts{UseWispsTable: useWisp}); err != nil {
			return GraphApplyResult{}, fmt.Errorf("applyGraph: node %q: defer assignee: %w", plan.Nodes[i].Key, err)
		}
	}

	return GraphApplyResult{IDs: keyToID}, nil
}

// graphParentDepPairs encodes the (childID, parentID) parent-child pairs
// implied by the plan's node ParentKey/ParentID fields. Used by applyGraph
// to dedup explicit edges against implicit parent-child relationships and
// to seed the in-memory adjacency for live cycle detection.
func graphParentDepPairs(nodes []GraphNode, keyToID map[string]string) map[string]bool {
	pairs := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		parentID := n.ParentID
		if n.ParentKey != "" {
			parentID = keyToID[n.ParentKey]
		}
		childID := keyToID[n.Key]
		if childID == "" || parentID == "" {
			continue
		}
		pairs[depPairKey(childID, parentID)] = true
	}
	return pairs
}

// depPairKey encodes an ordered (issueID, dependsOnID) pair using a NUL
// separator so the two halves can be recovered unambiguously without ID
// characters colliding with the delimiter.
func depPairKey(issueID, dependsOnID string) string {
	return issueID + "\x00" + dependsOnID
}

// depPairIDs decodes a key produced by depPairKey, returning (from, to, ok).
func depPairIDs(pair string) (string, string, bool) {
	for i := 0; i < len(pair); i++ {
		if pair[i] == 0 {
			return pair[:i], pair[i+1:], true
		}
	}
	return "", "", false
}

// cycleRelevantDepType returns true for dep types whose presence in the
// reverse direction of a parent-child link would form a cycle.
func cycleRelevantDepType(t types.DependencyType) bool {
	return t == types.DepBlocks || t == types.DepConditionalBlocks
}

// readyPathDepType reports whether a dependency type affects ready-work. It is
// the broad predicate used when walking existing deps for parent→child
// blocking-path validation, in contrast to the blocking-only
// cycleRelevantDepType used by the early pure-blocking preflight. The two must
// stay distinct: narrowing the parent-path walk would miss real ready-work
// deadlocks, while it may additionally reject a return path through waits-for.
func readyPathDepType(t types.DependencyType) bool {
	return t.AffectsReadyWork()
}

// resolveEdgeRef returns the ID for an edge endpoint: the explicit id when set
// (an ID override wins over a plan-local key, matching the CLI embedded path),
// else the keyToID lookup. Returns "" when neither resolves, which the caller
// should treat as a structural error.
func resolveEdgeRef(key, id string, keyToID map[string]string) string {
	if id != "" {
		return id
	}
	return keyToID[key]
}

// validatePlannedBlockingPaths rejects plans that would close a cycle
// once the parent-child deps are inserted. The adjacency it walks combines
// the planned parent-child pairs (child → parent), the cycle-relevant
// planned edges (excluding reverse-of-parent-child which is rejected by
// applyGraph's dedup pass), and live AffectsReadyWork dependencies pulled
// lazily from the store via depRepo. Mirrors embedded
// validateGraphApplyPlannedParentBlockingPaths.
func (u *issueUseCaseImpl) validatePlannedBlockingPaths(
	ctx context.Context,
	plan GraphPlan,
	keyToID map[string]string,
	parentDepPairs map[string]bool,
) error {
	adj := make(map[string][]string)
	for pair := range parentDepPairs {
		fromID, toID, ok := depPairIDs(pair)
		if ok {
			adj[fromID] = append(adj[fromID], toID)
		}
	}
	for _, edge := range plan.Edges {
		depType := edge.Type
		if depType == "" {
			depType = types.DepBlocks
		}
		if !readyPathDepType(depType) {
			continue
		}
		fromID := resolveEdgeRef(edge.FromKey, edge.FromID, keyToID)
		toID := resolveEdgeRef(edge.ToKey, edge.ToID, keyToID)
		if fromID == "" || toID == "" {
			continue
		}
		// Skip the reverse-of-parent-child case for cycle-relevant types —
		// applyGraph's edge dedup already errors on those with a clearer
		// message, so we don't want them showing up here as ambiguous
		// "blocking path" errors.
		if cycleRelevantDepType(depType) && parentDepPairs[depPairKey(toID, fromID)] {
			continue
		}
		adj[fromID] = append(adj[fromID], toID)
	}

	depCache := make(map[string][]*types.Dependency)
	for _, node := range plan.Nodes {
		parentID := node.ParentID
		if node.ParentKey != "" {
			parentID = keyToID[node.ParentKey]
		}
		childID := keyToID[node.Key]
		if childID == "" || parentID == "" {
			continue
		}
		hasPath, err := u.graphHasPath(ctx, adj, depCache, parentID, childID, readyPathDepType)
		if err != nil {
			return err
		}
		if hasPath {
			return fmt.Errorf("applyGraph: node %q: planned blocking dependencies create a path from parent %q to child %q", node.Key, parentID, childID)
		}
	}
	return nil
}

// validatePlannedBlockingCycles rejects planned blocking edges that would close
// a blocking-dependency cycle, evaluated whole-graph before any insert. It
// mirrors embedded validateGraphApplyPlannedBlockingCycles. This early
// preflight is intentionally restricted to blocking edges; repository Insert
// subsequently enforces the combined scheduling graph for every stored edge.
func (u *issueUseCaseImpl) validatePlannedBlockingCycles(
	ctx context.Context,
	plan GraphPlan,
	keyToID map[string]string,
) error {
	type plannedEdge struct {
		index  int
		fromID string
		toID   string
	}

	adj := make(map[string][]string)
	checks := make([]plannedEdge, 0, len(plan.Edges))
	for i, edge := range plan.Edges {
		depType := edge.Type
		if depType == "" {
			depType = types.DepBlocks
		}
		if !cycleRelevantDepType(depType) {
			continue
		}
		fromID := resolveEdgeRef(edge.FromKey, edge.FromID, keyToID)
		toID := resolveEdgeRef(edge.ToKey, edge.ToID, keyToID)
		if fromID == "" || toID == "" {
			continue
		}
		if fromID == toID {
			return fmt.Errorf("applyGraph: edge %d %s->%s creates a blocking dependency cycle", i, fromID, toID)
		}
		adj[fromID] = append(adj[fromID], toID)
		checks = append(checks, plannedEdge{index: i, fromID: fromID, toID: toID})
	}

	depCache := make(map[string][]*types.Dependency)
	for _, edge := range checks {
		hasPath, err := u.graphHasPath(ctx, adj, depCache, edge.toID, edge.fromID, cycleRelevantDepType)
		if err != nil {
			return fmt.Errorf("applyGraph: edge %d %s->%s: checking planned blocking cycle: %w", edge.index, edge.fromID, edge.toID, err)
		}
		if hasPath {
			return fmt.Errorf("applyGraph: edge %d %s->%s creates a blocking dependency cycle", edge.index, edge.fromID, edge.toID)
		}
	}
	return nil
}

// graphHasPath returns true if fromID can reach toID by following the
// in-memory adjacency (planned parent-child + planned blocking edges) and
// existing deps loaded lazily from the store. followExistingDep selects which
// existing dep types the walk traverses, so callers can mirror either the
// early blocking-only preflight or the broader ready-work graph. Per-node dep
// fetches are cached so each visited node hits the DB at most once.
//
// Existing deps are loaded from BOTH dependency tables. The per-edge
// depRepo.HasCycle probe this walk replaced traversed dependencies ∪
// wisp_dependencies (and the embedded path's GetDependencyRecords selects the
// table per node), so a blocking cycle that closes through the other table —
// e.g. an existing wisp edge reached during a regular graph-apply — must still
// be detected regardless of which table this graph-apply primarily writes.
func (u *issueUseCaseImpl) graphHasPath(
	ctx context.Context,
	adj map[string][]string,
	depCache map[string][]*types.Dependency,
	fromID, toID string,
	followExistingDep func(types.DependencyType) bool,
) (bool, error) {
	seen := make(map[string]bool)
	var visit func(string) (bool, error)
	visit = func(id string) (bool, error) {
		if id == toID {
			return true, nil
		}
		if seen[id] {
			return false, nil
		}
		seen[id] = true
		for _, next := range adj[id] {
			found, err := visit(next)
			if err != nil || found {
				return found, err
			}
		}
		deps, ok := depCache[id]
		if !ok {
			regular, err := u.depRepo.ListByIssueIDs(ctx, []string{id}, DepListOpts{
				Direction:     DepDirectionOut,
				UseWispsTable: false,
			})
			if err != nil {
				return false, fmt.Errorf("applyGraph: read existing deps for %s: %w", id, err)
			}
			wisp, err := u.depRepo.ListByIssueIDs(ctx, []string{id}, DepListOpts{
				Direction:     DepDirectionOut,
				UseWispsTable: true,
			})
			if err != nil {
				return false, fmt.Errorf("applyGraph: read existing wisp deps for %s: %w", id, err)
			}
			deps = append(regular.Outgoing[id], wisp.Outgoing[id]...)
			depCache[id] = deps
		}
		for _, dep := range deps {
			if !followExistingDep(dep.Type) {
				continue
			}
			found, err := visit(dep.DependsOnID)
			if err != nil || found {
				return found, err
			}
		}
		return false, nil
	}
	return visit(fromID)
}

// resolveTopLevelPrefix picks the prefix for a freshly-minted top-level ID,
// mirroring the embedded path's precedence (issueops/create.go:88-96 and
// dolt/wisps.go wispPrefix). Reads issue_prefix from config once and trims
// the trailing hyphen so a config value of "bd-" yields "bd-<hash>" rather
// than "bd--<hash>".
func (u *issueUseCaseImpl) resolveTopLevelPrefix(ctx context.Context, issue *types.Issue, useWisp bool) (string, error) {
	if issue.PrefixOverride != "" {
		return issue.PrefixOverride, nil
	}

	configPrefix, err := u.cfgRepo.GetConfig(ctx, "issue_prefix")
	if err != nil {
		return "", fmt.Errorf("read issue_prefix: %w", err)
	}
	configPrefix = strings.TrimSuffix(configPrefix, "-")
	if configPrefix == "" {
		return "", fmt.Errorf("issue_prefix config is missing")
	}

	switch {
	case issue.IDPrefix != "":
		return configPrefix + "-" + issue.IDPrefix, nil
	case useWisp:
		return configPrefix + "-wisp", nil
	}
	return configPrefix, nil
}

// mintTopLevelID generates a fresh top-level ID for an issue that has no
// ExplicitID and no ParentID. Honors counter mode for non-wisps (config key
// issue_id_mode=counter); otherwise uses adaptive hash-mode IDs that mirror
// issueops.GenerateIssueIDInTable. Reads issue.CreatedAt (caller must have
// stabilized it before this call so retries hash the same value). Both modes
// pass over the ids claimed names (CreateIssueParams.ClaimedIDs) and every id
// Taken reports: a live row of either plane or a tombstone (GH#8456).
func (u *issueUseCaseImpl) mintTopLevelID(ctx context.Context, issue *types.Issue, actor string, useWisp bool, claimed map[string]bool) (string, error) {
	prefix, err := u.resolveTopLevelPrefix(ctx, issue, useWisp)
	if err != nil {
		return "", err
	}

	// Counter mode applies only to the issues table — wisps always hash-mint
	// because there is no wisp_counter table and ephemeral churn would make
	// a monotonic counter meaningless.
	if !useWisp {
		mode, err := u.cfgRepo.GetConfig(ctx, "issue_id_mode")
		if err != nil {
			return "", fmt.Errorf("read issue_id_mode: %w", err)
		}
		if mode == "counter" {
			return u.nextFreeCounterID(ctx, prefix, claimed)
		}
	}

	cfg, err := u.cfgRepo.GetAdaptiveIDConfig(ctx)
	if err != nil {
		return "", fmt.Errorf("read adaptive id config: %w", err)
	}
	tableOpts := IssueTableOpts{UseWispsTable: useWisp}

	count, err := u.issueRepo.CountForPrefix(ctx, prefix, tableOpts)
	if err != nil {
		return "", err
	}
	baseLength := ComputeAdaptiveLength(count, cfg)
	if baseLength > cfg.MaxLength {
		baseLength = cfg.MaxLength
	}

	for length := baseLength; length <= cfg.MaxLength; length++ {
		for nonce := 0; nonce < 10; nonce++ {
			candidate := idgen.GenerateHashID(prefix, issue.Title, issue.Description, actor, issue.CreatedAt, length, nonce)
			if claimed[candidate] {
				continue
			}
			taken, err := u.issueRepo.Taken(ctx, candidate)
			if err != nil {
				return "", err
			}
			if !taken {
				return candidate, nil
			}
		}
	}
	return "", fmt.Errorf("failed to generate unique ID for prefix %q after lengths %d..%d with 10 nonces each", prefix, baseLength, cfg.MaxLength)
}

// maxCounterSkips bounds how many held counter values one counter-mode mint
// walks past one probe at a time before it skips the rest of the held run in
// one read, and again after (issueops.GenerateIssueIDInTable's bound).
const maxCounterSkips = 1000

// nextFreeCounterID is the counter-mode mint skipping values a live row of
// either plane holds, a retaining sweep retired, or the caller's batch
// claimed, so a fresh create is never handed an id it would overwrite or be
// refused. The counter only advances on its own mints, so an explicit id, an
// import or a wisp can sit ahead of it; a skipped value is never offered again.
//
// A held run longer than one walk (a bulk import ahead of an existing counter)
// is skipped in one read, AdvanceCounterPastHeld, rather than failing every
// auto create for good: a failed create rolls its bumps back with it, so the
// next one would walk the same run (issueops.nextFreeCounterIDTx).
func (u *issueUseCaseImpl) nextFreeCounterID(ctx context.Context, prefix string, claimed map[string]bool) (string, error) {
	if id, err := u.walkCounter(ctx, prefix, claimed); id != "" || err != nil {
		return id, err
	}
	if err := u.issueRepo.AdvanceCounterPastHeld(ctx, prefix, claimed); err != nil {
		return "", err
	}
	if id, err := u.walkCounter(ctx, prefix, claimed); id != "" || err != nil {
		return id, err
	}
	return "", fmt.Errorf("issue counter for prefix %q walked past %d taken or claimed ids without finding a free one", prefix, maxCounterSkips)
}

// walkCounter bumps prefix's counter at most maxCounterSkips+1 times and
// returns the first value claimed does not name and Taken reports free, or ""
// when every value it reached was held.
func (u *issueUseCaseImpl) walkCounter(ctx context.Context, prefix string, claimed map[string]bool) (string, error) {
	for range maxCounterSkips + 1 {
		n, err := u.issueRepo.NextCounterID(ctx, prefix)
		if err != nil {
			return "", err
		}
		candidate := fmt.Sprintf("%s-%d", prefix, n)
		if claimed[candidate] {
			continue
		}
		taken, err := u.issueRepo.Taken(ctx, candidate)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
	return "", nil
}

func (u *issueUseCaseImpl) CloseIssue(ctx context.Context, id string, params CloseIssueParams, actor string) (CloseIssueResult, error) {
	return u.close(ctx, id, params, actor, false)
}

func (u *issueUseCaseImpl) CloseWisp(ctx context.Context, id string, params CloseIssueParams, actor string) (CloseIssueResult, error) {
	return u.close(ctx, id, params, actor, true)
}

// CloseIssueChecked closes an issue through the shared guarded close path.
func (u *issueUseCaseImpl) CloseIssueChecked(ctx context.Context, id string, params CloseIssueParams, actor string, force bool) (CloseIssueResult, error) {
	return u.closeChecked(ctx, id, params, actor, force, false)
}

// CloseWispChecked is the wisp twin of CloseIssueChecked.
func (u *issueUseCaseImpl) CloseWispChecked(ctx context.Context, id string, params CloseIssueParams, actor string, force bool) (CloseIssueResult, error) {
	return u.closeChecked(ctx, id, params, actor, force, true)
}

func (u *issueUseCaseImpl) closeChecked(ctx context.Context, id string, params CloseIssueParams, actor string, force, useWisp bool) (CloseIssueResult, error) {
	if id == "" {
		return CloseIssueResult{}, fmt.Errorf("close: id must not be empty")
	}
	if actor == "" {
		return CloseIssueResult{}, fmt.Errorf("close: actor must not be empty")
	}
	row, err := u.issueRepo.CloseChecked(ctx, id, CloseRowParams{Reason: params.Reason, Session: params.Session}, actor, force)
	if err != nil {
		return CloseIssueResult{}, fmt.Errorf("close %s: %w", id, err)
	}
	issue, err := u.issueRepo.Get(ctx, id, IssueTableOpts{UseWispsTable: row.IsWisp || useWisp})
	if err != nil {
		return CloseIssueResult{}, fmt.Errorf("close %s: reload: %w", id, err)
	}
	return CloseIssueResult{Issue: issue, Closed: !row.AlreadyClosed, OpenChildren: row.OpenChildren}, nil
}

func (u *issueUseCaseImpl) close(ctx context.Context, id string, params CloseIssueParams, actor string, useWisp bool) (CloseIssueResult, error) {
	if id == "" {
		return CloseIssueResult{}, fmt.Errorf("close: id must not be empty")
	}
	if actor == "" {
		return CloseIssueResult{}, fmt.Errorf("close: actor must not be empty")
	}
	row, err := u.issueRepo.Close(ctx, id, CloseRowParams{Reason: params.Reason, Session: params.Session}, actor, IssueTableOpts{UseWispsTable: useWisp})
	if err != nil {
		return CloseIssueResult{}, fmt.Errorf("close %s: %w", id, err)
	}
	issue, err := u.issueRepo.Get(ctx, id, IssueTableOpts{UseWispsTable: row.IsWisp})
	if err != nil {
		return CloseIssueResult{}, fmt.Errorf("close %s: reload: %w", id, err)
	}
	return CloseIssueResult{
		Issue:  issue,
		Closed: !row.AlreadyClosed,
	}, nil
}

func (u *issueUseCaseImpl) ReopenIssue(ctx context.Context, id string, params ReopenIssueParams, actor string) (ReopenIssueResult, error) {
	return u.reopen(ctx, id, params, actor, false)
}

func (u *issueUseCaseImpl) ReopenWisp(ctx context.Context, id string, params ReopenIssueParams, actor string) (ReopenIssueResult, error) {
	return u.reopen(ctx, id, params, actor, true)
}

func (u *issueUseCaseImpl) reopen(ctx context.Context, id string, params ReopenIssueParams, actor string, useWisp bool) (ReopenIssueResult, error) {
	if id == "" {
		return ReopenIssueResult{}, fmt.Errorf("reopen: id must not be empty")
	}
	if actor == "" {
		return ReopenIssueResult{}, fmt.Errorf("reopen: actor must not be empty")
	}
	row, err := u.issueRepo.Reopen(ctx, id, ReopenRowParams{Reason: params.Reason}, actor, IssueTableOpts{UseWispsTable: useWisp})
	if err != nil {
		return ReopenIssueResult{}, fmt.Errorf("reopen %s: %w", id, err)
	}
	issue, err := u.issueRepo.Get(ctx, id, IssueTableOpts{UseWispsTable: row.IsWisp})
	if err != nil {
		return ReopenIssueResult{}, fmt.Errorf("reopen %s: reload: %w", id, err)
	}
	return ReopenIssueResult{
		Issue:    issue,
		Reopened: row.Updated,
	}, nil
}

func (u *issueUseCaseImpl) ClaimIssueIfOpen(ctx context.Context, id, actor string) (ClaimResult, error) {
	return u.claim(ctx, id, actor, false, false)
}

func (u *issueUseCaseImpl) ClaimWispIfOpen(ctx context.Context, id, actor string) (ClaimResult, error) {
	return u.claim(ctx, id, actor, true, false)
}

func (u *issueUseCaseImpl) CountOpenChildren(ctx context.Context, id string) (int, error) {
	return u.countOpenChildren(ctx, id, false)
}

func (u *issueUseCaseImpl) CountOpenWispChildren(ctx context.Context, id string) (int, error) {
	return u.countOpenChildren(ctx, id, true)
}

func (u *issueUseCaseImpl) countOpenChildren(ctx context.Context, id string, useWisp bool) (int, error) {
	if id == "" {
		return 0, fmt.Errorf("CountOpenChildren: id must not be empty")
	}
	children, err := u.depRepo.ListWithIssueMetadata(ctx, id, DepListOpts{
		Types:         []types.DependencyType{types.DepParentChild},
		Direction:     DepDirectionIn,
		UseWispsTable: useWisp,
	})
	if err != nil {
		return 0, fmt.Errorf("CountOpenChildren %s: %w", id, err)
	}
	open := 0
	for _, child := range children {
		if child.Status != types.StatusClosed {
			open++
		}
	}
	return open, nil
}

func (u *issueUseCaseImpl) GetNewlyUnblockedByClose(ctx context.Context, closedID string) ([]*types.Issue, error) {
	return u.getNewlyUnblockedByClose(ctx, closedID)
}

func (u *issueUseCaseImpl) GetNewlyUnblockedByCloseWisp(ctx context.Context, closedID string) ([]*types.Issue, error) {
	return u.getNewlyUnblockedByClose(ctx, closedID)
}

func (u *issueUseCaseImpl) getNewlyUnblockedByClose(ctx context.Context, closedID string) ([]*types.Issue, error) {
	if closedID == "" {
		return nil, fmt.Errorf("GetNewlyUnblockedByClose: closedID must not be empty")
	}
	out, err := u.issueRepo.GetNewlyUnblockedByClose(ctx, closedID)
	if err != nil {
		return nil, fmt.Errorf("GetNewlyUnblockedByClose %s: %w", closedID, err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) ClaimReadyIssue(ctx context.Context, filter types.WorkFilter, actor string) (ClaimReadyResult, error) {
	return u.claimReady(ctx, filter, actor, false)
}

func (u *issueUseCaseImpl) ClaimReadyWisp(ctx context.Context, filter types.WorkFilter, actor string) (ClaimReadyResult, error) {
	return u.claimReady(ctx, filter, actor, true)
}

func (u *issueUseCaseImpl) claimReady(ctx context.Context, filter types.WorkFilter, actor string, useWisp bool) (ClaimReadyResult, error) {
	var (
		issue *types.Issue
		err   error
	)
	if useWisp {
		issue, err = u.issueRepo.ClaimReadyWisp(ctx, filter, actor)
	} else {
		issue, err = u.issueRepo.ClaimReadyIssue(ctx, filter, actor)
	}
	if err != nil {
		if useWisp {
			return ClaimReadyResult{}, fmt.Errorf("ClaimReadyWisp: %w", err)
		}
		return ClaimReadyResult{}, fmt.Errorf("ClaimReadyIssue: %w", err)
	}
	return ClaimReadyResult{Issue: issue, Claimed: issue != nil}, nil
}

func (u *issueUseCaseImpl) GetBlockedIssues(ctx context.Context, filter types.WorkFilter) ([]*types.BlockedIssue, error) {
	out, err := u.issueRepo.GetBlockedIssues(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("GetBlockedIssues: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) GetStatistics(ctx context.Context) (*types.Statistics, error) {
	out, err := u.issueRepo.GetStatistics(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetStatistics: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) CountIssues(ctx context.Context, query string, filter types.IssueFilter) (int64, error) {
	out, err := u.issueRepo.CountIssues(ctx, query, filter)
	if err != nil {
		return 0, fmt.Errorf("CountIssues: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) CountIssuesByGroup(ctx context.Context, filter types.IssueFilter, groupBy string) (map[string]int, error) {
	out, err := u.issueRepo.CountIssuesByGroup(ctx, filter, groupBy)
	if err != nil {
		return nil, fmt.Errorf("CountIssuesByGroup: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) History(ctx context.Context, id string) ([]*storage.HistoryEntry, error) {
	out, err := u.issueRepo.History(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("History: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) IterEvents(ctx context.Context, id string, limit int) (storage.Iter[types.Event], error) {
	out, err := u.issueRepo.IterEvents(ctx, id, limit)
	if err != nil {
		return nil, fmt.Errorf("IterEvents: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) GetStaleIssues(ctx context.Context, filter types.StaleFilter) ([]*types.Issue, error) {
	out, err := u.issueRepo.GetStaleIssues(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("GetStaleIssues: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) GetEpicsEligibleForClosure(ctx context.Context) ([]*types.EpicStatus, error) {
	out, err := u.issueRepo.GetEpicsEligibleForClosure(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetEpicsEligibleForClosure: %w", err)
	}
	return out, nil
}

func (u *issueUseCaseImpl) Unclaim(ctx context.Context, id, actor string, force bool) error {
	if id == "" {
		return fmt.Errorf("Unclaim: id must not be empty")
	}
	if err := u.issueRepo.UnclaimIssue(ctx, id, actor, force); err != nil {
		return fmt.Errorf("Unclaim: %w", err)
	}
	return nil
}

// UnclaimIfAssignee is the compare-and-swap release: it clears the claim only
// while the issue is still assigned to expectedAssignee, and otherwise returns
// storage.ErrAssigneeMismatch having written nothing. It is the conditional
// twin of Unclaim and runs the SAME transition (assignee cleared, status
// reopened, started_at cleared, lease dropped, row_lock rewritten, "unclaimed"
// event recorded) because both reach the one classic implementation in
// issueops — which is what makes `bd unclaim --if-assignee` behave identically
// on the proxied-server and embedded backends.
func (u *issueUseCaseImpl) UnclaimIfAssignee(ctx context.Context, id, actor, expectedAssignee string) error {
	if id == "" {
		return fmt.Errorf("UnclaimIfAssignee: id must not be empty")
	}
	if err := u.issueRepo.UnclaimIssueIfAssignee(ctx, id, actor, expectedAssignee); err != nil {
		return fmt.Errorf("UnclaimIfAssignee: %w", err)
	}
	return nil
}

// Heartbeat refreshes the lease on an issue actor holds in_progress. A
// refresh touches ONLY the ephemeral leases table (bd-lrgn1) and needs no Dolt
// commit. A re-arm (a live claim with no lease row the caller holds) is
// recorded as a mutation in versioned tables, and this method cannot report
// one, so never commit it with uow.RunTxEphemeral: take RenewLease, which
// reports the re-arm, and commit as the Heartbeater role does
// (uow.RunTxScoped with issueops.LeaseRearmVersionCommit).
func (u *issueUseCaseImpl) Heartbeat(ctx context.Context, id, actor string) error {
	if id == "" {
		return fmt.Errorf("Heartbeat: id must not be empty")
	}
	if err := u.issueRepo.HeartbeatIssue(ctx, id, actor); err != nil {
		return fmt.Errorf("Heartbeat: %w", err)
	}
	return nil
}

// WakeExpiredDefers returns every expired DATED defer to open (see
// issueops.WakeExpiredDefersInTx) and reports how many permanent issues and
// wisps woke. The caller owns persistence: commit with a wake message iff
// issues > 0, and with the ephemeral plain-COMMIT form iff only wisps woke
// (wisp tables are dolt_ignored, so their wake needs a SQL commit but must
// mint no version commit).
func (u *issueUseCaseImpl) WakeExpiredDefers(ctx context.Context) (issues, wisps int, err error) {
	issues, wisps, err = u.issueRepo.WakeExpiredDefers(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("WakeExpiredDefers: %w", err)
	}
	return issues, wisps, nil
}

func (u *issueUseCaseImpl) ReclaimExpiredLeases(ctx context.Context, olderThan time.Duration, filter types.ReclaimFilter, actor string) ([]types.ReclaimedLease, error) {
	out, err := u.issueRepo.ReclaimExpiredLeases(ctx, olderThan, filter, actor)
	if err != nil {
		return nil, fmt.Errorf("ReclaimExpiredLeases: %w", err)
	}
	return out, nil
}

// Reclaim passes straight through to the repository with no pre-check and no
// error-wrapping, matching GetMany's reasoning: the request is fully
// validated inside the shared body (issueops.ExecuteReclaimInTx), and there is
// no use-case-level concern layered on top of it.
func (u *issueUseCaseImpl) Reclaim(ctx context.Context, request publicops.ReclaimRequest) (publicops.ReclaimResult, error) {
	return u.issueRepo.Reclaim(ctx, request)
}

// RenewLease passes straight through to the repository with no pre-check and
// no error-wrapping, Reclaim's reasoning: the request is fully validated inside
// the shared body (issueops.ExecuteHeartbeatInTx), and the role's typed
// refusals must reach the caller as the body built them.
func (u *issueUseCaseImpl) RenewLease(ctx context.Context, request publicops.HeartbeatRequest) (publicops.HeartbeatResult, error) {
	return u.issueRepo.RenewLease(ctx, request)
}

// createIDNamedByCaller reports whether a create's id is the caller's rather
// than a generator's: named by ExplicitID, or preset on the issue with no
// parent whose child counter would replace it. It mirrors issueops'
// prepareCreateIssueInTx, which treats an id present before assignment as
// explicit.
func createIDNamedByCaller(params CreateIssueParams) bool {
	if params.ExplicitID != "" {
		return true
	}
	return params.ParentID == "" && params.Issue != nil && params.Issue.ID != ""
}
