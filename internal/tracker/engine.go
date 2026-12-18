package tracker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
)

// syncTracer is the OTel tracer for tracker sync spans.
var syncTracer = otel.Tracer("github.com/steveyegge/beads/tracker")

// pullFetchOverlap widens an incremental pull's fetch window to start before
// the last full pull. That cursor is the end-of-sync wall time, but tracker
// list endpoints lag behind writes, clocks drift, and a remote write can land
// during a sync's post-fetch phases, so an issue updated just before the
// cursor would otherwise never be fetched again (#6806). Only the fetch moves:
// the conflict guard, DetectConflicts and pre-linked hydration keep the exact
// stored last_sync, and a row a fetch from it returns keeps the
// treatment it had before (pullOverlapOnly).
const pullFetchOverlap = 5 * time.Minute

// rateLimitExhaustedError is implemented by tracker errors (e.g.
// linear.ErrRateLimitExhausted) that signal the API quota floor has been
// hit and the sync loop should abort immediately rather than cascade the
// error across every remaining issue.
type rateLimitExhaustedError interface {
	RateLimitExhausted() bool
}

// isRateLimitExhausted reports whether err (or any error it wraps) signals
// that the API rate-limit circuit breaker has tripped.
func isRateLimitExhausted(err error) bool {
	var rle rateLimitExhaustedError
	return errors.As(err, &rle) && rle.RateLimitExhausted()
}

// PullHooks contains optional callbacks that customize pull (import) behavior.
// Trackers opt into behaviors by setting the hooks they need.
type PullHooks struct {
	// GenerateID assigns an ID to a newly-pulled issue before import.
	// If nil, issues keep whatever ID the storage layer assigns.
	// The hook receives the issue (with converted fields) and should set issue.ID.
	// Callers typically pre-load used IDs into the closure for collision avoidance.
	GenerateID func(ctx context.Context, issue *types.Issue) error

	// TransformIssue is called after FieldMapper.IssueToBeads() and before storage.
	// Use for description formatting, field normalization, etc.
	TransformIssue func(issue *types.Issue)

	// ShouldImport filters issues during pull. Return false to skip.
	// Called on the raw TrackerIssue before conversion to beads format.
	// If nil, all issues are imported.
	ShouldImport func(issue *TrackerIssue) bool

	// AfterConvert is called after the external issue has been converted to
	// a beads issue, transformed, and assigned an ID, but before it is stored.
	// Hooks may mutate the conversion, for example by adding dependencies that
	// should be created after all pulled issues have been saved.
	AfterConvert func(ctx context.Context, extIssue *TrackerIssue, conv *IssueConversion, ref string, existing *types.Issue, opts SyncOptions) error
}

// PushHooks contains optional callbacks that customize push (export) behavior.
// Trackers opt into behaviors by setting the hooks they need.
type PushHooks struct {
	// FormatDescription transforms the description before sending to tracker.
	// Linear uses this for BuildLinearDescription (merging structured fields).
	// If nil, issue.Description is used as-is.
	FormatDescription func(issue *types.Issue) string

	// ContentEqual compares local and remote issues to skip unnecessary API calls.
	// Returns true if content is identical (skip update). If nil, uses timestamp comparison.
	ContentEqual func(local *types.Issue, remote *TrackerIssue) bool

	// PushFieldsEqual reports whether remote already holds every field a push
	// of local sends, comparing content only and never timestamps (unlike
	// ContentEqual, which may keep a timestamp skip). A pull uses it to tell a
	// re-fetched echo of an earlier push from a remote edit among the rows
	// only its overlap window returned (#6806). A remote edit of a field the
	// push does not send (the assignee, which GitHub, GitLab and Linear do
	// not push) counts as an echo there. If nil, no overlap row counts as an
	// echo.
	PushFieldsEqual func(local *types.Issue, remote *TrackerIssue) bool

	// ContentHash, if set, returns a stable fingerprint of the issue's pushable
	// fields. When present, the engine binds the hash to the issue's external_ref
	// and TargetScope (when provided), and persists that fingerprint in local_metadata
	// after each fully successful create (one with no Warnings) or update (and
	// whenever ContentEqual reports a match). It consults the fingerprint BEFORE fetching the remote issue: if the
	// stored content and target still match, the remote fetch and update are
	// skipped entirely. This avoids the per-issue GET that ContentEqual alone
	// still incurs, so a no-op `--push-only` run does not drain the API rate limit
	// (gastownhall/beads#4214). Returning "" disables the short-circuit for that
	// issue (the engine falls back to the fetch + ContentEqual path).
	//
	// A pull that writes an issue, or finds it equal to the remote, refreshes
	// its fingerprint to the pulled content, which is what the remote then
	// holds. A pull by an engine without ContentHash (or one that returns "" for
	// the pulled content) clears a stored fingerprint instead, so a later push
	// never trusts the last push. While the stored fingerprint shows that the
	// remote's labels have not changed since the last push or pull, a pull keeps
	// the labels changed locally since then and still writes the remote's other
	// fields. The fingerprint it refreshes holds the remote's labels, so the
	// next push sends the kept ones.
	ContentHash func(local *types.Issue) string

	// TargetScope returns the canonical remote namespace in which external issue
	// identifiers are resolved. Trackers whose refs may omit that namespace (for
	// example github:42 omits host and repository) should provide it so changing
	// remote configuration invalidates the push cache. If nil or empty, only the
	// external_ref identifies the target.
	TargetScope func() string

	// ShouldPush filters issues during push. Return false to skip.
	// Called in addition to type/state/ephemeral filters. Use for prefix filtering, etc.
	// If nil, all issues (matching other filters) are pushed.
	ShouldPush func(issue *types.Issue) bool

	// BuildStateCache is called once before the push loop to pre-cache workflow states.
	// Returns an opaque cache value passed to ResolveState on each issue.
	// If nil, no caching is done.
	BuildStateCache func(ctx context.Context) (interface{}, error)

	// ResolveState maps a beads status to a tracker state ID using the cached state.
	// Only called if BuildStateCache is set. Returns (stateID, ok).
	ResolveState func(cache interface{}, status types.Status) (string, bool)
}

// Engine orchestrates synchronization between beads and an external tracker.
// It implements the shared Pull→Detect→Resolve→Push pattern that all tracker
// integrations follow, eliminating duplication between Linear, GitLab, etc.
type Engine struct {
	Tracker   IssueTracker
	Store     Store
	Actor     string
	PullHooks *PullHooks
	PushHooks *PushHooks

	// Callbacks for UI feedback (optional).
	OnMessage func(msg string)
	OnWarning func(msg string)

	// stateCache holds the opaque value from PushHooks.BuildStateCache during a push.
	// Tracker adapters access it via ResolveState().
	stateCache interface{}

	// warnings collects warning messages during a Sync() call for inclusion in SyncResult.
	warnings []string

	// pushesAfterPull is set by Sync: whether this run pushes once its pull
	// ends, so a pull warning can say whether its advice comes before a push.
	pushesAfterPull bool
}

// NewEngine creates a new sync engine for the given tracker and storage.
//
// store is typed rather than interface{} so the seam names its contract: a
// storage.Storage satisfies Store and is adapted here, while a caller that
// already adapted its store (trackerStoreForCommand) passes the adapter
// straight through. NewStore is idempotent, so adapting twice is a no-op.
func NewEngine(tracker IssueTracker, store Store, actor string) *Engine {
	return &Engine{
		Tracker: tracker,
		Store:   NewStore(store),
		Actor:   actor,
	}
}

// Sync performs a complete synchronization operation based on the given options.
func (e *Engine) Sync(ctx context.Context, opts SyncOptions) (*SyncResult, error) {
	if e == nil || e.Store == nil {
		return nil, fmt.Errorf("tracker sync store is not initialized")
	}
	ctx, span := syncTracer.Start(ctx, "tracker.sync",
		trace.WithAttributes(
			attribute.String("sync.tracker", e.Tracker.DisplayName()),
			attribute.Bool("sync.pull", opts.Pull || (!opts.Pull && !opts.Push)),
			attribute.Bool("sync.push", opts.Push || (!opts.Pull && !opts.Push)),
			attribute.Bool("sync.dry_run", opts.DryRun),
		),
	)
	defer span.End()

	result := &SyncResult{Success: true}
	e.warnings = nil

	// Default to bidirectional if neither specified
	if !opts.Pull && !opts.Push {
		opts.Pull = true
		opts.Push = true
	}
	e.pushesAfterPull = opts.Push && !opts.DryRun
	// The fetch cursor is read once, and doPull fetches from it. A sync that
	// cannot read it, or cannot record it on a store that does not hold it
	// yet, stops before it changes anything: any value it guessed, or the
	// moved last_sync a store without the cursor falls back to, would start
	// a later pull past remote changes no pull has fetched.
	fullPull, err := e.fullPullCursor(ctx, opts.DryRun)
	if err != nil {
		result.Success = false
		result.Error = fmt.Sprintf("sync failed: %v", err)
		span.RecordError(err)
		span.SetStatus(codes.Error, result.Error)
		return result, err
	}

	// Track IDs to skip/force during push based on conflict resolution
	skipPushIDs := make(map[string]bool)
	forcePushIDs := make(map[string]bool)

	allowPullOverwriteIDs := make(map[string]bool)

	// Phase 1: Detect conflicts (only for bidirectional sync)
	if opts.Pull && opts.Push {
		conflicts, err := e.DetectConflicts(ctx)
		if err != nil {
			e.warn("Failed to detect conflicts: %v", err)
		} else if len(conflicts) > 0 {
			result.Stats.Conflicts = len(conflicts)
			e.resolveConflicts(opts, conflicts, skipPushIDs, forcePushIDs, allowPullOverwriteIDs)
		}
	}

	// Phase 2: Pull
	if opts.Pull {
		pullStats, err := e.doPull(ctx, opts, fullPull, allowPullOverwriteIDs, skipPushIDs)
		if err != nil {
			result.Success = false
			result.Error = fmt.Sprintf("pull failed: %v", err)
			span.RecordError(err)
			span.SetStatus(codes.Error, result.Error)
			return result, err
		}
		result.PullStats = *pullStats
		result.Stats.Conflicts += pullStats.Conflicts
		result.Stats.Pulled = pullStats.Created + pullStats.Updated
		result.Stats.Created += pullStats.Created
		result.Stats.Updated += pullStats.Updated
		result.Stats.Skipped += pullStats.Skipped
		result.Stats.Errors += pullStats.Errors
	}

	// Phase 3: Push
	if opts.Push {
		pushStats, err := e.doPush(ctx, opts, skipPushIDs, forcePushIDs)
		if err != nil {
			result.Success = false
			result.Error = fmt.Sprintf("push failed: %v", err)
			span.RecordError(err)
			span.SetStatus(codes.Error, result.Error)
			return result, err
		}
		result.PushStats = *pushStats
		result.Stats.Pushed = pushStats.Created + pushStats.Updated
		result.Stats.Created += pushStats.Created
		result.Stats.Updated += pushStats.Updated
		result.Stats.Skipped += pushStats.Skipped
		result.Stats.Errors += pushStats.Errors
		result.Warnings = append(result.Warnings, pushStats.Warnings...)
	}

	// Record final stats as span attributes.
	span.SetAttributes(
		attribute.Int("sync.pulled", result.Stats.Pulled),
		attribute.Int("sync.pushed", result.Stats.Pushed),
		attribute.Int("sync.conflicts", result.Stats.Conflicts),
		attribute.Int("sync.created", result.Stats.Created),
		attribute.Int("sync.updated", result.Stats.Updated),
		attribute.Int("sync.skipped", result.Stats.Skipped),
		attribute.Int("sync.errors", result.Stats.Errors),
	)

	// Update last_sync timestamp. Dolt DATETIME columns round sub-second
	// values, so rows this sync just wrote can carry updated_at values up
	// to half a second in the future of wall clock. Record last_sync at
	// the next whole second so the engine's own writes are never misread
	// as local edits by the next pull's conflict guard.
	if !opts.DryRun {
		lastSync := time.Now().UTC().Truncate(time.Second).Add(time.Second).Format(time.RFC3339Nano)
		prefix := e.Tracker.ConfigPrefix()
		if err := e.Store.SetLocalMetadata(ctx, prefix+".last_sync", lastSync); err != nil {
			e.warn("Failed to update last_sync: %v", err)
		}
		// Only an unfiltered pull saw the whole window ("all" filters nothing),
		// so only it moves the fetch cursor; fullPullCursor already stored the
		// cursor every other sync keeps. The engine cannot see a scope an
		// adapter narrows from a per-run flag (a team, project or label), so
		// such a pull still counts. A failed write keeps the older cursor, so
		// the next pull only fetches more.
		if opts.Pull && len(opts.IssueIDs) == 0 && (opts.State == "" || opts.State == "all") {
			if err := e.Store.SetLocalMetadata(ctx, prefix+".last_full_pull", lastSync); err != nil {
				e.warn("Failed to update last_full_pull: %v", err)
			}
		}
		result.LastSync = lastSync
	}

	// Batch-push warnings were already appended above; e.warn-collected
	// warnings join them rather than replacing them.
	result.Warnings = append(result.Warnings, e.warnings...)
	return result, nil
}

// DetectConflicts identifies issues that were modified both locally and externally
// since the last sync.
func (e *Engine) DetectConflicts(ctx context.Context) ([]Conflict, error) {
	ctx, span := syncTracer.Start(ctx, "tracker.detect_conflicts",
		trace.WithAttributes(attribute.String("sync.tracker", e.Tracker.DisplayName())),
	)
	defer span.End()

	// Get last sync time
	key := e.Tracker.ConfigPrefix() + ".last_sync"
	lastSyncStr, err := e.Store.GetLocalMetadata(ctx, key)
	if err != nil || lastSyncStr == "" {
		return nil, nil // No previous sync, no conflicts possible
	}

	lastSync, err := parseSyncTime(lastSyncStr)
	if err != nil {
		return nil, fmt.Errorf("invalid last_sync timestamp %q: %w", lastSyncStr, err)
	}

	// Find local issues with external refs for this tracker
	filter := types.IssueFilter{}
	issues, err := e.Store.SearchIssues(ctx, "", filter)
	if err != nil {
		return nil, fmt.Errorf("searching issues: %w", err)
	}

	var conflicts []Conflict
	for _, issue := range issues {
		extRef := derefStr(issue.ExternalRef)
		if extRef == "" || !e.Tracker.IsExternalRef(extRef) {
			continue
		}

		// Check if locally modified since last sync
		if issue.UpdatedAt.Before(lastSync) || issue.UpdatedAt.Equal(lastSync) {
			continue
		}

		// Fetch external version to check if also modified
		extID := e.Tracker.ExtractIdentifier(extRef)
		if extID == "" {
			continue
		}

		extIssue, err := e.Tracker.FetchIssue(ctx, extID)
		if err != nil || extIssue == nil {
			continue
		}
		// The tracker answered with an issue it serves under a ref it cannot
		// address, so the issue left the configured target (GitHub: it was
		// transferred to another repository). The pull and the push both skip
		// it, so resolving a conflict could only force the local content over
		// it.
		if e.leftTarget(e.Tracker.BuildExternalRef(extIssue)) {
			continue
		}

		if extIssue.UpdatedAt.After(lastSync) {
			conflicts = append(conflicts, Conflict{
				IssueID:            issue.ID,
				LocalUpdated:       issue.UpdatedAt,
				ExternalUpdated:    extIssue.UpdatedAt,
				ExternalRef:        extRef,
				ExternalIdentifier: extIssue.Identifier,
				ExternalInternalID: extIssue.ID,
			})
		}
	}

	span.SetAttributes(attribute.Int("sync.conflicts", len(conflicts)))
	return conflicts, nil
}

// noFullPull is the last_full_pull value of a store that has never run a full
// pull: the next pull fetches with no Since.
const noFullPull = "none"

// fullPullCursor returns the stored last_full_pull. A store that does not
// hold it yet records its baseline first: the last_sync of a database an
// older bd wrote, or noFullPull on one that never synced. The baseline must
// be stored before this sync moves last_sync, or the next sync would read the
// moved last_sync instead and fetch from past remote changes no pull has
// fetched. Every store answers ("", nil) for a missing key, so a read error
// is returned, never taken for an absent cursor, and so is a failed write. A
// dry run writes nothing.
func (e *Engine) fullPullCursor(ctx context.Context, dryRun bool) (string, error) {
	prefix := e.Tracker.ConfigPrefix()
	key := prefix + ".last_full_pull"
	cursor, err := e.Store.GetLocalMetadata(ctx, key)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", key, err)
	}
	if cursor != "" {
		return cursor, nil
	}
	if cursor, err = e.Store.GetLocalMetadata(ctx, prefix+".last_sync"); err != nil {
		return "", fmt.Errorf("reading %s.last_sync: %w", prefix, err)
	}
	if cursor == "" {
		cursor = noFullPull
	}
	if !dryRun {
		if err := e.Store.SetLocalMetadata(ctx, key, cursor); err != nil {
			return "", fmt.Errorf("recording %s: %w", key, err)
		}
	}
	return cursor, nil
}

// doPull imports issues from the external tracker into beads.
// doPull imports tracker issues. IDs of issues it creates or updates are
// added to pulledIDs so a bidirectional sync's push phase does not echo the
// freshly pulled content straight back to the tracker. fullPull is the
// fetch cursor Sync read (fullPullCursor).
func (e *Engine) doPull(ctx context.Context, opts SyncOptions, fullPull string, allowOverwriteIDs, pulledIDs map[string]bool) (*PullStats, error) {
	ctx, span := syncTracer.Start(ctx, "tracker.pull",
		trace.WithAttributes(
			attribute.String("sync.tracker", e.Tracker.DisplayName()),
			attribute.Bool("sync.dry_run", opts.DryRun),
		),
	)
	defer span.End()

	stats := &PullStats{}

	// Determine if incremental sync is possible
	fetchOpts := FetchOptions{State: opts.State}
	var lastSync *time.Time
	key := e.Tracker.ConfigPrefix() + ".last_sync"
	if lastSyncStr, err := e.Store.GetLocalMetadata(ctx, key); err == nil && lastSyncStr != "" {
		if t, err := parseSyncTime(lastSyncStr); err == nil {
			lastSync = &t
		}
	}
	window := pullWindow{lastSync: lastSync}
	if fullPull != "" && fullPull != noFullPull {
		if t, err := parseSyncTime(fullPull); err == nil {
			fetchSince := t.Add(-pullFetchOverlap)
			fetchOpts.Since = &fetchSince
			window.since, window.fullPull = &fetchSince, &t
			stats.Incremental = true
			stats.SyncedSince = fullPull
		}
	}

	localIssues, err := e.Store.SearchIssues(ctx, "", types.IssueFilter{})
	if err != nil {
		return nil, fmt.Errorf("searching local issues: %w", err)
	}
	localByID := make(map[string]*types.Issue, len(localIssues))
	for _, localIssue := range localIssues {
		if localIssue == nil {
			continue
		}
		if localID := strings.TrimSpace(localIssue.ID); localID != "" {
			localByID[localID] = localIssue
		}
	}

	prelinkedHydrateIDs := make(map[string]bool)

	// Fetch issues from external tracker. The first bulkRows rows come from
	// the bulk FetchIssues call; only those can be overlap-only.
	var extIssues []TrackerIssue
	bulkRows := 0
	if len(opts.IssueIDs) > 0 {
		// Selective pull: fetch only requested issues via FetchIssue()
		prefix, _ := e.Store.GetConfig(ctx, "issue_prefix")
		for _, id := range opts.IssueIDs {
			var identifier string
			if isBeadID(id, prefix) {
				var ok bool
				if identifier, ok = e.selectivePullIdentifier(id, localByID[id]); !ok {
					stats.Skipped++
					continue
				}
			} else {
				identifier = id
			}
			extIssue, err := e.Tracker.FetchIssue(ctx, identifier)
			if err != nil {
				e.warn("Failed to fetch %s: %v", identifier, err)
				stats.Errors++
				continue
			}
			if extIssue == nil {
				e.warn("Issue %s not found in %s", identifier, e.Tracker.DisplayName())
				stats.Skipped++
				continue
			}
			extIssues = append(extIssues, *extIssue)
		}
		stats.Candidates = len(extIssues)
	} else {
		// Bulk pull: fetch all issues matching filters
		extIssues, err = e.Tracker.FetchIssues(ctx, fetchOpts)
		if err != nil {
			return nil, fmt.Errorf("fetching issues: %w", err)
		}
		stats.Candidates = len(extIssues)
		bulkRows = len(extIssues)
		if provider, ok := e.Tracker.(PullStatsProvider); ok {
			stats.Queried, stats.Candidates = provider.LastPullStats()
		}
		hydrated, hydratedLocalIDs, err := e.fetchPrelinkedIssues(ctx, extIssues, localIssues, lastSync)
		if err != nil {
			return nil, fmt.Errorf("hydrating pre-linked %s issues: %w", e.Tracker.DisplayName(), err)
		}
		extIssues = append(extIssues, hydrated...)
		stats.Candidates += len(hydrated)
		for id := range hydratedLocalIDs {
			prelinkedHydrateIDs[id] = true
		}
	}

	fallback := e.newPullFallbackIndex(localIssues, extIssues)
	mapper := e.Tracker.FieldMapper()
	var pendingDeps []DependencyInfo
	var dryRunIssues []*types.Issue
	var outsideRefs, skippedOutsideRefs []string

	for i, extIssue := range extIssues {
		// ShouldImport hook: filter before conversion
		if e.PullHooks != nil && e.PullHooks.ShouldImport != nil {
			if !e.PullHooks.ShouldImport(&extIssue) {
				stats.Skipped++
				continue
			}
		}

		// Check if we already have this issue before dry-run so preview stats
		// distinguish creates from updates.
		ref := e.Tracker.BuildExternalRef(&extIssue)
		existing, _ := e.Store.GetIssueByExternalRef(ctx, ref)
		if existing == nil && ref != "" {
			existing = fallback.match(&extIssue, ref)
		}
		conv := mapper.IssueToBeads(&extIssue)
		if conv == nil || conv.Issue == nil {
			stats.Skipped++
			continue
		}
		if existing == nil {
			if localID := strings.TrimSpace(conv.Issue.ID); localID != "" {
				existing = localByID[localID]
			}
		}
		// The tracker fetched this issue but cannot address its ref (GitHub:
		// an issue transferred to another repository, or one of a repository
		// renamed under a name Init did not read): unaddressablePull decides
		// which local issue it may update, if any, and under which ref.
		if e.unaddressable(ref) && (existing == nil || i >= bulkRows) {
			outsideRefs = append(outsideRefs, ref)
			var skip bool
			if existing, ref, skip = e.unaddressablePull(fallback, &extIssue, ref, i, bulkRows); skip {
				skippedOutsideRefs = append(skippedOutsideRefs, ref)
				stats.Skipped++
				continue
			}
		}

		// TransformIssue hook: description formatting, field normalization
		if e.PullHooks != nil && e.PullHooks.TransformIssue != nil {
			e.PullHooks.TransformIssue(conv.Issue)
		}

		// GenerateID hook: hash-based ID generation
		if e.PullHooks != nil && e.PullHooks.GenerateID != nil {
			if err := e.PullHooks.GenerateID(ctx, conv.Issue); err != nil {
				e.warn("Failed to generate ID for %s: %v", extIssue.Identifier, err)
				stats.Skipped++
				continue
			}
		}

		if existing != nil {
			// Conflict-aware pull: skip updating issues that were locally
			// modified since last sync. Conflict detection (Phase 2) will
			// handle these per the configured resolution strategy.
			// Without this guard, pull silently overwrites local changes
			// before conflict detection can compare timestamps.
			if lastSync != nil && existing.UpdatedAt.After(*lastSync) && !allowOverwriteIDs[existing.ID] && !prelinkedHydrateIDs[existing.ID] {
				stats.Skipped++
				continue
			}
			// A row only the overlap window returned must not rewrite a
			// linked issue the old exact-cursor fetch would have left alone:
			// skip it when it is an echo of our own push, or older than the
			// local issue (an edit a later sync never pushed). A newer row
			// over an issue edited since the last full pull, and since a sync
			// last left it in step with the tracker, is a conflict the
			// strategy settles.
			if i < bulkRows && !allowOverwriteIDs[existing.ID] && !prelinkedHydrateIDs[existing.ID] {
				skip, conflict := e.skipOverlapRow(ctx, existing, &extIssue, conv.Issue, ref, window, opts.ConflictResolution)
				if conflict {
					stats.Conflicts++
				}
				if skip {
					stats.Skipped++
					continue
				}
			}
		}

		if e.PullHooks != nil && e.PullHooks.AfterConvert != nil {
			if err := e.PullHooks.AfterConvert(ctx, &extIssue, conv, ref, existing, opts); err != nil {
				e.warn("Failed to prepare %s: %v", extIssue.Identifier, err)
				stats.Skipped++
				continue
			}
		}

		pendingDeps = appendFilteredDependencies(pendingDeps, conv.Dependencies, opts.DependencyTypes, opts.DependencySources)
		if opts.DryRun {
			dryRunIssue := *conv.Issue
			if strings.TrimSpace(ref) != "" {
				dryRunIssue.ExternalRef = strPtr(ref)
			}
			// The pull writes a matched issue to the local issue it matched,
			// so a preview endpoint naming the new ref resolves to that one.
			if existing != nil {
				dryRunIssue.ID = existing.ID
			}
			dryRunIssues = append(dryRunIssues, &dryRunIssue)
		}

		// A label edit moves no updated_at, so the conflict guard above lets
		// the issue through. While the remote's labels are still those of the
		// last push or pull, the pull keeps the labels changed locally since
		// then, so the push sends them. The push hash keeps fingerprinting the
		// remote, which holds the pulled labels.
		pulledLabels := conv.Issue.Labels
		keepLocalLabels := e.pullKeepsLocalLabels(ctx, existing, conv.Issue, ref)
		if keepLocalLabels {
			conv.Issue.Labels = existing.Labels
		}

		if existing != nil && pullIssueEqual(existing, conv.Issue, ref) {
			if !opts.DryRun {
				// Both sides can reach this content without a push, which
				// leaves the hash of the last push stale.
				e.refreshPushHashAfterPull(ctx, existing, withLabels(conv.Issue, pulledLabels), ref)
			}
			stats.Skipped++
			continue
		}

		if opts.DryRun {
			if existing != nil {
				e.msg("[dry-run] Would update local issue: %s - %s", extIssue.Identifier, ui.SanitizeForTerminal(extIssue.Title))
				stats.Updated++
			} else {
				e.msg("[dry-run] Would import: %s - %s", extIssue.Identifier, ui.SanitizeForTerminal(extIssue.Title))
				stats.Created++
			}
			continue
		}

		if existing != nil {
			updates := buildPullIssueUpdates(existing, conv.Issue, ref)
			if raw, ok := marshalTrackerMetadata(extIssue.Metadata); ok {
				updates["metadata"] = raw
				// The push hash below fingerprints the row this update writes.
				conv.Issue.Metadata = raw
			}

			markPullIssueFields(updates)
			updater, ok := e.Store.(IssueUpdater)
			if !ok {
				e.warn("tracker store does not support atomic issue updates")
				stats.Errors++
				continue
			}
			labels := conv.Issue.Labels
			if keepLocalLabels {
				labels = nil // ApplyIssueUpdate leaves the labels alone
			}
			if err := updater.ApplyIssueUpdate(ctx, existing.ID, updates, labels, e.Actor); err != nil {
				e.warn("Failed to update %s: %v", existing.ID, err)
				stats.Errors++
				if pulledIDs != nil {
					pulledIDs[existing.ID] = true
				}
				continue
			}
			stats.Updated++
			e.refreshPushHashAfterPull(ctx, existing, withLabels(conv.Issue, pulledLabels), ref)
			if keepLocalLabels {
				// The push must send the kept labels.
				continue
			}
			if pulledIDs != nil {
				pulledIDs[existing.ID] = true
			}
		} else {
			// Create new issue
			conv.Issue.ExternalRef = strPtr(ref)
			if raw, ok := marshalTrackerMetadata(extIssue.Metadata); ok {
				conv.Issue.Metadata = raw
			}
			if err := e.Store.CreateIssue(ctx, conv.Issue, e.Actor); err != nil {
				e.warn("Failed to create issue for %s: %v", extIssue.Identifier, err)
				continue
			}
			stats.Created++
			if pulledIDs != nil {
				pulledIDs[conv.Issue.ID] = true
			}
			// A new row has no stale entry to clear, so only record.
			if conv.Issue.ID != "" {
				e.recordPushHash(ctx, conv.Issue, ref)
				e.recordSynced(ctx, conv.Issue)
			}
		}
	}
	e.warnUnaddressablePulls(outsideRefs, skippedOutsideRefs)

	// Create dependencies after all issues are imported
	depErrors := 0
	if opts.DryRun {
		depErrors = e.previewDependencies(ctx, pendingDeps, dryRunIssues)
	} else {
		depErrors = e.createDependencies(ctx, pendingDeps)
	}
	stats.Skipped += depErrors

	span.SetAttributes(
		attribute.Int("sync.created", stats.Created),
		attribute.Int("sync.updated", stats.Updated),
		attribute.Int("sync.skipped", stats.Skipped),
	)
	return stats, nil
}

// selectivePullIdentifier returns the tracker identifier that local's external
// ref addresses, for a pull that selects the bead by ID. When there is none it
// warns why and reports false: the bead has no ref, or the tracker cannot
// address the one it has (gastownhall/beads#7781: another repository's issue).
func (e *Engine) selectivePullIdentifier(id string, local *types.Issue) (string, bool) {
	extRef := ""
	if local != nil {
		extRef = derefStr(local.ExternalRef)
	}
	if strings.TrimSpace(extRef) == "" {
		e.warn("No external ref found for local issue %s, skipping pull", id)
		return "", false
	}
	identifier := e.Tracker.ExtractIdentifier(extRef)
	if identifier == "" {
		e.warn("External ref %q of local issue %s is not an issue %s can address with its current configuration (another repository?), skipping pull",
			extRef, id, e.Tracker.DisplayName())
		return "", false
	}
	return identifier, true
}

// pullOverlapOnly reports whether a bulk incremental fetch row is one only
// the pullFetchOverlap window returned: it was updated before the earliest
// time a fetch from the stored last_sync returns (fetchFloor). A tracker that
// matches Since coarsely returned the rest of the cursor's minute or day
// before the window was widened, and those rows keep that treatment.
func (e *Engine) pullOverlapOnly(issue *TrackerIssue, lastSync *time.Time) bool {
	return lastSync != nil && !issue.UpdatedAt.IsZero() && issue.UpdatedAt.Before(e.fetchFloor(*lastSync))
}

// fetchFloor returns the earliest update time FetchIssues returns for since:
// since itself, or since truncated to the tracker's SinceGranularity.
func (e *Engine) fetchFloor(since time.Time) time.Time {
	if coarse, ok := e.Tracker.(SinceGranularityProvider); ok {
		if granularity := coarse.SinceGranularity(); granularity > 0 {
			return since.UTC().Truncate(granularity)
		}
	}
	return since
}

// pullWindow holds the cursors a pull reads before it fetches: since, where
// the bulk fetch starts (last_full_pull minus pullFetchOverlap, nil for a
// fetch with no Since); lastSync, the conflict guard's cursor; and fullPull,
// the last full pull (nil when none has run).
type pullWindow struct {
	since, lastSync, fullPull *time.Time
}

// skipOverlapRow decides a bulk row only the overlap window returned for
// existing, and reports whether the pull leaves existing untouched and
// whether the row is a conflict. The window reaches back to the last full
// pull, so a sync that is not a full pull can have moved last_sync past
// both the row and existing's last change.
//
// The pull skips the row when existing is linked to this tracker and the
// row predates the window itself, holds what a push of existing sends
// (PushHooks.PushFieldsEqual), or is older than existing. A tracker that
// matches Since coarsely returns rows before the window when the widened
// Since falls in the previous minute or day: Azure DevOps returns the whole
// previous UTC day for a cursor in a day's first five minutes. ContentEqual
// never decides it: a push-side hook may skip by timestamp (GitLab's does),
// which would drop every remote edit in the window.
//
// A newer row that differs from an existing edited since the last full pull
// is a conflict: both sides changed since the last pull that fetched the
// whole window, and the guard cannot see it once last_sync passed the local
// change. existing counts as edited when it changed after the last full pull
// and no longer holds what a sync last left on both sides (syncedCopy). Its
// updated_at alone cannot tell: a push leaves it at the edit the push sent,
// and a create push or a pull that was not a full pull stamps it. An issue
// with no such record (no sync touched it since an upgrade, or its record
// failed) counts as edited. On a conflict, ConflictLocal keeps existing, and
// any other strategy writes the row, the newer side. No push is forced, so
// the push compares existing as it would any other issue.
func (e *Engine) skipOverlapRow(ctx context.Context, existing *types.Issue, extIssue *TrackerIssue, pulled *types.Issue, ref string, w pullWindow, strategy ConflictResolution) (skip, conflict bool) {
	if !e.pullOverlapOnly(extIssue, w.lastSync) {
		return false, false
	}
	if _, linked := e.trackerRef(existing); !linked {
		return false, false
	}
	if w.since != nil && extIssue.UpdatedAt.Before(*w.since) {
		return true, false
	}
	if e.PushHooks != nil && e.PushHooks.PushFieldsEqual != nil && e.PushHooks.PushFieldsEqual(existing, extIssue) {
		return true, false
	}
	if extIssue.UpdatedAt.Before(existing.UpdatedAt) {
		return true, false
	}
	if (w.fullPull != nil && !existing.UpdatedAt.After(*w.fullPull)) || pullIssueEqual(existing, pulled, ref) || e.syncedCopy(ctx, existing) {
		return false, false
	}
	if strategy == ConflictLocal {
		e.msg("Conflict on %s: keeping local version", existing.ID)
		return true, true
	}
	e.msg("Conflict on %s: external is newer, importing", existing.ID)
	return false, true
}

func applyPullIssueFields(ctx context.Context, tx storage.IssueLifecycleTransaction, id string, updates map[string]interface{}, actor string) error {
	markPullIssueFields(updates)
	return tx.UpdateIssue(ctx, id, updates, actor)
}

// markPullIssueFields adds the external-authority close policy marker shared
// by direct and proxied store adapters.
func markPullIssueFields(updates map[string]interface{}) {
	updates[issueops.OpForceClosePolicy] = true
}

func pullIssueEqual(local *types.Issue, remote *types.Issue, ref string) bool {
	if local == nil || remote == nil {
		return false
	}
	if local.Title != remote.Title ||
		local.Description != remote.Description ||
		local.Priority != remote.Priority ||
		local.Status != remote.Status ||
		local.IssueType != remote.IssueType ||
		strings.TrimSpace(local.Assignee) != strings.TrimSpace(remote.Assignee) ||
		!equalNormalizedStrings(local.Labels, remote.Labels) {
		return false
	}
	localRef := ""
	if local.ExternalRef != nil {
		localRef = strings.TrimSpace(*local.ExternalRef)
	}
	return localRef == strings.TrimSpace(ref)
}

func buildPullIssueUpdates(existing *types.Issue, remote *types.Issue, ref string) map[string]interface{} {
	updates := map[string]interface{}{
		"title":       remote.Title,
		"description": remote.Description,
		"priority":    remote.Priority,
		"status":      string(remote.Status),
		"issue_type":  string(remote.IssueType),
		"assignee":    remote.Assignee,
	}
	trimmedRef := strings.TrimSpace(ref)
	if trimmedRef == "" {
		return updates
	}
	if existing.ExternalRef == nil || strings.TrimSpace(*existing.ExternalRef) != trimmedRef {
		updates["external_ref"] = trimmedRef
	}
	return updates
}

func marshalTrackerMetadata(metadata interface{}) (json.RawMessage, bool) {
	if metadata == nil {
		return nil, false
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return nil, false
	}
	return json.RawMessage(raw), true
}

func appendFilteredDependencies(dst []DependencyInfo, deps []DependencyInfo, allowedTypes []types.DependencyType, allowedSources []DependencySource) []DependencyInfo {
	if len(deps) == 0 {
		return dst
	}
	if len(allowedTypes) == 0 && len(allowedSources) == 0 {
		return append(dst, deps...)
	}
	allowed := make(map[string]struct{}, len(allowedTypes))
	for _, depType := range allowedTypes {
		allowed[string(depType)] = struct{}{}
	}
	allowedSourceSet := make(map[DependencySource]struct{}, len(allowedSources))
	for _, source := range allowedSources {
		allowedSourceSet[source] = struct{}{}
	}
	for _, dep := range deps {
		if len(allowed) > 0 {
			if _, ok := allowed[dep.Type]; !ok {
				continue
			}
		}
		if len(allowedSourceSet) > 0 {
			if _, ok := allowedSourceSet[dep.Source]; !ok {
				continue
			}
		}
		dst = append(dst, dep)
	}
	return dst
}

// matchKey returns the key under which a pull matches ref to a local issue
// when the exact external_ref lookup misses. Trackers whose identifiers are
// not unique across a pull's namespace supply it via MatchKeyer; the rest
// match by ExtractIdentifier.
func (e *Engine) matchKey(ref string) string {
	if mk, ok := e.Tracker.(MatchKeyer); ok {
		return mk.MatchKey(ref)
	}
	return e.Tracker.ExtractIdentifier(ref)
}

// pullFallbackIndex holds the local issues a pull falls back to when the exact
// external_ref lookup misses: by identity key (IdentityKeyer) and, for local
// issues that have none, by match key.
type pullFallbackIndex struct {
	identities IdentityKeyer // nil when the tracker records no identity
	matchKey   func(ref string) string
	byIdentity map[string]*types.Issue
	byMatchKey map[string]*types.Issue
	// exactRef maps the ID of each local issue whose external_ref is the ref
	// of an issue in this pull to that ref. The exact lookup gives the local
	// issue to that remote issue, so no other remote issue falls back to it,
	// whichever of the two the pull processes first: a pull never writes two
	// remote issues to one local issue.
	exactRef map[string]string
}

// newPullFallbackIndex indexes localIssues for a pull of extIssues. It runs
// after the fetch, since LocalIdentityKey may use what the fetch showed.
func (e *Engine) newPullFallbackIndex(localIssues []*types.Issue, extIssues []TrackerIssue) pullFallbackIndex {
	identities, _ := e.Tracker.(IdentityKeyer)
	idx := pullFallbackIndex{
		identities: identities,
		matchKey:   e.matchKey,
		byIdentity: e.identityIndex(localIssues),
		byMatchKey: make(map[string]*types.Issue, len(localIssues)),
		exactRef:   e.exactPullRefs(localIssues, extIssues),
	}
	for _, localIssue := range localIssues {
		localRef, ok := e.trackerRef(localIssue)
		if !ok {
			continue
		}
		if identities != nil && idx.byIdentity[identities.LocalIdentityKey(localIssue)] == localIssue {
			continue
		}
		if key := e.matchKey(localRef); key != "" {
			idx.byMatchKey[key] = localIssue
		}
	}
	return idx
}

// trackerRef returns issue's trimmed external_ref and whether it is one of the
// tracker's refs.
func (e *Engine) trackerRef(issue *types.Issue) (string, bool) {
	if issue == nil || issue.ExternalRef == nil {
		return "", false
	}
	ref := strings.TrimSpace(*issue.ExternalRef)
	return ref, ref != "" && e.Tracker.IsExternalRef(ref)
}

// identityIndex maps each identity key (IdentityKeyer) that exactly one of
// issues holds to that issue. A key two issues hold maps to neither: a pull
// never rewrites a recorded identity, so a bead an older pull relinked to
// another issue keeps the identity of the issue it was created for, which
// that issue's own bead holds too.
func (e *Engine) identityIndex(issues []*types.Issue) map[string]*types.Issue {
	byIdentity := make(map[string]*types.Issue)
	identities, ok := e.Tracker.(IdentityKeyer)
	if !ok {
		return byIdentity
	}
	shared := make(map[string]bool)
	for _, issue := range issues {
		if _, ok := e.trackerRef(issue); !ok {
			continue
		}
		key := identities.LocalIdentityKey(issue)
		if key == "" || shared[key] {
			continue
		}
		if _, held := byIdentity[key]; held {
			delete(byIdentity, key)
			shared[key] = true
			continue
		}
		byIdentity[key] = issue
	}
	return byIdentity
}

// exactPullRefs maps the ID of each local issue whose external_ref is the ref
// of one of extIssues to that ref: the exact lookup gives it to that issue.
func (e *Engine) exactPullRefs(localIssues []*types.Issue, extIssues []TrackerIssue) map[string]string {
	pulled := make(map[string]bool, len(extIssues))
	for i := range extIssues {
		pulled[e.Tracker.BuildExternalRef(&extIssues[i])] = true
	}
	exact := make(map[string]string)
	for _, localIssue := range localIssues {
		if localIssue == nil || localIssue.ExternalRef == nil || *localIssue.ExternalRef == "" {
			continue
		}
		if pulled[*localIssue.ExternalRef] {
			exact[localIssue.ID] = *localIssue.ExternalRef
		}
	}
	return exact
}

// match returns the local issue that the pulled issue extIssue, whose external
// ref is ref, falls back to, or nil. It skips a local issue whose external_ref
// is another pulled issue's ref.
func (idx pullFallbackIndex) match(extIssue *TrackerIssue, ref string) *types.Issue {
	if idx.identities != nil {
		if local := idx.byIdentity[idx.identities.RemoteIdentityKey(extIssue)]; idx.free(local, ref) {
			return local
		}
	}
	if local := idx.byMatchKey[idx.matchKey(ref)]; idx.free(local, ref) {
		return local
	}
	return nil
}

// free reports whether local may be the fallback match of the remote issue
// whose ref is ref: no other issue of this pull takes it by its exact ref.
func (idx pullFallbackIndex) free(local *types.Issue, ref string) bool {
	if local == nil {
		return false
	}
	exact, ok := idx.exactRef[local.ID]
	return !ok || exact == ref
}

func (e *Engine) fetchPrelinkedIssues(ctx context.Context, fetched []TrackerIssue, localIssues []*types.Issue, lastSync *time.Time) ([]TrackerIssue, map[string]bool, error) {
	hydratedLocalIDs := make(map[string]bool)
	if lastSync == nil {
		return nil, hydratedLocalIDs, nil
	}

	// seen holds the remotes a fetch from lastSync itself returns, which a
	// pull treats as changed after it. A row only the overlap window returned
	// (pullOverlapOnly) predates that fetch, so a pre-linked local matching it
	// is still hydrated, from that row instead of a FetchIssue.
	seen := make(map[string]struct{}, len(fetched))
	overlapOnly := make(map[string]struct{})
	for _, issue := range fetched {
		into := seen
		if e.pullOverlapOnly(&issue, lastSync) {
			into = overlapOnly
		}
		for _, id := range []string{
			strings.TrimSpace(issue.Identifier),
			strings.TrimSpace(e.Tracker.ExtractIdentifier(e.Tracker.BuildExternalRef(&issue))),
		} {
			if id != "" {
				into[id] = struct{}{}
				into[strings.ToLower(id)] = struct{}{}
			}
		}
	}

	var hydrated []TrackerIssue
	// unverified collects the issues whose links this pull could not check
	// against history, for one warning after the loop. Each issue is still
	// decided on its own history: one missing row says nothing about the
	// next issue's.
	unverified := unverifiedLinks{lastSync: *lastSync}
	for _, local := range localIssues {
		if local == nil || local.ExternalRef == nil {
			continue
		}
		ref := strings.TrimSpace(*local.ExternalRef)
		if ref == "" || !e.Tracker.IsExternalRef(ref) {
			continue
		}
		changedAfterLastSync, historyUnknown, err := e.externalRefChangedAfter(ctx, local, ref, *lastSync)
		if err != nil {
			return hydrated, hydratedLocalIDs, fmt.Errorf("checking pre-linked local issue %s: %w", local.ID, err)
		}
		unverified.note(local, historyUnknown)
		if !changedAfterLastSync {
			// An issue whose history at lastSync is missing is not hydrated:
			// hydration exempts it from the conflict and overlap guards,
			// which would let a stale remote overwrite unpushed local edits.
			continue
		}
		identifier := strings.TrimSpace(e.Tracker.ExtractIdentifier(ref))
		if identifier == "" {
			continue
		}
		if _, ok := seen[identifier]; ok {
			continue
		}
		if _, ok := seen[strings.ToLower(identifier)]; ok {
			continue
		}
		_, inOverlap := overlapOnly[identifier]
		if _, ok := overlapOnly[strings.ToLower(identifier)]; ok {
			inOverlap = true
		}
		if inOverlap {
			// The bulk row is already in the pull; marking the local lets the
			// conflict guard apply it instead of skipping the stub.
			hydratedLocalIDs[local.ID] = true
			seen[identifier] = struct{}{}
			seen[strings.ToLower(identifier)] = struct{}{}
			continue
		}

		extIssue, err := e.Tracker.FetchIssue(ctx, identifier)
		if err != nil {
			return hydrated, hydratedLocalIDs, err
		}
		if extIssue == nil {
			continue
		}
		hydrated = append(hydrated, *extIssue)
		hydratedLocalIDs[local.ID] = true
		seen[identifier] = struct{}{}
		seen[strings.ToLower(identifier)] = struct{}{}
	}
	e.warnUnverifiedLinks(unverified)
	return hydrated, hydratedLocalIDs, nil
}

// maxListedUnverifiedLinks caps how many issue IDs the missing-history
// warning names.
const maxListedUnverifiedLinks = 5

// unverifiedLinks collects, over one pull, the linked issues whose history
// at lastSync is missing (prelinkDecision reported historyUnknown) and that
// changed locally after lastSync. Only those can have been linked to
// another remote issue since that sync: every update stamps updated_at, so
// an issue untouched since lastSync still holds the link it had then.
type unverifiedLinks struct {
	lastSync time.Time
	ids      []string
}

// note records local when its link could not be verified and it changed
// after lastSync.
func (u *unverifiedLinks) note(local *types.Issue, historyUnknown bool) {
	if historyUnknown && local.UpdatedAt.After(u.lastSync) {
		u.ids = append(u.ids, local.ID)
	}
}

// warnUnverifiedLinks prints one warning for the issues u collected, naming
// up to maxListedUnverifiedLinks of them. The pull did not hydrate them as
// newly linked, so the conflict checks decided their content, and a push
// writes their local content to the remote issue each one is linked to now;
// for an issue linked to another remote issue since lastSync, that
// overwrites the remote. The advice says whether this run's own push
// follows the pull.
func (e *Engine) warnUnverifiedLinks(u unverifiedLinks) {
	if len(u.ids) == 0 {
		return
	}
	listed := u.ids
	if len(listed) > maxListedUnverifiedLinks {
		listed = listed[:maxListedUnverifiedLinks]
	}
	names := strings.Join(listed, ", ")
	if more := len(u.ids) - len(listed); more > 0 {
		names += fmt.Sprintf(" and %d more", more)
	}
	advice := "a push writes its local content to that remote issue: check their links before a sync that pushes"
	if e.pushesAfterPull {
		advice = "this sync's push may write its local content to that remote issue: check their links"
	}
	e.warn("%s: cannot verify the links of %d issue(s) changed since the last sync (%s): %s. Their history at that sync is missing (bd compact or bd flatten rewrote it, an issue was renamed, or changes were committed after that sync), so the pull did not treat them as newly linked, and the conflict checks decided their content. If one of them was linked to another remote issue since that sync, %s.",
		e.Tracker.DisplayName(), len(u.ids), u.lastSync.UTC().Format(time.RFC3339), names, advice)
}

// externalRefChangedAfter reports whether local's external_ref differed
// from currentRef as of lastSync. When the backing store can answer this
// precisely (storage.ExternalRefHistoryQuerier — Dolt-shaped stores that
// expose dolt_history_issues), it does, and prelinkDecision decides from
// the history it returns; otherwise it falls back to a coarser timestamp
// heuristic.
//
// The fast path is gated on the ExternalRefHistoryQuerier capability, not on
// whether the store happens to expose a raw *sql.DB: some Dolt-shaped
// backends (e.g. embeddeddolt.EmbeddedDoltStore) support the
// dolt_history_issues query without a pooled *sql.DB, and a non-Dolt SQL
// backend could expose *sql.DB without having that Dolt system table at
// all. Gating on the capability keeps this correct in both directions.
//
// A store without the history capability keeps the timestamp heuristic and
// never reports historyUnknown.
func (e *Engine) externalRefChangedAfter(ctx context.Context, local *types.Issue, currentRef string, lastSync time.Time) (changed, historyUnknown bool, err error) {
	if local == nil {
		return false, false, nil
	}
	querier, ok := externalRefHistoryQuerier(e.Store)
	if !ok {
		return local.CreatedAt.After(lastSync) || local.UpdatedAt.After(lastSync), false, nil
	}

	previousRef, found, err := querier.PreviousExternalRef(ctx, local.ID, lastSync)
	if err != nil {
		return false, false, err
	}
	changed, historyUnknown = prelinkDecision(local, currentRef, previousRef, found, lastSync)
	return changed, historyUnknown, nil
}

// prelinkDecision decides, from the history a store holds for the linked
// local issue at lastSync, whether pre-link detection treats the issue as
// linked after lastSync (changed: hydrate it from its remote) or cannot
// tell (historyUnknown). previousRef and found are what
// storage.ExternalRefHistoryQuerier.PreviousExternalRef returned for the
// issue at lastSync, and currentRef is its ref now. A path that reads this
// history for many issues at once must decide each issue here as well, so
// every path keeps the same rule (#7294).
//
// With a history row, the issue changed when its ref then differs from
// currentRef (a NULL ref reads as ""). Without one, the issue may be newer
// than lastSync, or the history that held its baseline was compacted,
// flattened or otherwise rewritten. An issue created at or after lastSync
// is reported changed, so a new pre-linked stub is still hydrated: last_sync
// is a whole second and created_at is rounded to one, so a stub created
// within half a second after the sync's stamp carries a created_at equal to
// it. This assumes an issue a pull created carries the remote's creation
// time, as the GitHub, GitLab, Linear and Notion mappers set it. The Jira
// and ADO mappers leave it to the store's clock, so an issue such a pull
// created in its last half second carries the stamp too, and reads as a new
// stub once its history at lastSync is missing. An older issue, or one with
// no creation time, reports historyUnknown instead: it is not hydrated, so
// the pull's conflict and overlap guards keep its local edits. UpdatedAt
// never decides this case, because a local edit after lastSync is exactly
// what those guards protect.
//
// An older wisps-plane issue (Ephemeral or NoHistory) is not hydrated
// either, and it does not report historyUnknown: Dolt does not version the
// wisps table that holds it, so it never has a history row, and the missing
// row is no sign of a rewritten history. No warning names it, and as for a
// compacted issue, nothing shows whether it was linked to another remote
// issue since lastSync.
func prelinkDecision(local *types.Issue, currentRef, previousRef string, found bool, lastSync time.Time) (changed, historyUnknown bool) {
	if local == nil {
		return false, false
	}
	if found {
		return strings.TrimSpace(previousRef) != strings.TrimSpace(currentRef), false
	}
	if !local.CreatedAt.Before(lastSync) {
		return true, false
	}
	if local.Ephemeral || local.NoHistory {
		return false, false
	}
	return false, true
}

// externalRefHistoryQuerier type-asserts store to storage.ExternalRefHistoryQuerier,
// unwrapping storage decorators (HookFiringStore, telemetry.InstrumentedStorage,
// etc.) first if needed. Decorators embed only the base storage.DoltStorage
// interface for passthrough, so a direct assertion on a decorated store would
// never see this optional capability even when the concrete store underneath
// implements it — the same reason cmd/bd type-asserts through
// storage.UnwrapStore for RawDBAccessor, StoreLocator, and friends.
func externalRefHistoryQuerier(store Store) (ExternalRefHistoryStore, bool) {
	if q, ok := store.(ExternalRefHistoryStore); ok {
		return q, true
	}
	if direct, ok := store.(*directStore); ok {
		if q, ok := direct.Storage.(ExternalRefHistoryStore); ok {
			return q, true
		}
		if dolt, ok := direct.Storage.(storage.DoltStorage); ok {
			if q, ok := storage.UnwrapStore(dolt).(ExternalRefHistoryStore); ok {
				return q, true
			}
		}
		return nil, false
	}
	if q, ok := store.(storage.ExternalRefHistoryQuerier); ok {
		return q, true
	}
	if dolt, ok := store.(storage.DoltStorage); ok {
		q, ok := storage.UnwrapStore(dolt).(storage.ExternalRefHistoryQuerier)
		return q, ok
	}
	return nil, false
}

func syncIssueLabels(ctx context.Context, tx storage.Transaction, issueID string, desired []string, actor string) error {
	current, err := tx.GetLabels(ctx, issueID)
	if err != nil {
		return err
	}
	currentSet := normalizedStringSet(current)
	desiredSet := normalizedStringSet(desired)
	for label := range currentSet {
		if _, ok := desiredSet[label]; ok {
			continue
		}
		if err := tx.RemoveLabel(ctx, issueID, label, actor); err != nil {
			return err
		}
	}
	for label := range desiredSet {
		if _, ok := currentSet[label]; ok {
			continue
		}
		if err := tx.AddLabel(ctx, issueID, label, actor); err != nil {
			return err
		}
	}
	return nil
}

func equalNormalizedStrings(a, b []string) bool {
	an := normalizedStringSlice(a)
	bn := normalizedStringSlice(b)
	if len(an) != len(bn) {
		return false
	}
	for i := range an {
		if an[i] != bn[i] {
			return false
		}
	}
	return true
}

func normalizedStringSet(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		result[value] = struct{}{}
	}
	return result
}

func normalizedStringSlice(values []string) []string {
	set := normalizedStringSet(values)
	result := make([]string, 0, len(set))
	for value := range set {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func parseSyncTime(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, fmt.Errorf("empty sync timestamp")
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, nil
	}
	return time.Parse(time.RFC3339, value)
}

// doPush exports beads issues to the external tracker.
// pushHashKey returns the local_metadata key under which the last-pushed
// content hash for an issue is stored, namespaced per tracker (e.g.
// "github.pushhash.bd-123"). local_metadata is dolt-ignored, so these hashes
// are clone-local and reset on clone/branch-checkout/server-restart; that only
// costs one fetch+ContentEqual pass to repopulate, never a missed update.
func (e *Engine) pushHashKey(issueID string) string {
	return e.Tracker.ConfigPrefix() + ".pushhash." + issueID
}

// pushCacheValue binds the content fingerprint to the remote target and its
// configured namespace. A local issue can be relinked, or a repo-less ref can
// resolve under a newly configured namespace, without changing any pushable
// content. Treating the content hash alone as valid in either case would skip
// the first update to the new target. Length prefixes keep fields unambiguous.
func (e *Engine) pushCacheValue(issue *types.Issue, externalRef string) string {
	if e.PushHooks == nil || e.PushHooks.ContentHash == nil {
		return ""
	}
	content := e.PushHooks.ContentHash(issue)
	if content == "" {
		return ""
	}
	target := strings.TrimSpace(externalRef)
	if target == "" {
		return ""
	}
	scope := ""
	if e.PushHooks.TargetScope != nil {
		scope = strings.TrimSpace(e.PushHooks.TargetScope())
	}
	return fmt.Sprintf("v3:%d:%s%d:%s%s", len(content), content, len(scope), scope, target)
}

// storedPushHashMatches reports whether the persisted push hash for issue still
// equals its current content-and-target fingerprint. When true, a push is
// provably a no-op and both the remote fetch and the update can be skipped.
func (e *Engine) storedPushHashMatches(ctx context.Context, issue *types.Issue, externalRef string) bool {
	current := e.pushCacheValue(issue, externalRef)
	if current == "" {
		return false
	}
	stored, err := e.Store.GetLocalMetadata(ctx, e.pushHashKey(issue.ID))
	return err == nil && stored != "" && stored == current
}

// recordPushHash persists the current content-and-target fingerprint for issue
// so subsequent pushes can short-circuit via storedPushHashMatches. No-op when
// ContentHash is unset or returns "", or when the target is empty. Never called
// during dry-run.
func (e *Engine) recordPushHash(ctx context.Context, issue *types.Issue, externalRef string) {
	h := e.pushCacheValue(issue, externalRef)
	if h == "" {
		return
	}
	if err := e.Store.SetLocalMetadata(ctx, e.pushHashKey(issue.ID), h); err != nil {
		e.warn("Failed to record push hash for %s: %v", issue.ID, err)
	}
}

// syncedKey returns the local_metadata key holding the fingerprint of what a
// sync last left on both sides of an issue (recordSynced), namespaced per
// tracker like the push hash. Like it, the entry is clone-local.
func (e *Engine) syncedKey(issueID string) string {
	return e.Tracker.ConfigPrefix() + ".synced." + issueID
}

// syncedFingerprint fingerprints the fields a pull writes and pullIssueEqual
// compares: title, description, priority, status, type, assignee, the label
// set and the external ref. Fields are length-prefixed so their boundaries
// cannot collide, and a version prefix lets a later format miss once.
func syncedFingerprint(issue *types.Issue) string {
	h := sha256.New()
	for _, field := range []string{
		issue.Title, issue.Description, strconv.Itoa(issue.Priority),
		string(issue.Status), string(issue.IssueType), strings.TrimSpace(issue.Assignee),
		strings.Join(normalizedStringSlice(issue.Labels), "\x00"), strings.TrimSpace(derefStr(issue.ExternalRef)),
	} {
		_, _ = fmt.Fprintf(h, "%d:%s", len(field), field)
	}
	return "v1:" + hex.EncodeToString(h.Sum(nil))
}

// recordSynced records issue, under its ID and with its external ref, as what
// this sync left on both sides: the local issue it pushed, or the pulled
// content it wrote or found equal. skipOverlapRow compares the local issue
// with it (syncedCopy) to tell a copy bd synced from a local edit. It writes
// only a changed entry, and a failed write only warns: the issue then reads
// as edited, as an issue without an entry does. Never called during dry-run.
func (e *Engine) recordSynced(ctx context.Context, issue *types.Issue) {
	if issue == nil || issue.ID == "" {
		return
	}
	key := e.syncedKey(issue.ID)
	value := syncedFingerprint(issue)
	if stored, err := e.Store.GetLocalMetadata(ctx, key); err == nil && stored == value {
		return
	}
	if err := e.Store.SetLocalMetadata(ctx, key, value); err != nil {
		e.warn("Failed to record the synced copy of %s: %v", issue.ID, err)
	}
}

// syncedCopy reports whether existing still holds what a sync last left on
// both sides (recordSynced), so it was not edited since in a field a pull
// writes. An issue with no entry, or whose entry cannot be read, reports
// false.
func (e *Engine) syncedCopy(ctx context.Context, existing *types.Issue) bool {
	stored, err := e.Store.GetLocalMetadata(ctx, e.syncedKey(existing.ID))
	return err == nil && stored != "" && stored == syncedFingerprint(existing)
}

// recordPushed records a push that wrote issue to externalRef: its push hash,
// and issue, linked to externalRef, as what the push left on both sides
// (recordSynced).
func (e *Engine) recordPushed(ctx context.Context, issue *types.Issue, externalRef string) {
	e.recordPushHash(ctx, issue, externalRef)
	e.recordSynced(ctx, withExternalRef(issue, externalRef))
}

// refreshPushHashAfterPull keeps the stored push hash of a pulled issue in
// step with the remote, and records the pulled content as what the sync left
// on both sides (recordSynced). After a pull the remote holds the pulled
// content, not the content of the last push. The hash fingerprints that
// content under the ID of row, the local issue the pull wrote or found equal
// (a GenerateID hook may have given pulled a fresh ID), with row's own labels
// when pulled.Labels is nil, because ApplyIssueUpdate leaves the labels alone
// for a nil set. A pull that keeps local labels passes the pulled ones, so
// the next push sends the kept labels, and the kept labels read as a local
// edit. Without a fingerprint, a stored hash is cleared so the next push
// fetches and compares instead of trusting the last push. Each entry is
// written only when it changes, so a pull of unchanged issues rewrites
// neither.
func (e *Engine) refreshPushHashAfterPull(ctx context.Context, row, pulled *types.Issue, ref string) {
	if row == nil || row.ID == "" || pulled == nil {
		return
	}
	hashed := *pulled
	hashed.ID = row.ID
	hashed.ExternalRef = strPtr(ref)
	if hashed.Labels == nil {
		hashed.Labels = row.Labels
	}
	e.recordSynced(ctx, &hashed)
	key := e.pushHashKey(row.ID)
	value := e.pushCacheValue(&hashed, ref)
	if stored, err := e.Store.GetLocalMetadata(ctx, key); err == nil && stored == value {
		return
	}
	if err := e.Store.SetLocalMetadata(ctx, key, value); err != nil {
		e.warn("Failed to refresh push hash for %s: %v", row.ID, err)
	}
}

// pullKeepsLocalLabels reports whether a pull must leave the labels of
// existing alone instead of writing pulled's. bd label add and remove move no
// updated_at, so the conflict guard cannot see such an edit. The stored push
// hash fingerprints the issue as the remote held it after the last push or
// pull. The labels that differ were changed locally since then, and the
// remote's labels were not, when the stored hash matches either the pulled
// content (the remote is unchanged) or the local issue with the pulled labels
// (the remote changed fields other than its labels, and the local issue
// changed only its labels). The labels are kept only when the hash tells them
// apart from the pulled ones, so that the next push sends them. With no stored
// hash, or when the remote's labels changed too, the pull writes the remote's
// labels.
func (e *Engine) pullKeepsLocalLabels(ctx context.Context, existing, pulled *types.Issue, ref string) bool {
	if existing == nil || pulled == nil || pulled.Labels == nil || equalNormalizedStrings(existing.Labels, pulled.Labels) {
		return false
	}
	hashed := *pulled
	hashed.ID = existing.ID
	hashed.ExternalRef = strPtr(ref)
	remote := e.pushCacheValue(&hashed, ref)
	if remote == "" {
		return false
	}
	hashed.Labels = existing.Labels
	if e.pushCacheValue(&hashed, ref) == remote {
		return false
	}
	stored, err := e.Store.GetLocalMetadata(ctx, e.pushHashKey(existing.ID))
	if err != nil || stored == "" {
		return false
	}
	if stored == remote {
		return true
	}
	local := *existing
	local.ExternalRef = strPtr(ref)
	local.Labels = pulled.Labels
	return e.pushCacheValue(&local, ref) == stored
}

// withLabels returns a copy of issue that carries labels.
func withLabels(issue *types.Issue, labels []string) *types.Issue {
	copied := *issue
	copied.Labels = labels
	return &copied
}

// withExternalRef returns a copy of issue linked to ref.
func withExternalRef(issue *types.Issue, ref string) *types.Issue {
	copied := *issue
	copied.ExternalRef = strPtr(ref)
	return &copied
}

func (e *Engine) doPush(ctx context.Context, opts SyncOptions, skipIDs, forceIDs map[string]bool) (*PushStats, error) {
	ctx, span := syncTracer.Start(ctx, "tracker.push",
		trace.WithAttributes(
			attribute.String("sync.tracker", e.Tracker.DisplayName()),
			attribute.Bool("sync.dry_run", opts.DryRun),
		),
	)
	defer span.End()

	stats := &PushStats{}

	// BuildStateCache hook: pre-cache workflow states once before the loop.
	// Stored on Engine so tracker adapters can call ResolveState() during push.
	e.stateCache = nil
	if e.PushHooks != nil && e.PushHooks.BuildStateCache != nil {
		var err error
		e.stateCache, err = e.PushHooks.BuildStateCache(ctx)
		if err != nil {
			return nil, fmt.Errorf("building state cache: %w", err)
		}
	}

	// Fetch local issues
	filter := types.IssueFilter{}
	issues, err := e.Store.SearchIssues(ctx, "", filter)
	if err != nil {
		return nil, fmt.Errorf("searching local issues: %w", err)
	}

	// Filter to specific IssueIDs if requested.
	if issueIDSet := buildIssueIDSet(opts.IssueIDs); issueIDSet != nil {
		filtered := make([]*types.Issue, 0, len(opts.IssueIDs))
		for _, issue := range issues {
			if issueIDSet[issue.ID] {
				filtered = append(filtered, issue)
			}
		}
		issues = filtered
	}

	// Build descendant set if --parent was specified.
	var descendantSet map[string]bool
	if opts.ParentID != "" {
		descendantSet, err = e.buildDescendantSet(ctx, opts.ParentID)
		if err != nil {
			return nil, fmt.Errorf("resolving parent %s: %w", opts.ParentID, err)
		}
	}

	if batchTracker, ok := e.Tracker.(BatchPushTracker); ok {
		pushIssues, skipped := e.collectBatchPushIssues(issues, opts, descendantSet, skipIDs, forceIDs)
		stats.Skipped += skipped
		if len(pushIssues) == 0 {
			return stats, nil
		}
		if opts.DryRun {
			if dryRunner, ok := e.Tracker.(BatchPushDryRunner); ok {
				batchResult, err := dryRunner.BatchPushDryRun(ctx, pushIssues, forceIDs)
				if err != nil {
					return nil, fmt.Errorf("previewing batch push: %w", err)
				}
				e.renderBatchDryRun(pushIssues, batchResult)
				stats.Created += len(batchResult.Created)
				stats.Updated += len(batchResult.Updated)
				stats.Skipped += len(batchResult.Skipped)
				stats.Errors += len(batchResult.Errors)
				stats.Warnings = append(stats.Warnings, batchResult.Warnings...)
				for _, item := range batchResult.Errors {
					if item.LocalID != "" {
						e.warn("Failed to preview push %s in %s: %s", item.LocalID, e.Tracker.DisplayName(), item.Message)
						continue
					}
					e.warn("Failed to preview pushes in %s: %s", e.Tracker.DisplayName(), item.Message)
				}
				return stats, nil
			}
			// No batch dry-runner (e.g. Linear): preview sequentially below,
			// but only over the issues the batch filter kept. It has already
			// counted every other issue as Skipped, and iterating all issues
			// would count those skips a second time (gastownhall/beads#6712).
			issues = keepBatchPushIssues(issues, pushIssues)
		} else {
			batchResult, err := batchTracker.BatchPush(ctx, pushIssues, forceIDs)
			if err != nil {
				return nil, fmt.Errorf("batch pushing issues: %w", err)
			}
			e.applyBatchPushResult(ctx, batchResult, issues)
			stats.Created += len(batchResult.Created)
			stats.Updated += len(batchResult.Updated)
			stats.Skipped += len(batchResult.Skipped)
			stats.Errors += len(batchResult.Errors)
			stats.Warnings = append(stats.Warnings, batchResult.Warnings...)
			for _, item := range batchResult.Errors {
				if item.LocalID != "" {
					e.warn("Failed to push %s in %s: %s", item.LocalID, e.Tracker.DisplayName(), item.Message)
					continue
				}
				e.warn("Failed to push issues in %s: %s", e.Tracker.DisplayName(), item.Message)
			}
			return stats, nil
		}
	}

	var unaddressableIDs, movedIDs, movedRefs []string
	// Report the skipped beads however the push ends, a rate-limit abort too.
	defer func() {
		e.warnUnaddressablePushes(opts, unaddressableIDs)
		e.warnMovedPushes(movedIDs, movedRefs)
	}()
	for _, issue := range issues {
		// Limit to parent and its descendants if requested.
		if descendantSet != nil && !descendantSet[issue.ID] {
			stats.Skipped++
			continue
		}
		// Skip filtered types/states/ephemeral
		if !e.shouldPushIssue(issue, opts) {
			stats.Skipped++
			continue
		}

		// ShouldPush hook: custom filtering (prefix filtering, etc.)
		if e.PushHooks != nil && e.PushHooks.ShouldPush != nil {
			if !e.PushHooks.ShouldPush(issue) {
				stats.Skipped++
				continue
			}
		}

		// Skip conflict-excluded issues
		if skipIDs[issue.ID] {
			stats.Skipped++
			continue
		}

		extRef := derefStr(issue.ExternalRef)
		willCreate := extRef == "" || !e.Tracker.IsExternalRef(extRef)

		if opts.DryRun {
			if willCreate {
				e.msg("[dry-run] Would create in %s: %s", e.Tracker.DisplayName(), ui.SanitizeForTerminal(issue.Title))
				stats.Created++
			} else if opts.CreateOnly && !forceIDs[issue.ID] {
				// A real --create-only run leaves linked issues alone, so the
				// preview must skip them too (gastownhall/beads#6337).
				stats.Skipped++
			} else if e.Tracker.ExtractIdentifier(extRef) == "" {
				// A real run skips a linked issue whose ref the tracker
				// cannot address (e.g. another repository's issue), so the
				// preview must skip it too (gastownhall/beads#7781).
				unaddressableIDs = append(unaddressableIDs, issue.ID)
				stats.Skipped++
			} else if !forceIDs[issue.ID] && e.storedPushHashMatches(ctx, issue, extRef) {
				// Content unchanged since last push: a real run would skip this
				// issue, so the preview must say so too (gastownhall/beads#4214).
				stats.Skipped++
			} else {
				e.msg("[dry-run] Would update in %s: %s", e.Tracker.DisplayName(), ui.SanitizeForTerminal(issue.Title))
				stats.Updated++
			}
			continue
		}

		// FormatDescription hook: apply to a copy so we don't mutate local data.
		pushIssue := issue
		if e.PushHooks != nil && e.PushHooks.FormatDescription != nil {
			copy := *issue
			copy.Description = e.PushHooks.FormatDescription(issue)
			pushIssue = &copy
		}

		if willCreate {
			// Create in external tracker
			created, err := e.Tracker.CreateIssue(ctx, pushIssue)
			if err != nil {
				if isRateLimitExhausted(err) {
					return stats, fmt.Errorf("sync aborted: %w", err)
				}
				e.warn("Failed to create %s in %s: %v", issue.ID, e.Tracker.DisplayName(), err)
				stats.Errors++
				if isRateLimitedErr(err) {
					e.warnRateLimitAbort(err, len(issues)-stats.Created-stats.Updated-stats.Skipped-stats.Errors)
					return stats, nil
				}
				continue
			}

			// Update local issue with external ref
			ref := e.Tracker.BuildExternalRef(created)
			updates := map[string]interface{}{"external_ref": ref}
			if err := e.Store.UpdateIssue(ctx, issue.ID, updates, e.Actor); err != nil {
				e.warn("Failed to update external_ref for %s: %v", issue.ID, err)
				stats.Errors++
				// Note: issue WAS created externally, so we still count Created
				// but also flag the error so the user knows the link is broken
			}
			// Surface any partial-success warnings from the create (e.g. a
			// follow-up state change that failed) through the sync result so a
			// degraded push is visible rather than silently swallowed.
			for _, w := range created.Warnings {
				e.warn("%s (%s)", w, issue.ID)
			}
			// Remember what we just pushed so the next sync can skip the fetch.
			// A create with warnings left the remote short of the local content,
			// so leave it uncached: the next push fetches, compares and repairs it.
			if len(created.Warnings) == 0 {
				e.recordPushed(ctx, issue, ref)
			}
			stats.Created++
		} else if !opts.CreateOnly || forceIDs[issue.ID] {
			// Update existing external issue
			extID := e.Tracker.ExtractIdentifier(extRef)
			if extID == "" {
				unaddressableIDs = append(unaddressableIDs, issue.ID)
				stats.Skipped++
				continue
			}

			// Check if update is needed
			if !forceIDs[issue.ID] {
				// Fast path: if the local content is unchanged since the last
				// successful push, the remote must already match it, so skip the
				// fetch entirely. This is what keeps a no-op `--push-only` run
				// from issuing one GET per issue (gastownhall/beads#4214).
				if e.storedPushHashMatches(ctx, issue, extRef) {
					stats.Skipped++
					continue
				}

				extIssue, err := e.Tracker.FetchIssue(ctx, extID)
				if isRateLimitExhausted(err) {
					return stats, fmt.Errorf("sync aborted: %w", err)
				}
				if err == nil && extIssue != nil {
					// The tracker answered with an issue it serves under a ref
					// it cannot address (GitHub: an issue transferred to
					// another repository). A pull skips that issue, so writing
					// over it would discard the remote edits the pull never
					// took.
					if movedRef := e.Tracker.BuildExternalRef(extIssue); e.leftTarget(movedRef) {
						movedIDs = append(movedIDs, issue.ID)
						movedRefs = append(movedRefs, movedRef)
						stats.Skipped++
						continue
					}
					// ContentEqual hook: content-hash dedup to skip unnecessary API calls
					if e.PushHooks != nil && e.PushHooks.ContentEqual != nil {
						if e.PushHooks.ContentEqual(issue, extIssue) {
							// Remote already matches: record the hash so future
							// runs skip the fetch above, not just the update.
							e.recordPushHash(ctx, issue, extRef)
							stats.Skipped++
							continue
						}
					} else if !extIssue.UpdatedAt.Before(issue.UpdatedAt) {
						stats.Skipped++ // Default: external is same or newer
						continue
					}
				}
			}

			if _, err := e.Tracker.UpdateIssue(ctx, extID, pushIssue); err != nil {
				if isRateLimitExhausted(err) {
					return stats, fmt.Errorf("sync aborted: %w", err)
				}
				e.warn("Failed to update %s in %s: %v", issue.ID, e.Tracker.DisplayName(), err)
				stats.Errors++
				if isRateLimitedErr(err) {
					e.warnRateLimitAbort(err, len(issues)-stats.Created-stats.Updated-stats.Skipped-stats.Errors)
					return stats, nil
				}
				continue
			}
			// Remember what we just pushed so the next sync can skip the fetch.
			e.recordPushed(ctx, issue, extRef)
			stats.Updated++
		} else {
			stats.Skipped++
		}
	}

	span.SetAttributes(
		attribute.Int("sync.created", stats.Created),
		attribute.Int("sync.updated", stats.Updated),
		attribute.Int("sync.skipped", stats.Skipped),
		attribute.Int("sync.errors", stats.Errors),
	)
	return stats, nil
}

func (e *Engine) collectBatchPushIssues(issues []*types.Issue, opts SyncOptions, descendantSet, skipIDs, forceIDs map[string]bool) ([]*types.Issue, int) {
	pushIssues := make([]*types.Issue, 0, len(issues))
	skipped := 0
	for _, issue := range issues {
		if descendantSet != nil && !descendantSet[issue.ID] {
			skipped++
			continue
		}
		if !e.shouldPushIssue(issue, opts) {
			skipped++
			continue
		}
		if e.PushHooks != nil && e.PushHooks.ShouldPush != nil && !e.PushHooks.ShouldPush(issue) {
			skipped++
			continue
		}
		if skipIDs[issue.ID] {
			skipped++
			continue
		}

		extRef := derefStr(issue.ExternalRef)
		willCreate := extRef == "" || !e.Tracker.IsExternalRef(extRef)
		if !willCreate && opts.CreateOnly && !forceIDs[issue.ID] {
			skipped++
			continue
		}
		pushIssues = append(pushIssues, e.formatPushIssue(issue))
	}
	return pushIssues, skipped
}

// keepBatchPushIssues returns the original (unformatted) issues whose IDs
// collectBatchPushIssues kept, in their original order. The sequential dry-run
// needs the originals: pushIssues may carry FormatDescription copies, which
// would change the content hash the stored-push-hash skip compares against.
// That is defensive today - the one batch-only tracker, Linear, sets no
// ContentHash - but keeps the preview honest for one that does.
func keepBatchPushIssues(issues, pushIssues []*types.Issue) []*types.Issue {
	kept := make(map[string]bool, len(pushIssues))
	for _, issue := range pushIssues {
		kept[issue.ID] = true
	}
	out := make([]*types.Issue, 0, len(pushIssues))
	for _, issue := range issues {
		if kept[issue.ID] {
			out = append(out, issue)
		}
	}
	return out
}

func (e *Engine) formatPushIssue(issue *types.Issue) *types.Issue {
	if e.PushHooks == nil || e.PushHooks.FormatDescription == nil {
		return issue
	}
	copy := *issue
	copy.Description = e.PushHooks.FormatDescription(issue)
	return &copy
}

// applyBatchPushResult links each issue a batch push created or updated to
// the ref the tracker answered with, and records it, from issues, as what the
// push left on both sides (recordSynced).
func (e *Engine) applyBatchPushResult(ctx context.Context, result *BatchPushResult, issues []*types.Issue) {
	if result == nil {
		return
	}
	byID := make(map[string]*types.Issue, len(issues))
	for _, issue := range issues {
		byID[issue.ID] = issue
	}
	items := append(append([]BatchPushItem(nil), result.Created...), result.Updated...)
	for _, item := range items {
		ref := strings.TrimSpace(item.ExternalRef)
		if item.LocalID == "" || ref == "" {
			continue
		}
		updates := map[string]interface{}{"external_ref": ref}
		if err := e.Store.UpdateIssue(ctx, item.LocalID, updates, e.Actor); err != nil {
			e.warn("Failed to update external_ref for %s: %v", item.LocalID, err)
		}
		if issue := byID[item.LocalID]; issue != nil {
			e.recordSynced(ctx, withExternalRef(issue, ref))
		}
	}
}

func (e *Engine) renderBatchDryRun(issues []*types.Issue, result *BatchPushResult) {
	if result == nil {
		return
	}
	titles := make(map[string]string, len(issues))
	for _, issue := range issues {
		if issue == nil || issue.ID == "" {
			continue
		}
		titles[issue.ID] = issue.Title
	}
	for _, item := range result.Created {
		e.msg("[dry-run] Would create in %s: %s", e.Tracker.DisplayName(), titles[item.LocalID])
	}
	for _, item := range result.Updated {
		e.msg("[dry-run] Would update in %s: %s", e.Tracker.DisplayName(), titles[item.LocalID])
	}
}

// resolveConflicts applies the configured conflict resolution strategy.
func (e *Engine) resolveConflicts(opts SyncOptions, conflicts []Conflict, skipIDs, forceIDs, allowPullOverwriteIDs map[string]bool) {
	for _, c := range conflicts {
		switch opts.ConflictResolution {
		case ConflictLocal:
			forceIDs[c.IssueID] = true
			e.msg("Conflict on %s: keeping local version", c.IssueID)

		case ConflictExternal:
			skipIDs[c.IssueID] = true
			allowPullOverwriteIDs[c.IssueID] = true
			e.msg("Conflict on %s: keeping external version", c.IssueID)

		default: // ConflictTimestamp or unset
			if c.LocalUpdated.After(c.ExternalUpdated) {
				forceIDs[c.IssueID] = true
				e.msg("Conflict on %s: local is newer, pushing", c.IssueID)
			} else {
				skipIDs[c.IssueID] = true
				allowPullOverwriteIDs[c.IssueID] = true
				e.msg("Conflict on %s: external is newer, importing", c.IssueID)
			}
		}
	}
}

// reimportIssue fetches an external version and reapplies its scalar fields.
// It deliberately preserves local labels because conflict reimport has no
// authoritative label collection to synchronize.
func (e *Engine) reimportIssue(ctx context.Context, c Conflict) {
	extIssue, err := e.Tracker.FetchIssue(ctx, c.ExternalIdentifier)
	if err != nil || extIssue == nil {
		e.warn("Failed to re-import %s: %v", c.IssueID, err)
		return
	}

	conv := e.Tracker.FieldMapper().IssueToBeads(extIssue)
	if conv == nil || conv.Issue == nil {
		return
	}

	updates := map[string]interface{}{
		"title":       conv.Issue.Title,
		"description": conv.Issue.Description,
		"priority":    conv.Issue.Priority,
		"status":      string(conv.Issue.Status),
	}
	if extIssue.Metadata != nil {
		if raw, err := json.Marshal(extIssue.Metadata); err == nil {
			updates["metadata"] = json.RawMessage(raw)
		}
	}

	markPullIssueFields(updates)
	updater, ok := e.Store.(IssueUpdater)
	if !ok {
		e.warn("tracker store does not support atomic issue updates")
		return
	}
	if err := updater.ApplyIssueUpdate(ctx, c.IssueID, updates, nil, e.Actor); err != nil {
		e.warn("Failed to update %s during reimport: %v", c.IssueID, err)
	}
}

// createDependencies creates dependencies from the pending list, matching
// external IDs to local issue IDs. Returns the number of dependencies that
// failed to resolve or create.
func (e *Engine) createDependencies(ctx context.Context, deps []DependencyInfo) int {
	if len(deps) == 0 {
		return 0
	}

	resolveIssue, err := e.dependencyIssueResolver(ctx, nil)
	if err != nil {
		e.warn("Failed to build dependency resolver: %v", err)
		return len(deps)
	}

	errCount := 0
	for _, dep := range deps {
		fromIssue, err := resolveIssue(ctx, dep.FromExternalID, dep.FromIdentityKey)
		if err != nil {
			e.warn("Failed to resolve dependency source %s: %v", dep.FromExternalID, err)
			errCount++
			continue
		}
		toIssue, err := resolveIssue(ctx, dep.ToExternalID, dep.ToIdentityKey)
		if err != nil {
			e.warn("Failed to resolve dependency target %s: %v", dep.ToExternalID, err)
			errCount++
			continue
		}

		if fromIssue == nil || toIssue == nil {
			continue // Not found (no error) — expected if issue wasn't imported
		}
		if dependencyExists(ctx, e.Store, fromIssue.ID, toIssue.ID, types.DependencyType(dep.Type)) {
			continue
		}

		d := &types.Dependency{
			IssueID:     fromIssue.ID,
			DependsOnID: toIssue.ID,
			Type:        types.DependencyType(dep.Type),
		}
		if err := e.Store.AddDependency(ctx, d, e.Actor); err != nil {
			e.warn("Failed to create dependency %s -> %s: %v", fromIssue.ID, toIssue.ID, err)
			errCount++
		}
	}
	return errCount
}

func (e *Engine) previewDependencies(ctx context.Context, deps []DependencyInfo, dryRunIssues []*types.Issue) int {
	if len(deps) == 0 {
		return 0
	}

	resolveIssue, err := e.dependencyIssueResolver(ctx, dryRunIssues)
	if err != nil {
		e.warn("Failed to build dependency resolver: %v", err)
		return len(deps)
	}

	wouldCreate := 0
	pending := make(map[string]struct{}, len(deps))
	for _, dep := range deps {
		fromIssue, err := resolveIssue(ctx, dep.FromExternalID, dep.FromIdentityKey)
		if err != nil {
			e.warn("Failed to resolve dependency source %s: %v", dep.FromExternalID, err)
			continue
		}
		toIssue, err := resolveIssue(ctx, dep.ToExternalID, dep.ToIdentityKey)
		if err != nil {
			e.warn("Failed to resolve dependency target %s: %v", dep.ToExternalID, err)
			continue
		}
		if fromIssue == nil || toIssue == nil {
			continue
		}
		if dependencyExists(ctx, e.Store, fromIssue.ID, toIssue.ID, types.DependencyType(dep.Type)) {
			continue
		}
		key := pendingDependencyPreviewKey(fromIssue.ID, toIssue.ID, dep.Type)
		if _, ok := pending[key]; ok {
			continue
		}
		pending[key] = struct{}{}
		fromDisplay := firstNonEmpty(fromIssue.ID, dep.FromExternalID)
		toDisplay := firstNonEmpty(toIssue.ID, dep.ToExternalID)
		e.msg("[dry-run] Would create dependency: %s -> %s (%s)", fromDisplay, toDisplay, dep.Type)
		wouldCreate++
	}
	if wouldCreate > 0 {
		e.msg("[dry-run] Would create %d dependencies", wouldCreate)
	}
	return 0
}

func pendingDependencyPreviewKey(fromID, toID, depType string) string {
	return strings.Join([]string{
		strings.TrimSpace(fromID),
		strings.TrimSpace(toID),
		strings.TrimSpace(depType),
	}, "\x00")
}

// dependencyIssueResolver returns a function that resolves a dependency
// endpoint, named by its external ref and identity key, to a local issue: by
// the exact ref, then by the identity key (IdentityKeyer), then by match key.
// That is the order a pull matches issues in, so an endpoint resolves to the
// issue the pull wrote for it.
func (e *Engine) dependencyIssueResolver(ctx context.Context, extraIssues []*types.Issue) (func(ctx context.Context, externalID, identityKey string) (*types.Issue, error), error) {
	issues, searchErr := e.Store.SearchIssues(ctx, "", types.IssueFilter{})
	if searchErr != nil {
		return nil, searchErr
	}
	// Dry-run issues carry the refs a pull would write, so the stored issues
	// alone hold the identities a moved endpoint can still be found by.
	byIdentity := e.identityIndex(issues)
	issues = append(issues, extraIssues...)

	byExternal := make(map[string]*types.Issue, len(issues)*2)
	for _, candidate := range issues {
		if candidate == nil || candidate.ExternalRef == nil {
			continue
		}
		ref := strings.TrimSpace(*candidate.ExternalRef)
		if ref == "" {
			continue
		}
		if _, exists := byExternal[ref]; !exists {
			byExternal[ref] = candidate
		}
		if !e.Tracker.IsExternalRef(ref) {
			continue
		}
		identifier := strings.TrimSpace(e.matchKey(ref))
		if identifier != "" {
			if _, exists := byExternal[identifier]; !exists {
				byExternal[identifier] = candidate
			}
			lowerIdentifier := strings.ToLower(identifier)
			if _, exists := byExternal[lowerIdentifier]; !exists {
				byExternal[lowerIdentifier] = candidate
			}
		}
	}

	return func(ctx context.Context, externalID, identityKey string) (*types.Issue, error) {
		externalID = strings.TrimSpace(externalID)
		if externalID == "" {
			return nil, nil
		}
		if issue := byExternal[externalID]; issue != nil {
			return issue, nil
		}
		if issue := byExternal[strings.ToLower(externalID)]; issue != nil {
			return issue, nil
		}
		if issue := byIdentity[identityKey]; issue != nil {
			return issue, nil
		}
		// Tracker refs come in URL variants (e.g. Linear URLs with and
		// without the title slug); match on the same key the index above
		// was built with, which a MatchKeyer qualifies (GitLab IIDs repeat
		// across projects).
		if e.Tracker.IsExternalRef(externalID) {
			if identifier := strings.TrimSpace(e.matchKey(externalID)); identifier != "" {
				if issue := byExternal[identifier]; issue != nil {
					return issue, nil
				}
				if issue := byExternal[strings.ToLower(identifier)]; issue != nil {
					return issue, nil
				}
			}
		}
		if strings.Contains(externalID, "://") {
			issue, err := e.Store.GetIssueByExternalRef(ctx, externalID)
			if errors.Is(err, storage.ErrNotFound) {
				// An endpoint no local issue names is one the pull did not
				// import, which callers skip without an error.
				return nil, nil
			}
			return issue, err
		}
		return nil, nil
	}, nil
}

func dependencyExists(ctx context.Context, store Store, issueID, dependsOnID string, depType types.DependencyType) bool {
	if strings.TrimSpace(issueID) == "" || strings.TrimSpace(dependsOnID) == "" {
		return false
	}
	records, err := store.GetDependenciesWithMetadata(ctx, issueID)
	if err != nil {
		return false
	}
	for _, record := range records {
		if record.ID == dependsOnID && record.DependencyType == depType {
			return true
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// buildDescendantSet returns the set of issue IDs consisting of the given parent
// and all its transitive descendants via parent-child dependencies.
func (e *Engine) buildDescendantSet(ctx context.Context, parentID string) (map[string]bool, error) {
	result := map[string]bool{parentID: true}
	queue := []string{parentID}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		dependents, err := e.Store.GetDependentsWithMetadata(ctx, current)
		if err != nil {
			return nil, fmt.Errorf("getting dependents of %s: %w", current, err)
		}
		for _, dep := range dependents {
			if dep.DependencyType == types.DepParentChild && !result[dep.Issue.ID] {
				result[dep.Issue.ID] = true
				queue = append(queue, dep.Issue.ID)
			}
		}
	}
	return result, nil
}

// shouldPushIssue checks if an issue should be included in push based on filters.
func (e *Engine) shouldPushIssue(issue *types.Issue, opts SyncOptions) bool {
	// Skip ephemeral issues (wisps, etc.) if requested
	if opts.ExcludeEphemeral && issue.Ephemeral {
		return false
	}

	if len(opts.TypeFilter) > 0 {
		found := false
		for _, t := range opts.TypeFilter {
			if issue.IssueType == t {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	for _, t := range opts.ExcludeTypes {
		if issue.IssueType == t {
			return false
		}
	}

	// ExcludeIDPrefix: case-sensitive prefix match on the bead ID. Filters
	// workflow-artifact beads (e.g. "hw-mol-foo") from external sync without
	// requiring them to share a type or label.
	if opts.ExcludeIDPrefix != "" && strings.HasPrefix(issue.ID, opts.ExcludeIDPrefix) {
		return false
	}
	// ExcludeIDPatterns: case-sensitive substring match anywhere in the ID.
	// Union with ExcludeIDPrefix — matching either rule excludes the issue.
	for _, p := range opts.ExcludeIDPatterns {
		if p != "" && strings.Contains(issue.ID, p) {
			return false
		}
	}

	if opts.State == "open" && issue.Status == types.StatusClosed {
		return false
	}

	return true
}

// ResolveState maps a beads status to a tracker state ID using the push state cache.
// Returns (stateID, ok). Only usable during a push operation after BuildStateCache has run.
func (e *Engine) ResolveState(status types.Status) (string, bool) {
	if e.PushHooks == nil || e.PushHooks.ResolveState == nil || e.stateCache == nil {
		return "", false
	}
	return e.PushHooks.ResolveState(e.stateCache, status)
}

// strPtr returns a pointer to the given string.
func strPtr(s string) *string { return &s }

// derefStr safely dereferences a *string, returning "" for nil.
func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// isBeadID returns true if the given string looks like a local bead ID
// (i.e. it starts with the configured prefix followed by a hyphen, like "bd-123").
// External tracker refs (URLs, "EXT-1", etc.) will return false.
func isBeadID(id, prefix string) bool {
	if prefix == "" || id == "" {
		return false
	}
	return strings.HasPrefix(id, prefix+"-")
}

// buildIssueIDSet converts a slice of IDs into a set for O(1) lookup.
func buildIssueIDSet(ids []string) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func (e *Engine) msg(format string, args ...interface{}) {
	if e.OnMessage != nil {
		e.OnMessage(fmt.Sprintf(format, args...))
	}
}

func (e *Engine) warn(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	e.warnings = append(e.warnings, msg)
	if e.OnWarning != nil {
		e.OnWarning(msg)
	}
}
