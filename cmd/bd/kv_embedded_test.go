//go:build cgo

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

// bdKV runs "bd kv" with the given args and returns stdout.
func bdKV(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"kv"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd kv %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// bdKVFail runs "bd kv" expecting failure.
func bdKVFail(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"kv"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected bd kv %s to fail, but succeeded:\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}

// bdKVListJSON runs "bd kv list --json" plus any extra args (such as
// --prefix) and returns the parsed map. Output with no JSON object fails the
// test rather than reading as an empty listing, which would let a check for
// "no pairs" pass on output that is not the JSON shape at all.
func bdKVListJSON(t *testing.T, bd, dir string, extraArgs ...string) map[string]string {
	t.Helper()
	args := append([]string{"kv", "list", "--json"}, extraArgs...)
	cmd := exec.Command(bd, args...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	s := strings.TrimSpace(stdout.String())
	start := strings.Index(s, "{")
	if start < 0 {
		t.Fatalf("no JSON object in bd %s output: %s", strings.Join(args, " "), s)
	}
	var raw map[string]interface{}
	if err := json.Unmarshal([]byte(s[start:]), &raw); err != nil {
		t.Fatalf("parse kv list JSON: %v\n%s", err, s)
	}
	m := make(map[string]string, len(raw))
	for k, v := range raw {
		if k == "schema_version" {
			continue
		}
		if sv, ok := v.(string); ok {
			m[k] = sv
		}
	}
	return m
}

// newWarmKVWorkspace inits its own embedded workspace and makes one committed
// write first: a fresh workspace's first command may commit bookkeeping of
// its own, which is not what the kv commit checks measure. It fails unless
// the working set is clean afterwards, so each check starts from nothing
// outstanding.
func newWarmKVWorkspace(t *testing.T, bd, prefix string) (dir, beadsDir string) {
	t.Helper()
	dir, beadsDir, _ = bdInit(t, bd, "--prefix", prefix)
	bdRemember(t, bd, dir, "warm the workspace up", "--key", "kv-commit-warmup")
	if _, dirty := embeddedLogCountAndDirtyTables(t, beadsDir); len(dirty) != 0 {
		t.Fatalf("precondition: working set dirty after the warm-up write: %v", dirty)
	}
	return dir, beadsDir
}

func TestEmbeddedKV(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "tk")

	// ===== Set and Get =====

	t.Run("kv_set_and_get", func(t *testing.T) {
		bdKV(t, bd, dir, "set", "mykey", "myvalue")
		out := bdKV(t, bd, dir, "get", "mykey")
		if !strings.Contains(out, "myvalue") {
			t.Errorf("expected 'myvalue' in get output: %s", out)
		}
	})

	t.Run("kv_set_overwrite", func(t *testing.T) {
		bdKV(t, bd, dir, "set", "overkey", "first")
		bdKV(t, bd, dir, "set", "overkey", "second")
		out := bdKV(t, bd, dir, "get", "overkey")
		if !strings.Contains(out, "second") {
			t.Errorf("expected 'second' after overwrite: %s", out)
		}
	})

	t.Run("kv_set_special_chars", func(t *testing.T) {
		bdKV(t, bd, dir, "set", "special", "hello world with spaces")
		out := bdKV(t, bd, dir, "get", "special")
		if !strings.Contains(out, "hello world with spaces") {
			t.Errorf("expected value with spaces: %s", out)
		}
	})

	// The value never rides argv on these two paths: it is read from the
	// pipe or the file, and stored whole.
	t.Run("kv_set_stdin", func(t *testing.T) {
		cmd := exec.Command(bd, "kv", "set", "frompipe", "--stdin")
		cmd.Dir = dir
		cmd.Env = bdEnv(dir)
		cmd.Stdin = strings.NewReader("line one\nline two\n")
		stdout, stderr, err := runCommandBuffers(t, cmd)
		if err != nil {
			t.Fatalf("bd kv set --stdin failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
		if got := bdKVListJSON(t, bd, dir, "--prefix", "frompipe")["frompipe"]; got != "line one\nline two" {
			t.Errorf("value read from stdin = %q, want %q", got, "line one\nline two")
		}
	})

	t.Run("kv_set_file", func(t *testing.T) {
		valueFile := filepath.Join(t.TempDir(), "value.txt")
		if err := os.WriteFile(valueFile, []byte("kept as written\n"), 0o600); err != nil {
			t.Fatalf("writing the value file: %v", err)
		}
		bdKV(t, bd, dir, "set", "fromfile", "--file", valueFile)
		if got := bdKVListJSON(t, bd, dir, "--prefix", "fromfile")["fromfile"]; got != "kept as written\n" {
			t.Errorf("value read from the file = %q, want %q", got, "kept as written\n")
		}
	})

	// "--file -" is stdin read verbatim, and a pipe with nothing in it must
	// not erase what the key holds: "kv get" reports an empty value as not set.
	t.Run("kv_set_empty_input_keeps_the_value", func(t *testing.T) {
		setFromStdin := func(input string, args ...string) (string, error) {
			cmd := exec.Command(bd, append([]string{"kv", "set", "keep"}, args...)...)
			cmd.Dir = dir
			cmd.Env = bdEnv(dir)
			cmd.Stdin = strings.NewReader(input)
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		if out, err := setFromStdin("precious\n", "--file", "-"); err != nil {
			t.Fatalf("bd kv set --file - failed: %v\n%s", err, out)
		}
		if got := bdKVListJSON(t, bd, dir, "--prefix", "keep")["keep"]; got != "precious\n" {
			t.Fatalf("value read with --file - = %q, want %q", got, "precious\n")
		}
		for _, args := range [][]string{{"--stdin"}, {"--file", "-"}} {
			out, err := setFromStdin("", args...)
			if err == nil {
				t.Errorf("bd kv set keep %v with empty stdin succeeded:\n%s", args, out)
			}
			if !strings.Contains(out, "is empty") {
				t.Errorf("bd kv set keep %v: expected the empty input to be named: %s", args, out)
			}
			if got := bdKVListJSON(t, bd, dir, "--prefix", "keep")["keep"]; got != "precious\n" {
				t.Errorf("after an empty %v the key holds %q, want %q", args, got, "precious\n")
			}
		}
	})

	t.Run("kv_set_value_sources_conflict", func(t *testing.T) {
		out := bdKVFail(t, bd, dir, "set", "twice", "positional", "--stdin")
		if !strings.Contains(out, "cannot combine a positional value") {
			t.Errorf("expected the conflict to be named: %s", out)
		}
		out = bdKVFail(t, bd, dir, "set", "novalue")
		if !strings.Contains(out, "no value provided") {
			t.Errorf("expected the missing value to be named: %s", out)
		}
		out = bdKVFail(t, bd, dir, "set", "emptypath", "positional", "--file", "")
		if !strings.Contains(out, "--file needs a path") {
			t.Errorf("expected the empty --file path to be named: %s", out)
		}
		for _, key := range []string{"twice", "novalue", "emptypath"} {
			if got, ok := bdKVListJSON(t, bd, dir, "--prefix", key)[key]; ok {
				t.Errorf("a refused set stored %s = %q", key, got)
			}
		}
	})

	// ===== List =====

	t.Run("kv_list", func(t *testing.T) {
		out := bdKV(t, bd, dir, "list")
		if !strings.Contains(out, "mykey") {
			t.Errorf("expected 'mykey' in list output: %s", out)
		}
	})

	t.Run("kv_list_json", func(t *testing.T) {
		m := bdKVListJSON(t, bd, dir)
		if v, ok := m["mykey"]; !ok || v != "myvalue" {
			t.Errorf("expected mykey=myvalue in JSON, got %q (exists=%v)", v, ok)
		}
	})

	t.Run("kv_list_prefix_json", func(t *testing.T) {
		// mail.doggerel.* shares mail.dog.'s leading characters, so a match
		// that dropped the prefix's trailing dot would leak it. The keys set
		// by the subtests above must not leak either.
		for _, kvp := range [][2]string{
			{"mail.dog.m1", "first"},
			{"mail.dog.m2", "second"},
			{"mail.doggerel.m3", "sibling"},
		} {
			bdKV(t, bd, dir, "set", kvp[0], kvp[1])
		}

		m := bdKVListJSON(t, bd, dir, "--prefix", "mail.dog.")
		if want := map[string]string{"mail.dog.m1": "first", "mail.dog.m2": "second"}; !reflect.DeepEqual(m, want) {
			t.Errorf("kv list --prefix mail.dog. --json = %v; want %v", m, want)
		}

		if m := bdKVListJSON(t, bd, dir, "--prefix", "mail.owl."); len(m) != 0 {
			t.Errorf("kv list --prefix mail.owl. --json = %v; want no pairs", m)
		}
	})

	// ===== Clear =====

	t.Run("kv_clear", func(t *testing.T) {
		bdKV(t, bd, dir, "set", "clearme", "temporary")
		out := bdKV(t, bd, dir, "get", "clearme")
		if !strings.Contains(out, "temporary") {
			t.Fatalf("expected 'temporary' before clear: %s", out)
		}
		bdKV(t, bd, dir, "clear", "clearme")
		// Verify it's gone from list
		m := bdKVListJSON(t, bd, dir)
		if _, ok := m["clearme"]; ok {
			t.Error("expected clearme to be absent from kv list after clear")
		}
	})

	// ===== Version commits (GH#7523) =====

	// A direct-route kv write is durable: with auto-commit on, `bd kv set`
	// and `bd kv clear` each add exactly one Dolt commit and leave the working
	// set clean, instead of leaving their config row for a later commit.
	t.Run("kv_writes_commit", func(t *testing.T) {
		wdir, beadsDir := newWarmKVWorkspace(t, bd, "kc")
		before, _ := embeddedLogCountAndDirtyTables(t, beadsDir)

		bdKV(t, bd, wdir, "set", "commitkey", "v1")
		afterSet, dirty := embeddedLogCountAndDirtyTables(t, beadsDir)
		if got := afterSet - before; got != 1 {
			t.Errorf("bd kv set: dolt_log %d -> %d (delta %d), want exactly one commit", before, afterSet, got)
		}
		if len(dirty) != 0 {
			t.Errorf("bd kv set left the working set dirty: %v", dirty)
		}
		if out := bdKV(t, bd, wdir, "get", "commitkey"); strings.TrimSpace(out) != "v1" {
			t.Errorf("bd kv get commitkey = %q after set, want v1", out)
		}

		bdKV(t, bd, wdir, "clear", "commitkey")
		afterClear, dirty := embeddedLogCountAndDirtyTables(t, beadsDir)
		if got := afterClear - afterSet; got != 1 {
			t.Errorf("bd kv clear: dolt_log %d -> %d (delta %d), want exactly one commit", afterSet, afterClear, got)
		}
		if len(dirty) != 0 {
			t.Errorf("bd kv clear left the working set dirty: %v", dirty)
		}
		if _, ok := bdKVListJSON(t, bd, wdir)["commitkey"]; ok {
			t.Error("commitkey still listed after bd kv clear")
		}

		// Clearing a key that is not there changes nothing, so on a clean
		// working set it must succeed without an empty commit.
		bdKV(t, bd, wdir, "clear", "never-set")
		afterNoop, dirty := embeddedLogCountAndDirtyTables(t, beadsDir)
		if afterNoop != afterClear || len(dirty) != 0 {
			t.Errorf("bd kv clear of an absent key: dolt_log %d -> %d, dirty %v; want no commit and a clean working set",
				afterClear, afterNoop, dirty)
		}
	})

	// batch and off defer every per-command version commit to an explicit
	// `bd dolt commit`, so a kv write under them lands in the working set and
	// adds no commit, set and clear alike.
	for _, mode := range []string{"batch", "off"} {
		t.Run("kv_writes_defer_under_"+mode, func(t *testing.T) {
			wdir, beadsDir := newWarmKVWorkspace(t, bd, "kd")
			// Committed under the default (on), so the clear below has a
			// HEAD row to change.
			bdKV(t, bd, wdir, "set", "committed", "v0")
			before, dirty := embeddedLogCountAndDirtyTables(t, beadsDir)
			if len(dirty) != 0 {
				t.Fatalf("precondition: working set dirty after an auto-committed kv set: %v", dirty)
			}

			bdKV(t, bd, wdir, "set", "deferred", "v1", "--dolt-auto-commit", mode)
			afterSet, dirty := embeddedLogCountAndDirtyTables(t, beadsDir)
			if afterSet != before {
				t.Errorf("bd kv set under %s: dolt_log %d -> %d, want no commit", mode, before, afterSet)
			}
			if !slices.Contains(dirty, "config:modified") {
				t.Errorf("bd kv set under %s: dirty = %v, want config left in the working set", mode, dirty)
			}

			bdKV(t, bd, wdir, "clear", "committed", "--dolt-auto-commit", mode)
			afterClear, dirty := embeddedLogCountAndDirtyTables(t, beadsDir)
			if afterClear != before {
				t.Errorf("bd kv clear under %s: dolt_log %d -> %d, want no commit", mode, before, afterClear)
			}
			if !slices.Contains(dirty, "config:modified") {
				t.Errorf("bd kv clear under %s: dirty = %v, want config left in the working set", mode, dirty)
			}
			got := bdKVListJSON(t, bd, wdir)
			if _, ok := got["committed"]; ok || got["deferred"] != "v1" {
				t.Errorf("kv list after the deferred writes = %v, want deferred=v1 and committed cleared", got)
			}
		})
	}

	// ===== Error Cases =====

	t.Run("kv_get_missing_key", func(t *testing.T) {
		// get on nonexistent key — check behavior
		cmd := exec.Command(bd, "kv", "get", "nonexistent_key_xyz")
		cmd.Dir = dir
		cmd.Env = bdEnv(dir)
		out, err := cmd.CombinedOutput()
		// May succeed with empty or fail — either way no crash
		_ = err
		_ = out
	})

	t.Run("kv_set_no_args", func(t *testing.T) {
		bdKVFail(t, bd, dir, "set")
	})

	t.Run("kv_get_no_args", func(t *testing.T) {
		bdKVFail(t, bd, dir, "get")
	})

	t.Run("kv_clear_no_args", func(t *testing.T) {
		bdKVFail(t, bd, dir, "clear")
	})
}

// TestEmbeddedKVConcurrent exercises kv operations concurrently.
func TestEmbeddedKVConcurrent(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "kx")

	const numWorkers = 8

	type workerResult struct {
		worker int
		err    error
	}

	results := make([]workerResult, numWorkers)
	var wg sync.WaitGroup
	wg.Add(numWorkers)

	for w := 0; w < numWorkers; w++ {
		go func(worker int) {
			defer wg.Done()
			r := workerResult{worker: worker}

			// Each worker sets its own keys
			for i := 0; i < 5; i++ {
				key := fmt.Sprintf("w%d-k%d", worker, i)
				value := fmt.Sprintf("v%d-%d", worker, i)

				cmd := exec.Command(bd, "kv", "set", key, value)
				cmd.Dir = dir
				cmd.Env = bdEnv(dir)
				out, err := cmd.CombinedOutput()
				if err != nil {
					r.err = fmt.Errorf("set %s: %v\n%s", key, err, out)
					results[worker] = r
					return
				}
			}

			// Read back
			for i := 0; i < 5; i++ {
				key := fmt.Sprintf("w%d-k%d", worker, i)
				expected := fmt.Sprintf("v%d-%d", worker, i)

				cmd := exec.Command(bd, "kv", "get", key)
				cmd.Dir = dir
				cmd.Env = bdEnv(dir)
				out, err := cmd.CombinedOutput()
				if err != nil {
					r.err = fmt.Errorf("get %s: %v\n%s", key, err, out)
					results[worker] = r
					return
				}
				if !strings.Contains(string(out), expected) {
					r.err = fmt.Errorf("key %s expected %q, got %q", key, expected, string(out))
					results[worker] = r
					return
				}
			}

			// Clear one key
			clearKey := fmt.Sprintf("w%d-k0", worker)
			cmd := exec.Command(bd, "kv", "clear", clearKey)
			cmd.Dir = dir
			cmd.Env = bdEnv(dir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				r.err = fmt.Errorf("clear %s: %v\n%s", clearKey, err, out)
				results[worker] = r
				return
			}

			results[worker] = r
		}(w)
	}
	wg.Wait()

	for _, r := range results {
		if r.err != nil && !strings.Contains(r.err.Error(), "one writer at a time") {
			t.Errorf("worker %d failed: %v", r.worker, r.err)
		}
	}

	// Verify remaining keys only for workers that succeeded (err==nil).
	// With exclusive flock, some workers may fail with "one writer at a time".
	m := bdKVListJSON(t, bd, dir)
	var successCount int
	for _, r := range results {
		if r.err != nil {
			continue
		}
		successCount++
		w := r.worker
		clearedKey := fmt.Sprintf("w%d-k0", w)
		if _, ok := m[clearedKey]; ok {
			t.Errorf("expected %s to be cleared", clearedKey)
		}
		for i := 1; i < 5; i++ {
			key := fmt.Sprintf("w%d-k%d", w, i)
			expected := fmt.Sprintf("v%d-%d", w, i)
			if v, ok := m[key]; !ok || v != expected {
				t.Errorf("key %s expected %q, got %q (exists=%v)", key, expected, v, ok)
			}
		}
	}
	if successCount == 0 {
		t.Fatal("expected at least 1 worker to succeed")
	}
}
