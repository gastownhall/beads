package tracker

import (
	"reflect"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

func TestParentSwapOps(t *testing.T) {
	dep := func(to string, typ types.DependencyType) *types.Dependency {
		return &types.Dependency{IssueID: "c", DependsOnID: to, Type: typ}
	}
	tests := []struct {
		name     string
		recs     []*types.Dependency
		remove   []string
		add      string
		wantDrop []string
		wantAdd  bool
	}{
		{name: "keep", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: nil, add: "e1"},
		{name: "keep when add is also in remove", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: []string{"e1"}, add: "e1"},
		{name: "replace", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: []string{"e1"}, add: "e2", wantDrop: []string{"e1"}, wantAdd: true},
		{name: "remove", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: []string{"e1"}, wantDrop: []string{"e1"}},
		{name: "add already present", recs: []*types.Dependency{dep("e2", types.DepParentChild)}, add: "e2"},
		{name: "remove edge gone", recs: []*types.Dependency{dep("p", types.DepParentChild)}, remove: []string{"e1"}, add: "e2", wantAdd: true},
		{name: "remove edge not parent-child", recs: []*types.Dependency{dep("e1", types.DepBlocks)}, remove: []string{"e1"}},
		{name: "add over a blocks edge still writes so the store refuses", recs: []*types.Dependency{dep("e1", types.DepParentChild), dep("e2", types.DepBlocks)}, remove: []string{"e1"}, add: "e2", wantDrop: []string{"e1"}, wantAdd: true},
		{name: "duplicate removes drop once", recs: []*types.Dependency{dep("e1", types.DepParentChild)}, remove: []string{"e1", " e1 "}, wantDrop: []string{"e1"}},
		{name: "nothing", recs: nil, remove: nil, add: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drop, addEdge := parentSwapOps(tt.recs, tt.remove, tt.add)
			if !reflect.DeepEqual(drop, tt.wantDrop) || addEdge != tt.wantAdd {
				t.Fatalf("parentSwapOps = (%v, %v), want (%v, %v)", drop, addEdge, tt.wantDrop, tt.wantAdd)
			}
		})
	}
}
