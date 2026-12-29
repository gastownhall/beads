package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	internalbeads "github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	internalgit "github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/storage"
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
	remoteAddCredentialsWarning = "Warning: the URL for origin (%s) contains credentials. bd records it as sync.remote in .beads/config.yaml, which git tracks, and commits that file, so the credentials are now in your git history. Use a URL without credentials and supply them through the environment or a git credential helper.\n"
	// remoteAdoptCredentialsWarning is the git-origin adoption's warning.
	remoteAdoptCredentialsWarning = "Warning: bd recorded origin's URL (%s) as sync.remote in .beads/config.yaml, which git tracks, and the URL contains credentials. Use a URL without credentials and supply them through the environment or a git credential helper.\n"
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
			adopted := captureStderr(t, func() { warnAdoptedRemoteURLCredentials(tc.url) })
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
// without them. Everything else is as before: url is recorded and committed as
// given, and stdout, --json included, is unchanged.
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
				if strings.Contains(stderr, remoteURLCredential) {
					t.Errorf("stderr prints the URL's credentials:\n%s", stderr)
				}
				// stdout is exactly what the command printed before it warned.
				wantStdout := fmt.Sprintf("Added remote %q → %s\n", "origin", tc.url)
				if asJSON {
					wantStdout = captureStdout(t, func() error {
						return outputJSON(map[string]interface{}{"name": "origin", "url": tc.url})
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

// TestDoltRemoteAddWithoutACommitDoesNotWarn covers the two adds after which
// git has no copy of the URL to warn about: outside a git repository bd
// records sync.remote but commits nothing, and a remote other than origin is
// not recorded as sync.remote at all.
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
// URL without them. Everything else is as before: the URL is recorded and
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
				// The adoption's own two lines, as before: the URL it adopts
				// (printed as given), then the commit. The warning, if any,
				// comes last and is the only new line.
				lines := strings.SplitAfter(stderr, "\n")
				if lines[len(lines)-1] == "" {
					lines = lines[:len(lines)-1]
				}
				want := []string{
					"Adopting Dolt remote origin from git origin: " + tc.adopted + "\n",
					"Committing .beads/config.yaml (sync.remote) under your git identity.\n",
				}
				if tc.redacted != "" {
					want = append(want, fmt.Sprintf(remoteAdoptCredentialsWarning, tc.redacted))
				}
				if !slices.Equal(lines, want) {
					t.Errorf("stderr lines =\n%q\nwant\n%q", lines, want)
				}
				if n := len(lines); tc.redacted != "" && n > 0 && strings.Contains(lines[n-1], remoteURLCredential) {
					t.Errorf("the warning prints the URL's credentials:\n%s", lines[n-1])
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
