package main

import (
	"context"
	"errors"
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

// bondTwoStepSubgraph is a proto root with one child step, so a bonded spawn
// mints two fixed IDs: <parent>.<ref> and <parent>.<ref>.first.
func bondTwoStepSubgraph() *TemplateSubgraph {
	root := &types.Issue{ID: "proto-arm", Title: "arm"}
	step := &types.Issue{ID: "proto-arm.first", Title: "first"}
	return &TemplateSubgraph{
		Root:   root,
		Issues: []*types.Issue{root, step},
		Dependencies: []*types.Dependency{
			{IssueID: step.ID, DependsOnID: root.ID, Type: types.DepParentChild},
		},
		IssueMap: map[string]*types.Issue{root.ID: root, step.ID: step},
	}
}

// takenIDsMolWriter answers IssueIDsInUse from a fixed id -> plane table and
// counts every write. It embeds the molWriter interface: any other call the
// clone makes panics and names itself.
type takenIDsMolWriter struct {
	molWriter
	rows        map[string]string // id -> "issues" | "wisps"
	inUseCalls  int
	createCalls int
	depCalls    int
}

func (w *takenIDsMolWriter) GetConfig(context.Context, string) (string, error) { return "", nil }

func (w *takenIDsMolWriter) IssueIDsInUse(_ context.Context, ids []string) ([]string, error) {
	w.inUseCalls++
	var taken []string
	for _, id := range ids {
		if _, ok := w.rows[id]; ok {
			taken = append(taken, id)
		}
	}
	return taken, nil
}

func (w *takenIDsMolWriter) CreateIssue(_ context.Context, issue *types.Issue, _ string) error {
	w.createCalls++
	if issue.ID == "" {
		issue.ID = "fresh-1"
	}
	return nil
}

func (w *takenIDsMolWriter) AddDependency(context.Context, *types.Dependency, string) error {
	w.depCalls++
	return nil
}

// TestCloneSubgraphIntoRefusesTakenBondedIDs (GH#8656): a --ref bond mints
// fixed IDs and creates through an upsert, so a bond whose IDs already exist
// must refuse before its first write instead of folding into the live run.
func TestCloneSubgraphIntoRefusesTakenBondedIDs(t *testing.T) {
	mol := &types.Issue{ID: "r-0ar", Title: "epic"}

	refusals := []struct {
		name  string
		ref   string
		rows  map[string]string
		taken string
	}{
		{name: "root taken", ref: "run", rows: map[string]string{"r-0ar.run": "issues"}, taken: "r-0ar.run"},
		{name: "only a step taken", ref: "run", rows: map[string]string{"r-0ar.run.first": "issues"}, taken: "r-0ar.run.first"},
		{name: "taken as a wisp row", ref: "run", rows: map[string]string{"r-0ar.run": "wisps"}, taken: "r-0ar.run"},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			sub := bondTwoStepSubgraph()
			opts, err := buildAttachCloneOpts(sub, mol, types.BondTypeParallel, nil, tc.ref, "tester", false, true)
			if err != nil {
				t.Fatalf("buildAttachCloneOpts: %v", err)
			}
			w := &takenIDsMolWriter{rows: tc.rows}
			result, err := cloneSubgraphInto(context.Background(), w, sub, opts)
			if err == nil {
				t.Fatalf("cloneSubgraphInto succeeded (id_mapping=%v), want a refusal because %s exists", result.IDMapping, tc.taken)
			}
			if !errors.Is(err, storage.ErrAlreadyExists) {
				t.Errorf("error %q does not wrap storage.ErrAlreadyExists", err)
			}
			for _, want := range []string{tc.taken, `--ref "` + tc.ref + `"`, mol.ID} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
			if w.createCalls != 0 || w.depCalls != 0 {
				t.Errorf("refused bond wrote %d issues and %d dependencies, want none", w.createCalls, w.depCalls)
			}
		})
	}

	t.Run("nothing taken creates as today", func(t *testing.T) {
		sub := bondTwoStepSubgraph()
		opts, err := buildAttachCloneOpts(sub, mol, types.BondTypeParallel, nil, "run", "tester", false, true)
		if err != nil {
			t.Fatalf("buildAttachCloneOpts: %v", err)
		}
		w := &takenIDsMolWriter{rows: map[string]string{"r-0ar.other": "issues"}}
		result, err := cloneSubgraphInto(context.Background(), w, sub, opts)
		if err != nil {
			t.Fatalf("cloneSubgraphInto: %v", err)
		}
		want := map[string]string{"proto-arm": "r-0ar.run", "proto-arm.first": "r-0ar.run.first"}
		for oldID, newID := range want {
			if result.IDMapping[oldID] != newID {
				t.Errorf("IDMapping[%s] = %q, want %q", oldID, result.IDMapping[oldID], newID)
			}
		}
		if result.Created != 2 || w.createCalls != 2 || w.inUseCalls != 1 {
			t.Errorf("Created=%d creates=%d inUse calls=%d, want 2, 2, 1", result.Created, w.createCalls, w.inUseCalls)
		}
	})

	t.Run("no ref never checks", func(t *testing.T) {
		sub := bondTwoStepSubgraph()
		opts, err := buildAttachCloneOpts(sub, mol, types.BondTypeParallel, nil, "", "tester", false, true)
		if err != nil {
			t.Fatalf("buildAttachCloneOpts: %v", err)
		}
		w := &takenIDsMolWriter{rows: map[string]string{"r-0ar.run": "issues"}}
		if _, err := cloneSubgraphInto(context.Background(), w, sub, opts); err != nil {
			t.Fatalf("cloneSubgraphInto: %v", err)
		}
		if w.inUseCalls != 0 {
			t.Errorf("IssueIDsInUse called %d times for a bond without --ref, want 0", w.inUseCalls)
		}
	})

	t.Run("invalid ref fails before any write", func(t *testing.T) {
		sub := bondTwoStepSubgraph()
		opts, err := buildAttachCloneOpts(sub, mol, types.BondTypeParallel, nil, "bad ref", "tester", false, true)
		if err != nil {
			t.Fatalf("buildAttachCloneOpts: %v", err)
		}
		w := &takenIDsMolWriter{}
		_, err = cloneSubgraphInto(context.Background(), w, sub, opts)
		if err == nil || !strings.Contains(err.Error(), "invalid childRef") {
			t.Fatalf("error = %v, want the invalid childRef refusal", err)
		}
		if w.createCalls != 0 || w.depCalls != 0 {
			t.Errorf("invalid ref wrote %d issues and %d dependencies, want none", w.createCalls, w.depCalls)
		}
	})
}
