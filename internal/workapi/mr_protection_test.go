package workapi

import (
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

func TestHasMRWispLabel(t *testing.T) {
	tests := []struct {
		name  string
		issue *types.Issue
		want  bool
	}{
		{"nil issue", nil, false},
		{"no labels", &types.Issue{ID: "x"}, false},
		{"other labels only", &types.Issue{ID: "x", Labels: []string{"gt:sling-context", "gt:keep"}}, false},
		{"merge request label", &types.Issue{ID: "x", Labels: []string{MRWispLabel}}, true},
		{"merge request among others", &types.Issue{ID: "x", Labels: []string{"gt:sling-context", MRWispLabel, "gt:keep"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasMRWispLabel(tt.issue); got != tt.want {
				t.Fatalf("HasMRWispLabel(%+v) = %v, want %v", tt.issue, got, tt.want)
			}
		})
	}
}
