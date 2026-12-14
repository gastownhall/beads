package main

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// TestBdTypesListsEveryBuiltIn pins that `bd types` (core + system sections)
// lists exactly the types that validate without configuration, i.e. the set
// IssueType.IsBuiltIn accepts, each with a description.
func TestBdTypesListsEveryBuiltIn(t *testing.T) {
	listed := map[types.IssueType]bool{}
	for _, ct := range coreWorkTypes {
		if listed[ct.Type] {
			t.Errorf("core type %q listed twice", ct.Type)
		}
		listed[ct.Type] = true
	}
	for _, st := range systemWorkTypes() {
		it := types.IssueType(st.Name)
		if listed[it] {
			t.Errorf("type %q listed as both core and system", it)
		}
		if st.Description == "" {
			t.Errorf("system type %q has no description", it)
		}
		listed[it] = true
	}
	for it := range listed {
		if !it.IsBuiltIn() {
			t.Errorf("bd types lists %q as built-in, but IsBuiltIn rejects it", it)
		}
	}
	for _, it := range append(append([]types.IssueType{}, types.AllIssueTypes...), types.TypeEvent) {
		if !listed[it] {
			t.Errorf("built-in type %q validates without configuration but bd types does not list it", it)
		}
	}
}

func TestAsdesiredCustomTypes(t *testing.T) {
	names := []types.IssueType{"issue", "review-note", types.TypeEvent, "alert"}
	names = append(names, types.AllIssueTypes...)
	decode := func(names []types.IssueType) ([]string, error) {
		var rows []map[string]string
		for _, name := range names {
			rows = append(rows, map[string]string{"type": "issue/" + string(name)})
		}
		raw, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		return asdesiredCustomTypes(raw)
	}
	if got, err := decode(names); err != nil || !slices.Equal(got, []string{"review-note", "alert"}) {
		t.Fatalf("expected only custom names in scope order, got %v, %v", got, err)
	}
	if _, err := decode(names[:len(names)-1]); err == nil {
		t.Error("missing built-in would be fabricated by the CLI")
	}
	if _, err := decode(append(names, "alert")); err == nil {
		t.Error("accepted a duplicate type")
	}
}
