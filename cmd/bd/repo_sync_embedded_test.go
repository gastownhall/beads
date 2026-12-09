//go:build cgo

package main

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// TestEmbeddedRepoSyncSkipsAnEdgeAcrossTwoReposHierarchy: repo b's issue
// b-kid1 is a grandchild of repo c's c-grand1 and also blocks on it. Repo b's
// own database never holds c-grand1, so it filed that edge as an unverified
// external ID and never hierarchy-checked it, and b's export carries it. Once
// both repos are hydrated here the edge would block an issue on its own
// ancestor, which the batch refuses (GH#8299). `bd repo sync` skips and
// reports that one edge and hydrates the rest of b, whichever repo it syncs
// first and on every later sync, instead of dropping the whole repository.
// Adapted from #8338's test of the same fix.
func TestEmbeddedRepoSyncSkipsAnEdgeAcrossTwoReposHierarchy(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)

	const stamps = `"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"`
	for _, tc := range []struct {
		name          string
		ancestorFirst bool
	}{
		{"ancestor repo first", true},
		{"dependent repo first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, beadsDir, _ := bdInit(t, bd, "--prefix", "a")
			repoC := writeRepoSyncExport(t,
				`{"id":"c-grand1","title":"Grand","status":"open","priority":2,"issue_type":"epic",`+stamps+`}`)
			repoB := writeRepoSyncExport(t,
				`{"id":"b-par1","title":"Parent","status":"open","priority":2,"issue_type":"task",`+stamps+
					`,"dependencies":[{"issue_id":"b-par1","depends_on_id":"c-grand1","type":"parent-child"}]}`,
				`{"id":"b-kid1","title":"Kid","status":"open","priority":2,"issue_type":"task",`+stamps+
					`,"dependencies":[{"issue_id":"b-kid1","depends_on_id":"b-par1","type":"parent-child"},`+
					`{"issue_id":"b-kid1","depends_on_id":"c-grand1","type":"blocks"}]}`,
				`{"id":"b-other1","title":"Other","status":"open","priority":2,"issue_type":"task",`+stamps+`}`)
			repos := []string{repoB, repoC}
			if tc.ancestorFirst {
				repos = []string{repoC, repoB}
			}
			for _, repo := range repos {
				bdRunSplit(t, bd, dir, "repo", "add", repo)
			}

			// The second sync re-reads b's changed export: with c already
			// hydrated, the edge is checked there whichever repo came first.
			for sync := 1; sync <= 2; sync++ {
				if sync == 2 {
					later := time.Now().Add(time.Hour)
					if err := os.Chtimes(filepath.Join(repoB, ".beads", "issues.jsonl"), later, later); err != nil {
						t.Fatalf("touch repo b's export: %v", err)
					}
				}
				_, stderr := bdRunSplit(t, bd, dir, "repo", "sync")
				if strings.Contains(stderr, "failed to import") {
					t.Fatalf("sync %d dropped a repository:\n%s", sync, stderr)
				}
				held := repoSyncIssueIDs(t, beadsDir)
				for _, id := range []string{"c-grand1", "b-par1", "b-kid1", "b-other1"} {
					if !held[id] {
						t.Errorf("sync %d: %s not hydrated\nstderr:\n%s", sync, id, stderr)
					}
				}
				refusalChecked := sync == 2 || tc.ancestorFirst
				if want := "skipped dependency b-kid1 -> c-grand1: b-kid1 cannot be blocked by its ancestor c-grand1"; refusalChecked && !strings.Contains(stderr, want) {
					t.Errorf("sync %d: stderr does not report the skipped edge (%q):\n%s", sync, want, stderr)
				}
			}

			// Both parent-child edges are stored. b-par1 -> c-grand1 is local
			// when c came first; when b came first it was filed external
			// before c-grand1 was here, and a re-add leaves a stored row where
			// it is.
			for _, edge := range [][2]string{{"b-par1", "c-grand1"}, {"b-kid1", "b-par1"}} {
				issueCol, found := repoSyncDepIssueColumn(t, beadsDir, edge[0], edge[1])
				if !found {
					t.Errorf("parent-child edge %s -> %s not stored", edge[0], edge[1])
					continue
				}
				wantLocal := edge[1] == "b-par1" || tc.ancestorFirst
				if wantLocal && issueCol.String != edge[1] {
					t.Errorf("parent-child edge %s -> %s: depends_on_issue_id = %v, want it local", edge[0], edge[1], issueCol)
				}
			}
			// The refused edge is never local: skipped when c came first, kept
			// external (where it gates nothing) when b's first sync stored it
			// before c-grand1 was here.
			if issueCol, _ := repoSyncDepIssueColumn(t, beadsDir, "b-kid1", "c-grand1"); issueCol.Valid {
				t.Errorf("blocking edge b-kid1 -> c-grand1 filed local onto b-kid1's own ancestor")
			}
		})
	}
}

// TestEmbeddedRepoSyncRecomputesTheDependentsOfABlockerItCloses: an issue
// here that depends on a hydrated issue of another prefix is blocked by it
// (GH#8299). When that issue closes in its own repository, the next `bd repo
// sync` writes it closed and recomputes what depends on it, as `bd close`
// does, so the dependent is ready again without `bd recompute-blocked`. A
// reopen there blocks it again on the sync after.
func TestEmbeddedRepoSyncRecomputesTheDependentsOfABlockerItCloses(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dir, beadsDir, _ := bdInit(t, bd, "--prefix", "a")

	const blocker = "c-blk1"
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	exportLine := func(status string, updated time.Time) string {
		stamp := updated.Format(time.RFC3339)
		closedAt := ""
		if status == "closed" {
			closedAt = `,"closed_at":"` + stamp + `"`
		}
		return `{"id":"` + blocker + `","title":"Blocker","status":"` + status + `","priority":2,"issue_type":"task",` +
			`"created_at":"` + created.Format(time.RFC3339) + `","updated_at":"` + stamp + `"` + closedAt + `}`
	}
	repoC := writeRepoSyncExport(t, exportLine("open", created))
	bdRunSplit(t, bd, dir, "repo", "add", repoC)
	bdRunSplit(t, bd, dir, "repo", "sync")

	dependent := bdCreate(t, bd, dir, "Dependent", "--type", "task")
	bdDepAdd(t, bd, dir, dependent.ID, blocker)
	if issueCol, found := repoSyncDepIssueColumn(t, beadsDir, dependent.ID, blocker); !found || issueCol.String != blocker {
		t.Fatalf("edge %s -> %s: depends_on_issue_id = %v (found %v), want the hydrated issue filed local", dependent.ID, blocker, issueCol, found)
	}

	resync := func(step int, status string) {
		t.Helper()
		export := filepath.Join(repoC, ".beads", "issues.jsonl")
		if err := os.WriteFile(export, []byte(exportLine(status, created.Add(time.Duration(step)*time.Hour))+"\n"), 0o600); err != nil {
			t.Fatalf("rewrite repo c's export: %v", err)
		}
		// A distinct mtime, so the sync's mtime cache does not skip it.
		later := time.Now().Add(time.Duration(step) * time.Hour)
		if err := os.Chtimes(export, later, later); err != nil {
			t.Fatalf("touch repo c's export: %v", err)
		}
		bdRunSplit(t, bd, dir, "repo", "sync")
	}
	assertReady := func(when string, want bool) {
		t.Helper()
		readyOut, _ := bdRunSplit(t, bd, dir, "ready", "--json", "--limit", "0")
		if got := strings.Contains(readyOut, `"`+dependent.ID+`"`); got != want {
			t.Errorf("%s: bd ready lists %s = %v, want %v\n%s", when, dependent.ID, got, want, readyOut)
		}
	}

	assertReady("blocker open", false)
	resync(1, "closed")
	assertReady("after the sync brought the blocker in closed", true)
	resync(2, "open")
	assertReady("after the sync brought the blocker in reopened", false)
}

// writeRepoSyncExport returns a new beads repository directory whose
// .beads/issues.jsonl holds lines, ready for `bd repo add`.
func writeRepoSyncExport(t *testing.T, lines ...string) string {
	t.Helper()
	repo := t.TempDir()
	beadsDir := filepath.Join(repo, ".beads")
	if err := os.MkdirAll(beadsDir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", beadsDir, err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "issues.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write export: %v", err)
	}
	return repo
}

// openRepoSyncSQL opens the embedded store of the workspace at beadsDir. The
// returned func closes it, so the next bd command can open it.
func openRepoSyncSQL(t *testing.T, beadsDir string) (*sql.DB, func()) {
	t.Helper()
	cfg, _ := configfile.Load(beadsDir)
	database := ""
	if cfg != nil {
		database = cfg.GetDoltDatabase()
	}
	db, cleanup, err := embeddeddolt.OpenSQL(t.Context(), filepath.Join(beadsDir, "embeddeddolt"), database, "main")
	if err != nil {
		t.Fatalf("OpenSQL: %v", err)
	}
	return db, func() {
		if err := cleanup(); err != nil {
			t.Errorf("close the embedded store: %v", err)
		}
	}
}

// repoSyncIssueIDs reads the id of every issues row of the embedded store.
func repoSyncIssueIDs(t *testing.T, beadsDir string) map[string]bool {
	t.Helper()
	db, cleanup := openRepoSyncSQL(t, beadsDir)
	defer cleanup()
	rows, err := db.QueryContext(t.Context(), "SELECT id FROM issues")
	if err != nil {
		t.Fatalf("read issues: %v", err)
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan issue id: %v", err)
		}
		ids[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read issues: %v", err)
	}
	return ids
}

// repoSyncDepIssueColumn reads the local issue column of the dependencies row
// from source to target, whichever column holds the target, and whether the
// row exists.
func repoSyncDepIssueColumn(t *testing.T, beadsDir, source, target string) (issueCol sql.NullString, found bool) {
	t.Helper()
	db, cleanup := openRepoSyncSQL(t, beadsDir)
	defer cleanup()
	err := db.QueryRowContext(t.Context(),
		"SELECT depends_on_issue_id FROM dependencies"+
			" WHERE issue_id = ? AND COALESCE(depends_on_issue_id, depends_on_wisp_id, depends_on_external) = ?",
		source, target).Scan(&issueCol)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return issueCol, false
	case err != nil:
		t.Fatalf("read dependencies row %s -> %s: %v", source, target, err)
	}
	return issueCol, true
}
