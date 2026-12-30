//go:build unix

package managedroot

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The environment that makes this test binary a worker of
// TestEnsureBoundFromTwoHomesKeepsThePassword: it calls EnsureBound on the
// root again and again, with a privileges file that holds the password, and
// prints what it saw.
const (
	rebindRaceRootEnv     = "BD_TEST_REBIND_RACE_ROOT"
	rebindRacePasswordEnv = "BD_TEST_REBIND_RACE_PASSWORD"
	rebindRaceCallsEnv    = "BD_TEST_REBIND_RACE_CALLS"
	rebindRaceResult      = "rebind-race-result"
)

// TestEnsureBoundFromTwoHomesKeepsThePassword: bd processes under two HOMEs
// (two binding keys) open one root at once, as a city's supervisor and its
// agents do. Each sees the file the other bound as not bound to it and
// re-binds it, again and again; the password in it must never change, since
// the running server's root account has it. A re-bind that wrote the file
// while another was replacing it used to store an empty password, which the
// next open moved aside and replaced with a password the server did not
// have: every open after that was refused.
func TestEnsureBoundFromTwoHomesKeepsThePassword(t *testing.T) {
	if root := os.Getenv(rebindRaceRootEnv); root != "" {
		rebindRaceWorker(root)
		return
	}
	root := t.TempDir()
	homes := []string{t.TempDir(), t.TempDir()}
	var keys []string
	for _, home := range homes {
		t.Setenv("HOME", home)
		path, err := BindingKeyPath()
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(path, home+string(filepath.Separator)), "a key of its own under %s: %s", home, path)
		key, err := bindingKey()
		require.NoError(t, err)
		keys = append(keys, string(key))
	}
	require.NotEqual(t, keys[0], keys[1], "two HOMEs, two keys")
	t.Setenv("HOME", homes[0])
	pw, created, err := EnsureBound(root, nil)
	require.NoError(t, err)
	require.True(t, created)

	const workersPerHome = 3
	const calls = 300
	outs := make([]string, 2*workersPerHome)
	runErrs := make([]error, len(outs))
	var wg sync.WaitGroup
	for i := range outs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestEnsureBoundFromTwoHomesKeepsThePassword$", "-test.count=1") //nolint:gosec // G204: this test binary
			cmd.Env = append(os.Environ(),
				"HOME="+homes[i%2],
				rebindRaceRootEnv+"="+root,
				rebindRacePasswordEnv+"="+pw,
				rebindRaceCallsEnv+"="+strconv.Itoa(calls))
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			outs[i] = string(out)
			if err != nil {
				runErrs[i] = fmt.Errorf("%w\n%s%s", err, out, stderr.String())
			}
		}(i)
	}
	wg.Wait()
	total := 0
	for i := range outs {
		require.NoError(t, runErrs[i], "worker %d", i)
		res := parseRebindRaceResult(t, outs[i])
		total += res.calls
		assert.Positive(t, res.calls, "worker %d (HOME %d) made no call", i, i%2)
		assert.Zero(t, res.failed, "worker %d (HOME %d): EnsureBound failed or returned another password: %s", i, i%2, res.first)
	}
	t.Logf("%d EnsureBound calls from %d processes under 2 HOMEs", total, len(outs))
	got, ok := ReadUnbound(root)
	assert.True(t, ok, "root_password holds a well-formed password")
	assert.Equal(t, pw, got, "root_password still holds the password the server has")
	aside, err := filepath.Glob(Path(root) + ".unbound-*")
	require.NoError(t, err)
	assert.Empty(t, aside, "nothing was moved aside: the server always had the password in the file")
	temps, err := filepath.Glob(filepath.Join(root, tempPrefix+"*"))
	require.NoError(t, err)
	assert.Empty(t, temps, "no temp file is left behind")
}

type rebindRaceOutcome struct {
	calls, failed int
	first         string
}

func parseRebindRaceResult(t *testing.T, out string) rebindRaceOutcome {
	t.Helper()
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), rebindRaceResult+" ")
		if !ok {
			continue
		}
		var res rebindRaceOutcome
		_, err := fmt.Sscanf(rest, "calls=%d failed=%d first=%q", &res.calls, &res.failed, &res.first)
		require.NoError(t, err, "result line %q", rest)
		return res
	}
	t.Fatalf("no %s line in the worker's output:\n%s", rebindRaceResult, out)
	return rebindRaceOutcome{}
}

// rebindRaceWorker is one bd process of the race: EnsureBound with a
// privileges file that holds want, until it has made its calls, its time is
// up, or it was given another password (the root is lost from then on).
func rebindRaceWorker(root string) {
	want := os.Getenv(rebindRacePasswordEnv)
	calls, _ := strconv.Atoi(os.Getenv(rebindRaceCallsEnv))
	holds := func(p string) bool { return p == want }
	deadline := time.Now().Add(8 * time.Second)
	failed, first, i := 0, "", 0
	for ; i < calls && time.Now().Before(deadline); i++ {
		got, _, err := EnsureBound(root, holds)
		if err == nil && got == want {
			continue
		}
		failed++
		if first == "" {
			if err != nil {
				first = fmt.Sprintf("call %d: %v", i, err)
			} else {
				first = fmt.Sprintf("call %d: another password", i)
			}
		}
		if err == nil {
			i++
			break
		}
	}
	fmt.Printf("%s calls=%d failed=%d first=%q\n", rebindRaceResult, i, failed, first)
}

// TestEnsureBoundFromOneHomeUsesTheFileAsItIs: under one HOME, concurrent
// opens use the file bd bound there as it is: they do not consult the
// privileges file, rewrite the file, or take the password lock (no lock file
// is made).
func TestEnsureBoundFromOneHomeUsesTheFileAsItIs(t *testing.T) {
	useTempConfigDir(t)
	root := t.TempDir()
	pw, created, err := EnsureBound(root, nil)
	require.NoError(t, err)
	require.True(t, created)
	before, err := os.Lstat(Path(root))
	require.NoError(t, err)
	content := mustRead(t, Path(root))

	var consulted atomic.Int64
	holds := func(p string) bool { consulted.Add(1); return p == pw }
	const goroutines, calls = 8, 100
	var wg sync.WaitGroup
	errs := make([]error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < calls; i++ {
				got, created, err := EnsureBound(root, holds)
				if err == nil && (got != pw || created) {
					err = fmt.Errorf("call %d: another password, or created", i)
				}
				if err != nil {
					errs[g] = err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	for g, err := range errs {
		require.NoError(t, err, "goroutine %d", g)
	}
	assert.Zero(t, consulted.Load(), "the privileges file is not consulted for bd's own file")
	after, err := os.Lstat(Path(root))
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "the file is not rewritten")
	assert.Equal(t, content, mustRead(t, Path(root)))
	assert.NoFileExists(t, Path(root)+passwordLockSuffix, "the password lock is not taken")
}

// TestEnsureBoundDecisionsOnAStableFile: what EnsureBound does with a file
// that is not bound to this key, when nothing changes it meanwhile, is as it
// was: a password the server holds is kept and re-bound; any other file is
// moved aside and replaced; bd's own file with a loose mode is refused, not
// replaced.
func TestEnsureBoundDecisionsOnAStableFile(t *testing.T) {
	known := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name    string
		content string
		holds   func(string) bool
		keep    bool
	}{
		{"held, unbound", known + "\n", func(p string) bool { return p == known }, true},
		{"held, bound elsewhere", known + "\nbound v2 " + strings.Repeat("0", 64) + "\n", func(p string) bool { return p == known }, true},
		{"not held", known + "\n", func(string) bool { return false }, false},
		{"nothing to consult", known + "\n", nil, false},
		{"empty password", "\nbound v2 " + strings.Repeat("0", 64) + "\n", func(string) bool { return true }, false},
		{"malformed", "not a password\n", func(string) bool { return true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempConfigDir(t)
			root := t.TempDir()
			require.NoError(t, os.WriteFile(Path(root), []byte(tc.content), 0o600))
			got, created, err := EnsureBound(root, tc.holds)
			require.NoError(t, err)
			stored, serr := Stored(root)
			require.NoError(t, serr, "the file is bound to this root now")
			assert.Equal(t, got, stored)
			aside, gerr := filepath.Glob(Path(root) + ".unbound-*")
			require.NoError(t, gerr)
			if tc.keep {
				assert.Equal(t, known, got, "the password the server holds is kept")
				assert.False(t, created)
				assert.Empty(t, aside)
				return
			}
			assert.NotEqual(t, known, got)
			assert.True(t, created, "a new password")
			require.Len(t, aside, 1, "the file is moved aside")
			assert.Equal(t, tc.content, string(mustRead(t, aside[0])), "as it was")
		})
	}

	t.Run("own file, loose mode", func(t *testing.T) {
		useTempConfigDir(t)
		root := t.TempDir()
		pw, _, err := EnsureBound(root, nil)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(Path(root), 0o644))
		content := mustRead(t, Path(root))
		_, _, err = EnsureBound(root, func(p string) bool { return p == pw })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "chmod 600")
		assert.Equal(t, content, mustRead(t, Path(root)), "not replaced")
		aside, _ := filepath.Glob(Path(root) + ".unbound-*")
		assert.Empty(t, aside)
	})
}

// boundUnderAnotherHome creates root's password under a HOME of its own and
// leaves the test under a second HOME, whose key does not verify the file;
// it returns the password.
func boundUnderAnotherHome(t *testing.T, root string) string {
	t.Helper()
	useTempConfigDir(t)
	pw, created, err := EnsureBound(root, nil)
	require.NoError(t, err)
	require.True(t, created)
	useTempConfigDir(t)
	_, err = Stored(root)
	require.ErrorIs(t, err, ErrUnbound)
	return pw
}

// TestEnsureBoundKeepsThePasswordWhenTheFileGoesWhileItDecides: the file is
// set aside (by an older bd) while EnsureBound asks the privileges file
// about its password. The password written back is the one read, never what
// a second read of the gone file gives (an empty password, which used to be
// written with a valid binding line).
func TestEnsureBoundKeepsThePasswordWhenTheFileGoesWhileItDecides(t *testing.T) {
	root := t.TempDir()
	pw := boundUnderAnotherHome(t, root)
	var once sync.Once
	holds := func(p string) bool {
		once.Do(func() { require.NoError(t, os.Rename(Path(root), Path(root)+".gone")) })
		return p == pw
	}
	got, created, err := EnsureBound(root, holds)
	require.NoError(t, err)
	assert.Equal(t, pw, got)
	assert.False(t, created)
	stored, err := Stored(root)
	require.NoError(t, err)
	assert.Equal(t, pw, stored, "the password the server holds, bound to this root")
}

// TestEnsureBoundDoesNotMoveAsideAFileReplacedWhileItDecides: a file whose
// password the server does not hold is replaced, while EnsureBound asks the
// privileges file, by one with the password it does hold (a concurrent
// re-bind or restore). That file is kept and re-bound, not moved aside.
func TestEnsureBoundDoesNotMoveAsideAFileReplacedWhileItDecides(t *testing.T) {
	useTempConfigDir(t)
	root := t.TempDir()
	stale, held := strings.Repeat("cd", 32), strings.Repeat("ab", 32)
	require.NoError(t, os.WriteFile(Path(root), []byte(stale+"\n"), 0o600))
	var once sync.Once
	holds := func(p string) bool {
		once.Do(func() { require.NoError(t, WritePrivateFile(Path(root), []byte(held+"\n"))) })
		return p == held
	}
	got, _, err := EnsureBound(root, holds)
	require.NoError(t, err)
	assert.Equal(t, held, got)
	aside, _ := filepath.Glob(Path(root) + ".unbound-*")
	assert.Empty(t, aside, "the replacement holding the server's password is not moved aside")
	stored, err := Stored(root)
	require.NoError(t, err)
	assert.Equal(t, held, stored)
}

// setRebindRead replaces the read EnsureBound decides on.
func setRebindRead(t *testing.T, fn func(string) (string, string, os.FileInfo, bool, error)) {
	t.Helper()
	prev := rebindRead
	rebindRead = fn
	t.Cleanup(func() { rebindRead = prev })
}

// TestEnsureBoundDecidesNothingOnAReadThatFails: a read of the file that
// meets a concurrent replacement (it changed between its check and its open,
// or was gone by then) is not taken for an unusable file: nothing is
// written, moved aside or asked of the privileges file on it, and the file
// is read again. When every read fails, EnsureBound fails and leaves the file
// as it is.
func TestEnsureBoundDecidesNothingOnAReadThatFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"changed", fmt.Errorf("root password: x %w", errFileChanged)},
		{"gone", fmt.Errorf("root password: read x: %w", &fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist})},
	} {
		readErr := tc.err
		t.Run(tc.name, func(t *testing.T) {
			t.Run("then a clean read", func(t *testing.T) {
				root := t.TempDir()
				pw := boundUnderAnotherHome(t, root)
				before, err := os.Lstat(Path(root))
				require.NoError(t, err)
				content := mustRead(t, Path(root))
				var consulted atomic.Int64
				failures := 0
				setRebindRead(t, func(path string) (string, string, os.FileInfo, bool, error) {
					if failures < 3 {
						failures++
						cur, err := os.Lstat(path)
						require.NoError(t, err)
						assert.True(t, os.SameFile(before, cur), "nothing was written before read %d", failures)
						assert.Equal(t, content, mustRead(t, path))
						assert.Zero(t, consulted.Load(), "nothing was decided on a failed read")
						return "", "", nil, false, readErr
					}
					return readCandidateFile(path)
				})
				got, _, err := EnsureBound(root, func(p string) bool { consulted.Add(1); return p == pw })
				require.NoError(t, err)
				assert.Equal(t, pw, got)
				assert.Equal(t, 3, failures)
				stored, err := Stored(root)
				require.NoError(t, err)
				assert.Equal(t, pw, stored)
			})
			t.Run("every read", func(t *testing.T) {
				root := t.TempDir()
				pw := boundUnderAnotherHome(t, root)
				before, err := os.Lstat(Path(root))
				require.NoError(t, err)
				content := mustRead(t, Path(root))
				setRebindRead(t, func(string) (string, string, os.FileInfo, bool, error) {
					return "", "", nil, false, readErr
				})
				var consulted atomic.Int64
				_, _, err = EnsureBound(root, func(p string) bool { consulted.Add(1); return p == pw })
				require.Error(t, err)
				assert.ErrorIs(t, err, errFileChanged)
				assert.Zero(t, consulted.Load())
				after, err := os.Lstat(Path(root))
				require.NoError(t, err)
				assert.True(t, os.SameFile(before, after), "left as it is")
				assert.Equal(t, content, mustRead(t, Path(root)))
				aside, _ := filepath.Glob(Path(root) + ".unbound-*")
				assert.Empty(t, aside)
			})
		})
	}
}

// TestWriteBoundPasswordRefusesAMalformedPassword: the re-bind never writes
// an empty or partial password.
func TestWriteBoundPasswordRefusesAMalformedPassword(t *testing.T) {
	useTempConfigDir(t)
	root := t.TempDir()
	pw, _, err := EnsureBound(root, nil)
	require.NoError(t, err)
	content := mustRead(t, Path(root))
	for _, bad := range []string{"", pw[:63], pw + "0", strings.Repeat("AB", 32)} {
		require.ErrorIs(t, writeBoundPassword(root, Path(root), bad), errMalformed)
	}
	assert.Equal(t, content, mustRead(t, Path(root)))
}
