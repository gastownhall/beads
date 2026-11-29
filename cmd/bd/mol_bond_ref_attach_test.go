package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

func bondSubgraph() *TemplateSubgraph {
	root := &types.Issue{ID: "proto-arm", Title: "arm"}
	return &TemplateSubgraph{
		Root:     root,
		Issues:   []*types.Issue{root},
		IssueMap: map[string]*types.Issue{root.ID: root},
	}
}

// A --ref arm is nested under the molecule, so it must not also be blocked by
// it: the arm would wait for the molecule to close while the molecule waits for
// its own open arm, and bd ready goes empty with nothing to point at.
func TestBuildAttachCloneOptsRefArmIsNotBlockedByItsParent(t *testing.T) {
	mol := &types.Issue{ID: "bd-patrol", Title: "patrol"}

	opts, err := buildAttachCloneOpts(bondSubgraph(), mol, types.BondTypeSequential, nil, "arm-ace", "tester", false, false)
	if err != nil {
		t.Fatalf("buildAttachCloneOpts() error = %v", err)
	}

	if opts.AttachToID != "" {
		t.Errorf("AttachToID = %q, want no blocking attachment for a nested arm", opts.AttachToID)
	}
	if opts.ParentID != mol.ID {
		t.Errorf("ParentID = %q, want %q", opts.ParentID, mol.ID)
	}
	if opts.ChildRef != "arm-ace" {
		t.Errorf("ChildRef = %q, want %q", opts.ChildRef, "arm-ace")
	}
}

// A conditional --ref arm is refused rather than degraded. Dropping a
// "conditional-blocks" edge does not lose ordering, it inverts the meaning:
// the edge says "run only if the molecule fails", so an arm without it runs
// unconditionally. A silent false dispatch is worse than the deadlock the
// sequential case trades away, and there is no safe reading of the two flags
// together, so bd refuses the combination instead of guessing.
func TestBuildAttachCloneOptsConditionalRefArmIsRefused(t *testing.T) {
	mol := &types.Issue{ID: "bd-patrol", Title: "patrol"}

	_, err := buildAttachCloneOpts(bondSubgraph(), mol, types.BondTypeConditional, nil, "arm-ace", "tester", false, false)
	if err == nil {
		t.Fatal("buildAttachCloneOpts() error = nil, want --ref + --type conditional to be refused")
	}
	if !strings.Contains(err.Error(), "--ref cannot be combined with --type conditional") {
		t.Errorf("error = %q, want it to name the refused flag combination", err.Error())
	}
}

// A conditional bond WITHOUT --ref keeps its edge: a sibling arm can wait on
// the molecule, so there is nothing unsatisfiable to work around.
func TestBuildAttachCloneOptsConditionalSiblingKeepsItsEdge(t *testing.T) {
	mol := &types.Issue{ID: "bd-patrol", Title: "patrol"}

	opts, err := buildAttachCloneOpts(bondSubgraph(), mol, types.BondTypeConditional, nil, "", "tester", false, false)
	if err != nil {
		t.Fatalf("buildAttachCloneOpts() error = %v", err)
	}

	if opts.AttachToID != mol.ID {
		t.Errorf("AttachToID = %q, want %q", opts.AttachToID, mol.ID)
	}
	if opts.AttachDepType != types.DepConditionalBlocks {
		t.Errorf("AttachDepType = %q, want %q", opts.AttachDepType, types.DepConditionalBlocks)
	}
}

// The refusal also has to fire before either bond route runs, so --dry-run
// and the proxied path refuse identically rather than previewing a bond the
// real command rejects.
func TestGatherMolBondInputRefusesConditionalRefArm(t *testing.T) {
	cmd := &cobra.Command{Use: "bond"}
	registerMolBondFlags(cmd)
	if err := cmd.Flags().Set("type", types.BondTypeConditional); err != nil {
		t.Fatalf("set --type: %v", err)
	}
	if err := cmd.Flags().Set("ref", "arm-ace"); err != nil {
		t.Fatalf("set --ref: %v", err)
	}

	_, err := gatherMolBondInput(cmd, []string{"mol-arm", "bd-patrol"})
	if err == nil {
		t.Fatal("gatherMolBondInput() error = nil, want --ref + --type conditional to be refused")
	}
	if !strings.Contains(err.Error(), "--ref cannot be combined with --type conditional") {
		t.Errorf("error = %q, want it to name the refused flag combination", err.Error())
	}
}

// Without --ref the arm is a sibling, which is satisfiable: the molecule closes
// and then the arm unblocks. That attachment must survive.
func TestBuildAttachCloneOptsSiblingKeepsBlockingAttachment(t *testing.T) {
	mol := &types.Issue{ID: "bd-patrol", Title: "patrol"}

	opts, err := buildAttachCloneOpts(bondSubgraph(), mol, types.BondTypeSequential, nil, "", "tester", false, false)
	if err != nil {
		t.Fatalf("buildAttachCloneOpts() error = %v", err)
	}

	if opts.AttachToID != mol.ID {
		t.Errorf("AttachToID = %q, want %q", opts.AttachToID, mol.ID)
	}
	if opts.AttachDepType != types.DepBlocks {
		t.Errorf("AttachDepType = %q, want %q", opts.AttachDepType, types.DepBlocks)
	}
	if opts.ParentID != "" {
		t.Errorf("ParentID = %q, want empty without --ref", opts.ParentID)
	}
}

// A parallel bond never blocked, so nesting changes nothing about it.
func TestBuildAttachCloneOptsParallelRefArmKeepsAttachment(t *testing.T) {
	mol := &types.Issue{ID: "bd-patrol", Title: "patrol"}

	opts, err := buildAttachCloneOpts(bondSubgraph(), mol, types.BondTypeParallel, nil, "arm-ace", "tester", false, false)
	if err != nil {
		t.Fatalf("buildAttachCloneOpts() error = %v", err)
	}

	if opts.AttachToID != mol.ID {
		t.Errorf("AttachToID = %q, want %q", opts.AttachToID, mol.ID)
	}
	if opts.AttachDepType != types.DepParentChild {
		t.Errorf("AttachDepType = %q, want %q", opts.AttachDepType, types.DepParentChild)
	}
}

// refGuardMolWriter is the molWriter stand-in for the --ref reuse guard: it
// never touches a database, reports exactly the IDs its taken maps hold (the
// same contract IssueIDsInUse gives on either route), and counts writes so a
// refusal that wrote anything, or a free pass that wrote nothing, is caught.
type refGuardMolWriter struct {
	molWriter
	taken     map[string]bool
	inUseArgs [][]string
	created   []*types.Issue
	deps      []*types.Dependency
}

func (w *refGuardMolWriter) GetConfig(context.Context, string) (string, error) {
	return "", nil
}

func (w *refGuardMolWriter) CreateIssue(_ context.Context, issue *types.Issue, _ string) error {
	if issue.ID == "" {
		issue.ID = fmt.Sprintf("minted-%d", len(w.created)+1)
	}
	w.created = append(w.created, issue)
	return nil
}

func (w *refGuardMolWriter) AddDependency(_ context.Context, dep *types.Dependency, _ string) error {
	w.deps = append(w.deps, dep)
	return nil
}

func (w *refGuardMolWriter) IssueIDsInUse(_ context.Context, ids []string) ([]string, error) {
	w.inUseArgs = append(w.inUseArgs, ids)
	var inUse []string
	for _, id := range ids {
		if w.taken[id] {
			inUse = append(inUse, id)
		}
	}
	return inUse, nil
}

// refGuardSubgraph is a two-issue arm: a root and one step under it, joined
// by a parent-child edge, so a --ref bond mints both a root ID and a step ID.
func refGuardSubgraph() (*TemplateSubgraph, *types.Dependency) {
	root := &types.Issue{ID: "proto-arm", Title: "arm", IssueType: types.TypeEpic}
	step := &types.Issue{ID: "proto-arm.capture", Title: "capture", IssueType: types.TypeTask}
	return &TemplateSubgraph{
			Root:     root,
			Issues:   []*types.Issue{root, step},
			IssueMap: map[string]*types.Issue{root.ID: root, step.ID: step},
		},
		&types.Dependency{IssueID: step.ID, DependsOnID: root.ID, Type: types.DepParentChild}
}

func refGuardOpts(t *testing.T, mol *types.Issue, ref string) CloneOptions {
	t.Helper()
	subgraph, _ := refGuardSubgraph()
	opts, err := buildAttachCloneOpts(subgraph, mol, types.BondTypeParallel, nil, ref, "tester", false, false)
	if err != nil {
		t.Fatalf("buildAttachCloneOpts() error = %v", err)
	}
	opts.Vars = map[string]string{}
	return opts
}

// TestCloneSubgraphIntoRefusesTakenBondedIDs (GH#8656): a --ref whose IDs
// already exist — the root's, a step's, or a wisp row's — must refuse before
// the first write, wrapping storage.ErrAlreadyExists and naming the ref and
// the taken IDs. At base the same bonds succeeded and overwrote the live run.
func TestCloneSubgraphIntoRefusesTakenBondedIDs(t *testing.T) {
	ctx := context.Background()
	mol := &types.Issue{ID: "bd-patrol", Title: "patrol"}

	for name, taken := range map[string][]string{
		"root taken":     {"bd-patrol.run"},
		"step taken":     {"bd-patrol.run.capture"},
		"wisp row taken": {"bd-patrol.run", "bd-patrol.run.capture"},
	} {
		t.Run(name, func(t *testing.T) {
			w := &refGuardMolWriter{taken: map[string]bool{}}
			for _, id := range taken {
				w.taken[id] = true
			}
			subgraph, dep := refGuardSubgraph()
			opts := refGuardOpts(t, mol, "run")
			subgraph.Dependencies = []*types.Dependency{dep}

			result, err := cloneSubgraphInto(ctx, w, subgraph, opts)
			if err == nil {
				t.Fatalf("cloneSubgraphInto() = %v, want a refusal", result)
			}
			if !errors.Is(err, storage.ErrAlreadyExists) {
				t.Errorf("error = %v, want it to wrap storage.ErrAlreadyExists", err)
			}
			for _, want := range []string{`--ref "run"`, mol.ID} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q, want it to name %q", err.Error(), want)
				}
			}
			for _, id := range taken {
				if !strings.Contains(err.Error(), id) {
					t.Errorf("error %q, want it to name the taken ID %q", err.Error(), id)
				}
			}
			if len(w.created) != 0 || len(w.deps) != 0 {
				t.Errorf("refused bond wrote %d issues and %d deps, want none", len(w.created), len(w.deps))
			}
			if len(w.inUseArgs) != 1 {
				t.Errorf("IssueIDsInUse called %d times, want exactly one pre-write check", len(w.inUseArgs))
			}
		})
	}

	t.Run("nothing taken creates as today", func(t *testing.T) {
		w := &refGuardMolWriter{taken: map[string]bool{}}
		subgraph, dep := refGuardSubgraph()
		opts := refGuardOpts(t, mol, "run")
		subgraph.Dependencies = []*types.Dependency{dep}

		result, err := cloneSubgraphInto(ctx, w, subgraph, opts)
		if err != nil {
			t.Fatalf("cloneSubgraphInto() error = %v", err)
		}
		if result.NewEpicID != "bd-patrol.run" {
			t.Errorf("NewEpicID = %q, want %q", result.NewEpicID, "bd-patrol.run")
		}
		if result.IDMapping["proto-arm.capture"] != "bd-patrol.run.capture" {
			t.Errorf("step mapping = %q, want %q", result.IDMapping["proto-arm.capture"], "bd-patrol.run.capture")
		}
		if result.Created != 2 || len(w.created) != 2 {
			t.Errorf("Created = %d, written = %d, want the full two-issue run", result.Created, len(w.created))
		}
		// The parallel --ref arm keeps its DepParentChild attachment on top
		// of the nesting (see buildAttachCloneOpts), plus the subgraph edge.
		if len(w.deps) != 2 {
			t.Errorf("deps written = %d, want the attach edge and the subgraph edge", len(w.deps))
		}
	})

	t.Run("no ref skips the in-use check", func(t *testing.T) {
		w := &refGuardMolWriter{taken: map[string]bool{}}
		subgraph, dep := refGuardSubgraph()
		subgraph.Dependencies = []*types.Dependency{dep}
		opts := refGuardOpts(t, mol, "")

		if _, err := cloneSubgraphInto(ctx, w, subgraph, opts); err != nil {
			t.Fatalf("cloneSubgraphInto() error = %v", err)
		}
		if len(w.inUseArgs) != 0 {
			t.Errorf("IssueIDsInUse called %d times, want none without --ref", len(w.inUseArgs))
		}
		if len(w.created) != 2 {
			t.Errorf("created %d issues, want the full run", len(w.created))
		}
	})

	t.Run("invalid ref after substitution refuses before any write", func(t *testing.T) {
		w := &refGuardMolWriter{taken: map[string]bool{}}
		subgraph, dep := refGuardSubgraph()
		subgraph.Dependencies = []*types.Dependency{dep}
		opts := refGuardOpts(t, mol, "arm-{{name}}") // vars are empty: the placeholder survives substitution

		_, err := cloneSubgraphInto(ctx, w, subgraph, opts)
		if err == nil {
			t.Fatal("cloneSubgraphInto() error = nil, want the generateBondedID refusal")
		}
		if !strings.Contains(err.Error(), "invalid childRef") {
			t.Errorf("error %q, want the existing generateBondedID message", err.Error())
		}
		if errors.Is(err, storage.ErrAlreadyExists) {
			t.Errorf("error %q wraps ErrAlreadyExists, want the refusal to be about the invalid ref", err.Error())
		}
		if len(w.created) != 0 || len(w.deps) != 0 {
			t.Errorf("invalid-ref bond wrote %d issues and %d deps, want none", len(w.created), len(w.deps))
		}
		if len(w.inUseArgs) != 0 {
			t.Errorf("IssueIDsInUse called %d times, want none when no ID could be generated", len(w.inUseArgs))
		}
	})
}

// bondGuardIssueUseCase answers the two reads the reuse guard makes through a
// unit of work - GetIssue and GetWisp, the two planes workapi.GetIssueOrWisp
// probes - from maps, and records every create so a refusal that wrote, or a
// free pass that did not, is caught. Its not-found errors mirror the real
// domain seam: the issue plane says storage.ErrNotFound (what IssueIDsInUse
// tests for) and the wisp plane says sql.ErrNoRows (what uowMolWriter.isWisp
// tests for on the AddDependency plane check); aliasing the two would hide
// which sentinel each consumer actually matches on.
type bondGuardIssueUseCase struct {
	domain.IssueUseCase
	rows    map[string]*types.Issue // the issues plane
	wisps   map[string]*types.Issue // the wisp plane
	getErr  error                   // backend error to raise on GetIssue
	created []*types.Issue
}

func (f *bondGuardIssueUseCase) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if row, ok := f.rows[id]; ok {
		return row, nil
	}
	return nil, fmt.Errorf("%w: issue %s", storage.ErrNotFound, id)
}

func (f *bondGuardIssueUseCase) GetWisp(_ context.Context, id string) (*types.Issue, error) {
	if row, ok := f.wisps[id]; ok {
		return row, nil
	}
	return nil, fmt.Errorf("%w: wisp %s", sql.ErrNoRows, id)
}

func (f *bondGuardIssueUseCase) CreateIssue(_ context.Context, params domain.CreateIssueParams, _ string) (domain.CreateIssueResult, error) {
	f.created = append(f.created, params.Issue)
	return domain.CreateIssueResult{Issue: params.Issue}, nil
}

type bondGuardDepUseCase struct {
	domain.DependencyUseCase
	added []*types.Dependency
}

func (f *bondGuardDepUseCase) AddDependency(_ context.Context, dep *types.Dependency, _ string) error {
	f.added = append(f.added, dep)
	return nil
}

// bondGuardUOW is the unit-of-work stand-in for the proxied writer route: it
// wires the use cases newUOWMolWriter's paths reach (IssueIDsInUse builds its
// detail source from all four accessors; CreateIssue and AddDependency from
// two). The embedded interfaces stay nil: nothing else may answer, so an
// unexpected call fails loudly instead of silently succeeding.
type bondGuardUOW struct {
	uow.UnitOfWork
	issues bondGuardIssueUseCase
	deps   bondGuardDepUseCase
}

func (f *bondGuardUOW) IssueUseCase() domain.IssueUseCase           { return &f.issues }
func (f *bondGuardUOW) LabelUseCase() domain.LabelUseCase           { return nil }
func (f *bondGuardUOW) DependencyUseCase() domain.DependencyUseCase { return &f.deps }
func (f *bondGuardUOW) CommentUseCase() domain.CommentUseCase       { return nil }

// TestCloneSubgraphIntoRefusesTakenBondedIDsOnProxiedRoute (GH#8656, AC-5):
// the same --ref reuse guard through uowMolWriter, the writer the proxied-server
// route bonds through. The unit of work holds rows in each plane in turn, and
// the bond must refuse through GetIssueOrWisp without writing anything; a
// free --ref run must create as today; a backend read error must fail closed
// rather than pass the IDs as free. At base this bond wrote over the live run
// on every case that holds a row, so the refusal assertions are red there.
func TestCloneSubgraphIntoRefusesTakenBondedIDsOnProxiedRoute(t *testing.T) {
	ctx := context.Background()
	mol := &types.Issue{ID: "bd-patrol", Title: "patrol"}

	newWriter := func(rows, wisps map[string]*types.Issue, getErr error) (*uowMolWriter, *bondGuardUOW) {
		uw := &bondGuardUOW{issues: bondGuardIssueUseCase{rows: map[string]*types.Issue{}, wisps: map[string]*types.Issue{}, getErr: getErr}, deps: bondGuardDepUseCase{}}
		for id, row := range rows {
			uw.issues.rows[id] = row
		}
		for id, row := range wisps {
			uw.issues.wisps[id] = row
		}
		return newUOWMolWriter(uw), uw
	}

	for name, tc := range map[string]struct {
		rows  map[string]*types.Issue
		wisps map[string]*types.Issue
	}{
		"issue row taken": {rows: map[string]*types.Issue{"bd-patrol.run": {ID: "bd-patrol.run", Title: "live run"}}},
		"wisp row taken":  {wisps: map[string]*types.Issue{"bd-patrol.run.capture": {ID: "bd-patrol.run.capture", Title: "live step"}}},
	} {
		t.Run(name, func(t *testing.T) {
			w, uw := newWriter(tc.rows, tc.wisps, nil)
			subgraph, dep := refGuardSubgraph()
			subgraph.Dependencies = []*types.Dependency{dep}
			opts := refGuardOpts(t, mol, "run")

			result, err := cloneSubgraphInto(ctx, w, subgraph, opts)
			if err == nil {
				t.Fatalf("cloneSubgraphInto() via uowMolWriter = %v, want a refusal", result)
			}
			if !errors.Is(err, storage.ErrAlreadyExists) {
				t.Errorf("error = %v, want it to wrap storage.ErrAlreadyExists", err)
			}
			for _, want := range []string{`--ref "run"`, "bd-patrol"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q, want it to name %q", err.Error(), want)
				}
			}
			for id := range tc.rows {
				if !strings.Contains(err.Error(), id) {
					t.Errorf("error %q, want it to name the taken ID %q", err.Error(), id)
				}
			}
			for id := range tc.wisps {
				if !strings.Contains(err.Error(), id) {
					t.Errorf("error %q, want it to name the taken wisp ID %q", err.Error(), id)
				}
			}
			if len(uw.issues.created) != 0 || len(uw.deps.added) != 0 {
				t.Errorf("refused proxied bond wrote %d issues and %d deps, want none", len(uw.issues.created), len(uw.deps.added))
			}
		})
	}

	t.Run("nothing taken creates as today", func(t *testing.T) {
		w, uw := newWriter(nil, nil, nil)
		subgraph, dep := refGuardSubgraph()
		subgraph.Dependencies = []*types.Dependency{dep}
		opts := refGuardOpts(t, mol, "run")

		result, err := cloneSubgraphInto(ctx, w, subgraph, opts)
		if err != nil {
			t.Fatalf("cloneSubgraphInto() via uowMolWriter error = %v", err)
		}
		if result.NewEpicID != "bd-patrol.run" || result.IDMapping["proto-arm.capture"] != "bd-patrol.run.capture" {
			t.Errorf("mappings = %v, want today's bonded IDs under bd-patrol.run", result.IDMapping)
		}
		if result.Created != 2 || len(uw.issues.created) != 2 {
			t.Errorf("Created = %d, written = %d, want the full two-issue run", result.Created, len(uw.issues.created))
		}
		if len(uw.deps.added) != 2 {
			t.Errorf("deps written = %d, want the attach edge and the subgraph edge", len(uw.deps.added))
		}
	})

	t.Run("backend read error fails closed", func(t *testing.T) {
		w, uw := newWriter(nil, nil, errors.New("connection refused"))
		subgraph, dep := refGuardSubgraph()
		subgraph.Dependencies = []*types.Dependency{dep}
		opts := refGuardOpts(t, mol, "run")

		_, err := cloneSubgraphInto(ctx, w, subgraph, opts)
		if err == nil {
			t.Fatal("cloneSubgraphInto() error = nil, want the read failure to fail the bond")
		}
		if errors.Is(err, storage.ErrAlreadyExists) {
			t.Errorf("error %q wraps ErrAlreadyExists, want the underlying read failure surfaced", err.Error())
		}
		if !strings.Contains(err.Error(), "connection refused") {
			t.Errorf("error %q, want it to carry the backend read failure", err.Error())
		}
		if len(uw.issues.created) != 0 || len(uw.deps.added) != 0 {
			t.Errorf("bond after a failed read wrote %d issues and %d deps, want none", len(uw.issues.created), len(uw.deps.added))
		}
	})
}
