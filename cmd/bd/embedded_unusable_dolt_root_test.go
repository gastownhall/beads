//go:build cgo

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// GH#8819: in embedded mode, a HOME that Dolt cannot use for its global
// configuration (missing and uncreatable, here because its parent is a
// regular file) with DOLT_ROOT_PATH unset made every command on a healthy
// store fail with "Error 1049: database not found". These tests pin the
// refusal that names HOME instead, and that the store is left unharmed.

// unusableRootWorkspace is an embedded workspace holding one issue, created
// under a usable HOME, plus a HOME path Dolt cannot use.
type unusableRootWorkspace struct {
	bd      string
	dir     string
	issueID string
	badHome string
}

func newUnusableRootWorkspace(t *testing.T, prefix string) unusableRootWorkspace {
	t.Helper()
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", prefix)
	issue := bdCreate(t, bd, dir, "probe row")
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return unusableRootWorkspace{bd: bd, dir: dir, issueID: issue.ID, badHome: filepath.Join(blocker, "home")}
}

// doltRootEnv is bdEnv(dir) with HOME set to home, DOLT_ROOT_PATH set to
// doltRoot (removed when empty), and the variables that could otherwise
// create or stand in for HOME removed. Metrics stay disabled (bdEnv), so
// the metrics bootstrap cannot create HOME and hide the bug.
func doltRootEnv(dir, home, doltRoot string) []string {
	env := bdEnv(dir)
	for _, name := range []string{"HOME", "DOLT_ROOT_PATH", "XDG_CONFIG_HOME", "DO_NOT_TRACK"} {
		env = envWithout(env, name)
	}
	env = append(env, "HOME="+home, "DO_NOT_TRACK=1")
	if doltRoot != "" {
		env = append(env, "DOLT_ROOT_PATH="+doltRoot)
	}
	return env
}

type doltRootRunResult struct {
	stdout, stderr string
	code           int
}

func (r doltRootRunResult) combined() string { return r.stdout + r.stderr }

func runBDUnderDoltRoot(t *testing.T, bd, dir string, env []string, args ...string) doltRootRunResult {
	t.Helper()
	cmd := exec.Command(bd, args...)
	cmd.Dir = dir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := doltRootRunResult{stdout: stdout.String(), stderr: stderr.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.code = ee.ExitCode()
	default:
		t.Fatalf("bd %s did not run: %v", strings.Join(args, " "), err)
	}
	return res
}

// requireNamesUnusableHome fails unless res failed with a message naming HOME
// and home, and none of the misleading "missing database" phrasing.
func requireNamesUnusableHome(t *testing.T, label string, res doltRootRunResult, home string, forbidden ...string) {
	t.Helper()
	if res.code == 0 {
		t.Fatalf("%s: exit 0 under an unusable HOME, want a refusal\n%s", label, res.combined())
	}
	out := res.combined()
	if !strings.Contains(out, "HOME") || !strings.Contains(out, home) {
		t.Errorf("%s: output does not name HOME and %s:\n%s", label, home, out)
	}
	// "Error 1049", not the bare number: the output names a path under
	// t.TempDir(), whose random suffix can hold the digits 1049.
	for _, bad := range append([]string{"database not found", "Error 1049"}, forbidden...) {
		if strings.Contains(out, bad) {
			t.Errorf("%s: output contains %q:\n%s", label, bad, out)
		}
	}
	if strings.Contains(out, "panic:") {
		t.Errorf("%s: output contains a Go panic:\n%s", label, out)
	}
}

// decodeDoltRootJSONError decodes the first JSON object in s.
func decodeDoltRootJSONError(t *testing.T, s string) map[string]any {
	t.Helper()
	start := strings.Index(s, "{")
	if start < 0 {
		t.Fatalf("no JSON object in output:\n%s", s)
	}
	var obj map[string]any
	if err := json.NewDecoder(strings.NewReader(s[start:])).Decode(&obj); err != nil {
		t.Fatalf("decode JSON error object: %v\n%s", err, s)
	}
	if inner, ok := obj["data"].(map[string]any); ok {
		obj = inner
	}
	return obj
}

func doltRootListedIDs(t *testing.T, stdout string) []string {
	t.Helper()
	start := strings.Index(stdout, "[")
	if start < 0 {
		t.Fatalf("no JSON array in bd list output:\n%s", stdout)
	}
	var issues []struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(strings.NewReader(stdout[start:])).Decode(&issues); err != nil {
		t.Fatalf("decode bd list output: %v\n%s", err, stdout)
	}
	ids := make([]string, 0, len(issues))
	for _, is := range issues {
		ids = append(ids, is.ID)
	}
	return ids
}

// TestEmbeddedUnusableHomeListJSONNamesHome pins AC-1: `bd list --json`
// exits 1 with a JSON error naming HOME and the path, whose hint names
// DOLT_ROOT_PATH, and never says the database is missing.
func TestEmbeddedUnusableHomeListJSONNamesHome(t *testing.T) {
	t.Parallel()
	ws := newUnusableRootWorkspace(t, "uhl")

	res := runBDUnderDoltRoot(t, ws.bd, ws.dir, doltRootEnv(ws.dir, ws.badHome, ""), "list", "--json")
	requireNamesUnusableHome(t, "bd list --json", res, ws.badHome)
	if res.code != 1 {
		t.Fatalf("bd list --json exit = %d, want 1\n%s", res.code, res.combined())
	}
	obj := decodeDoltRootJSONError(t, res.stderr+res.stdout)
	msg, _ := obj["error"].(string)
	hint, _ := obj["hint"].(string)
	if !strings.Contains(msg, "HOME") || !strings.Contains(msg, ws.badHome) {
		t.Errorf("JSON error %q does not name HOME and %s", msg, ws.badHome)
	}
	if !strings.Contains(hint, "DOLT_ROOT_PATH") {
		t.Errorf("JSON hint %q does not name DOLT_ROOT_PATH", hint)
	}
	if got, _ := obj["dolt_root_source"].(string); got != "HOME" {
		t.Errorf("dolt_root_source = %q, want HOME", got)
	}
	if got, _ := obj["dolt_root"].(string); got != ws.badHome {
		t.Errorf("dolt_root = %q, want %q", got, ws.badHome)
	}
}

// TestEmbeddedUnusableHomeCreateWritesNothing pins AC-2: `bd create` under
// the unusable HOME exits 1 naming HOME and the path, without the identity
// check's wrapper, and once HOME is usable again the store holds only the
// original issue.
func TestEmbeddedUnusableHomeCreateWritesNothing(t *testing.T) {
	t.Parallel()
	ws := newUnusableRootWorkspace(t, "uhc")

	res := runBDUnderDoltRoot(t, ws.bd, ws.dir, doltRootEnv(ws.dir, ws.badHome, ""), "create", "second row")
	requireNamesUnusableHome(t, "bd create", res, ws.badHome, "could not verify workspace identity")
	if res.code != 1 {
		t.Fatalf("bd create exit = %d, want 1\n%s", res.code, res.combined())
	}
	if !strings.Contains(res.stderr, "HOME") || !strings.Contains(res.stderr, ws.badHome) {
		t.Errorf("bd create stderr does not name HOME and %s:\n%s", ws.badHome, res.stderr)
	}

	list := runBDUnderDoltRoot(t, ws.bd, ws.dir, doltRootEnv(ws.dir, ws.dir, ""), "list", "--json")
	if list.code != 0 {
		t.Fatalf("bd list with a usable HOME exit = %d\n%s", list.code, list.combined())
	}
	if ids := doltRootListedIDs(t, list.stdout); len(ids) != 1 || ids[0] != ws.issueID {
		t.Fatalf("bd list after the refused create = %v, want only [%s]", ids, ws.issueID)
	}
}

// TestEmbeddedUnusableHomeReadOnlyPathsNameHome pins AC-3: the read-only
// open (`bd --readonly list --json`) and the doctor export check both exit
// non-zero naming HOME and the path, with dolt_root_source and dolt_root in
// the JSON error, flat and enveloped, and neither suggests bd init or says
// the database is missing. In text mode the doctor check prints the remedy
// once, as the other open paths do.
func TestEmbeddedUnusableHomeReadOnlyPathsNameHome(t *testing.T) {
	t.Parallel()
	ws := newUnusableRootWorkspace(t, "uhr")
	env := doltRootEnv(ws.dir, ws.badHome, "")

	for _, mode := range envelopeModes {
		modeEnv := append(envWithout(env, "BD_JSON_ENVELOPE"), "BD_JSON_ENVELOPE="+mode.env)
		for _, args := range [][]string{
			{"--readonly", "list", "--json"},
			{"doctor", "--check=export", "--json"},
		} {
			label := "bd " + strings.Join(args, " ") + " (" + mode.name + ")"
			res := runBDUnderDoltRoot(t, ws.bd, ws.dir, modeEnv, args...)
			requireNamesUnusableHome(t, label, res, ws.badHome, "bd init")
			if mode.envelope && !strings.Contains(res.stderr, `"data": {`) {
				t.Errorf("%s: JSON error is not enveloped:\n%s", label, res.stderr)
			}
			obj := decodeDoltRootJSONError(t, res.stderr+res.stdout)
			msg, _ := obj["error"].(string)
			if !strings.Contains(msg, "HOME="+ws.badHome) {
				t.Errorf("%s: JSON error %q does not name HOME=%s", label, msg, ws.badHome)
			}
			if hint, _ := obj["hint"].(string); !strings.Contains(hint, "DOLT_ROOT_PATH") {
				t.Errorf("%s: JSON hint %q does not name DOLT_ROOT_PATH", label, hint)
			}
			if got, _ := obj["dolt_root_source"].(string); got != "HOME" {
				t.Errorf("%s: dolt_root_source = %q, want HOME", label, got)
			}
			if got, _ := obj["dolt_root"].(string); got != ws.badHome {
				t.Errorf("%s: dolt_root = %q, want %q", label, got, ws.badHome)
			}
		}
	}

	res := runBDUnderDoltRoot(t, ws.bd, ws.dir, env, "doctor", "--check=export")
	requireNamesUnusableHome(t, "bd doctor --check=export", res, ws.badHome, "bd init")
	hint := (&embeddeddolt.DoltRootError{Source: embeddeddolt.DoltRootSourceHome, Path: ws.badHome}).Hint()
	if n := strings.Count(res.stderr, hint); n != 1 {
		t.Errorf("bd doctor --check=export printed the remedy %d times, want once:\n%s", n, res.stderr)
	}
}

// TestEmbeddedInitUnusableHomeDoesNotPanic pins AC-4: `bd init` under an
// unusable HOME used to reach Dolt's InitRepo with a nil config and panic.
// It must exit with the refusal naming HOME, leave no database directory,
// and a later init with a usable HOME must succeed in the same directory.
func TestEmbeddedInitUnusableHomeDoesNotPanic(t *testing.T) {
	t.Parallel()
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	bd := buildEmbeddedBD(t)
	dir := t.TempDir()
	initGitRepoAt(t, dir)
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badHome := filepath.Join(blocker, "home")

	res := runBDUnderDoltRoot(t, bd, dir, doltRootEnv(dir, badHome, ""), "init", "--quiet", "--prefix", "uhi")
	requireNamesUnusableHome(t, "bd init", res, badHome)
	if res.code == 2 {
		t.Errorf("bd init exit = 2 (Go panic exit), want a refusal\n%s", res.combined())
	}
	entries, err := os.ReadDir(filepath.Join(dir, ".beads", "embeddeddolt"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			t.Errorf("refused init left a database directory behind: %s", e.Name())
		}
	}

	retry := runBDUnderDoltRoot(t, bd, dir, doltRootEnv(dir, dir, ""), "init", "--quiet", "--prefix", "uhi")
	if retry.code != 0 {
		t.Fatalf("bd init with a usable HOME after the refusal exit = %d\n%s", retry.code, retry.combined())
	}
}

// TestEmbeddedUsableDoltRootControlsStillOpen pins AC-6: the refusal never
// fires for a root Dolt can use. A writable DOLT_ROOT_PATH overrides an
// unusable HOME, and an existing writable HOME without a .dolt directory
// opens as before.
func TestEmbeddedUsableDoltRootControlsStillOpen(t *testing.T) {
	t.Parallel()
	ws := newUnusableRootWorkspace(t, "uhk")
	freshHome := t.TempDir()

	for _, c := range []struct {
		name string
		env  []string
	}{
		{"unusable HOME with a writable DOLT_ROOT_PATH", doltRootEnv(ws.dir, ws.badHome, t.TempDir())},
		{"writable HOME without .dolt and DOLT_ROOT_PATH unset", doltRootEnv(ws.dir, freshHome, "")},
	} {
		res := runBDUnderDoltRoot(t, ws.bd, ws.dir, c.env, "list", "--json")
		if res.code != 0 {
			t.Errorf("%s: bd list --json exit = %d, want 0\n%s", c.name, res.code, res.combined())
			continue
		}
		if ids := doltRootListedIDs(t, res.stdout); len(ids) != 1 || ids[0] != ws.issueID {
			t.Errorf("%s: bd list = %v, want [%s]", c.name, ids, ws.issueID)
		}
	}
}

// TestEmbeddedMissingHomeUnderWritableParentIsNotCreated pins AC-7: a HOME
// that does not exist but whose parent is writable is refused by name, as
// Dolt refuses it, and bd does not create it.
func TestEmbeddedMissingHomeUnderWritableParentIsNotCreated(t *testing.T) {
	t.Parallel()
	ws := newUnusableRootWorkspace(t, "uhm")
	missing := filepath.Join(t.TempDir(), "missing-home")

	res := runBDUnderDoltRoot(t, ws.bd, ws.dir, doltRootEnv(ws.dir, missing, ""), "list", "--json")
	requireNamesUnusableHome(t, "bd list --json", res, missing)
	if res.code != 1 {
		t.Fatalf("bd list --json exit = %d, want 1\n%s", res.code, res.combined())
	}
	obj := decodeDoltRootJSONError(t, res.stderr+res.stdout)
	if got, _ := obj["dolt_root_source"].(string); got != "HOME" {
		t.Errorf("dolt_root_source = %q, want HOME", got)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bd created or touched the missing HOME %s (lstat err = %v)", missing, err)
	}
}
