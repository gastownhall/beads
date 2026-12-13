//go:build cgo

package main

// The duplicate/supersede guard pins for the one-batch routing (GH#8796,
// bd-4u8sm6): a template source refuses with the template sentence and
// writes nothing (no edge left behind), and a dotted child of its own
// ancestor refuses with the dotted-child sentence — both because the plan's
// dep_add item applies CheckDottedChildDependency and its close item keeps
// the close guard's template refusal even under Force.

import (
	"os"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

func TestEmbeddedDuplicateSupersedeGuards(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, beadsDir, _ := bdInit(t, bd, "--prefix", "dsg")

	for _, tc := range []struct {
		name      string
		args      func(source, target string) []string
		edgeLabel string
	}{
		{"duplicate", func(s, c string) []string { return []string{"duplicate", s, "--of", c} }, "duplicates"},
		{"supersede", func(s, c string) []string { return []string{"supersede", s, "--with", c} }, "supersedes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := bdCreate(t, bd, dir, tc.name+" source", "--type", "task")
			canonical := bdCreate(t, bd, dir, tc.name+" canonical", "--type", "task")
			markIssueTemplate(t, beadsDir, "dsg", source.ID)

			out, code := bdRunFailCode(t, bd, dir, tc.args(source.ID, canonical.ID)...)
			if code != 1 {
				t.Fatalf("bd %s on a template exited %d, want 1:\n%s", tc.name, code, out)
			}
			if want := "cannot modify template " + source.ID; !strings.Contains(out, want) {
				t.Errorf("refusal lacks %q:\n%s", want, out)
			}

			// A refused plan writes NOTHING: the template row is exactly as it
			// was (still open, still a template) and no edge landed on it.
			got := bdShow(t, bd, dir, source.ID)
			if got.Status != types.StatusOpen {
				t.Errorf("template %s is %s after the refusal, want open", source.ID, got.Status)
			}
			if !got.IsTemplate {
				t.Errorf("template %s lost is_template after the refusal", source.ID)
			}
			if deps := bdDep(t, bd, dir, "list", source.ID); strings.Contains(deps, canonical.ID) {
				t.Errorf("refused %s left an edge to %s:\n%s", tc.name, canonical.ID, deps)
			}

			// The same command on an ordinary source still closes and edges.
			plain := bdCreate(t, bd, dir, tc.name+" plain source", "--type", "task")
			if out := bdRunOK(t, bd, dir, tc.args(plain.ID, canonical.ID)...); !strings.Contains(out, "✓") {
				t.Errorf("plain %s output lacks the success mark:\n%s", tc.name, out)
			}
			closed := bdShow(t, bd, dir, plain.ID)
			if closed.Status != types.StatusClosed {
				t.Errorf("%s is %s after bd %s, want closed", plain.ID, closed.Status, tc.name)
			}
			// The default show payload is count-only, so read the edge through
			// `bd dep list`, as the base duplicate test does.
			deps := bdDep(t, bd, dir, "list", plain.ID)
			if !strings.Contains(deps, canonical.ID) || !strings.Contains(deps, tc.edgeLabel) {
				t.Errorf("%s has no %s edge to %s after bd %s:\n%s", plain.ID, tc.edgeLabel, canonical.ID, tc.name, deps)
			}
		})
	}

	// A dotted child may not be marked duplicate of, or superseded by, its own
	// ancestor: the hierarchy already carries that dependency, and the plan's
	// dep_add item refuses the edge the way `bd dep add` does.
	t.Run("dotted child of its own ancestor", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args func(source, target string) []string
		}{
			{"duplicate", func(s, c string) []string { return []string{"duplicate", s, "--of", c} }},
			{"supersede", func(s, c string) []string { return []string{"supersede", s, "--with", c} }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				parent := bdCreate(t, bd, dir, "dotted parent "+tc.name, "--type", "task")
				child := bdCreate(t, bd, dir, "dotted child "+tc.name, "--type", "task", "--parent", parent.ID)
				if !strings.Contains(child.ID, ".") {
					t.Fatalf("%s --parent minted %q, want a dotted child id", tc.name, child.ID)
				}

				out, code := bdRunFailCode(t, bd, dir, tc.args(child.ID, parent.ID)...)
				if code != 1 {
					t.Fatalf("bd %s of a dotted child exited %d, want 1:\n%s", tc.name, code, out)
				}
				if want := "is already a child of " + parent.ID; !strings.Contains(out, want) {
					t.Errorf("refusal lacks %q:\n%s", want, out)
				}
				if got := bdShow(t, bd, dir, child.ID); got.Status != types.StatusOpen {
					t.Errorf("dotted child %s is %s after the refusal, want open", child.ID, got.Status)
				}
			})
		}
	})
}
