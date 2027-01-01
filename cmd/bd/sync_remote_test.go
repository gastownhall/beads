package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	internalbeads "github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	internalgit "github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/schema"
)

func TestNormalizeRemoteURL(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		// Dolt-native schemes — returned as-is
		{"dolthub://myorg/beads", "dolthub://myorg/beads"},
		{"file:///tmp/doltdb", "file:///tmp/doltdb"},
		{"aws://[dolt-table:us-east-1]/mydb", "aws://[dolt-table:us-east-1]/mydb"},
		{"gs://my-bucket/mydb", "gs://my-bucket/mydb"},
		{"git+https://github.com/org/repo.git", "git+https://github.com/org/repo.git"},
		{"git+ssh://git@github.com/org/repo.git", "git+ssh://git@github.com/org/repo.git"},
		{"git+http://example.com/repo.git", "git+http://example.com/repo.git"},

		// Git URLs — converted to dolt remote format
		{"https://github.com/org/repo.git", "git+https://github.com/org/repo.git"},
		{"http://github.com/org/repo.git", "git+http://github.com/org/repo.git"},
		{"ssh://git@github.com/org/repo.git", "git+ssh://git@github.com/org/repo.git"},
		{"git@github.com:org/repo.git", "git+ssh://git@github.com/org/repo.git"},
		{"C:/Users/alice/repos/beads.git", "git+C:/Users/alice/repos/beads.git"},
		{`D:\repos\beads.git`, `git+D:\repos\beads.git`},

		// Dolt remotesapi URLs — also converted (callers that need
		// pass-through for user-provided URLs should skip normalization)
		{"http://myserver:7007/mydb", "git+http://myserver:7007/mydb"},
		{"https://doltremoteapi.example.com/mydb", "git+https://doltremoteapi.example.com/mydb"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := normalizeRemoteURL(tt.input)
			if got != tt.want {
				t.Errorf("normalizeRemoteURL(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestCommitBeadsConfigSkipsGitHooks(t *testing.T) {
	repo := t.TempDir()

	// Pin bd's repo resolution to this temp repo. commitBeadsConfig resolves the
	// target repo via GetRepoContext -> FindBeadsDir, which walks UP the
	// directory tree. When the test runs from a checkout nested inside another
	// beads repo (e.g. a verification worktree under the coordination repo),
	// FindBeadsDir escapes the temp repo and resolves to the OUTER repo's
	// .beads; commitBeadsConfig then commits against the wrong repository and
	// fails (observed as `git commit` exit 128 and "branch has no commits yet").
	// os.Chdir below is not enough because resolution is not purely CWD-based.
	// BEADS_DIR pins it deterministically regardless of where the test runs.
	t.Setenv("BEADS_DIR", filepath.Join(repo, ".beads"))

	// Isolate git config and pin the initial branch so the commit never depends
	// on the developer's ~/.gitconfig or the ambient init.defaultBranch.
	gitHome := t.TempDir()
	t.Setenv("HOME", gitHome)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(gitHome, ".gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	runGitForCommitConfigTest(t, repo, "init", "--initial-branch=main")
	runGitForCommitConfigTest(t, repo, "config", "user.email", "test@example.com")
	runGitForCommitConfigTest(t, repo, "config", "user.name", "Test User")

	beadsDir := filepath.Join(repo, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatalf("mkdir .beads: %v", err)
	}
	configPath := filepath.Join(beadsDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("sync:\n  remote: git+https://example.com/repo.git\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	hooksDir := filepath.Join(repo, ".git", "hooks")
	hookMarker := filepath.Join(repo, "hook-ran")
	hook := "#!/bin/sh\n" +
		"echo hook-ran > " + shellQuoteForTest(hookMarker) + "\n" +
		"exit 42\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-commit"), []byte(hook), 0o755); err != nil {
		t.Fatalf("write pre-commit hook: %v", err)
	}

	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	internalbeads.ResetCaches()
	internalgit.ResetCaches()
	t.Cleanup(func() {
		_ = os.Chdir(oldWD)
		internalbeads.ResetCaches()
		internalgit.ResetCaches()
	})

	commitBeadsConfig("bd: update sync.remote")

	if _, err := os.Stat(hookMarker); !os.IsNotExist(err) {
		t.Fatalf("pre-commit hook ran during internal config commit")
	}
	out := runGitForCommitConfigTest(t, repo, "log", "-1", "--format=%s")
	if got := strings.TrimSpace(out); got != "bd: update sync.remote" {
		t.Fatalf("commit subject = %q, want %q", got, "bd: update sync.remote")
	}
}

func runGitForCommitConfigTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := gitCommand(args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func shellQuoteForTest(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// TestRedactRemoteURL pins the credential scrubbing applied to every remote URL
// bd echoes into an error, a hint, a log line or JSON. CI commonly configures
// sync.remote as https://x-access-token:<token>@github.com/org/repo.git.
func TestRedactRemoteURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "https token is dropped whole",
			in:   "https://x-access-token:ghp_secret@github.com/org/repo.git",
			want: "https://github.com/org/repo.git",
		},
		{
			name: "git+https token is dropped whole",
			in:   "git+https://user:pass@github.com/org/repo.git",
			want: "git+https://github.com/org/repo.git",
		},
		{
			name: "http basic auth is dropped whole",
			in:   "http://user:pass@myserver:7007/mydb",
			want: "http://myserver:7007/mydb",
		},
		{
			// The conventional SSH account selector is not a secret, and the
			// ls-remote hint is useless without it.
			name: "ssh user is kept",
			in:   "git+ssh://git@github.com/org/repo.git",
			want: "git+ssh://git@github.com/org/repo.git",
		},
		{
			name: "ssh password is dropped, user kept",
			in:   "ssh://alice:hunter2@my-dolt.example.com/org/db",
			want: "ssh://alice@my-dolt.example.com/org/db",
		},
		{
			name: "scp style is untouched",
			in:   "git@github.com:org/repo.git",
			want: "git@github.com:org/repo.git",
		},
		{name: "no userinfo", in: "https://github.com/org/repo.git", want: "https://github.com/org/repo.git"},
		{name: "dolt native", in: "dolthub://myorg/mydb", want: "dolthub://myorg/mydb"},
		{name: "empty", in: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := redactRemoteURL(tt.in); got != tt.want {
				t.Errorf("redactRemoteURL(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestScrubURLCredentials covers the redaction of credential-bearing URLs that
// arrive embedded in free-form text — most importantly a `git ls-remote` stderr
// line that echoes the tokenized remote. Credential-free diagnostics must pass
// through untouched so the probe error keeps git's actual complaint (#5743).
func TestScrubURLCredentials(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			// The contingent leak Finding 2 guards: a git build that echoes the
			// full tokenized URL. The token must go; host and path must stay.
			name: "tokenized git stderr is scrubbed, host and path kept",
			in:   "fatal: unable to access 'https://x-access-token:ghp_TESTTOKEN@github.com/org/repo.git/': The requested URL returned error: 403",
			want: "fatal: unable to access 'https://github.com/org/repo.git/': The requested URL returned error: 403",
		},
		{
			// A raw "'" in the password used to end the match, so the whole
			// tokenized URL was echoed.
			name: "apostrophe in a quoted URL's password is scrubbed",
			in:   "fatal: unable to access 'https://user:canary'secret@github.com/org/repo.git/': The requested URL returned error: 403",
			want: "fatal: unable to access 'https://github.com/org/repo.git/': The requested URL returned error: 403",
		},
		{
			name: "ssh password embedded in text is dropped, user kept",
			in:   "note: not cloning ssh://alice:hunter2@dolt.example.com/org/db right now",
			want: "note: not cloning ssh://alice@dolt.example.com/org/db right now",
		},
		{
			name: "two credential URLs in one line are both scrubbed",
			in:   "https://u:p@a.example.com/x and https://v:q@b.example.com/y",
			want: "https://a.example.com/x and https://b.example.com/y",
		},
		{
			// The common case: modern git already prints host-only, and DNS/repo
			// errors carry no userinfo. Nothing must be altered.
			name: "credential-free git stderr is unchanged",
			in:   "fatal: repository 'https://github.com/org/repo.git/' not found",
			want: "fatal: repository 'https://github.com/org/repo.git/' not found",
		},
		{
			name: "plain diagnostic without a URL is unchanged",
			in:   "fatal: Could not read from remote repository.",
			want: "fatal: Could not read from remote repository.",
		},
		{name: "empty", in: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := scrubURLCredentials(tt.in); got != tt.want {
				t.Errorf("scrubURLCredentials(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// remoteURLCredential is the credential the URLs in the tests below carry. It
// is distinctive, so output that printed it could not pass by accident.
const remoteURLCredential = "cred-9f3kq-not-real"

const (
	// remoteAddCredentialsWarning is `bd dolt remote add`'s warning, for the
	// URL as redactRemoteURL spells it.
	remoteAddCredentialsWarning = "Warning: the URL for origin (%s) may contain credentials. bd records it as sync.remote in .beads/config.yaml, which git tracks, and commits that file, so any credentials in it are now in your git history. Use a URL without credentials and supply them through the environment or a git credential helper.\n"
	// remoteAdoptCredentialsWarning is the git-origin adoption's warning.
	remoteAdoptCredentialsWarning = "Warning: bd recorded origin's URL (%s) as sync.remote in .beads/config.yaml, which git tracks, and the URL may contain credentials. Use a URL without credentials and supply them through the environment or a git credential helper.\n"
)

// TestRemoteURLCredentialsWarnings pins what both warnings detect and print:
// each fires exactly when redactRemoteURL changes the URL, names the URL as
// redactRemoteURL spells it (escaped, like any value bd prints, when it does
// not print as itself), and never prints the credentials it removed.
func TestRemoteURLCredentialsWarnings(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		// printed is the URL as each warning names it, "" for no warning.
		printed string
	}{
		{"https user and password", "https://x-access-token:" + remoteURLCredential + "@example.com/org/repo.git", "https://example.com/org/repo.git"},
		{"https credential as the user", "https://" + remoteURLCredential + "@example.com/org/repo.git", "https://example.com/org/repo.git"},
		{"git+https", "git+https://user:" + remoteURLCredential + "@example.com/org/repo.git", "git+https://example.com/org/repo.git"},
		{"http with a port", "http://root:" + remoteURLCredential + "@db.example.com:50051/beads", "http://db.example.com:50051/beads"},
		{"ssh password", "git+ssh://git:" + remoteURLCredential + "@example.com/org/repo.git", "git+ssh://git@example.com/org/repo.git"},
		{"a line break in the path", "https://user:" + remoteURLCredential + "@example.com/org\nrepo", `"https://example.com/org\nrepo"`},
		{"no userinfo", "https://example.com/org/repo.git", ""},
		{"ssh account", "ssh://git@example.com/org/repo.git", ""},
		{"scp style", "git@example.com:org/repo.git", ""},
		{"file", "file:///srv/dolt/beads", ""},
		{"dolthub", "dolthub://org/repo", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			committed := captureStderr(t, func() { warnCommittedRemoteURLCredentials("origin", tc.url) })
			adopted := captureStderr(t, func() { warnRecordedRemoteURLCredentials(tc.url) })
			wantCommitted, wantAdopted := "", ""
			if tc.printed != "" {
				wantCommitted = fmt.Sprintf(remoteAddCredentialsWarning, tc.printed)
				wantAdopted = fmt.Sprintf(remoteAdoptCredentialsWarning, tc.printed)
			}
			if committed != wantCommitted {
				t.Errorf("remote add warning for %q =\n%q\nwant\n%q", tc.url, committed, wantCommitted)
			}
			if adopted != wantAdopted {
				t.Errorf("adoption warning for %q =\n%q\nwant\n%q", tc.url, adopted, wantAdopted)
			}
			if strings.Contains(committed+adopted, remoteURLCredential) {
				t.Errorf("a warning prints the URL's credentials:\n%s%s", committed, adopted)
			}
		})
	}
}

// recordingRemoteStore is the store `bd dolt remote add` and `bd dolt push`
// write through in the tests below: no remote configured at first, an
// AddRemote that records what it was given, and a push that succeeds.
type recordingRemoteStore struct {
	fakeSyncStore
	added []storage.RemoteInfo
}

func (s *recordingRemoteStore) AddRemote(_ context.Context, name, url string) error {
	s.added = append(s.added, storage.RemoteInfo{Name: name, URL: url})
	return nil
}

// remoteWriteWorkspace makes a bd workspace (.beads/config.yaml) for the tests
// of the writes that record sync.remote, in a git repository when gitRepo is
// set, and pins bd's workspace, repository and git resolution to it, with an
// isolated git identity, so the config.yaml write and its commit land there
// and nowhere else. It returns the workspace root.
func remoteWriteWorkspace(t *testing.T, gitRepo bool) string {
	t.Helper()
	isolateBeadsDirForTest(t)
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// Outside a repository, git must not find one above the temp dir.
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	t.Setenv("BD_NO_REMOTE_ADOPT", "")
	if gitRepo {
		initBareGitRepoForTest(t, dir)
	}
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatalf("mkdir .beads: %v", err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("issue-prefix: tst\n"), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	t.Setenv("BEADS_DIR", beadsDir)
	t.Chdir(dir)
	internalbeads.ResetCaches()
	internalgit.ResetCaches()
	t.Cleanup(func() {
		internalbeads.ResetCaches()
		internalgit.ResetCaches()
	})
	return dir
}

// assertSyncRemoteRecorded asserts that dir's .beads/config.yaml records url
// as sync.remote, and, when committed, that bd committed it with its usual
// message and left nothing of it uncommitted.
func assertSyncRemoteRecorded(t *testing.T, dir, url string, committed bool) {
	t.Helper()
	if got := config.GetStringFromDir(filepath.Join(dir, ".beads"), "sync.remote"); got != url {
		t.Errorf("sync.remote = %q, want %q", got, url)
	}
	if !committed {
		return
	}
	if got := strings.TrimSpace(runGitForCommitConfigTest(t, dir, "log", "-1", "--format=%s")); got != "bd: update sync.remote" {
		t.Errorf("last commit = %q, want bd's sync.remote commit", got)
	}
	if status := runGitForCommitConfigTest(t, dir, "status", "--porcelain", "--", ".beads/config.yaml"); status != "" {
		t.Errorf("config.yaml is not committed:\n%s", status)
	}
}

// runDoltRemoteAdd runs `bd dolt remote add <name> <url>` against st, with
// --json when asJSON, in the workspace remoteWriteWorkspace made, and returns
// what it printed.
func runDoltRemoteAdd(t *testing.T, st storage.DoltStorage, asJSON bool, name, url string) (stdout, stderr string) {
	t.Helper()
	saveAndRestoreGlobals(t)
	resetCommandContext()
	savedJSON := jsonOutput
	t.Cleanup(func() { jsonOutput = savedJSON })
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)
	if err := config.Initialize(); err != nil {
		t.Fatalf("config.Initialize: %v", err)
	}
	store = st
	jsonOutput = asJSON
	var err error
	stdout, stderr = captureStdio(t, func() {
		err = doltRemoteAddCmd.RunE(doltRemoteAddCmd, []string{name, url})
	})
	if err != nil {
		t.Fatalf("bd dolt remote add %s %q: %v\nstdout:\n%s\nstderr:\n%s", name, url, err, stdout, stderr)
	}
	return stdout, stderr
}

// TestDoltRemoteAddWarnsWhenTheURLItCommitsHasCredentials covers
// `bd dolt remote add origin <url>`, which records url as sync.remote in
// .beads/config.yaml and commits that file. When url carries credentials, that
// puts them in a file git tracks, so it now says so on stderr, naming the URL
// without them, and stdout, --json included, names it without them too; the
// credentials appear nowhere in the output. url is still recorded and
// committed as given, and a URL without credentials prints as before.
func TestDoltRemoteAddWarnsWhenTheURLItCommitsHasCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		// redacted is the URL as the warning names it, "" for no warning.
		redacted string
	}{
		{"https user and password", "https://x-access-token:" + remoteURLCredential + "@example.com/org/repo.git", "https://example.com/org/repo.git"},
		{"ssh password", "ssh://alice:" + remoteURLCredential + "@example.com/org/db", "ssh://alice@example.com/org/db"},
		{"no credentials", "https://example.com/org/repo.git", ""},
		{"ssh account", "git+ssh://git@example.com/org/repo.git", ""},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%v", tc.name, asJSON), func(t *testing.T) {
				dir := remoteWriteWorkspace(t, true)
				st := &recordingRemoteStore{}
				stdout, stderr := runDoltRemoteAdd(t, st, asJSON, "origin", tc.url)

				wantStderr := ""
				if tc.redacted != "" {
					wantStderr = fmt.Sprintf(remoteAddCredentialsWarning, tc.redacted)
				}
				if stderr != wantStderr {
					t.Errorf("stderr =\n%q\nwant\n%q", stderr, wantStderr)
				}
				if strings.Contains(stdout+stderr, remoteURLCredential) {
					t.Errorf("the output prints the URL's credentials:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
				}
				// stdout is what the command printed before, with the URL as
				// the warning names it.
				printed := tc.url
				if tc.redacted != "" {
					printed = tc.redacted
				}
				wantStdout := fmt.Sprintf("Added remote %q → %s\n", "origin", printed)
				if asJSON {
					wantStdout = captureStdout(t, func() error {
						return outputJSON(map[string]interface{}{"name": "origin", "url": printed})
					})
				}
				if stdout != wantStdout {
					t.Errorf("stdout =\n%q\nwant\n%q", stdout, wantStdout)
				}
				if len(st.added) != 1 || st.added[0].Name != "origin" || st.added[0].URL != tc.url {
					t.Errorf("AddRemote calls = %+v, want one for origin at %q", st.added, tc.url)
				}
				assertSyncRemoteRecorded(t, dir, tc.url, true)
			})
		}
	}
}

// TestDoltRemoteAddWithoutACommitDoesNotWarn covers the adds after which git
// has no copy of the URL to warn about: outside a git repository, and in a
// stealth workspace (whose .beads git ignores), bd records sync.remote but
// commits nothing, and a remote other than origin is not recorded as
// sync.remote at all.
func TestDoltRemoteAddWithoutACommitDoesNotWarn(t *testing.T) {
	url := "https://x-access-token:" + remoteURLCredential + "@example.com/org/repo.git"

	t.Run("outside a git repository", func(t *testing.T) {
		dir := remoteWriteWorkspace(t, false)
		_, stderr := runDoltRemoteAdd(t, &recordingRemoteStore{}, false, "origin", url)
		if stderr != "" {
			t.Errorf("stderr = %q, want nothing: bd commits nothing outside a git repository", stderr)
		}
		assertSyncRemoteRecorded(t, dir, url, false)
	})

	t.Run("a stealth workspace", func(t *testing.T) {
		dir := remoteWriteWorkspace(t, true)
		if err := os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte(".beads/\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, stderr := runDoltRemoteAdd(t, &recordingRemoteStore{}, false, "origin", url)
		if stderr != "" {
			t.Errorf("stderr = %q, want nothing: git ignores a stealth workspace's .beads, so bd commits nothing", stderr)
		}
		assertSyncRemoteRecorded(t, dir, url, false)
	})

	t.Run("a remote other than origin", func(t *testing.T) {
		dir := remoteWriteWorkspace(t, true)
		st := &recordingRemoteStore{}
		_, stderr := runDoltRemoteAdd(t, st, false, "backup", url)
		if stderr != "" {
			t.Errorf("stderr = %q, want nothing: only origin is recorded as sync.remote", stderr)
		}
		if len(st.added) != 1 || st.added[0].Name != "backup" {
			t.Errorf("AddRemote calls = %+v, want one for backup", st.added)
		}
		assertSyncRemoteRecorded(t, dir, "", false)
	})
}

// TestDoltPushAdoptionWarnsWhenTheURLItRecordsHasCredentials covers
// `bd dolt push --yes` adopting the git origin: it records the origin's URL as
// sync.remote in .beads/config.yaml and commits that file. When the URL
// carries credentials it now says so on stderr, after its own lines, naming the
// URL without them, and its own announcement names it without them too; the
// credentials appear nowhere in the output. The URL is still recorded and
// committed as given, the push runs, and stdout, --json included, is
// unchanged. (`bd sync` adopts through the same function.)
func TestDoltPushAdoptionWarnsWhenTheURLItRecordsHasCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, origin, adopted string
		// redacted is the URL as the warning names it, "" for no warning.
		redacted string
	}{
		{"https user and password", "https://x-access-token:" + remoteURLCredential + "@example.com/org/repo.git",
			"git+https://x-access-token:" + remoteURLCredential + "@example.com/org/repo.git", "git+https://example.com/org/repo.git"},
		{"no credentials", "https://example.com/org/repo.git", "git+https://example.com/org/repo.git", ""},
		{"scp-style account", "git@example.com:org/repo.git", "git+ssh://git@example.com/org/repo.git", ""},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%v", tc.name, asJSON), func(t *testing.T) {
				dir := remoteWriteWorkspace(t, true)
				runGitCommand(t, dir, "remote", "add", "origin", tc.origin)
				raw := &recordingRemoteStore{}
				setupSyncCommandTest(t, &raw.fakeSyncStore)
				store = raw
				jsonOutput = asJSON
				for _, f := range []struct{ name, value string }{
					{"yes", "true"}, {"no-adopt", "false"}, {"force", "false"}, {"remote", ""},
				} {
					if err := doltPushCmd.Flags().Set(f.name, f.value); err != nil {
						t.Fatalf("set --%s: %v", f.name, err)
					}
				}
				t.Cleanup(func() { _ = doltPushCmd.Flags().Set("yes", "false") })

				var err error
				stdout, stderr := captureStdio(t, func() { err = doltPushCmd.RunE(doltPushCmd, nil) })
				if err != nil {
					t.Fatalf("bd dolt push --yes: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
				}

				if want := "Configured Dolt remote origin from git origin.\nPushing to Dolt remote...\nPush complete.\n"; stdout != want {
					t.Errorf("stdout =\n%q\nwant\n%q", stdout, want)
				}
				// The adoption's own two lines: the URL it adopts (named as
				// the warning names it), then the commit. The warning, if
				// any, comes last and is the only new line.
				lines := strings.SplitAfter(stderr, "\n")
				if lines[len(lines)-1] == "" {
					lines = lines[:len(lines)-1]
				}
				printed := tc.adopted
				if tc.redacted != "" {
					printed = tc.redacted
				}
				want := []string{
					"Adopting Dolt remote origin from git origin: " + printed + "\n",
					"Committing .beads/config.yaml (sync.remote) under your git identity.\n",
				}
				if tc.redacted != "" {
					want = append(want, fmt.Sprintf(remoteAdoptCredentialsWarning, tc.redacted))
				}
				if !slices.Equal(lines, want) {
					t.Errorf("stderr lines =\n%q\nwant\n%q", lines, want)
				}
				if strings.Contains(stdout+stderr, remoteURLCredential) {
					t.Errorf("the output prints the URL's credentials:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
				}

				if len(raw.added) != 1 || raw.added[0].Name != "origin" || raw.added[0].URL != tc.adopted {
					t.Errorf("AddRemote calls = %+v, want one for origin at %q", raw.added, tc.adopted)
				}
				if raw.pushCalls != 1 {
					t.Errorf("push calls = %d, want 1", raw.pushCalls)
				}
				assertSyncRemoteRecorded(t, dir, tc.adopted, true)
			})
		}
	}
}

const (
	// credentialedRemoteURL and plainRemoteURL are one remote URL with and
	// without credentials: everything bd prints for the first must be exactly
	// what it prints for the second.
	credentialedRemoteURL = "https://x-access-token:" + remoteURLCredential + "@example.com/org/repo.git"
	plainRemoteURL        = "https://example.com/org/repo.git"
)

// TestRemoteURLDisplayHelpers pins the helpers behind the config and list
// views: the value of a key that holds a remote URL prints without
// credentials, any other value prints as stored, a list keeps its shape, and
// what they are given is left as it is.
func TestRemoteURLDisplayHelpers(t *testing.T) {
	for _, key := range []string{"sync.remote", "sync.git-remote", "federation.remote"} {
		for in, want := range map[string]string{
			credentialedRemoteURL: plainRemoteURL,
			plainRemoteURL:        plainRemoteURL,
			"upstream":            "upstream",
		} {
			if got := displayConfigValue(key, in); got != want {
				t.Errorf("displayConfigValue(%q, %q) = %q, want %q", key, in, got, want)
			}
		}
	}
	if got := displayConfigValue("custom.endpoint", credentialedRemoteURL); got != credentialedRemoteURL {
		t.Errorf("displayConfigValue changed a value that is not a remote URL setting: %q", got)
	}

	settings := map[string]string{"sync.remote": credentialedRemoteURL, "issue_prefix": "bd"}
	got := displayConfigMap(settings)
	if got["sync.remote"] != plainRemoteURL || got["issue_prefix"] != "bd" || len(got) != 2 {
		t.Errorf("displayConfigMap = %v", got)
	}
	if settings["sync.remote"] != credentialedRemoteURL {
		t.Error("displayConfigMap changed the map it was given")
	}

	if got := redactRemoteURLs(nil); got != nil {
		t.Errorf("redactRemoteURLs(nil) = %#v, want nil (JSON prints null for none)", got)
	}
	if got := redactRemoteURLs([]string{credentialedRemoteURL, "../other-repo"}); !slices.Equal(got, []string{plainRemoteURL, "../other-repo"}) {
		t.Errorf("redactRemoteURLs = %q", got)
	}
}

// withStdin runs fn with os.Stdin reading input.
func withStdin(t *testing.T, input string, fn func()) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(input); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	saved := os.Stdin
	os.Stdin = f
	defer func() {
		os.Stdin = saved
		_ = f.Close()
	}()
	fn()
}

// TestPrintedRemoteURLsCarryNoCredentials covers the messages bd builds
// around a remote URL: each, built for a URL with credentials, is byte for byte
// the message built for the same URL without them. The credentials never
// print, and nothing else in the message changes.
func TestPrintedRemoteURLsCarryNoCredentials(t *testing.T) {
	gate := &schema.RemoteMigrateGateError{CurrentVersion: 66, LatestVersion: 67, Pending: 1}
	for _, tc := range []struct {
		name   string
		render func(url string) string
	}{
		{"the remote only in a leftover database", func(u string) string {
			return (&remoteOnlyInLeftoverDatabaseError{dir: "/srv/beads/dolt", remotes: []storage.RemoteInfo{{Name: "origin", URL: u}}}).Error()
		}},
		{"the command that adds a remote on the server", func(u string) string {
			return serverRemoteAddCommand("linux", storage.RemoteInfo{Name: "origin", URL: u})
		}},
		{"the statement that adds a remote on its own git ref", func(u string) string {
			return serverRemoteAddCommand("linux", storage.RemoteInfo{Name: "origin", URL: u, Ref: "refs/dolt/beads"})
		}},
		{"the adoption refusal", func(u string) string { return adoptionRefusedError(u, pushAdoptOptIn).Error() }},
		{"the adoption announcement", func(u string) string {
			return captureStderr(t, func() { _, _ = applyAdoptionConsent(u, adoptPolicy{AssumeYes: true}, pushAdoptOptIn) })
		}},
		{"the adoption prompt", func(u string) string {
			var out string
			withStdin(t, "n\n", func() {
				out = captureStderr(t, func() { _ = confirmRemoteAdoption(u, syncAdoptOptIn) })
			})
			return out
		}},
		{"the init line for a database already on the server", func(u string) string {
			return initCloneTargetHeldLine("beads", &initCloneTargetHeldError{location: "127.0.0.1:3307"}, u)
		}},
		{"the init guard's tip", func(u string) string {
			return initGuardServerMessage("beads", "127.0.0.1", 3307, "bd", u).Error()
		}},
		{"the bootstrap guidance for a remote behind this bd", func(u string) string {
			var b bytes.Buffer
			printBootstrapRemoteBehindGuidance(&b, gate, u, "bd bootstrap")
			return b.String()
		}},
		{"the federation.remote hint", func(u string) string {
			return fmt.Sprint(checkConfigSetSideEffects("federation.remote", u))
		}},
		{"the sync.git-remote hint", func(u string) string {
			return fmt.Sprint(checkConfigSetSideEffects("sync.git-remote", u))
		}},
		{"bd dolt remote list --json", func(u string) string {
			return fmt.Sprint(formatDoltRemoteListJSON([]storage.RemoteInfo{{Name: "origin", URL: u}}))
		}},
		{"bd context", func(u string) string {
			view := contextInfoView(domain.ContextInfo{SyncRemote: u})
			return view.SyncRemote + " " + view.SyncGitRemote
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			with, without := tc.render(credentialedRemoteURL), tc.render(plainRemoteURL)
			if strings.Contains(with, remoteURLCredential) {
				t.Errorf("the message prints the URL's credentials:\n%s", with)
			}
			if with != without {
				t.Errorf("the message for a URL with credentials =\n%s\nwant the message for the same URL without them:\n%s", with, without)
			}
			if !strings.Contains(without, plainRemoteURL) {
				t.Errorf("the message does not name the URL:\n%s", without)
			}
		})
	}
}

// TestDoltRemoteListPrintsURLsWithoutCredentials covers `bd dolt remote list`,
// text and --json: a remote whose URL carries credentials lists exactly as the
// same URL without them.
func TestDoltRemoteListPrintsURLsWithoutCredentials(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%v", asJSON), func(t *testing.T) {
			saveAndRestoreGlobals(t)
			resetCommandContext()
			savedJSON := jsonOutput
			t.Cleanup(func() { jsonOutput = savedJSON })
			jsonOutput = asJSON
			out := map[string]string{}
			for _, url := range []string{credentialedRemoteURL, plainRemoteURL} {
				store = &recordingRemoteStore{fakeSyncStore: fakeSyncStore{remotes: []storage.RemoteInfo{{Name: "origin", URL: url}}}}
				var err error
				stdout, stderr := captureStdio(t, func() { err = doltRemoteListCmd.RunE(doltRemoteListCmd, nil) })
				if err != nil {
					t.Fatalf("bd dolt remote list: %v\n%s%s", err, stdout, stderr)
				}
				out[url] = stdout + stderr
			}
			if strings.Contains(out[credentialedRemoteURL], remoteURLCredential) {
				t.Errorf("the listing prints the URL's credentials:\n%s", out[credentialedRemoteURL])
			}
			if out[credentialedRemoteURL] != out[plainRemoteURL] || !strings.Contains(out[plainRemoteURL], plainRemoteURL) {
				t.Errorf("listing =\n%s\nwant\n%s", out[credentialedRemoteURL], out[plainRemoteURL])
			}
		})
	}
}

// TestConfigPrintsSyncRemoteWithoutCredentials covers `bd config set` and
// `bd config get` of sync.remote, text and --json: they print a URL with
// credentials exactly as the same URL without them, and store it as given.
func TestConfigPrintsSyncRemoteWithoutCredentials(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%v", asJSON), func(t *testing.T) {
			out := map[string]string{}
			for _, url := range []string{credentialedRemoteURL, plainRemoteURL} {
				dir := remoteWriteWorkspace(t, false)
				saveAndRestoreGlobals(t)
				resetCommandContext()
				savedJSON := jsonOutput
				t.Cleanup(func() { jsonOutput = savedJSON })
				config.ResetForTesting()
				t.Cleanup(config.ResetForTesting)
				if err := config.Initialize(); err != nil {
					t.Fatalf("config.Initialize: %v", err)
				}
				jsonOutput = asJSON
				var setErr, getErr error
				stdout, stderr := captureStdio(t, func() {
					setErr = configSetCmd.RunE(configSetCmd, []string{"sync.remote", url})
					if err := config.Initialize(); err != nil {
						t.Errorf("config.Initialize: %v", err)
					}
					getErr = configGetCmd.RunE(configGetCmd, []string{"sync.remote"})
				})
				if setErr != nil || getErr != nil {
					t.Fatalf("bd config set/get sync.remote: %v, %v\n%s%s", setErr, getErr, stdout, stderr)
				}
				assertSyncRemoteRecorded(t, dir, url, false)
				out[url] = stdout + stderr
			}
			if strings.Contains(out[credentialedRemoteURL], remoteURLCredential) {
				t.Errorf("bd config prints the URL's credentials:\n%s", out[credentialedRemoteURL])
			}
			if out[credentialedRemoteURL] != out[plainRemoteURL] || !strings.Contains(out[plainRemoteURL], plainRemoteURL) {
				t.Errorf("output =\n%s\nwant\n%s", out[credentialedRemoteURL], out[plainRemoteURL])
			}
		})
	}
}

// TestInitAndBootstrapWarnWhenTheURLTheyRecordHasCredentials covers the other
// two writes that record sync.remote in .beads/config.yaml: `bd init`
// (persistInitSyncRemote, for --remote and for the git origin) and
// `bd bootstrap` (finalizeSyncedBootstrap). Each says so on stderr when the
// URL carries credentials, naming the URL without them, and records the URL as
// given; without credentials it says nothing.
func TestInitAndBootstrapWarnWhenTheURLTheyRecordHasCredentials(t *testing.T) {
	// newBeadsDir makes a beads dir inside a git repository, as init and
	// bootstrap write it: the warnings speak of a file git tracks.
	newBeadsDir := func(t *testing.T, configYAML string) string {
		t.Helper()
		root := t.TempDir()
		t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
		initBareGitRepoForTest(t, root)
		beadsDir := filepath.Join(root, ".beads")
		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte(configYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		return beadsDir
	}
	writes := []struct {
		name  string
		write func(beadsDir, url string) error
	}{
		{"bd init --remote", func(beadsDir, url string) error {
			return persistInitSyncRemote(beadsDir, url, url, true, true, false)
		}},
		{"bd init from the git origin", func(beadsDir, url string) error {
			return persistInitSyncRemote(beadsDir, "", url, false, false, true)
		}},
		{"bd bootstrap", func(beadsDir, url string) error {
			return finalizeSyncedBootstrap(beadsDir, url, configfile.DefaultConfig(), "beads")
		}},
	}
	warning := fmt.Sprintf(remoteAdoptCredentialsWarning, plainRemoteURL)
	for _, w := range writes {
		for _, url := range []string{credentialedRemoteURL, plainRemoteURL} {
			t.Run(fmt.Sprintf("%s/credentials=%v", w.name, url == credentialedRemoteURL), func(t *testing.T) {
				beadsDir := newBeadsDir(t, "# Beads Config\n")
				var err error
				stderr := captureStderr(t, func() { err = w.write(beadsDir, url) })
				if err != nil {
					t.Fatalf("%s: %v", w.name, err)
				}
				wantWarnings := 0
				if url == credentialedRemoteURL {
					wantWarnings = 1
				}
				if got := strings.Count(stderr, warning); got != wantWarnings {
					t.Errorf("stderr has %d credentials warnings, want %d:\n%s", got, wantWarnings, stderr)
				}
				if strings.Contains(stderr, remoteURLCredential) {
					t.Errorf("stderr prints the URL's credentials:\n%s", stderr)
				}
				if got := config.GetStringFromDir(beadsDir, "sync.remote"); got != url {
					t.Errorf("sync.remote = %q, want %q", got, url)
				}
			})
		}
	}

	// Where git does not track config.yaml, neither warning's claim holds:
	// a stealth workspace ignores .beads, and a directory outside a
	// repository has no git history. The URL is still recorded as given.
	for _, where := range []string{"a stealth workspace", "outside a git repository"} {
		for _, w := range writes {
			t.Run(where+"/"+w.name, func(t *testing.T) {
				var beadsDir string
				if where == "a stealth workspace" {
					beadsDir = newBeadsDir(t, "# Beads Config\n")
					if err := os.WriteFile(filepath.Join(filepath.Dir(beadsDir), ".git", "info", "exclude"), []byte(".beads/\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					root := t.TempDir()
					t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
					beadsDir = filepath.Join(root, ".beads")
					if err := os.MkdirAll(beadsDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("# Beads Config\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				var err error
				stderr := captureStderr(t, func() { err = w.write(beadsDir, credentialedRemoteURL) })
				if err != nil {
					t.Fatalf("%s: %v", w.name, err)
				}
				if stderr != "" {
					t.Errorf("stderr = %q, want nothing: git does not track config.yaml here", stderr)
				}
				if got := config.GetStringFromDir(beadsDir, "sync.remote"); got != credentialedRemoteURL {
					t.Errorf("sync.remote = %q, want %q", got, credentialedRemoteURL)
				}
			})
		}
	}

	t.Run("bd init leaves an existing sync.remote as it is, and says nothing", func(t *testing.T) {
		beadsDir := newBeadsDir(t, "sync:\n  remote: "+credentialedRemoteURL+"\n")
		var err error
		stderr := captureStderr(t, func() { err = persistInitSyncRemote(beadsDir, "", plainRemoteURL, false, false, true) })
		if err != nil {
			t.Fatal(err)
		}
		if stderr != "" {
			t.Errorf("stderr = %q, want nothing: init wrote nothing", stderr)
		}
	})
}

// TestDoltRemoteAddGitOriginTextsNameTheURLWithoutCredentials covers the two
// texts `bd dolt remote add` prints for a URL that is the git origin: the
// refusal, and the warning --allow-git-origin proceeds with. Each names the
// URL exactly as it names the same URL without credentials; with
// --allow-git-origin, a URL with credentials adds only the credentials
// warning.
func TestDoltRemoteAddGitOriginTextsNameTheURLWithoutCredentials(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow-git-origin=%v", allow), func(t *testing.T) {
			out := map[string]string{}
			for _, url := range []string{credentialedRemoteURL, plainRemoteURL} {
				dir := remoteWriteWorkspace(t, true)
				runGitCommand(t, dir, "remote", "add", "origin", url)
				saveAndRestoreGlobals(t)
				resetCommandContext()
				savedJSON := jsonOutput
				t.Cleanup(func() { jsonOutput = savedJSON })
				jsonOutput = false
				config.ResetForTesting()
				t.Cleanup(config.ResetForTesting)
				if err := config.Initialize(); err != nil {
					t.Fatalf("config.Initialize: %v", err)
				}
				if err := doltRemoteAddCmd.Flags().Set("allow-git-origin", fmt.Sprint(allow)); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = doltRemoteAddCmd.Flags().Set("allow-git-origin", "false") })
				store = &recordingRemoteStore{}
				var err error
				stdout, stderr := captureStdio(t, func() { err = doltRemoteAddCmd.RunE(doltRemoteAddCmd, []string{"origin", url}) })
				if (err == nil) != allow {
					t.Fatalf("bd dolt remote add (allow-git-origin=%v) = %v\n%s%s", allow, err, stdout, stderr)
				}
				out[url] = stdout + stderr
			}
			if strings.Contains(out[credentialedRemoteURL], remoteURLCredential) {
				t.Errorf("the output prints the URL's credentials:\n%s", out[credentialedRemoteURL])
			}
			with := strings.Replace(out[credentialedRemoteURL], fmt.Sprintf(remoteAddCredentialsWarning, plainRemoteURL), "", 1)
			if with != out[plainRemoteURL] || !strings.Contains(out[plainRemoteURL], plainRemoteURL) {
				t.Errorf("output =\n%s\nwant\n%s", out[credentialedRemoteURL], out[plainRemoteURL])
			}
		})
	}
}

// initRemoteStore is the store bd init wires its Dolt remote through: no
// remote yet, and an AddRemote that fails with addErr when it is set.
type initRemoteStore struct {
	recordingRemoteStore
	addErr error
}

func (s *initRemoteStore) HasRemote(context.Context, string) (bool, error) { return false, nil }

func (s *initRemoteStore) AddRemote(ctx context.Context, name, url string) error {
	if s.addErr != nil {
		return s.addErr
	}
	return s.recordingRemoteStore.AddRemote(ctx, name, url)
}

// TestConfigureInitDoltRemoteNamesTheURLWithoutCredentials covers bd init's
// "Configured Dolt remote: origin → <url>" line and its warning when adding
// the remote fails with an error that repeats the URL: each names the URL
// exactly as it names the same URL without credentials. The remote itself is
// added with the URL as given.
func TestConfigureInitDoltRemoteNamesTheURLWithoutCredentials(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("add fails=%v", fail), func(t *testing.T) {
			out := map[string]string{}
			for _, url := range []string{credentialedRemoteURL, plainRemoteURL} {
				st := &initRemoteStore{}
				if fail {
					st.addErr = fmt.Errorf("remote origin at %s is unreachable", url)
				}
				stdout, stderr := captureStdio(t, func() { configureInitDoltRemote(context.Background(), st, url, false) })
				if !fail && (len(st.added) != 1 || st.added[0].URL != url) {
					t.Errorf("AddRemote calls = %+v, want one at %q", st.added, url)
				}
				out[url] = stdout + stderr
			}
			if strings.Contains(out[credentialedRemoteURL], remoteURLCredential) {
				t.Errorf("the output prints the URL's credentials:\n%s", out[credentialedRemoteURL])
			}
			if out[credentialedRemoteURL] != out[plainRemoteURL] || !strings.Contains(out[plainRemoteURL], plainRemoteURL) {
				t.Errorf("output =\n%s\nwant\n%s", out[credentialedRemoteURL], out[plainRemoteURL])
			}
		})
	}
}

// TestRepoListNamesRemoteURLsWithoutCredentials covers `bd repo list`, text
// and --json, for an additional repository given by a remote URL: it lists
// exactly as the same URL without credentials.
func TestRepoListNamesRemoteURLsWithoutCredentials(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%v", asJSON), func(t *testing.T) {
			out := map[string]string{}
			for _, url := range []string{credentialedRemoteURL, plainRemoteURL} {
				dir := remoteWriteWorkspace(t, false)
				if err := os.WriteFile(filepath.Join(dir, ".beads", "config.yaml"), []byte("issue-prefix: tst\nrepos:\n  additional:\n    - \""+url+"\"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				saveAndRestoreGlobals(t)
				resetCommandContext()
				savedJSON := jsonOutput
				t.Cleanup(func() { jsonOutput = savedJSON })
				jsonOutput = asJSON
				config.ResetForTesting()
				t.Cleanup(config.ResetForTesting)
				if err := config.Initialize(); err != nil {
					t.Fatalf("config.Initialize: %v", err)
				}
				var err error
				stdout, stderr := captureStdio(t, func() { err = repoListCmd.RunE(repoListCmd, nil) })
				if err != nil {
					t.Fatalf("bd repo list: %v\n%s%s", err, stdout, stderr)
				}
				out[url] = stdout + stderr
			}
			if strings.Contains(out[credentialedRemoteURL], remoteURLCredential) {
				t.Errorf("bd repo list prints the URL's credentials:\n%s", out[credentialedRemoteURL])
			}
			if out[credentialedRemoteURL] != out[plainRemoteURL] || !strings.Contains(out[plainRemoteURL], plainRemoteURL) {
				t.Errorf("output =\n%s\nwant\n%s", out[credentialedRemoteURL], out[plainRemoteURL])
			}
		})
	}
}

// repoAddCredentialsWarning is the warning `bd repo add` prints once it has
// recorded a URL that may contain credentials under repos.additional in a
// config.yaml git tracks.
const repoAddCredentialsWarning = "Warning: bd recorded the repository's URL (%s) under repos.additional in .beads/config.yaml, which git tracks, and the URL may contain credentials. Use a URL without credentials and supply them through the environment or a git credential helper.\n"

// TestRepoAddWarnsOfCredentialsInTrackedConfig covers `bd repo add` of a
// remote URL, text and --json. The entry is stored as given in every case.
// Where git tracks config.yaml and the URL may contain credentials, stderr
// holds the warning, which names the URL without them; a URL without
// credentials, a stealth workspace and a directory outside a repository get
// no warning. Stdout is what the same URL without credentials prints.
func TestRepoAddWarnsOfCredentialsInTrackedConfig(t *testing.T) {
	const adding = "Adding remote repository: %s\n"
	urls := []struct{ name, url, printed string }{
		{"a user name and a token", credentialedRemoteURL, plainRemoteURL},
		{"a user name alone", "https://" + remoteURLCredential + "@example.com/org/repo.git", plainRemoteURL},
		{"an ssh password", "ssh://git:" + remoteURLCredential + "@example.com/org/repo.git", "ssh://git@example.com/org/repo.git"},
		{"no credentials", plainRemoteURL, plainRemoteURL},
	}
	for _, where := range []string{"git tracks config.yaml", "a stealth workspace", "outside a git repository"} {
		for _, u := range urls {
			for _, asJSON := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/json=%v", where, u.name, asJSON), func(t *testing.T) {
					add := func(url string) (string, string) {
						t.Helper()
						dir := remoteWriteWorkspace(t, where != "outside a git repository")
						if where == "a stealth workspace" {
							if err := os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte(".beads/\n"), 0o600); err != nil {
								t.Fatal(err)
							}
						}
						saveAndRestoreGlobals(t)
						resetCommandContext()
						savedJSON := jsonOutput
						t.Cleanup(func() { jsonOutput = savedJSON })
						jsonOutput = asJSON
						config.ResetForTesting()
						t.Cleanup(config.ResetForTesting)
						if err := config.Initialize(); err != nil {
							t.Fatalf("config.Initialize: %v", err)
						}
						var err error
						stdout, stderr := captureStdio(t, func() { err = repoAddCmd.RunE(repoAddCmd, []string{url}) })
						if err != nil {
							t.Fatalf("bd repo add: %v\n%s%s", err, stdout, stderr)
						}
						repos, err := config.GetReposFromYAML(filepath.Join(dir, ".beads", "config.yaml"))
						if err != nil {
							t.Fatal(err)
						}
						if !slices.Equal(repos.Additional, []string{url}) {
							t.Errorf("repos.additional = %q, want the URL as given, %q", repos.Additional, url)
						}
						return stdout, stderr
					}
					stdout, stderr := add(u.url)
					if strings.Contains(stdout+stderr, remoteURLCredential) {
						t.Errorf("the output prints the URL's credentials:\n%s%s", stdout, stderr)
					}
					want := fmt.Sprintf(adding, u.printed)
					if where == "git tracks config.yaml" && u.url != u.printed {
						want += fmt.Sprintf(repoAddCredentialsWarning, u.printed)
					}
					if stderr != want {
						t.Errorf("stderr =\n%q\nwant\n%q", stderr, want)
					}
					if plainStdout, _ := add(u.printed); stdout != plainStdout || !strings.Contains(stdout, u.printed) {
						t.Errorf("stdout =\n%s\nwant what the URL without credentials prints:\n%s", stdout, plainStdout)
					}
				})
			}
		}
	}
}

// failingRemoteAddStore is a store whose AddRemote fails with an error that
// repeats the URL, as a Dolt error can.
type failingRemoteAddStore struct{ recordingRemoteStore }

func (s *failingRemoteAddStore) AddRemote(_ context.Context, name, url string) error {
	return fmt.Errorf("remote %s at %s already exists", name, url)
}

// TestDoltRemoteAddErrorNamesTheURLWithoutCredentials covers `bd dolt remote
// add` failing with a store error that repeats the URL, text and --json: the
// error names the URL exactly as it names the same URL without credentials.
func TestDoltRemoteAddErrorNamesTheURLWithoutCredentials(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%v", asJSON), func(t *testing.T) {
			out := map[string]string{}
			for _, url := range []string{credentialedRemoteURL, plainRemoteURL} {
				remoteWriteWorkspace(t, true)
				saveAndRestoreGlobals(t)
				resetCommandContext()
				savedJSON := jsonOutput
				t.Cleanup(func() { jsonOutput = savedJSON })
				jsonOutput = asJSON
				config.ResetForTesting()
				t.Cleanup(config.ResetForTesting)
				if err := config.Initialize(); err != nil {
					t.Fatalf("config.Initialize: %v", err)
				}
				store = &failingRemoteAddStore{}
				var err error
				stdout, stderr := captureStdio(t, func() { err = doltRemoteAddCmd.RunE(doltRemoteAddCmd, []string{"origin", url}) })
				if err == nil {
					t.Fatalf("bd dolt remote add succeeded with a failing store:\n%s%s", stdout, stderr)
				}
				out[url] = stdout + stderr
			}
			if strings.Contains(out[credentialedRemoteURL], remoteURLCredential) {
				t.Errorf("the error prints the URL's credentials:\n%s", out[credentialedRemoteURL])
			}
			if out[credentialedRemoteURL] != out[plainRemoteURL] || !strings.Contains(out[plainRemoteURL], plainRemoteURL) {
				t.Errorf("output =\n%s\nwant\n%s", out[credentialedRemoteURL], out[plainRemoteURL])
			}
		})
	}
}

// TestDoltRemoteAddWhoseCommitFailsClaimsNoCommit covers `bd dolt remote add
// origin <url>` in a git repository where git takes config.yaml but the commit
// fails: the warning says git tracks the file, as it does, and claims no
// commit.
func TestDoltRemoteAddWhoseCommitFailsClaimsNoCommit(t *testing.T) {
	dir := remoteWriteWorkspace(t, true)
	// A commit that has to be signed by a program that always fails.
	runGitCommand(t, dir, "config", "commit.gpgsign", "true")
	runGitCommand(t, dir, "config", "gpg.program", "false")
	_, stderr := runDoltRemoteAdd(t, &recordingRemoteStore{}, false, "origin", credentialedRemoteURL)
	if want := fmt.Sprintf(remoteAdoptCredentialsWarning, plainRemoteURL); !strings.Contains(stderr, want) {
		t.Errorf("stderr =\n%s\nwant the warning that claims no commit:\n%s", stderr, want)
	}
	if strings.Contains(stderr, "commits that file") || strings.Contains(stderr, remoteURLCredential) {
		t.Errorf("stderr claims a commit, or prints the URL's credentials:\n%s", stderr)
	}
	assertSyncRemoteRecorded(t, dir, credentialedRemoteURL, false)
}

// TestConfigValidateNamesFederationRemoteWithoutCredentials covers
// `bd config validate` (validateSyncConfig) for a federation.remote that fails
// validation, malformed or outside federation.allowed-remote-patterns: each
// issue names the URL exactly as it names the same URL without credentials.
func TestConfigValidateNamesFederationRemoteWithoutCredentials(t *testing.T) {
	const cred = "x-access-token:" + remoteURLCredential + "@"
	for _, tc := range []struct{ name, yaml string }{
		{"malformed", "federation:\n  remote: \"https://%s127.0.0.1:9x/org/repo.git\"\n"},
		{"outside the allowed patterns", "federation:\n  remote: \"https://%s127.0.0.1:9/org/repo.git\"\n  allowed-remote-patterns:\n    - \"dolthub://myorg/*\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := map[string]string{}
			for _, userinfo := range []string{cred, ""} {
				dir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".beads", "config.yaml"), []byte(fmt.Sprintf(tc.yaml, userinfo)), 0o600); err != nil {
					t.Fatal(err)
				}
				issues[userinfo] = strings.Join(validateSyncConfig(dir), "\n")
			}
			if strings.Contains(issues[cred], remoteURLCredential) {
				t.Errorf("bd config validate prints the URL's credentials:\n%s", issues[cred])
			}
			if issues[cred] != issues[""] || !strings.Contains(issues[""], "federation.remote") {
				t.Errorf("issues =\n%s\nwant\n%s", issues[cred], issues[""])
			}
		})
	}
}

// forkConfigStore is the store autoConfigureForkContributor reads the
// recorded routing.contributor from.
type forkConfigStore struct {
	storage.DoltStorage
	routing string
}

func (s *forkConfigStore) GetConfig(_ context.Context, key string) (string, error) {
	if key == "routing.contributor" {
		return s.routing, nil
	}
	return "", nil
}

// TestForkUpstreamPrintedWithoutCredentials covers the lines bd init prints
// for a fork's git upstream (promptForkExclude, and autoConfigureForkContributor
// with --role=maintainer, with routing already recorded, and with routing set
// in config.yaml): each names the upstream exactly as it names the same URL
// without credentials.
func TestForkUpstreamPrintedWithoutCredentials(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T) string
	}{
		{"the fork-exclude prompt", func(t *testing.T) string {
			var out string
			withStdin(t, "n\n", func() {
				out, _ = captureStdio(t, func() { _, _ = promptForkExclude(detectedUpstream(t), false) })
			})
			return out
		}},
		{"--role=maintainer", func(t *testing.T) string {
			out, _ := captureStdio(t, func() { _ = autoConfigureForkContributor(context.Background(), nil, false, "maintainer") })
			return out
		}},
		{"routing already recorded", func(t *testing.T) string {
			out, _ := captureStdio(t, func() {
				_ = autoConfigureForkContributor(context.Background(), &forkConfigStore{routing: "~/planning"}, false, "")
			})
			return out
		}},
		{"routing set in config.yaml", func(t *testing.T) string {
			beadsDir := os.Getenv("BEADS_DIR")
			if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("routing:\n  contributor: ~/planning\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			config.ResetForTesting()
			t.Cleanup(config.ResetForTesting)
			if err := config.Initialize(); err != nil {
				t.Fatalf("config.Initialize: %v", err)
			}
			out, _ := captureStdio(t, func() {
				_ = autoConfigureForkContributor(context.Background(), &forkConfigStore{}, false, "")
			})
			return out
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := map[string]string{}
			for _, url := range []string{credentialedRemoteURL, plainRemoteURL} {
				dir := remoteWriteWorkspace(t, true)
				runGitCommand(t, dir, "remote", "add", "upstream", url)
				out[url] = tc.run(t)
			}
			if strings.Contains(out[credentialedRemoteURL], remoteURLCredential) {
				t.Errorf("the output prints the upstream's credentials:\n%s", out[credentialedRemoteURL])
			}
			if out[credentialedRemoteURL] != out[plainRemoteURL] || !strings.Contains(out[plainRemoteURL], plainRemoteURL) {
				t.Errorf("output =\n%s\nwant\n%s", out[credentialedRemoteURL], out[plainRemoteURL])
			}
		})
	}
}

// detectedUpstream is the upstream URL bd init detects in the current
// repository, as it hands it to promptForkExclude.
func detectedUpstream(t *testing.T) string {
	t.Helper()
	isFork, upstream := detectForkSetup()
	if !isFork {
		t.Fatal("fixture: no upstream remote detected")
	}
	return upstream
}

// TestDoltRemoteAddWarnsWhereGitTracksANestedBeadsDir covers the monorepo
// layouts, where .beads is not at the root of the git repository: in a
// subdirectory, and selected through BEADS_DIR from outside any repository.
// bd commits nothing there, but git tracks config.yaml, so remote add warns
// without claiming a commit.
func TestDoltRemoteAddWarnsWhereGitTracksANestedBeadsDir(t *testing.T) {
	for _, cwdOutsideGit := range []bool{false, true} {
		t.Run(fmt.Sprintf("cwd outside git=%v", cwdOutsideGit), func(t *testing.T) {
			root := remoteWriteWorkspace(t, true)
			sub := filepath.Join(root, "services", "tracker")
			beadsDir := filepath.Join(sub, ".beads")
			if err := os.MkdirAll(beadsDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("issue-prefix: tst\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BEADS_DIR", beadsDir)
			if cwdOutsideGit {
				t.Chdir(t.TempDir())
			} else {
				t.Chdir(sub)
			}
			internalbeads.ResetCaches()
			internalgit.ResetCaches()
			_, stderr := runDoltRemoteAdd(t, &recordingRemoteStore{}, false, "origin", credentialedRemoteURL)
			if want := fmt.Sprintf(remoteAdoptCredentialsWarning, plainRemoteURL); stderr != want {
				t.Errorf("stderr =\n%q\nwant\n%q", stderr, want)
			}
			assertSyncRemoteRecorded(t, sub, credentialedRemoteURL, false)
		})
	}
}

// TestDoltPushAdoptionInAStealthWorkspaceNamesNoCommit covers `bd dolt push
// --yes` adopting the git origin in a stealth workspace, whose .beads git
// ignores: bd commits nothing there, so it neither says it is committing the
// file nor warns that git tracks it. The URL is still recorded as given.
func TestDoltPushAdoptionInAStealthWorkspaceNamesNoCommit(t *testing.T) {
	dir := remoteWriteWorkspace(t, true)
	if err := os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte(".beads/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitCommand(t, dir, "remote", "add", "origin", credentialedRemoteURL)
	raw := &recordingRemoteStore{}
	setupSyncCommandTest(t, &raw.fakeSyncStore)
	store = raw
	for _, f := range []struct{ name, value string }{
		{"yes", "true"}, {"no-adopt", "false"}, {"force", "false"}, {"remote", ""},
	} {
		if err := doltPushCmd.Flags().Set(f.name, f.value); err != nil {
			t.Fatalf("set --%s: %v", f.name, err)
		}
	}
	t.Cleanup(func() { _ = doltPushCmd.Flags().Set("yes", "false") })
	var err error
	_, stderr := captureStdio(t, func() { err = doltPushCmd.RunE(doltPushCmd, nil) })
	if err != nil {
		t.Fatalf("bd dolt push --yes: %v\n%s", err, stderr)
	}
	if want := "Adopting Dolt remote origin from git origin: git+" + plainRemoteURL + "\n"; stderr != want {
		t.Errorf("stderr =\n%q\nwant only the adoption line\n%q", stderr, want)
	}
	assertSyncRemoteRecorded(t, dir, "git+"+credentialedRemoteURL, false)
}
