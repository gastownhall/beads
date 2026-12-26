//go:build cgo

package bdhttp_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// importE2EAt is the timestamp every fixture row and comment carries: over
// HTTP a comment must carry its created_at, or a re-sent chunk would add it a
// second time.
const importE2EAt = "2026-01-02T03:04:05Z"

// importE2EReport is the `bd import --json` report, as much of it as these
// tests read.
type importE2EReport struct {
	Created   int      `json:"created"`
	Updated   int      `json:"updated"`
	Unchanged int      `json:"unchanged"`
	Memories  int      `json:"memories"`
	IDs       []string `json:"ids"`
	DryRun    bool     `json:"dry_run"`
}

func parseImportE2EReport(t *testing.T, what string, r bdResult) importE2EReport {
	t.Helper()
	var rep importE2EReport
	if err := json.Unmarshal([]byte(strings.TrimSpace(r.stdout)), &rep); err != nil {
		t.Fatalf("%s: parse the --json report %q: %v (stderr: %s)", what, r.stdout, err, r.stderr)
	}
	return rep
}

func writeImportE2EFile(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "import.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// importE2EShape is what an import wrote for one issue, in a form two exports
// can be compared by: its edges, labels and comment texts, each sorted.
type importE2EShape struct {
	Deps     []string
	Labels   []string
	Comments []string
}

func importE2EShapes(t *testing.T, bd func(args ...string) bdResult, ids []string) map[string]importE2EShape {
	t.Helper()
	path := filepath.Join(t.TempDir(), "export.jsonl")
	mustRun(t, bd, "export", "--all", "-o", path)
	got := readExportLines(t, path)
	out := map[string]importE2EShape{}
	for _, id := range ids {
		rec, ok := got[id]
		if !ok {
			continue
		}
		var s importE2EShape
		for _, d := range rec.Dependencies {
			s.Deps = append(s.Deps, d.DependsOnID+":"+d.Type)
		}
		s.Labels = append(s.Labels, rec.Labels...)
		for _, c := range rec.Comments {
			s.Comments = append(s.Comments, c.Text)
		}
		sort.Strings(s.Deps)
		sort.Strings(s.Labels)
		sort.Strings(s.Comments)
		out[id] = s
	}
	return out
}

func importE2EMemories(t *testing.T, bd func(args ...string) bdResult) map[string]string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "export.jsonl")
	mustRun(t, bd, "export", "--all", "-o", path)
	return readExportMemories(t, path)
}

// TestE2E_ImportOverHTTP drives `bd import` against a real bd serve through
// the built binary: a mixed file (a blocks edge, a related edge, labels,
// comments, a closed row and a memory record) previews with --dry-run and
// writes nothing, lands whole, and lands the same graph again when re-run —
// no edge, label or comment is duplicated.
func TestE2E_ImportOverHTTP(t *testing.T) {
	bd := connectE2EWorkspace(t, "importer")

	row := func(id, title, extra string) string {
		return fmt.Sprintf(`{"id":%q,"title":%q,"status":"open","priority":2,"issue_type":"task","created_at":%q,"updated_at":%q%s}`,
			id, title, importE2EAt, importE2EAt, extra)
	}
	file := writeImportE2EFile(t,
		row("imp-blocker", "the blocker", `,"labels":["lane:a","imported"]`),
		row("imp-blocked", "blocked work",
			`,"dependencies":[{"issue_id":"imp-blocked","depends_on_id":"imp-blocker","type":"blocks","created_at":"`+importE2EAt+`"}]`+
				`,"comments":[{"author":"alice","text":"first comment","created_at":"`+importE2EAt+`"},{"author":"bob","text":"second comment","created_at":"2026-01-02T04:00:00Z"}]`),
		row("imp-related", "related work",
			`,"dependencies":[{"issue_id":"imp-related","depends_on_id":"imp-blocked","type":"related","created_at":"`+importE2EAt+`"}]`),
		fmt.Sprintf(`{"id":"imp-closed","title":"closed work","status":"closed","priority":3,"issue_type":"bug","created_at":%q,"updated_at":%q,"closed_at":%q}`,
			importE2EAt, importE2EAt, importE2EAt),
		`{"_type":"memory","key":"imp-memory","value":"remembered through import"}`,
	)
	ids := []string{"imp-blocker", "imp-blocked", "imp-related", "imp-closed"}

	// The dry run classifies every row as new and writes nothing: no row and
	// no memory.
	dry := parseImportE2EReport(t, "dry run", mustRun(t, bd, "import", file, "--dry-run", "--json"))
	if !dry.DryRun || dry.Created != len(ids) || dry.Updated != 0 || dry.Memories != 1 {
		t.Errorf("dry run report = %+v, want dry_run with %d created, 0 updated and 1 memory", dry, len(ids))
	}
	if got := importE2EShapes(t, bd, ids); len(got) != 0 {
		t.Fatalf("the dry run wrote %d issues: %v", len(got), got)
	}
	if _, ok := importE2EMemories(t, bd)["imp-memory"]; ok {
		t.Fatal("the dry run wrote the memory record")
	}

	// The import lands every row, edge, label, comment and the memory.
	first := parseImportE2EReport(t, "import", mustRun(t, bd, "import", file, "--json"))
	if first.Created != len(ids) || first.Updated != 0 || first.Memories != 1 {
		t.Errorf("import report = %+v, want %d created, 0 updated and 1 memory", first, len(ids))
	}
	want := map[string]importE2EShape{
		"imp-blocker": {Labels: []string{"imported", "lane:a"}},
		"imp-blocked": {Deps: []string{"imp-blocker:blocks"}, Comments: []string{"first comment", "second comment"}},
		"imp-related": {Deps: []string{"imp-blocked:related"}},
		"imp-closed":  {},
	}
	landed := importE2EShapes(t, bd, ids)
	if !reflect.DeepEqual(landed, want) {
		t.Errorf("the import landed\n  %+v\nwant\n  %+v", landed, want)
	}
	if got := importE2EMemories(t, bd)["imp-memory"]; got != "remembered through import" {
		t.Errorf("memory imp-memory = %q, want the imported value", got)
	}
	if out := mustRun(t, bd, "show", "imp-closed", "--json").stdout; !strings.Contains(out, `"status": "closed"`) && !strings.Contains(out, `"status":"closed"`) {
		t.Errorf("imp-closed did not land closed: %s", out)
	}

	// Re-running converges: no edge, label or comment is duplicated. Over HTTP
	// a row that ties the stored one is rewritten to the same values rather
	// than proved unchanged (ledger L-import-no-unchanged-fast-path), so the
	// re-run reports every row imported again, where a local re-run reports
	// them unchanged.
	again := parseImportE2EReport(t, "re-run", mustRun(t, bd, "import", file, "--json"))
	if again.Created != len(ids) || again.Updated != 0 || again.Unchanged != 0 {
		t.Errorf("re-run report = %+v, want all %d rows imported again and none reported unchanged", again, len(ids))
	}
	if got := importE2EShapes(t, bd, ids); !reflect.DeepEqual(got, landed) {
		t.Errorf("the re-run changed the graph:\n  got  %+v\n  want %+v", got, landed)
	}
}

// TestE2E_ImportOverHTTPCutsAtOneHundredRows imports a file larger than one
// request: every request carries at most 100 rows, so 150 rows land in two
// chunks, each reported as committed, and all 150 are stored.
func TestE2E_ImportOverHTTPCutsAtOneHundredRows(t *testing.T) {
	bd := connectE2EWorkspace(t, "importer")

	const n = 150
	lines := make([]string, 0, n)
	ids := make([]string, 0, n)
	for i := range n {
		id := fmt.Sprintf("imp-bulk-%03d", i)
		ids = append(ids, id)
		lines = append(lines, fmt.Sprintf(`{"id":%q,"title":"bulk %d","status":"open","priority":2,"issue_type":"task","created_at":%q,"updated_at":%q}`,
			id, i, importE2EAt, importE2EAt))
	}
	file := writeImportE2EFile(t, lines...)

	r := mustRun(t, bd, "import", file, "--json")
	if rep := parseImportE2EReport(t, "import", r); rep.Created != n {
		t.Errorf("import report = %+v, want %d created", rep, n)
	}
	for _, line := range []string{"bd import: 100/150 issues committed", "bd import: 150/150 issues committed"} {
		if !strings.Contains(r.stderr, line) {
			t.Errorf("stderr lacks %q; got:\n%s", line, r.stderr)
		}
	}
	if got := importE2EShapes(t, bd, ids); len(got) != n {
		t.Errorf("%d of %d rows are stored", len(got), n)
	}
}
