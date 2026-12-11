package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dberrors"
	"github.com/steveyegge/beads/internal/storage/depid"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/storage/sqlbuild"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

func NewDependencySQLRepository(runner Runner) domain.DependencySQLRepository {
	return &dependencySQLRepositoryImpl{
		runner: runner,
		events: NewEventsSQLRepository(runner),
	}
}

type dependencySQLRepositoryImpl struct {
	runner Runner
	events domain.EventsSQLRepository
}

var _ domain.DependencySQLRepository = (*dependencySQLRepositoryImpl)(nil)

const depTargetExpr = sqlbuild.DepTargetExpr

const depSelectColumns = "issue_id, " + depTargetExpr + " AS depends_on_id, type, created_at, created_by, metadata, thread_id"

func pickDepTable(useWisps bool) string {
	if useWisps {
		return "wisp_dependencies"
	}
	return "dependencies"
}

// classifyDepTarget classifies an edge's target by the rule the in-tx store
// bodies use, issueops.ClassifyDepTargetFrom, reading presence on the runner: a
// target this database holds is a local edge whatever its prefix, and only an
// "external:" reference or another prefix's id with no local row goes to
// depends_on_external, which carries no foreign key. A deployment without a
// wisps table reads as having no wisps; any other failed read is returned.
func (r *dependencySQLRepositoryImpl) classifyDepTarget(ctx context.Context, issueID, dependsOnID string) (issueops.DepTargetKind, error) {
	return issueops.ClassifyDepTargetFrom(issueID, dependsOnID, issueops.DepTargetPresence{
		IsWisp: func(id string) (bool, error) {
			exists, err := r.rowExists(ctx, "wisps", id)
			if err != nil && dberrors.IsTableNotExist(err) {
				return false, nil
			}
			return exists, err
		},
		IsIssue: func(id string) (bool, error) {
			return r.rowExists(ctx, "issues", id)
		},
	})
}

// lazyDepTargetKind classifies dep's target on first use and remembers it, so
// one Insert reads the target's presence at most once across its hierarchy
// check and its column choice, and not at all on a path that needs neither.
func (r *dependencySQLRepositoryImpl) lazyDepTargetKind(ctx context.Context, dep *types.Dependency) func() (issueops.DepTargetKind, error) {
	var kind *issueops.DepTargetKind
	return func() (issueops.DepTargetKind, error) {
		if kind == nil {
			k, err := r.classifyDepTarget(ctx, dep.IssueID, dep.DependsOnID)
			if err != nil {
				return k, err
			}
			kind = &k
		}
		return *kind, nil
	}
}

func (r *dependencySQLRepositoryImpl) Insert(ctx context.Context, dep *types.Dependency, actor string, opts domain.DepInsertOpts) error {
	if dep == nil {
		return errors.New("db: DependencySQLRepository.Insert: dep must not be nil")
	}
	if dep.IssueID == "" {
		return errors.New("db: DependencySQLRepository.Insert: IssueID must not be empty")
	}
	if dep.DependsOnID == "" {
		return errors.New("db: DependencySQLRepository.Insert: DependsOnID must not be empty")
	}
	if dep.IssueID == dep.DependsOnID {
		// Lead with the sentinel so this defensive repo-layer guard renders like
		// every other self-dep site ("cannot add self-dependency: X cannot depend
		// on itself") instead of appending the sentinel text.
		return fmt.Errorf("db: DependencySQLRepository.Insert: %w: %s cannot depend on itself", domain.ErrSelfDependency, dep.IssueID)
	}
	if strings.HasPrefix(dep.DependsOnID, "external:") && dep.Type == types.DepParentChild {
		return errors.New("external capability dependencies cannot use parent-child edges")
	}

	metadata := dep.Metadata
	if metadata == "" {
		metadata = "{}"
	}

	targetKind := r.lazyDepTargetKind(ctx, dep)
	if !opts.HierarchyValidated {
		if err := r.validateBlockingHierarchy(ctx, "ValidateBlockingHierarchy", dep, targetKind); err != nil {
			return err
		}
	}
	if !opts.CycleValidated && types.IsSchedulingEdge(dep.Type) {
		cycle, err := r.HasCycle(ctx, dep.IssueID, dep.DependsOnID)
		if err != nil {
			return fmt.Errorf("db: DependencySQLRepository.Insert: cycle check: %w", err)
		}
		if cycle {
			return domain.ErrDependencyCycle
		}
	}
	table := pickDepTable(opts.UseWispsTable)

	var existingType string
	var existingMetadataNS, existingThreadNS sql.NullString
	err := r.runner.QueryRowContext(ctx,
		//nolint:gosec // G201: table and depTargetExpr are hardcoded constants
		fmt.Sprintf("SELECT type, metadata, thread_id FROM %s WHERE issue_id = ? AND %s = ?", table, depTargetExpr),
		dep.IssueID, dep.DependsOnID,
	).Scan(&existingType, &existingMetadataNS, &existingThreadNS)
	switch {
	case err == nil:
		existingMetadata := existingMetadataNS.String
		if !existingMetadataNS.Valid {
			existingMetadata = "{}"
		}
		if existingType == string(dep.Type) {
			// A re-add naming a thread the row does not carry moves it; one
			// naming none keeps the stored thread (the issueops twin's rule).
			thread, threadChanged := issueops.ReAddedDependencyThread(existingThreadNS, dep.ThreadID)
			if !threadChanged && issueops.DependencyMetadataEqual(existingMetadata, metadata) {
				// Same type, same metadata, same thread: a change-free write.
				// Nothing is written and nothing is journaled (#5898 R3).
				return nil
			}
			//nolint:gosec // G201: table and depTargetExpr are hardcoded constants
			if _, err := r.runner.ExecContext(ctx,
				fmt.Sprintf("UPDATE %s SET metadata = ?, thread_id = ? WHERE issue_id = ? AND %s = ?", table, depTargetExpr),
				metadata, thread, dep.IssueID, dep.DependsOnID,
			); err != nil {
				return fmt.Errorf("db: DependencySQLRepository.Insert: refresh metadata: %w", err)
			}
			// A same-type add refreshes the edge's metadata or thread. It is an
			// observable graph mutation, so journal the replacement edge for
			// replay. EventDep has no thread member, so a thread-only change
			// journals the same payload as the original add; the source's
			// version snapshot is what records the new thread.
			if err := issueops.RecordDepEventInTx(ctx, r.runner, issueops.EventDepAdd, dep.IssueID, string(dep.Type), dep.DependsOnID, metadata, actor); err != nil {
				return err
			}
			// The metadata or thread genuinely changed, so this re-add is a
			// real durable-state mutation of the source issue (its version
			// snapshot carries each edge's thread_id) and mints on the same
			// terms as a new edge (#5898 leg 2: "a same-type re-add whose
			// metadata actually changed mints EXACTLY ONE version carrying the
			// new state").
			return issueops.RecordVersionInTx(ctx, r.runner, dep.IssueID, actor)
		}
		return &domain.DependencyTypeConflictError{
			IssueID:       dep.IssueID,
			DependsOnID:   dep.DependsOnID,
			ExistingType:  existingType,
			RequestedType: string(dep.Type),
		}
	case errors.Is(err, sql.ErrNoRows):
	default:
		return fmt.Errorf("db: DependencySQLRepository.Insert: check existing: %w", err)
	}

	kind, err := targetKind()
	if err != nil {
		return fmt.Errorf("db: DependencySQLRepository.Insert: %w", err)
	}
	targetCol := kind.Column()

	// Deterministic id keyed on (issue_id, target), the same derivation as the
	// embedded/issueops path, so server-mode (use-case) dependency creation stays
	// merge-safe across clones and works once the DEFAULT (UUID()) is dropped (#4259).
	//nolint:gosec // G201: table is one of two hardcoded constants; targetCol is from DepTargetKind.Column()
	if _, err := r.runner.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO %s (id, issue_id, %s, type, created_at, created_by, metadata, thread_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, table, targetCol),
		depid.New(dep.IssueID, dep.DependsOnID), dep.IssueID, dep.DependsOnID, string(dep.Type),
		time.Now().UTC(), actor, metadata, dep.ThreadID,
	); err != nil {
		if missing := r.classifyMissingEndpoint(ctx, dep, opts.UseWispsTable, targetCol, err); missing != nil {
			return missing
		}
		return fmt.Errorf("db: DependencySQLRepository.Insert: %w", err)
	}
	if dep.Type == types.DepParentChild {
		if err := issueops.TouchDependencyCoordinationTableInTx(ctx, r.runner, dep.DependsOnID, table); err != nil {
			return fmt.Errorf("db: DependencySQLRepository.Insert: %w", err)
		}
	}

	// Record the dependency_added event on the source's event table, matching the
	// embedded/issueops AddDependencyInTx path so the bd CLI and library callers
	// observe the same history from either write plumbing. Reached only on the
	// genuine new-edge path; the idempotent same-type refresh returned earlier.
	// Gated on EmitEvent so only the explicit dep verbs emit: create-with-deps
	// and reparent call Insert directly without it, so an implicit parent-child /
	// --deps / waits-for edge produces no event. The embedded structural paths
	// (createIssueWithDeps, reparent) match this by calling the plain,
	// no-event AddDependency/tx.AddDependency, whose issueops.AddDependencyInTx
	// EmitEvent gate is likewise unset — so both backends stay silent on implicit
	// edges and emit only for the explicit bd dep add / bd link verbs.
	if opts.EmitEvent {
		if err := r.events.Record(ctx, domain.Event{
			IssueID:  dep.IssueID,
			Type:     types.EventDependencyAdded,
			Actor:    actor,
			NewValue: fmt.Sprintf("Added dependency: %s %s %s", dep.IssueID, dep.Type, dep.DependsOnID),
		}, domain.RecordEventOpts{UseWispsTable: opts.UseWispsTable}); err != nil {
			return fmt.Errorf("db: DependencySQLRepository.Insert: record dependency_added event: %w", err)
		}
	}

	// is_blocked maintenance mirrors the classic AddDependencyInTx flow
	// (issueops/dependencies.go): the affected set expands the source by its
	// parent-child descendants (plus, for parent-child edges, waiters on the
	// target spawner), then a Mark pass propagates blocked state — or, for
	// parent-child adds (not monotonic: an already-closed child can satisfy an
	// any-children waits-for gate), a full mark/unmark Recompute. Skipping the
	// expansion left descendants stale when a blocking edge landed on their
	// ancestor (bd-6dnrw.44 item 3).
	srcIsWisp := opts.UseWispsTable
	var affectedIssues, affectedWisps []string
	var aerr error
	if srcIsWisp {
		affectedIssues, affectedWisps, aerr = issueops.AffectedByDepChangeForWispInTx(ctx, r.runner, dep.IssueID, dep.DependsOnID, dep.Type)
	} else {
		affectedIssues, affectedWisps, aerr = issueops.AffectedByDepChangeInTx(ctx, r.runner, dep.IssueID, dep.DependsOnID, dep.Type)
	}
	if aerr != nil {
		return fmt.Errorf("db: DependencySQLRepository.Insert: affected set: %w", aerr)
	}
	if dep.Type == types.DepBlocks || dep.Type == types.DepConditionalBlocks {
		if err := r.markDirectBlockedSource(ctx, dep.IssueID, srcIsWisp, dep.DependsOnID, targetCol); err != nil {
			return fmt.Errorf("db: DependencySQLRepository.Insert: mark is_blocked: %w", err)
		}
		affectedIssues, affectedWisps = issueops.RemoveSourceFromAffected(dep.IssueID, srcIsWisp, affectedIssues, affectedWisps)
	}
	if dep.Type == types.DepParentChild {
		if err := issueops.RecomputeIsBlockedInTx(ctx, r.runner, affectedIssues, affectedWisps, actor); err != nil {
			return fmt.Errorf("db: DependencySQLRepository.Insert: recompute is_blocked: %w", err)
		}
		// Snapshot only after all derived blocked-state maintenance has completed.
		if err := issueops.RecordDepEventInTx(ctx, r.runner, issueops.EventDepAdd, dep.IssueID, string(dep.Type), dep.DependsOnID, metadata, actor); err != nil {
			return err
		}
		// A new edge is durable state of the referencing issue: version it,
		// as issueops.AddDependencyInTx does on the store legs. The same-type
		// refresh returned above without minting.
		return issueops.RecordVersionInTx(ctx, r.runner, dep.IssueID, actor)
	}
	if err := issueops.MarkIsBlockedInTx(ctx, r.runner, affectedIssues, affectedWisps, actor); err != nil {
		return fmt.Errorf("db: DependencySQLRepository.Insert: mark is_blocked (affected): %w", err)
	}
	// Snapshot only after all derived blocked-state maintenance has completed.
	// Never gated on opts.EmitEvent: a structurally-wired edge is as real to a
	// replaying consumer as one added by an explicit dep verb — and neither is
	// the version row minted beside it.
	if err := issueops.RecordDepEventInTx(ctx, r.runner, issueops.EventDepAdd, dep.IssueID, string(dep.Type), dep.DependsOnID, metadata, actor); err != nil {
		return err
	}
	return issueops.RecordVersionInTx(ctx, r.runner, dep.IssueID, actor)
}

// classifyMissingEndpoint names the endpoint behind a foreign-key refusal,
// re-read on the same runner that refused the insert. The driver's message
// names its constraint, but taking identity out of driver prose is the thing a
// typed refusal exists to avoid, so the two endpoints are read back instead —
// only on the refusal path, so a bulk add still pays no probe per edge.
//
// The refusal is never downgraded to a probe's failure: anything the reads
// cannot settle returns nil and the caller keeps the original error.
func (r *dependencySQLRepositoryImpl) classifyMissingEndpoint(ctx context.Context, dep *types.Dependency, sourceIsWisp bool, targetCol string, insertErr error) error {
	if !dberrors.IsMissingForeignKeyTarget(insertErr) {
		return nil
	}
	sourceTable := "issues"
	if sourceIsWisp {
		sourceTable = "wisps"
	}
	sourceExists, probeErr := r.rowExists(ctx, sourceTable, dep.IssueID)
	if probeErr != nil {
		return nil
	}
	if !sourceExists {
		return issueops.MissingDependencySource(dep.IssueID, dep.DependsOnID)
	}

	var targetTable string
	switch targetCol {
	case "depends_on_issue_id":
		targetTable = "issues"
	case "depends_on_wisp_id":
		targetTable = "wisps"
	default:
		return nil
	}
	targetExists, probeErr := r.rowExists(ctx, targetTable, dep.DependsOnID)
	if probeErr != nil || targetExists {
		return nil
	}
	return issueops.MissingDependencyTarget(dep.IssueID, dep.DependsOnID)
}

func (r *dependencySQLRepositoryImpl) rowExists(ctx context.Context, table, id string) (bool, error) {
	var probe int
	//nolint:gosec // G201: table is one of the two hardcoded plane tables
	err := r.runner.QueryRowContext(ctx, fmt.Sprintf("SELECT 1 FROM %s WHERE id = ? LIMIT 1", table), id).Scan(&probe)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	default:
		return false, err
	}
}

func (r *dependencySQLRepositoryImpl) ValidateBlockingHierarchy(ctx context.Context, dep *types.Dependency) error {
	if dep == nil {
		return errors.New("db: DependencySQLRepository.ValidateBlockingHierarchy: dep must not be nil")
	}
	return r.validateBlockingHierarchy(ctx, "ValidateBlockingHierarchy", dep, r.lazyDepTargetKind(ctx, dep))
}

// ValidateWrittenBlockingHierarchy is ValidateBlockingHierarchy for an edge
// this unit of work has already written. It exempts the target by the typed
// column the edge's row holds, not by presence read now: a request can file an
// edge onto an absent target of another prefix, which is stored external, and
// then create that target. Creating it does not move the row, so the edge
// gates nothing and has no hierarchy to conflict with. This is the rule the
// store bodies' end gate applies with the kind their write reported.
func (r *dependencySQLRepositoryImpl) ValidateWrittenBlockingHierarchy(ctx context.Context, dep *types.Dependency) error {
	if dep == nil {
		return errors.New("db: DependencySQLRepository.ValidateWrittenBlockingHierarchy: dep must not be nil")
	}
	return r.validateBlockingHierarchy(ctx, "ValidateWrittenBlockingHierarchy", dep, func() (issueops.DepTargetKind, error) {
		return r.storedDepTargetKind(ctx, dep)
	})
}

// storedDepTargetKind reads the typed column dep's row holds its target in,
// from the dependency table of the source's plane: the table AddDependencies
// routes an edge to.
func (r *dependencySQLRepositoryImpl) storedDepTargetKind(ctx context.Context, dep *types.Dependency) (issueops.DepTargetKind, error) {
	wisps, err := issueops.WispIDSetInTx(ctx, r.runner, []string{dep.IssueID})
	if err != nil {
		return issueops.DepTargetIssue, err
	}
	_, sourceIsWisp := wisps[dep.IssueID]
	kind, found, err := issueops.StoredDepTargetKindInTx(ctx, r.runner, pickDepTable(sourceIsWisp), dep.IssueID, dep.DependsOnID)
	if err != nil {
		return issueops.DepTargetIssue, err
	}
	if !found {
		return issueops.DepTargetIssue, fmt.Errorf("no stored dependency %s -> %s", dep.IssueID, dep.DependsOnID)
	}
	return kind, nil
}

// validateBlockingHierarchy refuses a blocking edge between endpoints on one
// hierarchy line. Only a genuinely external target is exempt — it has no local
// hierarchy — so a local target of another prefix is checked like any other.
// The target is classified only for a blocking edge, the one kind checked;
// method names the caller in a classification error.
//
// An edge already stored external with this type is exempt too, read only
// once the check refuses: filed while its target was absent, it keeps that
// column (a re-add does not move it), so it gates nothing and has no
// hierarchy to conflict with, even once its target is here and an ancestor
// of the source (GH#8299). Replaying it is the change-free re-add the store
// bodies accept (issueops.AddDependencyInTx).
func (r *dependencySQLRepositoryImpl) validateBlockingHierarchy(ctx context.Context, method string, dep *types.Dependency, targetKind func() (issueops.DepTargetKind, error)) error {
	if dep.Type != types.DepBlocks && dep.Type != types.DepConditionalBlocks {
		return nil
	}
	kind, err := targetKind()
	if err != nil {
		return fmt.Errorf("db: DependencySQLRepository.%s: %w", method, err)
	}
	if kind == issueops.DepTargetExternal {
		return nil
	}
	err = issueops.CheckBlockingHierarchyInTx(ctx, r.runner, dep, nil)
	var conflict *domain.DependencyHierarchyConflictError
	if !errors.As(err, &conflict) {
		return err
	}
	storedExternal, serr := r.storedExternalWithType(ctx, dep)
	if serr != nil {
		return fmt.Errorf("db: DependencySQLRepository.%s: %w", method, serr)
	}
	if storedExternal {
		return nil
	}
	return err
}

// storedExternalWithType reports whether dep's edge already has a row of
// dep's type holding its target in depends_on_external, in the dependency
// table of the source's plane: the table AddDependencies routes an edge to.
func (r *dependencySQLRepositoryImpl) storedExternalWithType(ctx context.Context, dep *types.Dependency) (bool, error) {
	wisps, err := issueops.WispIDSetInTx(ctx, r.runner, []string{dep.IssueID})
	if err != nil {
		return false, err
	}
	_, sourceIsWisp := wisps[dep.IssueID]
	var storedType string
	err = r.runner.QueryRowContext(ctx,
		//nolint:gosec // G201: the table is one of two hardcoded constants
		fmt.Sprintf("SELECT type FROM %s WHERE issue_id = ? AND depends_on_external = ?", pickDepTable(sourceIsWisp)),
		dep.IssueID, dep.DependsOnID,
	).Scan(&storedType)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read the stored edge %s -> %s: %w", dep.IssueID, dep.DependsOnID, err)
	}
	return storedType == string(dep.Type), nil
}

// markDirectBlockedSource mirrors issueops.markDirectBlockingDependencySourceInTx:
// is_blocked is derived state, and ready-work queries filter on it directly
// (is_blocked = 0), so a blocking edge insert must set it on the source row
// while the target is still open. updated_at is pinned because recomputing
// derived state is not an edit.
func (r *dependencySQLRepositoryImpl) markDirectBlockedSource(ctx context.Context, source string, srcIsWisp bool, target, targetCol string) error {
	sourceTable := "issues"
	if srcIsWisp {
		sourceTable = "wisps"
	}
	var targetTable string
	switch targetCol {
	case "depends_on_issue_id":
		targetTable = "issues"
	case "depends_on_wisp_id":
		targetTable = "wisps"
	default:
		// External targets carry no local status to derive from.
		return nil
	}

	//nolint:gosec // G201: sourceTable/targetTable are hardcoded constants
	_, err := r.runner.ExecContext(ctx, fmt.Sprintf(`
		UPDATE %s s SET s.is_blocked = 1, s.updated_at = s.updated_at
		WHERE s.id = ?
		  AND s.is_blocked = 0
		  AND s.status <> 'closed' AND s.status <> 'pinned'
		  AND EXISTS (
		    SELECT 1 FROM %s t
		    WHERE t.id = ?
		      AND t.status <> 'closed' AND t.status <> 'pinned'
		  )
	`, sourceTable, targetTable), source, target)
	return err
}

func (r *dependencySQLRepositoryImpl) Delete(ctx context.Context, issueID, dependsOnID, actor string, opts domain.DepInsertOpts) (domain.DepDeleteResult, error) {
	if issueID == "" || dependsOnID == "" {
		return domain.DepDeleteResult{}, errors.New("db: DependencySQLRepository.Delete: issueID and dependsOnID must not be empty")
	}
	table := pickDepTable(opts.UseWispsTable)

	var depType, depMetadata string
	//nolint:gosec // G201: table and depTargetExpr are hardcoded constants
	err := r.runner.QueryRowContext(ctx,
		fmt.Sprintf("SELECT type, metadata FROM %s WHERE issue_id = ? AND %s = ?", table, depTargetExpr),
		issueID, dependsOnID,
	).Scan(&depType, &depMetadata)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return domain.DepDeleteResult{Found: false}, nil
	case err != nil:
		return domain.DepDeleteResult{}, fmt.Errorf("db: DependencySQLRepository.Delete: lookup type %s -> %s: %w", issueID, dependsOnID, err)
	}

	//nolint:gosec // G201: table and depTargetExpr are hardcoded constants
	if _, err := r.runner.ExecContext(ctx,
		fmt.Sprintf("DELETE FROM %s WHERE issue_id = ? AND %s = ?", table, depTargetExpr),
		issueID, dependsOnID,
	); err != nil {
		return domain.DepDeleteResult{}, fmt.Errorf("db: DependencySQLRepository.Delete: %s -> %s: %w", issueID, dependsOnID, err)
	}

	// The type lookup above returned Found:false when no edge existed, so reaching
	// here means a row was deleted — record the dependency_removed event on the
	// source's event table, matching the embedded/issueops RemoveDependencyInTx path.
	// Gated on EmitEvent so only the explicit `bd dep remove` verb emits.
	if opts.EmitEvent {
		if err := r.events.Record(ctx, domain.Event{
			IssueID:  issueID,
			Type:     types.EventDependencyRemoved,
			Actor:    actor,
			NewValue: fmt.Sprintf("Removed dependency on %s", dependsOnID),
		}, domain.RecordEventOpts{UseWispsTable: opts.UseWispsTable}); err != nil {
			return domain.DepDeleteResult{}, fmt.Errorf("db: DependencySQLRepository.Delete: record dependency_removed event: %w", err)
		}
	}

	dt := types.DependencyType(depType)
	var affectedIssues, affectedWisps []string
	var aerr error
	if opts.UseWispsTable {
		affectedIssues, affectedWisps, aerr = issueops.AffectedByDepChangeForWispInTx(ctx, r.runner, issueID, dependsOnID, dt)
	} else {
		affectedIssues, affectedWisps, aerr = issueops.AffectedByDepChangeInTx(ctx, r.runner, issueID, dependsOnID, dt)
	}
	if aerr != nil {
		return domain.DepDeleteResult{}, fmt.Errorf("db: DependencySQLRepository.Delete: affected set: %w", aerr)
	}
	if err := issueops.RecomputeIsBlockedInTx(ctx, r.runner, affectedIssues, affectedWisps, actor); err != nil {
		return domain.DepDeleteResult{}, fmt.Errorf("db: DependencySQLRepository.Delete: recompute is_blocked: %w", err)
	}
	issueops.NoteDependencyRemovalBlockedRecheck(r.runner, issueID, dependsOnID, actor, affectedIssues, affectedWisps)

	// Snapshot only after all derived blocked-state maintenance has completed.
	// Never gated on opts.EmitEvent — a structural removal is as real to a
	// replaying consumer as one from an explicit dep verb.
	if err := issueops.RecordDepEventInTx(ctx, r.runner, issueops.EventDepRemove, issueID, depType, dependsOnID, depMetadata, actor); err != nil {
		return domain.DepDeleteResult{}, err
	}
	// The Found:false return above keeps this actually-deleted-only, so the
	// referencing issue is versioned for a real change, as
	// issueops.RemoveDependencyInTx does on the store legs.
	if err := issueops.RecordVersionInTx(ctx, r.runner, issueID, actor); err != nil {
		return domain.DepDeleteResult{}, err
	}

	return domain.DepDeleteResult{Found: true, Type: dt, DependsOnID: dependsOnID}, nil
}

func (r *dependencySQLRepositoryImpl) HasCycle(ctx context.Context, issueID, dependsOnID string) (bool, error) {
	if issueID == "" || dependsOnID == "" {
		return false, errors.New("db: DependencySQLRepository.HasCycle: issueID and dependsOnID must not be empty")
	}

	cycle, err := issueops.WouldCreateSchedulingCycleInTx(ctx, r.runner, issueID, dependsOnID, nil)
	if err != nil {
		return false, fmt.Errorf("db: DependencySQLRepository.HasCycle: %w", err)
	}
	return cycle, nil
}

func (r *dependencySQLRepositoryImpl) ListByIssueIDs(ctx context.Context, issueIDs []string, opts domain.DepListOpts) (domain.DepBulkResult, error) {
	result := domain.DepBulkResult{
		Outgoing: make(map[string][]*types.Dependency),
		Incoming: make(map[string][]*types.Dependency),
	}
	typeWhere, typeArgs := buildTypeFilter(opts.Types)
	table := pickDepTable(opts.UseWispsTable)

	err := forEachIDBatch(issueIDs, func(batch []string) error {
		idPlaceholders, idArgs := buildInPlaceholders(batch)

		if opts.Direction == domain.DepDirectionBoth || opts.Direction == domain.DepDirectionOut {
			//nolint:gosec // G201: table and depSelectColumns are hardcoded
			q := fmt.Sprintf(
				`SELECT %s FROM %s WHERE issue_id IN (%s)%s ORDER BY issue_id`,
				depSelectColumns, table, idPlaceholders, typeWhere,
			)
			args := combineArgs(idArgs, typeArgs)
			if err := r.queryDeps(ctx, q, args, result.Outgoing, true); err != nil {
				return fmt.Errorf("db: DependencySQLRepository.ListByIssueIDs (out): %w", err)
			}
		}

		if opts.Direction == domain.DepDirectionBoth || opts.Direction == domain.DepDirectionIn {
			//nolint:gosec // G201: table, depSelectColumns, depTargetExpr are hardcoded
			q := fmt.Sprintf(
				`SELECT %s FROM %s WHERE %s IN (%s)%s ORDER BY issue_id`,
				depSelectColumns, table, depTargetExpr, idPlaceholders, typeWhere,
			)
			args := combineArgs(idArgs, typeArgs)
			if err := r.queryDeps(ctx, q, args, result.Incoming, false); err != nil {
				return fmt.Errorf("db: DependencySQLRepository.ListByIssueIDs (in): %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return domain.DepBulkResult{}, err
	}
	return result, nil
}

func (r *dependencySQLRepositoryImpl) CountsByIssueIDs(ctx context.Context, issueIDs []string, opts domain.DepCountsOpts) (map[string]*types.DependencyCounts, error) {
	result := make(map[string]*types.DependencyCounts)
	for _, id := range issueIDs {
		result[id] = &types.DependencyCounts{}
	}
	table := pickDepTable(opts.UseWispsTable)

	err := forEachIDBatch(issueIDs, func(batch []string) error {
		idPlaceholders, idArgs := buildInPlaceholders(batch)

		//nolint:gosec // G201: table is one of two hardcoded constants
		outQ := fmt.Sprintf(
			`SELECT issue_id, COUNT(*) FROM %s WHERE issue_id IN (%s) AND type = 'blocks' GROUP BY issue_id`,
			table, idPlaceholders,
		)
		if err := scanCounts(ctx, r.runner, outQ, idArgs, result, func(c *types.DependencyCounts, n int) { c.DependencyCount = n }); err != nil {
			return fmt.Errorf("db: DependencySQLRepository.CountsByIssueIDs (out): %w", err)
		}

		//nolint:gosec // G201: table and depTargetExpr are hardcoded
		inQ := fmt.Sprintf(
			`SELECT %s AS depends_on_id, COUNT(*) FROM %s WHERE %s IN (%s) AND type = 'blocks' GROUP BY %s`,
			depTargetExpr, table, depTargetExpr, idPlaceholders, depTargetExpr,
		)
		if err := scanCounts(ctx, r.runner, inQ, idArgs, result, func(c *types.DependencyCounts, n int) { c.DependentCount = n }); err != nil {
			return fmt.Errorf("db: DependencySQLRepository.CountsByIssueIDs (in): %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (r *dependencySQLRepositoryImpl) GetBlockingInfo(ctx context.Context, issueIDs []string, opts domain.DepListOpts) (domain.BlockingInfo, error) {
	info := domain.BlockingInfo{
		BlockedBy: make(map[string][]string),
		Blocks:    make(map[string][]string),
		Parent:    make(map[string]string),
	}
	if len(issueIDs) == 0 {
		return info, nil
	}

	table := pickDepTable(opts.UseWispsTable)

	// Both legs are batched at queryBatchSize and their rows concatenated.
	// Each leg keys its result by a column the IN list constrains — outbound
	// by issue_id, inbound by the dependency target — and an id lands in
	// exactly one batch, so every row that shares a key comes from the same
	// batch and the merge below is unchanged by the split.
	var outRows, inRows []blockingRow
	err := forEachIDBatch(issueIDs, func(batch []string) error {
		idPlaceholders, idArgs := buildInPlaceholders(batch)

		//nolint:gosec // G201: table and depTargetExpr are hardcoded constants
		outQ := fmt.Sprintf(
			"SELECT issue_id, %s AS depends_on_id, type FROM %s WHERE issue_id IN (%s) AND type IN ('blocks', 'parent-child')",
			depTargetExpr, table, idPlaceholders,
		)
		batchOut, err := r.scanBlockingRows(ctx, outQ, idArgs)
		if err != nil {
			return fmt.Errorf("db: DependencySQLRepository.GetBlockingInfo: outbound: %w", err)
		}
		outRows = append(outRows, batchOut...)

		//nolint:gosec // G201: table and depTargetExpr are hardcoded constants
		inQ := fmt.Sprintf(
			"SELECT issue_id, %s AS depends_on_id, type FROM %s WHERE %s IN (%s) AND type = 'blocks'",
			depTargetExpr, table, depTargetExpr, idPlaceholders,
		)
		batchIn, err := r.scanBlockingRows(ctx, inQ, idArgs)
		if err != nil {
			return fmt.Errorf("db: DependencySQLRepository.GetBlockingInfo: inbound: %w", err)
		}
		inRows = append(inRows, batchIn...)
		return nil
	})
	if err != nil {
		return domain.BlockingInfo{}, err
	}

	statusIDs := make(map[string]struct{})
	for _, row := range outRows {
		statusIDs[row.dependsOnID] = struct{}{}
	}
	for _, row := range inRows {
		statusIDs[row.dependsOnID] = struct{}{}
	}
	statusByID, err := r.loadStatusByID(ctx, statusIDs)
	if err != nil {
		return domain.BlockingInfo{}, fmt.Errorf("db: DependencySQLRepository.GetBlockingInfo: status lookup: %w", err)
	}

	for _, row := range outRows {
		if statusByID[row.dependsOnID] == types.StatusClosed {
			continue
		}
		if row.depType == "parent-child" {
			info.Parent[row.issueID] = row.dependsOnID
		} else {
			info.BlockedBy[row.issueID] = append(info.BlockedBy[row.issueID], row.dependsOnID)
		}
	}
	for _, row := range inRows {
		if statusByID[row.dependsOnID] == types.StatusClosed {
			continue
		}
		info.Blocks[row.dependsOnID] = append(info.Blocks[row.dependsOnID], row.issueID)
	}

	return info, nil
}

// IsBlockedBatch reads the stored transitive is_blocked flag for ids from both
// planes through the shared body (issueops.IsBlockedBatchInTx) every store
// uses, so the unit-of-work answer cannot drift from the store's.
func (r *dependencySQLRepositoryImpl) IsBlockedBatch(ctx context.Context, ids []string) (map[string]bool, error) {
	out, err := issueops.IsBlockedBatchInTx(ctx, r.runner, ids)
	if err != nil {
		return nil, fmt.Errorf("db: DependencySQLRepository.IsBlockedBatch: %w", err)
	}
	return out, nil
}

func (r *dependencySQLRepositoryImpl) GetBlockingInfoAcrossIssuesAndWisps(ctx context.Context, issueIDs []string) (domain.BlockingInfo, error) {
	perm, err := r.GetBlockingInfo(ctx, issueIDs, domain.DepListOpts{UseWispsTable: false})
	if err != nil {
		return domain.BlockingInfo{}, err
	}
	wisp, err := r.GetBlockingInfo(ctx, issueIDs, domain.DepListOpts{UseWispsTable: true})
	if err != nil {
		if !dberrors.IsTableNotExist(err) {
			return domain.BlockingInfo{}, err
		}
		wisp = domain.BlockingInfo{
			BlockedBy: map[string][]string{},
			Blocks:    map[string][]string{},
			Parent:    map[string]string{},
		}
	}
	for k, v := range wisp.BlockedBy {
		perm.BlockedBy[k] = append(perm.BlockedBy[k], v...)
	}
	for k, v := range wisp.Blocks {
		perm.Blocks[k] = append(perm.Blocks[k], v...)
	}
	for k, v := range wisp.Parent {
		if _, ok := perm.Parent[k]; !ok {
			perm.Parent[k] = v
		}
	}
	return perm, nil
}

type blockingRow struct {
	issueID, dependsOnID, depType string
}

func (r *dependencySQLRepositoryImpl) scanBlockingRows(ctx context.Context, q string, args []any) ([]blockingRow, error) {
	rows, err := r.runner.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []blockingRow
	for rows.Next() {
		var row blockingRow
		if err := rows.Scan(&row.issueID, &row.dependsOnID, &row.depType); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (r *dependencySQLRepositoryImpl) loadStatusByID(ctx context.Context, idSet map[string]struct{}) (map[string]types.Status, error) {
	statusByID := make(map[string]types.Status, len(idSet))
	if len(idSet) == 0 {
		return statusByID, nil
	}
	ids := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	sourceByID := make(map[string]string, len(idSet))
	// Each table is read in ceil(len(ids)/queryBatchSize) statements. The
	// cross-table duplicate check is unaffected: an id lands in exactly one
	// batch per table, so it is still recorded under `issues` before the
	// `wisps` pass reaches it.
	for _, table := range []string{"issues", "wisps"} {
		err := forEachIDBatch(ids, func(batch []string) error {
			placeholders, args := buildInPlaceholders(batch)
			//nolint:gosec // G201: table is a hardcoded constant
			q := fmt.Sprintf("SELECT id, status FROM %s WHERE id IN (%s)", table, placeholders)
			return r.scanStatusRows(ctx, q, args, table, statusByID, sourceByID)
		})
		if err != nil {
			return nil, err
		}
	}
	return statusByID, nil
}

func (r *dependencySQLRepositoryImpl) scanStatusRows(ctx context.Context, q string, args []any, table string, statusByID map[string]types.Status, sourceByID map[string]string) error {
	rows, err := r.runner.QueryContext(ctx, q, args...)
	if err != nil {
		if dberrors.IsTableNotExist(err) {
			return nil
		}
		return fmt.Errorf("status from %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var status types.Status
		if err := rows.Scan(&id, &status); err != nil {
			return fmt.Errorf("status from %s: scan: %w", table, err)
		}
		if existing, dup := sourceByID[id]; dup {
			return fmt.Errorf("status id %q exists in both %s and %s", id, existing, table)
		}
		sourceByID[id] = table
		statusByID[id] = status
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("status rows from %s: %w", table, err)
	}
	return nil
}

func (r *dependencySQLRepositoryImpl) queryDeps(ctx context.Context, q string, args []any, into map[string][]*types.Dependency, keyByIssueID bool) error {
	rows, err := r.runner.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var d types.Dependency
		var typ string
		var createdBy, metadata, threadID sql.NullString
		var createdAt sql.NullTime
		if err := rows.Scan(&d.IssueID, &d.DependsOnID, &typ, &createdAt, &createdBy, &metadata, &threadID); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		d.Type = types.DependencyType(typ)
		if createdAt.Valid {
			d.CreatedAt = createdAt.Time
		}
		if createdBy.Valid {
			d.CreatedBy = createdBy.String
		}
		if metadata.Valid && metadata.String != "" && metadata.String != "{}" {
			d.Metadata = metadata.String
		}
		if threadID.Valid {
			d.ThreadID = threadID.String
		}
		dd := d
		var key string
		if keyByIssueID {
			key = d.IssueID
		} else {
			key = d.DependsOnID
		}
		into[key] = append(into[key], &dd)
	}
	return rows.Err()
}

func scanCounts(ctx context.Context, runner Runner, q string, args []any, into map[string]*types.DependencyCounts, assign func(c *types.DependencyCounts, n int)) error {
	rows, err := runner.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		if c, ok := into[id]; ok {
			assign(c, n)
		}
	}
	return rows.Err()
}

func buildInPlaceholders[T ~string](values []T) (string, []any) {
	ph := make([]string, len(values))
	args := make([]any, len(values))
	for i, v := range values {
		ph[i] = "?"
		args[i] = string(v)
	}
	return strings.Join(ph, ","), args
}

func buildTypeFilter(depTypes []types.DependencyType) (string, []any) {
	if len(depTypes) == 0 {
		return "", nil
	}
	ph := make([]string, len(depTypes))
	args := make([]any, len(depTypes))
	for i, t := range depTypes {
		ph[i] = "?"
		args[i] = string(t)
	}
	return " AND type IN (" + strings.Join(ph, ",") + ")", args
}

func combineArgs(a, b []any) []any {
	out := make([]any, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	return out
}

func (r *dependencySQLRepositoryImpl) DeleteAllForIDs(ctx context.Context, ids []string, opts domain.DepInsertOpts, actor string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	table := "dependencies"
	if opts.UseWispsTable {
		table = "wisp_dependencies"
	}
	total := 0
	for start := 0; start < len(ids); start += deleteBatchSize {
		end := start + deleteBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, 0, 2*len(batch))
		for i, id := range batch {
			placeholders[i] = "?"
			args = append(args, id)
		}
		for _, id := range batch {
			args = append(args, id)
		}
		ph := strings.Join(placeholders, ",")
		// Journal the edges this batch is about to remove, while they and their
		// source snapshots are still readable.
		if err := issueops.RecordDependencyRemovalsForTableInTx(ctx, r.runner, table, batch, actor); err != nil {
			return total, fmt.Errorf("db: DependencySQLRepository.DeleteAllForIDs journal removals from %s: %w", table, err)
		}
		//nolint:gosec // G201: table is one of two hardcoded constants; ? placeholders only.
		res, err := r.runner.ExecContext(ctx,
			fmt.Sprintf("DELETE FROM %s WHERE issue_id IN (%s) OR %s IN (%s)", table, ph, issueops.DepTargetExpr, ph),
			args...)
		if err != nil {
			if opts.UseWispsTable && dberrors.IsTableNotExist(err) {
				return total, nil
			}
			return total, fmt.Errorf("db: DependencySQLRepository.DeleteAllForIDs from %s: %w", table, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("db: DependencySQLRepository.DeleteAllForIDs rows affected: %w", err)
		}
		total += int(n)
	}
	return total, nil
}

func (r *dependencySQLRepositoryImpl) CountAllForIDs(ctx context.Context, ids []string, opts domain.DepCountsOpts) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	table := "dependencies"
	if opts.UseWispsTable {
		table = "wisp_dependencies"
	}
	total := 0
	for start := 0; start < len(ids); start += deleteBatchSize {
		end := start + deleteBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, 0, 2*len(batch))
		for i, id := range batch {
			placeholders[i] = "?"
			args = append(args, id)
		}
		for _, id := range batch {
			args = append(args, id)
		}
		ph := strings.Join(placeholders, ",")
		var count int
		//nolint:gosec // G201: table is one of two hardcoded constants; ? placeholders only.
		err := r.runner.QueryRowContext(ctx,
			fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE issue_id IN (%s) OR %s IN (%s)", table, ph, issueops.DepTargetExpr, ph),
			args...).Scan(&count)
		if err != nil {
			if opts.UseWispsTable && dberrors.IsTableNotExist(err) {
				return total, nil
			}
			return total, fmt.Errorf("db: DependencySQLRepository.CountAllForIDs from %s: %w", table, err)
		}
		total += count
	}
	return total, nil
}

func (r *dependencySQLRepositoryImpl) ListWithIssueMetadata(ctx context.Context, sourceID string, opts domain.DepListOpts) ([]*types.IssueWithDependencyMetadata, error) {
	var out []*types.IssueWithDependencyMetadata
	if opts.Direction == domain.DepDirectionOut || opts.Direction == domain.DepDirectionBoth {
		deps, err := issueops.GetDependenciesWithMetadataInTx(ctx, r.runner, sourceID)
		if err != nil {
			return nil, err
		}
		out = append(out, filterDepsByType(deps, opts.Types)...)
	}
	if opts.Direction == domain.DepDirectionIn || opts.Direction == domain.DepDirectionBoth {
		deps, err := issueops.GetDependentsWithMetadataInTx(ctx, r.runner, sourceID)
		if err != nil {
			return nil, err
		}
		out = append(out, filterDepsByType(deps, opts.Types)...)
	}
	return out, nil
}

func (r *dependencySQLRepositoryImpl) IterWithIssueMetadata(ctx context.Context, sourceID string, opts domain.DepListOpts) (storage.Iter[types.IssueWithDependencyMetadata], error) {
	items, err := r.ListWithIssueMetadata(ctx, sourceID, opts)
	if err != nil {
		return nil, err
	}
	return storage.NewSliceIter(items), nil
}

func (r *dependencySQLRepositoryImpl) CountByID(ctx context.Context, sourceID string, opts domain.DepListOpts) (int64, error) {
	return issueops.CountDependencyEdgesInTx(ctx, r.runner, sourceID, opts.Direction, opts.Types)
}

func filterDepsByType(deps []*types.IssueWithDependencyMetadata, filter []types.DependencyType) []*types.IssueWithDependencyMetadata {
	if len(filter) == 0 {
		return deps
	}
	allowed := make(map[types.DependencyType]struct{}, len(filter))
	for _, t := range filter {
		allowed[t] = struct{}{}
	}
	out := make([]*types.IssueWithDependencyMetadata, 0, len(deps))
	for _, d := range deps {
		if _, ok := allowed[d.DependencyType]; ok {
			out = append(out, d)
		}
	}
	return out
}

func (r *dependencySQLRepositoryImpl) IsBlocked(ctx context.Context, issueID string, opts domain.DepListOpts) (bool, []string, error) {
	blocked, blockers, err := issueops.IsBlockedInTx(ctx, r.runner, issueID)
	if err != nil {
		return false, nil, fmt.Errorf("db: DependencySQLRepository.IsBlocked %s: %w", issueID, err)
	}
	return blocked, blockers, nil
}

func (r *dependencySQLRepositoryImpl) DetectCycles(ctx context.Context) ([][]*types.Issue, error) {
	out, err := issueops.DetectCyclesInTx(ctx, r.runner)
	if err != nil {
		return nil, fmt.Errorf("db: DependencySQLRepository.DetectCycles: %w", err)
	}
	return out, nil
}

func (r *dependencySQLRepositoryImpl) DetectCycleReport(ctx context.Context, req publicops.DetectCyclesRequest) (publicops.CycleReport, error) {
	out, err := issueops.DetectCycleReportInTx(ctx, r.runner, req)
	if err != nil {
		return publicops.CycleReport{}, fmt.Errorf("db: DependencySQLRepository.DetectCycleReport: %w", err)
	}
	return out, nil
}

// WalkDependencyTree runs the SHARED walk body, unwrapped.
//
// It does NOT wrap the error the way its siblings above do, and that is the one
// thing to keep when editing it: the body publishes issueops.ErrValidation,
// storage.ErrNotFound and *issueops.ErrTooManyRows as the role's own vocabulary,
// and every one of those is classified by errors.Is/errors.As at both front
// doors and in the HTTP problem mapping. A `fmt.Errorf("db: ...: %w")` would keep
// them matchable but would also put this repository's name into the message a
// user reads, which the direct route never does for the same refusal.
func (r *dependencySQLRepositoryImpl) WalkDependencyTree(ctx context.Context, req publicops.WalkTreeRequest) (publicops.TreeResult, error) {
	return issueops.WalkDependencyTreeInTx(ctx, r.runner, req)
}

// CountEdges runs the SHARED edge-count body, unwrapped for
// WalkDependencyTree's reason: the body publishes issueops.ErrValidation as the
// role's own vocabulary, and a `fmt.Errorf("db: ...: %w")` would keep it
// matchable while putting this repository's name into a message the direct
// route never decorates.
func (r *dependencySQLRepositoryImpl) CountEdges(ctx context.Context, req publicops.EdgeCountRequest) (publicops.EdgeCountResult, error) {
	return issueops.ExecuteEdgeCount(ctx, r.runner, req)
}

func (r *dependencySQLRepositoryImpl) GetTree(ctx context.Context, rootID string, opts domain.DepTreeOpts) ([]*types.TreeNode, error) {
	if rootID == "" {
		return nil, errors.New("db: DependencySQLRepository.GetTree: rootID must not be empty")
	}
	if opts.Direction == domain.DepDirectionBoth {
		return nil, errors.New("db: DependencySQLRepository.GetTree: DepDirectionBoth not supported; callers must invoke once per direction and merge")
	}
	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 50
	}
	reverse := opts.Direction == domain.DepDirectionIn
	out, err := issueops.GetDependencyTreeInTx(ctx, r.runner, rootID, maxDepth, opts.ShowAllPaths, reverse)
	if err != nil {
		return nil, fmt.Errorf("db: DependencySQLRepository.GetTree: %w", err)
	}
	return out, nil
}

func (r *dependencySQLRepositoryImpl) CycleThroughEdges(ctx context.Context, edges [][2]string) (string, error) {
	if len(edges) == 0 {
		return "", nil
	}
	graph := make(map[string][]string)
	if err := issueops.AppendSchedulingGraphInTx(ctx, r.runner, []string{"dependencies"}, graph); err != nil {
		return "", fmt.Errorf("db: DependencySQLRepository.CycleThroughEdges: %w", err)
	}
	if err := issueops.AppendSchedulingGraphInTx(ctx, r.runner, []string{"wisp_dependencies"}, graph); err != nil && !dberrors.IsTableNotExist(err) {
		return "", fmt.Errorf("db: DependencySQLRepository.CycleThroughEdges (wisps): %w", err)
	}
	return issueops.CycleThroughEdgesInGraph(graph, edges), nil
}

// WispSourceIDs classifies a batch of ids by plane in one scoped query. It is
// the proxied twin of the in-tx probe the store-backed dependency editor runs,
// and shares its implementation so the two answer the same question — down to
// treating a missing wisps table as "no wisps" rather than an error.
func (r *dependencySQLRepositoryImpl) WispSourceIDs(ctx context.Context, ids []string) (map[string]struct{}, error) {
	set, err := issueops.WispIDSetInTx(ctx, r.runner, ids)
	if err != nil {
		return nil, fmt.Errorf("db: DependencySQLRepository.WispSourceIDs: %w", err)
	}
	return set, nil
}

func (r *dependencySQLRepositoryImpl) GetDependencyRecordsForIssues(ctx context.Context, issueIDs []string) (map[string][]*types.Dependency, error) {
	if len(issueIDs) == 0 {
		return map[string][]*types.Dependency{}, nil
	}
	out, err := issueops.GetDependencyRecordsForIssuesInTx(ctx, r.runner, issueIDs)
	if err != nil {
		return nil, fmt.Errorf("db: DependencySQLRepository.GetDependencyRecordsForIssues: %w", err)
	}
	return out, nil
}

func (r *dependencySQLRepositoryImpl) GetExternalBlockingDependencyRecords(ctx context.Context) (map[string][]*types.Dependency, error) {
	out, err := issueops.GetExternalBlockingDependencyRecordsInTx(ctx, r.runner)
	if err != nil {
		return nil, fmt.Errorf("db: DependencySQLRepository.GetExternalBlockingDependencyRecords: %w", err)
	}
	return out, nil
}

func (r *dependencySQLRepositoryImpl) GetWispDependencyRecordsForIDs(ctx context.Context, wispIDs []string) (map[string][]*types.Dependency, error) {
	if len(wispIDs) == 0 {
		return map[string][]*types.Dependency{}, nil
	}
	out, err := issueops.GetDependencyRecordsForIssuesFromTableInTx(ctx, r.runner, "wisp_dependencies", wispIDs)
	if err != nil {
		if dberrors.IsTableNotExist(err) {
			return map[string][]*types.Dependency{}, nil
		}
		return nil, fmt.Errorf("db: DependencySQLRepository.GetWispDependencyRecordsForIDs: %w", err)
	}
	return out, nil
}
