package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// TestStripCloneLocalFieldsDropsArrivalSeq pins what an export record carries:
// arrival_seq is the events-journal seq of a row's create record in THIS
// clone, so JSONL interchange — a git-tracked file other clones read — never
// writes it.
func TestStripCloneLocalFieldsDropsArrivalSeq(t *testing.T) {
	issue := &types.Issue{ID: "bd-1", Title: "t", NoHistory: true, ArrivalSeq: 42}
	stripCloneLocalFields(issue)
	raw, err := json.Marshal(&exportIssueRecord{RecordType: "issue", IssueWithCounts: &types.IssueWithCounts{Issue: issue}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "arrival_seq") {
		t.Errorf("an export record carries arrival_seq: %s", raw)
	}
}

// GH#8891: an import clears due_at, defer_until, spec_id or pinned only when the
// line carries the key, so an export record writes all four even when empty,
// while the issue itself keeps omitting them everywhere else.
func TestExportRecordAlwaysCarriesSchedulingKeys(t *testing.T) {
	due := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		issue types.Issue
		want  map[string]string
	}{
		{"empty", types.Issue{ID: "bd-1", Title: "t"},
			map[string]string{"due_at": "null", "defer_until": "null", "spec_id": `""`, "pinned": "false"}},
		{"set", types.Issue{ID: "bd-1", Title: "t", DueAt: &due, DeferUntil: &due, SpecID: "spec-a", Pinned: true},
			map[string]string{"due_at": `"2027-03-01T00:00:00Z"`, "defer_until": `"2027-03-01T00:00:00Z"`, "spec_id": `"spec-a"`, "pinned": "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := exportIssueRecord{
				RecordType:      "issue",
				IssueWithCounts: &types.IssueWithCounts{Issue: &tc.issue, DependencyCount: 2},
				WispPlane:       true,
			}
			raw, err := json.Marshal(&record)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			for key, want := range tc.want {
				if string(got[key]) != want {
					t.Errorf("%s = %s, want %s", key, got[key], want)
				}
				if n := strings.Count(string(raw), `"`+key+`":`); n != 1 {
					t.Errorf("%s appears %d times in %s", key, n, raw)
				}
			}
			for key, want := range map[string]string{"_type": `"issue"`, "id": `"bd-1"`, "dependency_count": "2", "wisp_plane": "true"} {
				if string(got[key]) != want {
					t.Errorf("%s = %s, want %s: the other members must survive", key, got[key], want)
				}
			}
		})
	}

	raw, err := json.Marshal(&types.Issue{ID: "bd-1", Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"due_at", "defer_until", "spec_id", "pinned"} {
		if strings.Contains(string(raw), `"`+key+`"`) {
			t.Errorf("types.Issue JSON carries an empty %s: %s", key, raw)
		}
	}
}

// TestEveryExportRecordBuilderStripsCloneLocalFields holds every export path
// to the strip: each function in this package that builds an
// exportIssueRecord must call stripCloneLocalFields, so a new export path
// cannot start writing a clone-local value into interchange unnoticed.
func TestEveryExportRecordBuilderStripsCloneLocalFields(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var builders int
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var builds, strips bool
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CompositeLit:
					if ident, ok := n.Type.(*ast.Ident); ok && ident.Name == "exportIssueRecord" {
						builds = true
					}
				case *ast.CallExpr:
					if ident, ok := n.Fun.(*ast.Ident); ok && ident.Name == "stripCloneLocalFields" {
						strips = true
					}
				}
				return true
			})
			if !builds {
				continue
			}
			builders++
			if !strips {
				t.Errorf("%s: %s builds an exportIssueRecord without calling stripCloneLocalFields", name, fn.Name.Name)
			}
		}
	}
	if builders < 3 {
		t.Fatalf("found %d export record builders; the guard is not seeing the export paths", builders)
	}
}
