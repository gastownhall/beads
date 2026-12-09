package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunExportCreatesMissingOutputDirs pins GH#8709: the upgrade checklist
// backs up with `bd export --all -o .beads/backup/pre-migrate-<date>.jsonl`,
// and .beads/backup does not exist in a workspace without a git remote.
func TestRunExportCreatesMissingOutputDirs(t *testing.T) {
	useClassicExportStore(t, &failingExportRelationStore{fail: "none"})
	root := t.TempDir()
	exportOutput = filepath.Join(root, ".beads", "backup", "pre-migrate.jsonl")
	t.Cleanup(func() { exportOutput = "" })

	var err error
	stderr := captureStderr(t, func() { err = runExport(exportCmd, nil) })
	if err != nil {
		t.Fatalf("runExport: %v; stderr:\n%s", err, stderr)
	}
	data, readErr := os.ReadFile(exportOutput)
	if readErr != nil {
		t.Fatalf("export file not written: %v; stderr:\n%s", readErr, stderr)
	}
	if !strings.Contains(string(data), "bd-export1") {
		t.Fatalf("export file = %q, want the served issue", data)
	}
	if !strings.Contains(stderr, "Exported 1 issues to "+exportOutput) {
		t.Fatalf("stderr = %q, want the export summary", stderr)
	}
}

// TestRunExportFailureRemovesCreatedOutputDirs keeps a failed export from
// leaving behind the directories it created for its output file.
func TestRunExportFailureRemovesCreatedOutputDirs(t *testing.T) {
	useClassicExportStore(t, &failingExportRelationStore{fail: "labels"})
	root := t.TempDir()
	exportOutput = filepath.Join(root, "a", "b", "issues.jsonl")
	t.Cleanup(func() { exportOutput = "" })

	var err error
	_ = captureStderr(t, func() { err = runExport(exportCmd, nil) })
	if err == nil {
		t.Fatal("runExport err = nil, want failure")
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("root entries = %v (err %v), want the created dirs removed", entries, readErr)
	}
}

func TestMakeExportParentDirsKeepsExistingDirs(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "existing")
	if err := os.Mkdir(existing, 0o755); err != nil {
		t.Fatal(err)
	}

	remove, err := makeExportParentDirs(filepath.Join(existing, "new", "deeper", "out.jsonl"))
	if err != nil {
		t.Fatalf("makeExportParentDirs: %v", err)
	}
	if info, statErr := os.Stat(filepath.Join(existing, "new", "deeper")); statErr != nil || !info.IsDir() {
		t.Fatalf("parent dirs not created: %v", statErr)
	}
	remove()
	if _, statErr := os.Stat(filepath.Join(existing, "new")); !os.IsNotExist(statErr) {
		t.Fatalf("created dir not removed: stat err = %v", statErr)
	}
	if info, statErr := os.Stat(existing); statErr != nil || !info.IsDir() {
		t.Fatalf("pre-existing dir removed: %v", statErr)
	}

	remove, err = makeExportParentDirs(filepath.Join(existing, "out.jsonl"))
	if err != nil {
		t.Fatalf("makeExportParentDirs with existing parent: %v", err)
	}
	remove()
	if _, statErr := os.Stat(existing); statErr != nil {
		t.Fatalf("existing parent removed by a no-op cleanup: %v", statErr)
	}
}

func TestMakeExportParentDirsRefusesAFileInThePath(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := makeExportParentDirs(filepath.Join(file, "sub", "out.jsonl")); err == nil {
		t.Fatal("makeExportParentDirs under a regular file: err = nil, want failure")
	}
}
