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

func TestRunExportRefusesAFileInTheOutputPath(t *testing.T) {
	useClassicExportStore(t, &failingExportRelationStore{fail: "none"})
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	exportOutput = filepath.Join(file, "sub", "out.jsonl")
	t.Cleanup(func() { exportOutput = "" })

	var err error
	stderr := captureStderr(t, func() { err = runExport(exportCmd, nil) })
	if err == nil || !strings.Contains(stderr, "failed to create output directory") {
		t.Fatalf("runExport err = %v, stderr = %q, want an output directory failure", err, stderr)
	}
	if data, readErr := os.ReadFile(file); readErr != nil || string(data) != "keep" {
		t.Fatalf("file in the path = %q (err %v), want it untouched", data, readErr)
	}
}

func TestRunExportKeepsExistingOutputDir(t *testing.T) {
	useClassicExportStore(t, &failingExportRelationStore{fail: "none"})
	dir := filepath.Join(t.TempDir(), "backup")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(dir, "older.jsonl")
	if err := os.WriteFile(sibling, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	exportOutput = filepath.Join(dir, "out.jsonl")
	t.Cleanup(func() { exportOutput = "" })

	var err error
	stderr := captureStderr(t, func() { err = runExport(exportCmd, nil) })
	if err != nil {
		t.Fatalf("runExport: %v; stderr:\n%s", err, stderr)
	}
	if info, statErr := os.Stat(dir); statErr != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("existing dir changed: info %v, err %v", info, statErr)
	}
	if data, readErr := os.ReadFile(sibling); readErr != nil || string(data) != "keep" {
		t.Fatalf("sibling = %q (err %v), want it untouched", data, readErr)
	}
	if _, statErr := os.Stat(exportOutput); statErr != nil {
		t.Fatalf("export file not written: %v", statErr)
	}
}

func TestRunExportOutputWithoutDirectory(t *testing.T) {
	useClassicExportStore(t, &failingExportRelationStore{fail: "none"})
	t.Chdir(t.TempDir())
	exportOutput = "out.jsonl"
	t.Cleanup(func() { exportOutput = "" })

	var err error
	stderr := captureStderr(t, func() { err = runExport(exportCmd, nil) })
	if err != nil {
		t.Fatalf("runExport: %v; stderr:\n%s", err, stderr)
	}
	if _, statErr := os.Stat("out.jsonl"); statErr != nil {
		t.Fatalf("export file not written: %v", statErr)
	}
}
