package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/storage"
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
