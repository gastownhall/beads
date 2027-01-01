//go:build cgo

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/types"
)

// bdImport runs "bd import" with extra args. Returns combined output.
// bd import writes status lines like "Imported N issues" to stderr
// (see cmd/bd/import.go), so callers grepping for those need both streams.
func bdImport(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"import"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd import %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String() + stderr.String()
}

// writeJSONLFile writes issues as JSONL to the given path.
func writeJSONLFile(t *testing.T, path string, issues []types.Issue) {
	t.Helper()
	var lines []string
	for _, issue := range issues {
		b, err := json.Marshal(issue)
		if err != nil {
			t.Fatalf("marshal issue: %v", err)
		}
		lines = append(lines, string(b))
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatalf("write JSONL: %v", err)
	}
}

// TestEmbeddedImportFromSources was split from TestEmbeddedImport (originally
// ~239s, measured under --config=embedded) into 2 top-level tests over
// disjoint subtest groups, for CI shard balance (see
// scripts/ci/embedded_cmd_test_durations.json and engdocs/TESTING.md). Every original
// subtest is preserved exactly once.
func TestEmbeddedImportFromSources(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt import tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)

	t.Run("from_explicit_file", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "imfile")

		// Create a JSONL file with test issues
		jsonlPath := filepath.Join(t.TempDir(), "import.jsonl")
		now := time.Now().UTC()
		writeJSONLFile(t, jsonlPath, []types.Issue{
			{ID: "imfile-aaa", Title: "Import A", Status: types.StatusOpen, IssueType: types.TypeTask, CreatedAt: now, UpdatedAt: now},
			{ID: "imfile-bbb", Title: "Import B", Status: types.StatusOpen, IssueType: types.TypeBug, CreatedAt: now, UpdatedAt: now},
		})

		out := bdImport(t, bd, dir, jsonlPath)
		if !strings.Contains(out, "Imported 2 issues") {
			t.Errorf("expected 'Imported 2 issues', got: %s", out)
		}
	})

	t.Run("from_default_path", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "imdef")

		// Write issues to the default .beads/issues.jsonl location
		jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
		now := time.Now().UTC()
		writeJSONLFile(t, jsonlPath, []types.Issue{
			{ID: "imdef-xxx", Title: "Default Path Issue", Status: types.StatusOpen, IssueType: types.TypeTask, CreatedAt: now, UpdatedAt: now},
		})

		out := bdImport(t, bd, dir)
		if !strings.Contains(out, "Imported 1 issue") {
			t.Errorf("expected 'Imported 1 issue', got: %s", out)
		}
	})

	t.Run("from_configured_import_path", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "imcfg")

		cmd := exec.Command(bd, "config", "set", "import.path", "beads.jsonl")
		cmd.Dir = dir
		cmd.Env = bdEnv(dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bd config set import.path failed: %v\n%s", err, out)
		}

		jsonlPath := filepath.Join(dir, ".beads", "beads.jsonl")
		now := time.Now().UTC()
		writeJSONLFile(t, jsonlPath, []types.Issue{
			{ID: "imcfg-xxx", Title: "Configured Import Path Issue", Status: types.StatusOpen, IssueType: types.TypeTask, CreatedAt: now, UpdatedAt: now},
		})

		out := bdImport(t, bd, dir)
		if !strings.Contains(out, "Imported 1 issue") {
			t.Errorf("expected 'Imported 1 issue', got: %s", out)
		}
	})

	t.Run("dry_run", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "imdry")

		jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
		now := time.Now().UTC()
		writeJSONLFile(t, jsonlPath, []types.Issue{
			{ID: "imdry-qqq", Title: "Dry Run Issue", Status: types.StatusOpen, IssueType: types.TypeTask, CreatedAt: now, UpdatedAt: now},
		})

		out := bdImport(t, bd, dir, "--dry-run")
		if !strings.Contains(out, "Would import") {
			t.Errorf("expected 'Would import' in dry-run output, got: %s", out)
		}

		// Verify issue was NOT actually created
		cmd := exec.Command(bd, "show", "imdry-qqq", "--json")
		cmd.Dir = dir
		cmd.Env = bdEnv(dir)
		if showOut, err := cmd.CombinedOutput(); err == nil {
			t.Errorf("issue should not exist after dry-run, but show succeeded: %s", showOut)
		}
	})

	t.Run("with_memories", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "immem")

		// Create a JSONL file with an issue and a memory record
		jsonlPath := filepath.Join(t.TempDir(), "import-memories.jsonl")
		now := time.Now().UTC()
		issue := types.Issue{
			ID: "immem-aaa", Title: "Memory Test Issue",
			Status: types.StatusOpen, IssueType: types.TypeTask,
			CreatedAt: now, UpdatedAt: now,
		}
		issueLine, _ := json.Marshal(issue)
		memoryLine, _ := json.Marshal(map[string]string{
			"_type": "memory",
			"key":   "test-key",
			"value": "test-value",
		})
		content := string(issueLine) + "\n" + string(memoryLine) + "\n"
		if err := os.WriteFile(jsonlPath, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}

		out := bdImport(t, bd, dir, jsonlPath)
		if !strings.Contains(out, "1 issue") {
			t.Errorf("expected '1 issue' in output, got: %s", out)
		}
		if !strings.Contains(out, "1 memor") {
			t.Errorf("expected '1 memor' in output, got: %s", out)
		}
	})
}

func TestEmbeddedImportUpsertAndPrefixSync(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt import tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)

	t.Run("empty_file", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "imemp")

		jsonlPath := filepath.Join(t.TempDir(), "empty.jsonl")
		if err := os.WriteFile(jsonlPath, []byte{}, 0644); err != nil {
			t.Fatal(err)
		}

		out := bdImport(t, bd, dir, jsonlPath)
		if !strings.Contains(out, "Empty file") {
			t.Errorf("expected 'Empty file' message, got: %s", out)
		}
	})

	t.Run("upsert_existing", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "imups")

		// Create an issue via bd create
		id := bdCreateSilent(t, bd, dir, "Original Title")

		// Import with updated title for the same ID. UpdatedAt must be
		// strictly newer than the created row's second-granularity
		// updated_at: equal-timestamp rows keep the local row (bd-hj85c).
		jsonlPath := filepath.Join(t.TempDir(), "upsert.jsonl")
		now := time.Now().UTC().Add(time.Hour)
		writeJSONLFile(t, jsonlPath, []types.Issue{
			{ID: id, Title: "Updated Title", Status: types.StatusOpen, IssueType: types.TypeTask, CreatedAt: now, UpdatedAt: now},
		})

		bdImport(t, bd, dir, jsonlPath)

		// Verify the title was updated
		showCmd := exec.Command(bd, "show", id, "--json")
		showCmd.Dir = dir
		showCmd.Env = bdEnv(dir)
		stdout, stderr, err := runCommandBuffers(t, showCmd)
		if err != nil {
			t.Fatalf("bd show %s failed: %v\nstdout:\n%s\nstderr:\n%s", id, err, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "Updated Title") {
			t.Errorf("expected 'Updated Title' after upsert, got: %s", stdout.String())
		}
	})

	t.Run("prefix_sync", func(t *testing.T) {
		// Simulate a stale DB: init with --prefix bd (DB has issue_prefix=bd),
		// then overwrite config.yaml with issue-prefix: be. bd import must sync
		// the DB to match config.yaml (be-llaf).
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "bd")

		if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("issue-prefix: be\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		jsonlPath := filepath.Join(t.TempDir(), "prefix-sync.jsonl")
		now := time.Now().UTC()
		writeJSONLFile(t, jsonlPath, []types.Issue{
			{ID: "bd-sync1", Title: "Prefix Sync Issue", Status: types.StatusOpen, IssueType: types.TypeTask, CreatedAt: now, UpdatedAt: now},
		})

		bdImport(t, bd, dir, jsonlPath)

		if val := readBack(t, beadsDir, "bd", "issue_prefix", false); val != "be" {
			t.Errorf("issue_prefix after import: got %q, want %q", val, "be")
		}
	})

	t.Run("prefix_sync_no_config_key", func(t *testing.T) {
		// config.yaml with no issue-prefix key must not touch the DB's
		// issue_prefix; the sync block only fires when yamlPrefix != "" (be-llaf).
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "bd")

		if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("export:\n  auto: false\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		jsonlPath := filepath.Join(t.TempDir(), "prefix-sync-no-key.jsonl")
		now := time.Now().UTC()
		writeJSONLFile(t, jsonlPath, []types.Issue{
			{ID: "bd-nokey1", Title: "No Prefix Key Issue", Status: types.StatusOpen, IssueType: types.TypeTask, CreatedAt: now, UpdatedAt: now},
		})

		bdImport(t, bd, dir, jsonlPath)

		if val := readBack(t, beadsDir, "bd", "issue_prefix", false); val != "bd" {
			t.Errorf("issue_prefix after import: got %q, want %q", val, "bd")
		}
	})
}

func TestEmbeddedImportConcurrent(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt import tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "imconc")

	const numWorkers = 5

	type result struct {
		worker int
		out    string
		err    error
	}

	results := make([]result, numWorkers)
	var wg sync.WaitGroup
	wg.Add(numWorkers)

	for w := 0; w < numWorkers; w++ {
		go func(worker int) {
			defer wg.Done()
			// Each worker imports its own JSONL file with unique IDs
			jsonlPath := filepath.Join(t.TempDir(), fmt.Sprintf("import-%d.jsonl", worker))
			now := time.Now().UTC()
			var issues []types.Issue
			for i := 0; i < 3; i++ {
				issues = append(issues, types.Issue{
					ID:        fmt.Sprintf("imconc-w%d-%d", worker, i),
					Title:     fmt.Sprintf("Worker %d Issue %d", worker, i),
					Status:    types.StatusOpen,
					IssueType: types.TypeTask,
					CreatedAt: now,
					UpdatedAt: now,
				})
			}
			var lines []string
			for _, issue := range issues {
				b, _ := json.Marshal(issue)
				lines = append(lines, string(b))
			}
			_ = os.WriteFile(jsonlPath, []byte(strings.Join(lines, "\n")+"\n"), 0644)

			cmd := exec.Command(bd, "import", jsonlPath)
			cmd.Dir = dir
			cmd.Env = bdEnv(dir)
			out, err := cmd.CombinedOutput()
			results[worker] = result{worker: worker, out: string(out), err: err}
		}(w)
	}
	wg.Wait()

	successes := 0
	for _, r := range results {
		if strings.Contains(r.out, "panic") {
			t.Errorf("worker %d panicked:\n%s", r.worker, r.out)
		}
		if r.err == nil {
			successes++
		} else if strings.Contains(r.out, "one writer at a time") ||
			strings.Contains(r.out, "nothing to commit") {
			// Expected concurrent contention errors
		} else {
			t.Errorf("worker %d failed with unexpected error: %v\n%s", r.worker, r.err, r.out)
		}
	}
	if successes < 1 {
		t.Errorf("expected at least 1 successful import, got %d", successes)
	}
	t.Logf("%d/%d import workers succeeded", successes, numWorkers)
}

// importSchedulingState is the slice of an issue the GH#8891 steps compare.
type importSchedulingState struct {
	DueAt, DeferUntil, SpecID string
	Pinned                    bool
	SourceSystem              string
}

func schedulingStateOf(issue types.Issue) importSchedulingState {
	stamp := func(v *time.Time) string {
		if v == nil {
			return ""
		}
		return v.UTC().Format(time.RFC3339Nano)
	}
	return importSchedulingState{
		DueAt: stamp(issue.DueAt), DeferUntil: stamp(issue.DeferUntil),
		SpecID: issue.SpecID, Pinned: issue.Pinned, SourceSystem: issue.SourceSystem,
	}
}

// checkImportSchedulingFields drives one issue through newer, equal, older,
// clearing, keyless and fractional-second rows and a real export (GH#8891).
// The direct and proxied tests share it so the two modes are held to the same
// rows and the same report. run runs bd with args and returns stdout;
// storedHash reads the issue's content_hash column, which no command prints.
//
// Rows come in two shapes: apply writes what bd 1.5.1 and earlier export, where
// an empty field has no key, and applyExplicit what this bd exports, where
// all four keys are always there.
func checkImportSchedulingFields(t *testing.T, id string, run func(args ...string) []byte, storedHash func() string) {
	t.Helper()
	show := func() types.Issue {
		t.Helper()
		var shown []types.Issue
		if err := json.Unmarshal(run("show", id, "--json"), &shown); err != nil || len(shown) != 1 {
			t.Fatalf("unmarshal bd show %s: %v (%d issues)", id, err, len(shown))
		}
		return shown[0]
	}
	// Every row below is in the past, so the real bd update at the end is newer.
	t0 := time.Now().UTC().Truncate(time.Second).Add(-24 * time.Hour)
	day := func(d int) *time.Time {
		v := time.Date(2027, 3, d, 0, 0, 0, 0, time.UTC)
		return &v
	}

	type report struct {
		Updated         int            `json:"updated"`
		UpdatedIssues   []ImportChange `json:"updated_issues"`
		TieKeptLocalIDs []string       `json:"tie_kept_local_ids"`
		StaleSkippedIDs []string       `json:"stale_skipped_ids"`
	}
	importLine := func(line []byte, flags ...string) report {
		t.Helper()
		path := filepath.Join(t.TempDir(), "row.jsonl")
		if err := os.WriteFile(path, append(line, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		out := run(append(append([]string{"import", "--json"}, flags...), path)...)
		var got report
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("unmarshal import report: %v\n%s", err, out)
		}
		return got
	}
	marshal := func(v any) []byte {
		t.Helper()
		line, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return line
	}
	apply := func(row types.Issue, flags ...string) report {
		t.Helper()
		return importLine(marshal(row), flags...)
	}
	applyExplicit := func(row types.Issue, flags ...string) report {
		t.Helper()
		return importLine(marshal(exportIssueRecord{RecordType: "issue", IssueWithCounts: &types.IssueWithCounts{Issue: &row}}), flags...)
	}
	expect := func(step string, want importSchedulingState) {
		t.Helper()
		if got := schedulingStateOf(show()); got != want {
			t.Errorf("%s: stored = %+v, want %+v", step, got, want)
		}
	}
	expectChanges := func(step string, got report, want string) {
		t.Helper()
		if got.Updated != 1 || len(got.UpdatedIssues) != 1 || got.UpdatedIssues[0].ID != id || got.UpdatedIssues[0].Changes != want {
			t.Errorf("%s: updated = %d, updated_issues = %+v, want one %q change for %s", step, got.Updated, got.UpdatedIssues, want, id)
		}
	}

	expectNoChange := func(step string, got report) {
		t.Helper()
		if got.Updated != 0 || len(got.UpdatedIssues) != 0 || len(got.TieKeptLocalIDs) != 0 || len(got.StaleSkippedIDs) != 0 {
			t.Errorf("%s: report = %+v, want no update, tie or stale skip", step, got)
		}
	}
	expectTie := func(step string, got report) {
		t.Helper()
		if got.Updated != 0 || len(got.UpdatedIssues) != 0 || len(got.TieKeptLocalIDs) != 1 || got.TieKeptLocalIDs[0] != id {
			t.Errorf("%s: report = %+v, want only %s kept local", step, got, id)
		}
	}

	row := types.Issue{
		ID: id, Title: "scheduling fields", Status: types.StatusOpen, IssueType: types.TypeTask,
		CreatedBy: "creator@example.com", Owner: "owner@example.com", CreatedAt: t0, UpdatedAt: t0,
		DueAt: day(1), DeferUntil: day(2), SpecID: "spec-a", SourceSystem: "sys-a",
	}
	apply(row)
	seeded := schedulingStateOf(row)
	expect("seed", seeded)

	row.DueAt, row.UpdatedAt = day(10), t0.Add(time.Hour)
	preview := apply(row, "--dry-run")
	expectChanges("dry run of newer due_at only", preview, "due_at")
	expect("dry run writes nothing", seeded)
	expectChanges("newer due_at only", apply(row), "due_at")
	dueOnly := schedulingStateOf(row)
	expect("newer due_at only", dueOnly)

	tied := row
	tied.DueAt = day(11)
	expectTie("equal timestamp, due_at only", apply(tied))
	expect("equal timestamp, due_at only", dueOnly)

	// source_system differs from the stored "sys-a" in every row from here on
	// and must never be written or reported.
	other := row
	other.DueAt, other.DeferUntil, other.SpecID, other.SourceSystem = day(20), day(21), "spec-b", "sys-b"
	expectTie("equal timestamp", apply(other))
	expect("equal timestamp", dueOnly)

	other.Pinned = true
	older := other
	older.UpdatedAt = t0
	stale := apply(older)
	if stale.Updated != 0 || len(stale.StaleSkippedIDs) != 1 || stale.StaleSkippedIDs[0] != id {
		t.Errorf("older row: report = %+v, want %s stale-skipped", stale, id)
	}
	expect("older row", dueOnly)

	other.UpdatedAt = t0.Add(2 * time.Hour)
	const all = "due_at, defer_until, spec_id, pinned"
	expectChanges("newer all fields", apply(other), all)
	allWritten := schedulingStateOf(other)
	allWritten.SourceSystem = "sys-a"
	expect("newer all fields", allWritten)

	cleared := other
	cleared.DueAt, cleared.DeferUntil, cleared.SpecID, cleared.Pinned, cleared.SourceSystem = nil, nil, "", false, ""
	cleared.CreatedBy, cleared.CreatedAt = "someone-else@example.com", t0.Add(-time.Hour)
	cleared.UpdatedAt = t0.Add(3 * time.Hour)
	expectNoChange("newer row without the keys", apply(cleared))
	expect("newer row without the keys", allWritten)
	cleared.UpdatedAt = t0.Add(3*time.Hour + time.Minute)
	expectChanges("dry run of newer clearing row", applyExplicit(cleared, "--dry-run"), all)
	expect("dry run of newer clearing row writes nothing", allWritten)
	expectChanges("newer clearing row", applyExplicit(cleared), all)
	empty := importSchedulingState{SourceSystem: "sys-a"}
	expect("newer clearing row", empty)

	// Fractions, against real storage: due_at and defer_until are stored as the
	// nearest second, half up, and the report follows what was stored.
	due, until := *day(10), *day(2)
	frac := cleared
	hour := 4
	step := func(name string, dueOffset, untilOffset time.Duration, wantChanges string, wantDue, wantUntil time.Duration) {
		t.Helper()
		d, u := due.Add(dueOffset), until.Add(untilOffset)
		frac.DueAt, frac.DeferUntil, frac.UpdatedAt = &d, &u, t0.Add(time.Duration(hour)*time.Hour)
		hour++
		got := apply(frac)
		if wantChanges == "" {
			expectNoChange(name, got)
		} else {
			expectChanges(name, got, wantChanges)
		}
		storedDue, storedUntil := due.Add(wantDue), until.Add(wantUntil)
		expect(name, schedulingStateOf(types.Issue{DueAt: &storedDue, DeferUntil: &storedUntil, SourceSystem: "sys-a"}))
	}
	const ms = time.Millisecond
	step("whole seconds", 0, 0, "due_at, defer_until", 0, 0)
	step("+.400 stores the same second", 400*ms, 400*ms, "", 0, 0)
	step("due_at +.600 stores the next second", 600*ms, 0, "due_at", time.Second, 0)
	expectNoChange("re-import of the .600 row", apply(frac))
	step("due_at +.400 stores the previous second", 400*ms, 0, "due_at", 0, 0)
	step("defer_until +.600 stores the next second", 0, 600*ms, "defer_until", 0, time.Second)
	step("defer_until +.400 stores the previous second", 0, 400*ms, "defer_until", 0, 0)
	step("+.500 rounds up", 500*ms, 500*ms, "due_at, defer_until", time.Second, time.Second)

	stored := schedulingStateOf(show())
	tiedFraction := frac
	nudged := due.Add(1600 * ms)
	tiedFraction.DueAt = &nudged
	expectTie("equal timestamp, fractional due_at", apply(tiedFraction))
	expect("equal timestamp, fractional due_at", stored)

	// --allow-stale writes an older row, clears only the keys it carries and
	// still keeps source_system. It skips classification, so only its dry run
	// names fields.
	restore := cleared
	restore.UpdatedAt = t0
	expectChanges("dry run of --allow-stale", applyExplicit(restore, "--allow-stale", "--dry-run"), "due_at, defer_until")
	expect("dry run of --allow-stale writes nothing", stored)
	apply(restore, "--allow-stale")
	expect("--allow-stale older row without the keys", stored)
	applyExplicit(restore, "--allow-stale")
	expect("--allow-stale older clearing row", empty)

	// A store cannot tell a value an older bd dropped from one cleared on
	// purpose, so a row with the stored updated_at changes nothing: not a value,
	// not updated_at, not content_hash. The dry run, the import and a repeat all
	// report the row as kept local and none reports an update.
	tieKeepsLocal := func(step string, send func(types.Issue, ...string) report, tied types.Issue) {
		t.Helper()
		before, hash := show(), storedHash()
		expectTie(step+", dry run", send(tied, "--dry-run"))
		expectTie(step, send(tied))
		expectTie(step+", repeated", send(tied))
		after := show()
		if got, want := schedulingStateOf(after), schedulingStateOf(before); got != want {
			t.Errorf("%s: stored = %+v, want the local %+v", step, got, want)
		}
		if after.Title != before.Title || after.Notes != before.Notes || !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Errorf("%s: title %q, notes %q, updated_at %s; want %q, %q, %s", step,
				after.Title, after.Notes, after.UpdatedAt, before.Title, before.Notes, before.UpdatedAt)
		}
		if got := storedHash(); got != hash {
			t.Errorf("%s: content_hash = %s, want the unchanged %s", step, got, hash)
		}
	}
	owner := restore
	owner.DueAt, owner.DeferUntil, owner.SpecID, owner.Pinned = day(5), day(6), "spec-owner", true
	owner.Notes, owner.UpdatedAt = "local notes", t0.Add(time.Hour)
	owned := schedulingStateOf(owner)
	owned.SourceSystem = "sys-a"
	applyExplicit(owner)
	expect("newer row sets all four", owned)
	unset := owner
	unset.DueAt, unset.DeferUntil, unset.SpecID, unset.Pinned = nil, nil, "", false
	expectNoChange("tie without the keys", apply(unset))
	tieKeepsLocal("tie with explicit empty values", applyExplicit, unset)

	// The clear and the unpin are deliberate; the older values come back at the
	// same second, as an older and as a current bd would export them.
	unset.UpdatedAt = t0.Add(2 * time.Hour)
	expectChanges("newer row clears all four", applyExplicit(unset), all)
	expect("newer row clears all four", empty)
	returned := owner
	returned.UpdatedAt = unset.UpdatedAt
	tieKeepsLocal("tie with the cleared values", apply, returned)
	returned.Title, returned.Notes = "edited elsewhere", ""
	tieKeepsLocal("tie with the cleared values and other edits", applyExplicit, returned)
	expect("ties after the clear", empty)

	owner.UpdatedAt = t0.Add(3 * time.Hour)
	expectChanges("newer row sets all four again", applyExplicit(owner), all)
	expect("newer row sets all four again", owned)

	// Real exports carry the clear: every line has the four keys, and importing
	// the later one over the values it cleared clears them.
	exported := func() []byte {
		t.Helper()
		for _, line := range strings.Split(string(run("export")), "\n") {
			var rec map[string]json.RawMessage
			if json.Unmarshal([]byte(line), &rec) != nil || string(rec["id"]) != `"`+id+`"` {
				continue
			}
			for _, key := range []string{"due_at", "defer_until", "spec_id", "pinned"} {
				if _, ok := rec[key]; !ok {
					t.Errorf("bd export line has no %s key: %s", key, line)
				}
			}
			return []byte(line)
		}
		t.Fatalf("bd export has no line for %s", id)
		return nil
	}
	before := exported()
	run("update", id, "--due", "", "--spec-id", "")
	after := exported()
	bothCleared := owned
	bothCleared.DueAt, bothCleared.SpecID = "", ""
	expect("bd update cleared due_at and spec_id", bothCleared)
	returned = owner
	returned.UpdatedAt = show().UpdatedAt
	tieKeepsLocal("tie with the values bd update cleared", apply, returned)
	importLine(before, "--allow-stale")
	expect("--allow-stale restores the earlier export", owned)
	expectChanges("import of the export that cleared them", importLine(after), "due_at, spec_id")
	expect("import of the export that cleared them", bothCleared)

	// The recovery the changelog gives for a store that lost the values and was
	// edited since: bd update for three of them, then the issue's own exported
	// line with the pin and a newer updated_at. Later edits survive both.
	ownLine := func(changes map[string]any) []byte {
		t.Helper()
		var rec map[string]any
		if err := json.Unmarshal(exported(), &rec); err != nil {
			t.Fatal(err)
		}
		for key, value := range changes {
			rec[key] = value
		}
		rec["updated_at"] = show().UpdatedAt.Add(time.Second).Format(time.RFC3339)
		return marshal(rec)
	}
	importLine(ownLine(map[string]any{"due_at": nil, "defer_until": nil, "spec_id": "", "pinned": false}))
	expect("store that lost all four", empty)
	run("update", id, "--title", "edited after the loss")
	run("update", id, "--due", owner.DueAt.Format(time.RFC3339), "--defer", owner.DeferUntil.Format(time.RFC3339),
		"--status", "open", "--spec-id", owner.SpecID)
	expectChanges("pin restored from the issue's own line", importLine(ownLine(map[string]any{"pinned": true})), "pinned")
	expect("recovered", owned)
	if got := show(); got.Title != "edited after the loss" || got.Notes != owner.Notes || got.Status != types.StatusOpen {
		t.Errorf("recovered: title %q, notes %q, status %s; want the later edit, %q and open", got.Title, got.Notes, got.Status, owner.Notes)
	}

	// The creation record is not the import's to rewrite.
	if got := show(); got.CreatedBy != "creator@example.com" || !got.CreatedAt.Equal(t0) {
		t.Errorf("creation record = %q at %s, want creator@example.com at %s", got.CreatedBy, got.CreatedAt, t0)
	}
}

func TestEmbeddedImportRewritesSchedulingFields(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt import tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "imsch")
	const id = "imsch-1"

	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command(bd, args...)
		cmd.Dir = dir
		cmd.Env = bdEnv(dir)
		stdout, stderr, err := runCommandBuffers(t, cmd)
		if err != nil {
			t.Fatalf("bd %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
		}
		return stdout.Bytes()
	}

	// Read in-process between commands, when no bd process holds the store.
	storedHash := func() string {
		t.Helper()
		db, cleanup, err := embeddeddolt.OpenSQL(t.Context(), filepath.Join(dir, ".beads", "embeddeddolt"), "imsch", "main")
		if err != nil {
			t.Fatalf("OpenSQL: %v", err)
		}
		defer cleanup()
		var hash string
		if err := db.QueryRowContext(t.Context(), "SELECT content_hash FROM issues WHERE id = ?", id).Scan(&hash); err != nil {
			t.Fatalf("read content_hash: %v", err)
		}
		return hash
	}

	checkImportSchedulingFields(t, id, run, storedHash)
}

// GH#8891: only an import rewrites the scheduling fields. `bd repo sync` writes
// through the same batch upsert with no stale guard, so it must keep the defer,
// due date, spec and pin set on a hydrated issue, while still refreshing the
// columns it always has.
func TestEmbeddedRepoSyncKeepsSchedulingFields(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt import tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "hyd")
	source := t.TempDir()
	sourceJSONL := filepath.Join(source, ".beads", "issues.jsonl")
	if err := os.MkdirAll(filepath.Dir(sourceJSONL), 0o750); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command(bd, args...)
		cmd.Dir = dir
		cmd.Env = bdEnv(dir)
		stdout, stderr, err := runCommandBuffers(t, cmd)
		if err != nil {
			t.Fatalf("bd %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
		}
		return stdout.Bytes()
	}
	show := func(id string) types.Issue {
		t.Helper()
		var shown []types.Issue
		if err := json.Unmarshal(run("show", id, "--json"), &shown); err != nil || len(shown) != 1 {
			t.Fatalf("unmarshal bd show %s: %v (%d issues)", id, err, len(shown))
		}
		return shown[0]
	}

	t0 := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	row := types.Issue{ID: "src-1", Title: "hydrated", Status: types.StatusOpen, IssueType: types.TypeTask, CreatedAt: t0, UpdatedAt: t0}
	writeJSONLFile(t, sourceJSONL, []types.Issue{row})
	run("repo", "add", source)
	run("repo", "sync")

	run("update", row.ID, "--defer", "2027-06-01", "--due", "2027-07-01", "--spec-id", "local-spec")
	// bd update has no pin flag; a strictly newer import row sets the column.
	pin := show(row.ID)
	pin.Pinned, pin.UpdatedAt = true, time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	pinPath := filepath.Join(t.TempDir(), "pin.jsonl")
	writeJSONLFile(t, pinPath, []types.Issue{pin})
	run("import", pinPath)
	local := schedulingStateOf(show(row.ID))
	if local.DueAt == "" || local.DeferUntil == "" || local.SpecID != "local-spec" || !local.Pinned {
		t.Fatalf("local state before sync = %+v, want all four set", local)
	}

	sourceDue := time.Date(2027, 9, 1, 0, 0, 0, 0, time.UTC)
	for _, step := range []struct {
		title  string
		due    *time.Time
		specID string
	}{
		{title: "source without the fields"},
		{title: "source with its own values", due: &sourceDue, specID: "source-spec"},
	} {
		row.Title, row.DueAt, row.DeferUntil, row.SpecID = step.title, step.due, step.due, step.specID
		writeJSONLFile(t, sourceJSONL, []types.Issue{row})
		// The sync skips a source whose mtime it has already read.
		mtime := time.Now().Add(time.Duration(len(step.title)) * time.Second)
		if err := os.Chtimes(sourceJSONL, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		run("repo", "sync")

		got := show(row.ID)
		if got.Title != step.title {
			t.Fatalf("title after sync = %q, want %q (the sync did not apply)", got.Title, step.title)
		}
		if state := schedulingStateOf(got); state != local {
			t.Errorf("%s: stored = %+v, want the local %+v", step.title, state, local)
		}
	}
}
