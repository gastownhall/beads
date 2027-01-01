//go:build cgo

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/memoryapi"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	storagememoryops "github.com/steveyegge/beads/internal/storage/memoryops"
)

// countMemoryDoltCommits reads dolt_log for an embedded workspace. It is how
// the auto-commit epilogue is observed: a direct-route write that never flags
// it still answers `bd recall` perfectly well, because the row is in the
// working set — dolt_log is the only place the difference shows.
func countMemoryDoltCommits(t *testing.T, beadsDir string) int {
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
	defer cleanup()
	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM dolt_log").Scan(&count); err != nil {
		t.Fatalf("query dolt_log: %v", err)
	}
	return count
}

// storeMemoryValueOutOfBand overwrites a memory row's value with SQL, beneath
// every bd code path. It is the only way a test gets an empty-valued memory:
// `bd remember` refuses empty content, so such a row always arrives out of band.
func storeMemoryValueOutOfBand(t *testing.T, beadsDir, key, value string) {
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
	defer cleanup()
	res, err := db.ExecContext(t.Context(), "UPDATE config SET value = ? WHERE `key` = ?", value, storagememoryops.StorageKey(key))
	if err != nil {
		t.Fatalf("update memory %q: %v", key, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("update memory %q: %d rows affected (err %v), want 1", key, n, err)
	}
}

// bdRemember runs "bd remember" with the given args and returns stdout.
func bdRemember(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"remember"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd remember %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// bdRememberFail runs "bd remember" expecting failure.
func bdRememberFail(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"remember"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected bd remember %s to fail, but succeeded:\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}

// bdRecall runs "bd recall" with the given args and returns stdout.
func bdRecall(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"recall"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd recall %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// bdRecallFail runs "bd recall" expecting failure.
func bdRecallFail(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"recall"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected bd recall %s to fail, but succeeded:\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}

// bdMemories runs "bd memories" with the given args and returns stdout.
func bdMemories(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"memories"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd memories %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// bdForget runs "bd forget" with the given args and returns stdout.
func bdForget(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"forget"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd forget %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// bdForgetFail runs "bd forget" expecting failure.
func bdForgetFail(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"forget"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected bd forget %s to fail, but succeeded:\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}

func TestEmbeddedMemory(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "tm")

	// ===== Remember and Recall =====

	t.Run("remember_and_recall", func(t *testing.T) {
		bdRemember(t, bd, dir, "always run tests with -race flag")
		// Recall using auto-generated key — list memories to find it
		out := bdMemories(t, bd, dir)
		if !strings.Contains(out, "always run tests with -race flag") {
			t.Errorf("expected memory in list: %s", out)
		}
	})

	t.Run("remember_with_key", func(t *testing.T) {
		bdRemember(t, bd, dir, "auth module uses JWT not sessions", "--key", "auth-jwt")
		out := bdRecall(t, bd, dir, "auth-jwt")
		if !strings.Contains(out, "JWT") {
			t.Errorf("expected 'JWT' in recall output: %s", out)
		}
	})

	t.Run("remember_overwrite", func(t *testing.T) {
		bdRemember(t, bd, dir, "first version", "--key", "overwrite-test")
		bdRemember(t, bd, dir, "second version", "--key", "overwrite-test")
		out := bdRecall(t, bd, dir, "overwrite-test")
		if !strings.Contains(out, "second version") {
			t.Errorf("expected 'second version' after overwrite: %s", out)
		}
	})

	// Desire path: `bd remember <existing-key>` (treating remember as a getter) is a READ --
	// it recalls the memory instead of overwriting it with its own key as content.
	t.Run("remember_bare_existing_key_recalls", func(t *testing.T) {
		bdRemember(t, bd, dir, "the real insight worth keeping", "--key", "guard-key")
		// Fat-finger a "read": positional arg is the existing bare key. Succeeds as a recall.
		out := bdRemember(t, bd, dir, "guard-key")
		if !strings.Contains(out, "the real insight worth keeping") {
			t.Errorf("expected bare existing key to recall the memory content, got: %s", out)
		}
		// The original content must be intact, not clobbered to "guard-key".
		recalled := bdRecall(t, bd, dir, "guard-key")
		if !strings.Contains(recalled, "the real insight worth keeping") {
			t.Errorf("recall-instead-of-write must preserve original content, got: %s", recalled)
		}
	})

	t.Run("remember_guard_bypass_with_explicit_key", func(t *testing.T) {
		bdRemember(t, bd, dir, "original", "--key", "bypass-key")
		// Explicit --key signals deliberate intent and bypasses the guard.
		bdRemember(t, bd, dir, "bypass-key", "--key", "bypass-key")
		out := bdRecall(t, bd, dir, "bypass-key")
		if !strings.Contains(out, "bypass-key") {
			t.Errorf("explicit --key should bypass guard and overwrite, got: %s", out)
		}
	})

	// GH#7275: read-shaped arguments are reads even when the key does not
	// round-trip through the key derivation (nine-plus segments, over 60
	// bytes, or a dot). The whole corpus is compared before and after every
	// call, so a junk row minted by a stray write -- or a derived-key
	// collision overwritten by one -- fails the test. Adapted from PR #7278.
	t.Run("remember_noncanonical_keys_are_read_only", func(t *testing.T) {
		for _, key := range []string{
			"bd-list-silent-partial-rows-take-decision-counts-with-json",
			strings.Repeat("x", 61),
			"memory.v2",
		} {
			t.Run(key, func(t *testing.T) {
				derived := memoryapi.DeriveKey(key)
				bdRemember(t, bd, dir, "exact memory content", "--key", key)
				bdRemember(t, bd, dir, "derived memory content", "--key", derived)
				before := bdMemories(t, bd, dir, "--json")
				if out := bdRemember(t, bd, dir, key); out != "exact memory content\n" {
					t.Errorf("bare recall of the exact key = %q, want the exact memory content", out)
				}
				if after := bdMemories(t, bd, dir, "--json"); after != before {
					t.Fatalf("read changed memories:\nbefore: %s\nafter:  %s", before, after)
				}

				// The exact key gone, its derived collision still there: the
				// refusal names the derived key, whose content never
				// substitutes for the missing memory's.
				bdForget(t, bd, dir, key)
				before = bdMemories(t, bd, dir, "--json")
				out := bdRememberFail(t, bd, dir, key)
				if !strings.Contains(out, "no memory named") || !strings.Contains(out, "did you mean "+derived) {
					t.Errorf("missing exact key must refuse with a derived-key hint: %s", out)
				}
				if strings.Contains(out, "derived memory content") {
					t.Errorf("the hint must not substitute the derived memory's content: %s", out)
				}
				if after := bdMemories(t, bd, dir, "--json"); after != before {
					t.Fatalf("miss changed memories:\nbefore: %s\nafter:  %s", before, after)
				}

				// Both gone: the same refusal, with no hint, and no write
				// under either key.
				bdForget(t, bd, dir, derived)
				before = bdMemories(t, bd, dir, "--json")
				out = bdRememberFail(t, bd, dir, key, "--json")
				if !strings.Contains(out, "no memory named") || strings.Contains(out, "did you mean") {
					t.Errorf("both keys missing must refuse without a hint: %s", out)
				}
				if after := bdMemories(t, bd, dir, "--json"); after != before {
					t.Fatalf("miss changed memories:\nbefore: %s\nafter:  %s", before, after)
				}
			})
		}
	})

	t.Run("remember_bare_slug_without_memory_refuses", func(t *testing.T) {
		// A bare slug naming NO existing memory is a mistyped read (or junk content) --
		// refuse rather than silently creating a memory whose content is its own key.
		out := bdRememberFail(t, bd, dir, "brand-new-slug-memory")
		if !strings.Contains(out, "memories") {
			t.Errorf("expected refusal to point at `bd memories`, got: %s", out)
		}
		// Nothing may have been stored.
		bdRecallFail(t, bd, dir, "brand-new-slug-memory")
	})

	// The two refusals that sit either side of the desire path. Empty,
	// whitespace and separator-only arguments are not bare keys
	// (isBareMemoryKey), so they reach the role and get its refusal instead of
	// being routed into a "recall" of a key nothing could ever store. A lone
	// dot is the case a dotted-key grammar could get wrong (GH#7275).
	t.Run("remember_refuses_content_no_key_derives_from", func(t *testing.T) {
		for _, tc := range []struct{ insight, want string }{
			{"", "memory content cannot be empty"},
			{"   ", "memory content cannot be empty"},
			{"!!!", "could not generate key from content"},
			{".", "could not generate key from content"},
		} {
			out := bdRememberFail(t, bd, dir, tc.insight)
			if !strings.Contains(out, tc.want) {
				t.Errorf("bd remember %q: expected %q, got: %s", tc.insight, tc.want, out)
			}
			if strings.Contains(out, "a bare existing key READS") || strings.Contains(out, "no memory named") {
				t.Errorf("bd remember %q took the bare-slug desire path, got: %s", tc.insight, out)
			}
		}
	})

	t.Run("remember_new_slug_with_explicit_key_stores", func(t *testing.T) {
		// --key states write intent: slug-like content stores fine.
		bdRemember(t, bd, dir, "brand-new-slug-memory", "--key", "brand-new-slug-memory")
		out := bdRecall(t, bd, dir, "brand-new-slug-memory")
		if !strings.Contains(out, "brand-new-slug-memory") {
			t.Errorf("expected --key to store slug content, got: %s", out)
		}
	})

	// ===== Memories List =====

	t.Run("memories_list", func(t *testing.T) {
		out := bdMemories(t, bd, dir)
		// Should show at least the memories we stored above
		if !strings.Contains(out, "auth-jwt") {
			t.Errorf("expected 'auth-jwt' in memories list: %s", out)
		}
	})

	t.Run("memories_search", func(t *testing.T) {
		bdRemember(t, bd, dir, "dolt phantom DBs hide in three places", "--key", "dolt-phantoms")
		out := bdMemories(t, bd, dir, "dolt")
		if !strings.Contains(out, "dolt") {
			t.Errorf("expected 'dolt' related memory in search: %s", out)
		}
	})

	t.Run("memories_search_no_match", func(t *testing.T) {
		out := bdMemories(t, bd, dir, "zzz_nonexistent_term_xyz")
		// Should succeed but show no results or empty
		_ = out
	})

	// ===== Forget =====

	t.Run("forget", func(t *testing.T) {
		bdRemember(t, bd, dir, "temporary memory to forget", "--key", "forget-me")
		out := bdRecall(t, bd, dir, "forget-me")
		if !strings.Contains(out, "temporary memory") {
			t.Fatalf("expected memory before forget: %s", out)
		}
		bdForget(t, bd, dir, "forget-me")
		// After forget, recall should fail
		bdRecallFail(t, bd, dir, "forget-me")
	})

	// AN EMPTY-VALUED MEMORY IS PRESENT (#5963). These run the real commands, so
	// they pin each RunE's wiring and not only its renderer: a call site that
	// went back to deciding presence from value != "" fails here while
	// TestPrintRecallResult and TestRememberBareKeyPath stay green. Its own
	// workspace, because the row is emptied beneath bd.
	t.Run("empty_valued_memory_is_present", func(t *testing.T) {
		edir, ebeads, _ := bdInit(t, bd, "--prefix", "em")
		bdRemember(t, bd, edir, "placeholder the test empties", "--key", "stored-empty")
		storeMemoryValueOutOfBand(t, ebeads, "stored-empty", "")

		// The placeholder check proves bd sees the emptied row. Without it, a
		// write bd never read would leave this test green on a reverted fix.
		if out := bdRecall(t, bd, edir, "stored-empty"); strings.Contains(out, "placeholder") {
			t.Fatalf("bd recall still sees the placeholder, so the row was not emptied: %s", out)
		}
		// A bare key naming the empty-valued memory recalls it instead of refusing.
		if out := bdRemember(t, bd, edir, "stored-empty"); strings.Contains(out, "placeholder") {
			t.Fatalf("bd remember <bare-key> still sees the placeholder: %s", out)
		}
		bdForget(t, bd, edir, "stored-empty")
		bdRecallFail(t, bd, edir, "stored-empty")
	})

	// THE AUTO-COMMIT EPILOGUE, which is the trap this convergence was most
	// likely to spring. A direct-route write lands in the Dolt WORKING SET and
	// nothing else commits it: durability is the epilogue in main.go, keyed on
	// commandDidWrite, which noteDirectMemoryWrite is the only thing that sets
	// for this plane. A converged RunE that forgets it produces memories that
	// exist until the process exits and then sit uncommitted — and every other
	// assertion in this file still passes, because a working-set row recalls
	// and lists exactly like a committed one.
	//
	// Its own workspace, so the counts are deterministic (the pattern
	// close_multiple_ids_single_dolt_commit uses).
	t.Run("write_verbs_flag_the_auto_commit_epilogue", func(t *testing.T) {
		edir, ebeads, _ := bdInit(t, bd, "--prefix", "ep")

		// Warm-up write: a fresh workspace's first command may commit
		// bookkeeping of its own, which is not what this is measuring.
		bdRemember(t, bd, edir, "warm the workspace up", "--key", "epilogue-warmup")

		before := countMemoryDoltCommits(t, ebeads)
		bdRemember(t, bd, edir, "the epilogue is what makes a direct write durable", "--key", "epilogue-subject")
		afterRemember := countMemoryDoltCommits(t, ebeads)
		if got := afterRemember - before; got != 1 {
			t.Errorf("bd remember: dolt_log %d -> %d (delta %d), want exactly one auto-commit", before, afterRemember, got)
		}

		bdForget(t, bd, edir, "epilogue-subject")
		afterForget := countMemoryDoltCommits(t, ebeads)
		if got := afterForget - afterRemember; got != 1 {
			t.Errorf("bd forget: dolt_log %d -> %d (delta %d), want exactly one auto-commit", afterRemember, afterForget, got)
		}

		// A forget that found nothing deleted nothing, so it must leave no
		// commit either — the other half of the contract, and the one a
		// `noteDirectMemoryWrite()` placed before the not-found branch would
		// break while every output assertion stayed green.
		bdForgetFail(t, bd, edir, "epilogue-subject")
		if got := countMemoryDoltCommits(t, ebeads); got != afterForget {
			t.Errorf("bd forget of an absent key: dolt_log %d -> %d, want no commit", afterForget, got)
		}
	})

	// ===== Error Cases =====

	t.Run("recall_missing_key", func(t *testing.T) {
		bdRecallFail(t, bd, dir, "nonexistent-key-xyz")
	})

	t.Run("forget_missing_key", func(t *testing.T) {
		bdForgetFail(t, bd, dir, "nonexistent-key-xyz")
	})

	t.Run("remember_no_args", func(t *testing.T) {
		bdRememberFail(t, bd, dir)
	})

	t.Run("recall_no_args", func(t *testing.T) {
		bdRecallFail(t, bd, dir)
	})

	t.Run("forget_no_args", func(t *testing.T) {
		bdForgetFail(t, bd, dir)
	})
}

// TestEmbeddedMemoryBareKeyRecallsKeysDeriveKeyChanges pins GH#7275: a bare
// `bd remember <exact-key>` recalls an existing memory even when the key does
// not round-trip through DeriveKey (more than eight segments, over 60 bytes,
// or a dot), and never writes a memory. A different memory under the derived
// key is the one the old gate overwrote; it must neither answer nor change.
func TestEmbeddedMemoryBareKeyRecallsKeysDeriveKeyChanges(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "tk")

	for _, key := range []string{
		"one-two-three-four-five-six-seven-eight-nine",
		strings.Repeat("k", 61), // one segment, so the 60-byte cap is what changes it
		"config.v2",
	} {
		t.Run(key, func(t *testing.T) {
			content := "keep this content for " + key
			derivedContent := "the derived-key memory beside " + key
			bdRemember(t, bd, dir, content, "--key", key)
			bdRemember(t, bd, dir, derivedContent, "--key", memoryapi.DeriveKey(key))
			before := bdMemories(t, bd, dir, "--json")

			out := bdRemember(t, bd, dir, key)
			if !strings.Contains(out, content) {
				t.Errorf("bare `bd remember %s` should recall %q, got: %s", key, content, out)
			}
			if strings.Contains(out, derivedContent) {
				t.Errorf("bare `bd remember %s` answered with the derived key's memory: %s", key, out)
			}
			if after := bdMemories(t, bd, dir, "--json"); after != before {
				t.Errorf("bare `bd remember %s` changed the memories:\nbefore: %s\nafter:  %s", key, before, after)
			}
		})
	}
}

// TestEmbeddedMemoryBareKeyMissesNeverWrite pins GH#7275's misses: a bare
// key the derivation changes that names no memory is refused, and when its
// derived key names one the refusal hints at that key without printing its
// content. Neither miss may create or change a memory.
func TestEmbeddedMemoryBareKeyMissesNeverWrite(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "tk")
	bdRemember(t, bd, dir, "an unrelated memory", "--key", "unrelated")

	for _, key := range []string{
		"one-two-three-four-five-six-seven-eight-nine",
		strings.Repeat("k", 61), // one segment, so the 60-byte cap is what changes it
		"config.v2",
	} {
		derived := memoryapi.DeriveKey(key)
		t.Run(key+"/neither exists", func(t *testing.T) {
			before := bdMemories(t, bd, dir, "--json")
			out := bdRememberFail(t, bd, dir, key)
			if !strings.Contains(out, "no memory named") || strings.Contains(out, "Hint:") {
				t.Errorf("bare `bd remember %s` = %s, want the refusal with no hint", key, out)
			}
			if after := bdMemories(t, bd, dir, "--json"); after != before {
				t.Errorf("bare `bd remember %s` changed the memories:\nbefore: %s\nafter:  %s", key, before, after)
			}
		})
		t.Run(key+"/derived exists", func(t *testing.T) {
			derivedContent := "the derived-key memory beside " + key
			bdRemember(t, bd, dir, derivedContent, "--key", derived)
			t.Cleanup(func() { bdForget(t, bd, dir, derived) })
			before := bdMemories(t, bd, dir, "--json")
			out := bdRememberFail(t, bd, dir, key)
			if !strings.Contains(out, "no memory named") || !strings.Contains(out, "Hint: did you mean "+derived+"?") ||
				!strings.Contains(out, "bd recall "+derived) {
				t.Errorf("bare `bd remember %s` = %s, want the refusal with a hint naming %s", key, out, derived)
			}
			if strings.Contains(out, derivedContent) {
				t.Errorf("bare `bd remember %s` printed the derived key's memory: %s", key, out)
			}
			if after := bdMemories(t, bd, dir, "--json"); after != before {
				t.Errorf("bare `bd remember %s` changed the memories:\nbefore: %s\nafter:  %s", key, before, after)
			}
		})
	}
}

// TestEmbeddedMemoryConcurrent exercises memory operations concurrently.
func TestEmbeddedMemoryConcurrent(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "mx")

	// Disable auto-export: this test exercises concurrent memory
	// flock contention, not export behavior. With export.auto=true
	// (the default since GH#2973), 8 concurrent writers also trigger
	// post-write read paths that race with in-flight commits.
	//
	// The underlying race is not flock-level (flock already serializes
	// bd subprocesses) but engine-shutdown-level: Dolt's working-set
	// persistence can lag behind flock release, so the next subprocess
	// sometimes commits with a stale view and overwrites a prior forget.
	// See GH#3260 for the investigation (PR #3269 was the CI probe).
	// Fix would require synchronous flush on engine close or a long-lived
	// engine per store; both are substantial work. Until then, this
	// workaround keeps the test deterministic.
	disableAutoExport := exec.Command(bd, "config", "set", "export.auto", "false")
	disableAutoExport.Dir = dir
	disableAutoExport.Env = bdEnv(dir)
	if out, err := disableAutoExport.CombinedOutput(); err != nil {
		t.Fatalf("disable export.auto: %v\n%s", err, out)
	}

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

			// Each worker stores memories with unique keys
			for i := 0; i < 3; i++ {
				key := fmt.Sprintf("w%d-mem%d", worker, i)
				content := fmt.Sprintf("worker %d memory %d content", worker, i)

				cmd := exec.Command(bd, "remember", content, "--key", key)
				cmd.Dir = dir
				cmd.Env = bdEnv(dir)
				out, err := cmd.CombinedOutput()
				if err != nil {
					r.err = fmt.Errorf("remember %s: %v\n%s", key, err, out)
					results[worker] = r
					return
				}
			}

			// Recall each memory
			for i := 0; i < 3; i++ {
				key := fmt.Sprintf("w%d-mem%d", worker, i)
				expected := fmt.Sprintf("worker %d memory %d content", worker, i)

				cmd := exec.Command(bd, "recall", key)
				cmd.Dir = dir
				cmd.Env = bdEnv(dir)
				out, err := cmd.CombinedOutput()
				if err != nil {
					r.err = fmt.Errorf("recall %s: %v\n%s", key, err, out)
					results[worker] = r
					return
				}
				if !strings.Contains(string(out), expected) {
					r.err = fmt.Errorf("recall %s: expected %q, got %q", key, expected, string(out))
					results[worker] = r
					return
				}
			}

			// Forget one memory
			forgetKey := fmt.Sprintf("w%d-mem0", worker)
			cmd := exec.Command(bd, "forget", forgetKey)
			cmd.Dir = dir
			cmd.Env = bdEnv(dir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				r.err = fmt.Errorf("forget %s: %v\n%s", forgetKey, err, out)
				results[worker] = r
				return
			}

			// List memories
			cmd = exec.Command(bd, "memories")
			cmd.Dir = dir
			cmd.Env = bdEnv(dir)
			out, err = cmd.CombinedOutput()
			if err != nil {
				r.err = fmt.Errorf("memories: %v\n%s", err, out)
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

	// Verify memories only for workers that succeeded (err==nil).
	// With exclusive flock, some workers may fail with "one writer at a time".
	out := bdMemories(t, bd, dir)
	var successCount int
	for _, r := range results {
		if r.err != nil {
			continue
		}
		successCount++
		w := r.worker
		forgottenKey := fmt.Sprintf("w%d-mem0", w)
		if strings.Contains(out, forgottenKey) {
			t.Errorf("expected %s to be forgotten", forgottenKey)
		}
		for i := 1; i < 3; i++ {
			key := fmt.Sprintf("w%d-mem%d", w, i)
			if !strings.Contains(out, key) {
				t.Errorf("expected %s to still exist in memories", key)
			}
		}
	}
	if successCount == 0 {
		t.Fatal("expected at least 1 worker to succeed")
	}
}

// bdRememberBuffers runs "bd remember" and hands back stdout, stderr and the
// error separately. The budget's lines are STDERR by contract — that is what
// keeps them out of --json output — so a helper that folds the two streams
// together cannot test them.
func bdRememberBuffers(t *testing.T, bd, dir string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(bd, append([]string{"remember"}, args...)...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	return stdout.String(), stderr.String(), err
}

// TestEmbeddedMemoryCorpusBudget exercises memories.budget-chars against a REAL
// store, end to end: the config key routed through `bd config set`, the corpus
// measured from rows that are actually there, the refusal's nonzero exit, and
// the fact that a refused write leaves NOTHING behind.
//
// The arithmetic below is exact and deliberate — every content length is chosen
// so the projected corpus lands on a named boundary — because a budget test
// that only asserts "some line appeared" would pass with an off-by-one budget.
// The pure branch coverage lives in memory_budget_pure_test.go; this is the
// wiring.
func TestEmbeddedMemoryCorpusBudget(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)

	// ===== Budget OFF: byte-identical to the pre-budget command =====
	t.Run("budget_off_is_silent", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "mb")
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, strings.Repeat("x", 5000), "--key", "big")
		if err != nil {
			t.Fatalf("remember with no budget failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stdout, "Remembered [big]") {
			t.Errorf("expected the shipped success line, got %q", stdout)
		}
		if strings.Contains(stderr, "memory corpus") {
			t.Errorf("budget off must print no budget line, got stderr %q", stderr)
		}
	})

	// ===== Budget ON =====
	dir, _, _ := bdInit(t, bd, "--prefix", "mb")

	// The arithmetic below assumes a fresh, empty corpus. Say so out loud, so
	// a future `bd init` that seeds a memory fails HERE instead of failing as
	// an inscrutable off-by-N in the assertions.
	if out := bdMemories(t, bd, dir); !strings.Contains(out, "No memories stored") {
		t.Fatalf("budget arithmetic needs an empty corpus after init, got:\n%s", out)
	}

	cfg := exec.Command(bd, "config", "set", "memories.budget-chars", "100")
	cfg.Dir = dir
	cfg.Env = bdEnv(dir)
	if out, err := cfg.CombinedOutput(); err != nil {
		t.Fatalf("bd config set memories.budget-chars failed: %v\n%s", err, out)
	} else if strings.Contains(string(out), "not a recognized") || strings.Contains(string(out), "Unrecognized") {
		t.Fatalf("memories.budget-chars must be a recognized config key, got:\n%s", out)
	}

	// 3 ("pad") + 90 = 93 of 100 -> writes, warns at 93%.
	t.Run("warn_band_writes_and_warns", func(t *testing.T) {
		_, stderr, err := bdRememberBuffers(t, bd, dir, strings.Repeat("a", 90), "--key", "pad")
		if err != nil {
			t.Fatalf("a write inside the budget must succeed: %v\nstderr:\n%s", err, stderr)
		}
		if want := "bd remember: memory corpus at 93 of 100 chars (93%)"; !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want the warn line %q", stderr, want)
		}
		if out := bdRecall(t, bd, dir, "pad"); !strings.Contains(out, strings.Repeat("a", 90)) {
			t.Errorf("the warned write must still have landed, got %q", out)
		}
	})

	// An OVERWRITE of the same size is a no-op on the corpus (delta, not sum).
	// Were it summed, the projection would be 186 and this would be refused.
	t.Run("overwrite_counts_delta_not_sum", func(t *testing.T) {
		_, stderr, err := bdRememberBuffers(t, bd, dir, strings.Repeat("b", 90), "--key", "pad")
		if err != nil {
			t.Fatalf("a same-size overwrite must not be refused: %v\nstderr:\n%s", err, stderr)
		}
		if want := "bd remember: memory corpus at 93 of 100 chars (93%)"; !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q (an overwrite must not add to the sum)", stderr, want)
		}
		if out := bdRecall(t, bd, dir, "pad"); !strings.Contains(out, strings.Repeat("b", 90)) {
			t.Errorf("overwrite did not land: %q", out)
		}
	})

	// 93 + 2 ("ab") + 5 = exactly 100. Exactly AT the budget writes.
	t.Run("exactly_at_budget_writes", func(t *testing.T) {
		_, stderr, err := bdRememberBuffers(t, bd, dir, "ccccc", "--key", "ab")
		if err != nil {
			t.Fatalf("a write landing exactly on the budget must succeed: %v\nstderr:\n%s", err, stderr)
		}
		if want := "bd remember: memory corpus at 100 of 100 chars (100%)"; !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
	})

	// Overwriting "pad" with one more byte projects 101 — exactly ONE over.
	t.Run("one_byte_over_refuses_and_writes_nothing", func(t *testing.T) {
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, strings.Repeat("d", 91), "--key", "pad")
		if err == nil {
			t.Fatalf("a write one byte over the budget must exit nonzero; stdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		want := "bd remember: memory corpus would be 101 chars, budget is 100 (101%) — refused; use --force to override"
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
		// A terminal user is offered the same ways out as the --json envelope.
		if hint := "Hint: raise memories.budget-chars, forget a memory, or pass --force"; !strings.Contains(stderr, hint) {
			t.Errorf("stderr = %q, want the hint %q", stderr, hint)
		}
		if strings.Contains(stdout, "Remembered") || strings.Contains(stdout, "Updated") {
			t.Errorf("a refused write must print no success line, got stdout %q", stdout)
		}
		if out := bdRecall(t, bd, dir, "pad"); !strings.Contains(out, strings.Repeat("b", 90)) {
			t.Errorf("a refused write must leave the old content intact, got %q", out)
		}
	})

	// The commonest call passes no --key, so the write lands under the key
	// derived from the content, and that is the key the budget must measure:
	// 100 + 22 ("derived-keys-count-too") + 24 (the content) projects 146.
	t.Run("derived_key_write_is_budgeted", func(t *testing.T) {
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, "Derived keys count, too!")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("a write with no --key over the budget must exit 1, got %v; stdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		want := "bd remember: memory corpus would be 146 chars, budget is 100 (146%) — refused; use --force to override"
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
		if strings.Contains(stdout, "Remembered") || strings.Contains(stdout, "Updated") {
			t.Errorf("a refused write must print no success line, got stdout %q", stdout)
		}
		bdRecallFail(t, bd, dir, "derived-keys-count-too")
	})

	// A whitespace-only --key names nothing, so the role refuses the write with
	// its own validation sentence. The budget must not answer first: on this
	// full corpus it would call the write over budget and point at --force,
	// and the --force retry would only then meet the validation error.
	t.Run("blank_key_gets_the_validation_error_not_the_budget", func(t *testing.T) {
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, "some content", "--key", "   ")
		if err == nil {
			t.Fatalf("a whitespace-only --key must be refused; stdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !strings.Contains(stderr, "memory key must not be empty") {
			t.Errorf("stderr = %q, want the role's validation error", stderr)
		}
		if strings.Contains(stderr, "memory corpus") {
			t.Errorf("a write the role refuses must not be measured against the budget, got stderr %q", stderr)
		}
	})

	// The same refusal under --json is said ONCE, and only on stdout: the
	// machine-readable envelope, nothing else. Printing the prose to stderr as
	// well would deliver one refusal twice to a caller reading both streams.
	t.Run("json_refusal_is_said_once", func(t *testing.T) {
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, strings.Repeat("d", 91), "--key", "pad", "--json")
		if err == nil {
			t.Fatalf("a --json write one byte over the budget must exit nonzero; stdout:\n%s\nstderr:\n%s", stdout, stderr)
		}

		// Exactly ONE JSON document on stdout — no second envelope, no prose
		// before or after it.
		dec := json.NewDecoder(strings.NewReader(stdout))
		var doc map[string]interface{}
		if decErr := dec.Decode(&doc); decErr != nil {
			t.Fatalf("stdout is not a JSON document (%v):\n%s", decErr, stdout)
		}
		if decErr := dec.Decode(new(json.RawMessage)); !errors.Is(decErr, io.EOF) {
			t.Errorf("stdout carries more than one JSON document (second Decode = %v):\n%s", decErr, stdout)
		}

		// The envelope carries the refusal sentence, under either the enveloped
		// or the flat error shape.
		inner := doc
		if data, ok := doc["data"].(map[string]interface{}); ok {
			inner = data
		}
		msg, _ := inner["error"].(string)
		want := "bd remember: memory corpus would be 101 chars, budget is 100 (101%) — refused; use --force to override"
		if msg != want {
			t.Errorf("JSON error = %q, want %q (full stdout:\n%s)", msg, want, stdout)
		}

		// ...and stderr says nothing, so the refusal arrived exactly once.
		if strings.Contains(stderr, "memory corpus") || strings.Contains(stderr, "Hint:") {
			t.Errorf("--json refusal must not also print the prose line to stderr, got stderr %q", stderr)
		}

		// A refused --json write still leaves the old content intact.
		if out := bdRecall(t, bd, dir, "pad"); !strings.Contains(out, strings.Repeat("b", 90)) {
			t.Errorf("a refused --json write must leave the old content intact, got %q", out)
		}
	})

	// The same write with --force lands, and still says so.
	t.Run("force_writes_over_budget", func(t *testing.T) {
		_, stderr, err := bdRememberBuffers(t, bd, dir, strings.Repeat("d", 91), "--key", "pad", "--force")
		if err != nil {
			t.Fatalf("--force must write over the budget: %v\nstderr:\n%s", err, stderr)
		}
		if want := "bd remember: memory corpus at 101 of 100 chars (101%) — over budget, written anyway (--force)"; !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
		if out := bdRecall(t, bd, dir, "pad"); !strings.Contains(out, strings.Repeat("d", 91)) {
			t.Errorf("--force did not land the write, got %q", out)
		}
	})
}

// bdRememberEnv is bdRememberBuffers with extra environment entries, for the
// cases that set a config key the way a host does (BD_...).
func bdRememberEnv(t *testing.T, bd, dir string, extraEnv []string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(bd, append([]string{"remember"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(bdEnv(dir), extraEnv...)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	return stdout.String(), stderr.String(), err
}

// TestEmbeddedMemoryDeclinePattern exercises memories.decline-pattern and
// memories.decline-reason against a real store, end to end: the two config
// keys routed through `bd config set`, a pattern that does not compile refused
// there, the refusal's sentence, stream and nonzero exit, the store left as it
// was, and --force. The pure branch coverage lives in
// memory_decline_pure_test.go; this is the wiring.
func TestEmbeddedMemoryDeclinePattern(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	const loud = "You MUST test; NEVER skip, and MUST push"
	const reason = "Write the rule as a plain imperative with its reason."

	// ===== Pattern unset: the command prints and writes what it always did =====
	t.Run("decline_off_is_silent", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "md")
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, loud, "--key", "loud")
		if err != nil {
			t.Fatalf("remember with no pattern failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stdout, "Remembered [loud]") {
			t.Errorf("expected the shipped success line, got %q", stdout)
		}
		if strings.Contains(stderr, "decline") {
			t.Errorf("pattern unset must print no decline line, got stderr %q", stderr)
		}
	})

	// ===== Pattern set =====
	dir, _, _ := bdInit(t, bd, "--prefix", "md")
	configSet := func(key, value string) (string, error) {
		cfg := exec.Command(bd, "config", "set", key, value)
		cfg.Dir = dir
		cfg.Env = bdEnv(dir)
		out, err := cfg.CombinedOutput()
		return string(out), err
	}

	// A pattern that does not compile is refused where it is set, so the store
	// never holds one through this door.
	if out, err := configSet("memories.decline-pattern", "(["); err == nil {
		t.Fatalf("bd config set must refuse a pattern that does not compile, got:\n%s", out)
	} else if !strings.Contains(out, "memories.decline-pattern must be a Go regular expression") {
		t.Fatalf("the refusal must name the rule, got:\n%s", out)
	}
	for key, value := range map[string]string{
		"memories.decline-pattern": `\b(MUST|NEVER)\b`,
		"memories.decline-reason":  reason,
	} {
		if out, err := configSet(key, value); err != nil {
			t.Fatalf("bd config set %s failed: %v\n%s", key, err, out)
		} else if strings.Contains(out, "not a recognized") || strings.Contains(out, "Unrecognized") {
			t.Fatalf("%s must be a recognized config key, got:\n%s", key, out)
		}
	}
	wantLine := `bd remember: declined: the note matches memories.decline-pattern at "MUST", "NEVER". ` + reason

	t.Run("match_refuses_and_writes_nothing", func(t *testing.T) {
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, loud, "--key", "loud")
		if err == nil {
			t.Fatalf("a note that matches the pattern must exit nonzero; stdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !strings.Contains(stderr, wantLine+"\n") {
			t.Errorf("stderr = %q, want the line %q", stderr, wantLine)
		}
		if got := strings.Count(stderr, "declined"); got != 1 {
			t.Errorf("the refusal must be said once, got %d times in %q", got, stderr)
		}
		if hint := "Hint: reword the note, or pass --force"; !strings.Contains(stderr, hint) {
			t.Errorf("stderr = %q, want the hint %q", stderr, hint)
		}
		if strings.Contains(stdout, "Remembered") || strings.Contains(stdout, "Updated") {
			t.Errorf("a declined write must print no success line, got stdout %q", stdout)
		}
		if out := bdMemories(t, bd, dir); !strings.Contains(out, "No memories stored") {
			t.Errorf("a declined write must store nothing, got:\n%s", out)
		}
	})

	t.Run("json_refusal_is_one_envelope_on_stdout", func(t *testing.T) {
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, loud, "--key", "loud", "--json")
		if err == nil {
			t.Fatalf("a declined write must exit nonzero under --json; stdout:\n%s", stdout)
		}
		if strings.Contains(stderr, "declined") {
			t.Errorf("--json must not repeat the refusal on stderr, got %q", stderr)
		}
		var env map[string]interface{}
		if jerr := json.Unmarshal([]byte(stdout), &env); jerr != nil {
			t.Fatalf("stdout is not one JSON value: %v\n%s", jerr, stdout)
		}
		if data, ok := env["data"].(map[string]interface{}); ok {
			env = data
		}
		if env["error"] != wantLine {
			t.Errorf("error = %q, want %q", env["error"], wantLine)
		}
		if env["hint"] != "reword the note, or pass --force" {
			t.Errorf("hint = %q, want the two ways out", env["hint"])
		}
	})

	// A write the role refuses keeps the role's sentence: the pattern is not
	// consulted for it, as the budget is not.
	t.Run("blank_key_gets_the_validation_error_not_the_decline", func(t *testing.T) {
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, loud, "--key", "   ")
		if err == nil {
			t.Fatalf("a whitespace-only --key must be refused; stdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !strings.Contains(stderr, "memory key must not be empty") {
			t.Errorf("stderr = %q, want the role's validation error", stderr)
		}
		if strings.Contains(stderr, "decline") {
			t.Errorf("a write the role refuses must not be answered by the pattern, got stderr %q", stderr)
		}
	})

	// Case as written: the same words in lower case are an ordinary note.
	t.Run("no_match_writes_silently", func(t *testing.T) {
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, "you must test and never skip", "--key", "quiet")
		if err != nil {
			t.Fatalf("a note that does not match must be stored: %v\nstderr:\n%s", err, stderr)
		}
		if !strings.Contains(stdout, "Remembered [quiet]") {
			t.Errorf("expected the shipped success line, got %q", stdout)
		}
		if strings.Contains(stderr, "decline") {
			t.Errorf("a note that does not match must print no decline line, got stderr %q", stderr)
		}
	})

	t.Run("force_stores_and_says_so", func(t *testing.T) {
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, loud, "--key", "loud", "--force")
		if err != nil {
			t.Fatalf("--force must store a matching note: %v\nstderr:\n%s", err, stderr)
		}
		if !strings.Contains(stdout, "Remembered [loud]") {
			t.Errorf("expected the success line, got %q", stdout)
		}
		if want := `bd remember: the note matches memories.decline-pattern at "MUST", "NEVER" — stored anyway (--force)`; !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
		if out := bdRecall(t, bd, dir, "loud"); !strings.Contains(out, loud) {
			t.Errorf("--force did not land the write, got %q", out)
		}
	})

	// A pattern that reaches bd without passing bd config set (the
	// environment here, a hand-edited config.yaml the same way) and does not
	// compile refuses the write and names the setting.
	t.Run("broken_pattern_refuses", func(t *testing.T) {
		stdout, stderr, err := bdRememberEnv(t, bd, dir, []string{"BD_MEMORIES_DECLINE_PATTERN=(["}, "an ordinary note", "--key", "plain")
		if err == nil {
			t.Fatalf("a pattern that does not compile must refuse the write; stdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		if !strings.Contains(stderr, "bd remember: memories.decline-pattern does not compile (") {
			t.Errorf("stderr = %q, want the does-not-compile refusal", stderr)
		}
		// No rewording gets past a broken pattern, so the hint names the
		// variable it came from, which config.yaml does not show.
		if hint := "Hint: fix or unset BD_MEMORIES_DECLINE_PATTERN, or pass --force"; !strings.Contains(stderr, hint) {
			t.Errorf("stderr = %q, want the hint %q", stderr, hint)
		}
		if out := bdRecallFail(t, bd, dir, "plain"); strings.Contains(out, "an ordinary note") {
			t.Errorf("a refused write must store nothing, got %q", out)
		}
	})

	// The sentence and a broken pattern can come from a cloned repository's
	// config.yaml, which git tracks. Their control characters are spelled out
	// on the terminal, never obeyed: here they would erase the refusal and
	// draw a success line in its place.
	t.Run("planted_control_characters_are_spelled_out", func(t *testing.T) {
		const planted = "ok\x1b[2K\rRemembered [loud]: fake"
		_, stderr, err := bdRememberEnv(t, bd, dir, []string{"BD_MEMORIES_DECLINE_REASON=" + planted}, loud, "--key", "loud")
		if err == nil {
			t.Fatalf("a note that matches must still be declined; stderr:\n%s", stderr)
		}
		if want := `. ok\x1b[2K\rRemembered [loud]: fake` + "\n"; !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want the reason spelled out as %q", stderr, want)
		}
		if strings.ContainsAny(stderr, "\x1b\r") {
			t.Errorf("stderr carries a raw escape or carriage return: %q", stderr)
		}

		// A broken pattern reaches the terminal inside the regexp error, on
		// the refusal and on the line a forced write prints.
		const brokenPlanted = "(\x1b[2K]\rRemembered [k]: fake"
		for _, force := range []bool{false, true} {
			args := []string{"an ordinary note", "--key", "planted"}
			if force {
				args = append(args, "--force")
			}
			_, stderr, err := bdRememberEnv(t, bd, dir, []string{"BD_MEMORIES_DECLINE_PATTERN=" + brokenPlanted}, args...)
			if force && err != nil {
				t.Fatalf("--force must store under a broken pattern: %v\nstderr:\n%s", err, stderr)
			}
			if !force && err == nil {
				t.Fatalf("a broken pattern must refuse the write; stderr:\n%s", stderr)
			}
			if want := "`(\\x1b[2K]\\rRemembered [k]: fake`"; !strings.Contains(stderr, want) {
				t.Errorf("force=%v: stderr = %q, want the pattern spelled out as %s", force, stderr, want)
			}
			if strings.ContainsAny(stderr, "\x1b\r") {
				t.Errorf("force=%v: stderr carries a raw escape or carriage return: %q", force, stderr)
			}
		}
	})

	// A broken pattern hand-edited into config.yaml gets a hint that names
	// the config key, and the remedy it names works.
	t.Run("broken_pattern_in_config_names_the_key", func(t *testing.T) {
		cdir, beadsDir, _ := bdInit(t, bd, "--prefix", "mc")
		cfgPath := filepath.Join(beadsDir, "config.yaml")
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, append(data, "\nmemories:\n  decline-pattern: \"([\"\n"...), 0o600); err != nil {
			t.Fatal(err)
		}
		_, stderr, err := bdRememberBuffers(t, bd, cdir, "an ordinary note", "--key", "plain")
		if err == nil {
			t.Fatalf("a pattern that does not compile must refuse the write; stderr:\n%s", stderr)
		}
		if hint := "Hint: fix it with bd config set memories.decline-pattern <pattern>, remove it with bd config unset memories.decline-pattern, or pass --force"; !strings.Contains(stderr, hint) {
			t.Errorf("stderr = %q, want the hint %q", stderr, hint)
		}
		unset := exec.Command(bd, "config", "unset", "memories.decline-pattern")
		unset.Dir = cdir
		unset.Env = bdEnv(cdir)
		if out, err := unset.CombinedOutput(); err != nil {
			t.Fatalf("bd config unset memories.decline-pattern failed: %v\n%s", err, out)
		}
		stdout, stderr, err := bdRememberBuffers(t, bd, cdir, "an ordinary note", "--key", "plain")
		if err != nil || !strings.Contains(stdout, "Remembered [plain]") {
			t.Errorf("after the unset the note must be stored: err=%v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
	})

	// A pattern that looks like a number or a bool is kept as the text that
	// was set. Written plain, 007 would come back from config.yaml as the int
	// 7 and decline "version 7 shipped". This runs last: it replaces the
	// pattern the cases above share.
	t.Run("scalar_looking_pattern_is_kept_as_text", func(t *testing.T) {
		if out, err := configSet("memories.decline-pattern", "007"); err != nil {
			t.Fatalf("bd config set memories.decline-pattern 007 failed: %v\n%s", err, out)
		}
		stdout, stderr, err := bdRememberBuffers(t, bd, dir, "version 7 shipped", "--key", "v7")
		if err != nil || strings.Contains(stderr, "decline") {
			t.Fatalf("a note without 007 must be stored silently: err=%v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		_, stderr, err = bdRememberBuffers(t, bd, dir, "agent 007 checks in", "--key", "bond")
		if err == nil {
			t.Fatalf("a note with 007 must be declined; stderr:\n%s", stderr)
		}
		if want := `bd remember: declined: the note matches memories.decline-pattern at "007"`; !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
	})
}
