package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/doltremote"
	"github.com/steveyegge/beads/internal/gitenv"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/remotecache"
	"github.com/steveyegge/beads/internal/utils"
)

// resolveSyncRemote returns the effective sync remote URL.
// Resolution order:
//  1. sync.remote (primary — any Dolt-compatible remote URL)
//  2. sync.git-remote (deprecated fallback)
//  3. "" (not configured)
func resolveSyncRemote() string {
	if v := config.GetString("sync.remote"); v != "" {
		return v
	}
	return config.GetString("sync.git-remote")
}

// resolveSyncRemoteChecked is resolveSyncRemote for paths that hand the value
// to git or dolt: a committed config.yaml can set it, so a value git would
// parse as an option is refused, naming the key that set it.
func resolveSyncRemoteChecked() (string, error) {
	key := "sync.remote"
	v := config.GetString(key)
	if v == "" {
		key = "sync.git-remote"
		v = config.GetString(key)
	}
	if err := checkRemoteNotOption(key, v); err != nil {
		return "", err
	}
	return v, nil
}

// checkRemoteNotOption rejects a remote URL that a program it reaches would
// read as an option (remotecache.OptionShapedPart): one that begins with
// "-", including after a "git+" scheme prefix, which git and dolt would read
// as an option (e.g. --upload-pack=<command> or -u<command>), and an ssh://
// URL whose user name or host begins with "-", which Dolt's ssh transport
// hands to ssh as an option (e.g. -oProxyCommand=<command>).
func checkRemoteNotOption(source, remote string) error {
	switch part := remotecache.OptionShapedPart(remote); part {
	case "":
		return nil
	case remotecache.OptionShapedURL:
		return fmt.Errorf("%s %q is not a valid remote URL: it must not start with '-'", source, redactRemoteURL(remote))
	default:
		return fmt.Errorf("%s %q is not a valid remote URL: its %s must not start with '-'", source, redactRemoteURL(remote), part)
	}
}

// resolveSyncRemoteFromDir is like resolveSyncRemote but reads from a
// specific beads directory's config.yaml. Used by context_cmd, doctor,
// and other paths that operate on a resolved beads dir rather than CWD.
func resolveSyncRemoteFromDir(beadsDir string) string {
	if v := config.GetStringFromDir(beadsDir, "sync.remote"); v != "" {
		return v
	}
	return config.GetStringFromDir(beadsDir, "sync.git-remote")
}

const beadsConfigRelPath = ".beads/config.yaml"

// beadsConfigGitCmd constructs a git command running in dir with routing
// environment variables scrubbed, hooks/templates disabled (SEC-001/002), and
// C message locale forced so git diagnostics stay locale-independent.
func beadsConfigGitCmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
	gitArgs := append([]string{"-c", "core.hooksPath="}, args...)
	cmd := exec.CommandContext(ctx, "git", gitArgs...) // #nosec G204 G702 -- no shell is involved: binary is literal "git" and subcommands/pathspecs are fixed internal arguments
	cmd.Dir = dir
	cmd.Env = append(gitenv.ScrubRouting(os.Environ()), "GIT_TEMPLATE_DIR=", "LC_ALL=C", "LC_MESSAGES=C")
	return cmd
}

// activeGitOperation reports whether worktreeRoot has an unfinished git
// operation in progress (merge, cherry-pick, revert, or rebase). It inspects
// the per-worktree gitdir so linked worktrees check their own state rather
// than the main checkout's.
func activeGitOperation(ctx context.Context, worktreeRoot string) string {
	gitDirOut, err := beadsConfigGitCmd(ctx, worktreeRoot, "rev-parse", "--git-dir").Output()
	if err != nil {
		return ""
	}
	gitDir := strings.TrimRight(string(gitDirOut), "\r\n")
	if gitDir == "" {
		return ""
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktreeRoot, gitDir)
	}
	markers := []struct {
		path string
		op   string
	}{
		{"MERGE_HEAD", "merge"},
		{"CHERRY_PICK_HEAD", "cherry-pick"},
		{"REVERT_HEAD", "revert"},
		{"rebase-merge", "rebase"},
		{"rebase-apply", "rebase"},
	}
	for _, m := range markers {
		if _, err := os.Stat(filepath.Join(gitDir, m.path)); err == nil {
			return m.op
		}
	}
	return ""
}

func isNothingToCommitOutput(out string) bool {
	return strings.Contains(out, "nothing to commit") ||
		strings.Contains(out, "nothing added to commit") ||
		strings.Contains(out, "no changes added to commit")
}

// commitBeadsConfig commits only .beads/config.yaml without sweeping in
// unrelated staged files. Silently no-ops if the file is clean, ignored, or
// not at the repository root. Used by bd dolt remote add/remove to keep the
// working tree clean after persisting sync.remote.
func commitBeadsConfig(msg string) {
	commitBeadsConfigForActiveRepo(context.Background(), msg)
}

// commitBeadsConfigForActiveRepo resolves the active config.yaml and commits
// only that file in its own git worktree, reporting whether a commit was made.
func commitBeadsConfigForActiveRepo(ctx context.Context, msg string) (committed bool) {
	if configPath, err := config.FindConfigYAMLPath(); err == nil {
		return commitBeadsConfigInDir(ctx, filepath.Dir(configPath), msg)
	}
	rc, err := beads.GetRepoContext()
	if err != nil {
		return false
	}
	return commitBeadsConfigInDir(ctx, rc.BeadsDir, msg)
}

// commitBeadsConfigInDir commits only <worktreeRoot>/.beads/config.yaml in the
// git worktree containing beadsDir, leaving unrelated staged files untouched.
// Returns true iff a commit was created.
//
// It silently returns false when:
//   - beadsDir is not inside a git worktree or config.yaml does not exist
//   - config.yaml is not at <worktreeRoot>/.beads/config.yaml (e.g. a nested
//     monorepo subdirectory)
//   - config.yaml is ignored by git (e.g. a stealth workspace)
//   - config.yaml is already tracked and matches HEAD (no changes to commit)
//
// It warns and returns false without mutating the index when a merge,
// cherry-pick, revert, or rebase is in progress in the target worktree.
func commitBeadsConfigInDir(ctx context.Context, beadsDir, msg string) (committed bool) {
	if beadsDir == "" {
		return false
	}
	configPath := filepath.Join(beadsDir, "config.yaml")
	if _, err := os.Stat(configPath); err != nil {
		return false
	}

	// Resolve the git worktree root for beadsDir directly (not the main repo
	// root) so linked worktrees target their own branch and index rather than
	// committing in the main checkout.
	topOut, err := beadsConfigGitCmd(ctx, beadsDir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return false
	}
	worktreeRoot := strings.TrimRight(string(topOut), "\r\n")
	if worktreeRoot == "" {
		return false
	}

	// Only auto-commit when config.yaml sits at <worktreeRoot>/.beads/config.yaml.
	expectedConfigPath := filepath.Join(worktreeRoot, ".beads", "config.yaml")
	if !utils.PathsEqual(configPath, expectedConfigPath) {
		return false
	}

	// Determine whether config.yaml is already tracked in the index.
	isTracked := beadsConfigGitCmd(ctx, worktreeRoot, "ls-files", "--error-unmatch", "--", beadsConfigRelPath).Run() == nil
	if !isTracked {
		// Respect git ignore rules (e.g. stealth workspaces excluding .beads/).
		// check-ignore exits 0 if ignored, 1 if not ignored, 128 on error.
		var exitErr *exec.ExitError
		err := beadsConfigGitCmd(ctx, worktreeRoot, "check-ignore", "-q", "--", beadsConfigRelPath).Run()
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return false
		}
	} else {
		// Already tracked: skip if working tree matches HEAD (e.g. re-running
		// `bd dolt remote add origin` with the same URL). On an unborn branch
		// `git diff --quiet HEAD` exits 128 (non-nil), so we proceed to commit.
		if beadsConfigGitCmd(ctx, worktreeRoot, "diff", "--quiet", "HEAD", "--", beadsConfigRelPath).Run() == nil {
			return false
		}
	}

	// Never commit or mutate the index while a merge, cherry-pick, revert, or
	// rebase is in progress in this worktree.
	if op := activeGitOperation(ctx, worktreeRoot); op != "" {
		fmt.Fprintf(os.Stderr, "Warning: skipping auto-commit of %s because a git %s is in progress\n", beadsConfigRelPath, op)
		return false
	}

	// `git commit --only -- <path>` requires the path to be known to git.
	// For a newly created, untracked config.yaml, register it with intent-to-add
	// (`git add -N`) so `--only` commits only config.yaml without sweeping in
	// unrelated staged files. If the commit fails, remove the index entry.
	addedIntent := false
	if !isTracked {
		if err := beadsConfigGitCmd(ctx, worktreeRoot, "add", "-N", "--", beadsConfigRelPath).Run(); err != nil {
			return false
		}
		addedIntent = true
	}

	commitCmd := beadsConfigGitCmd(ctx, worktreeRoot, "commit", "--only", "-m", msg, "--", beadsConfigRelPath)
	if out, err := commitCmd.CombinedOutput(); err != nil {
		if addedIntent {
			_ = beadsConfigGitCmd(ctx, worktreeRoot, "rm", "--cached", "--quiet", "--", beadsConfigRelPath).Run()
		}
		if isNothingToCommitOutput(string(out)) {
			return false
		}
		fmt.Fprintf(os.Stderr, "Warning: failed to commit config change: %v\n", err)
		return false
	}
	return true
}

// gitTracksBeadsConfig reports whether git tracks, or would track, the
// config.yaml in beadsDir: beadsDir is in a git work tree and the file is not
// ignored. A stealth workspace ignores .beads (.git/info/exclude), and a
// directory outside a repository has no git history at all; in either case
// the warnings below would claim what is not so, and they stay silent.
func gitTracksBeadsConfig(beadsDir string) bool {
	cmd := exec.Command("git", "check-ignore", "-q", "--", "config.yaml") // #nosec G204 -- fixed arguments
	cmd.Dir = beadsDir
	cmd.Env = gitenv.ScrubRouting(os.Environ())
	// Exit 1 is "not ignored" inside a work tree; 0 is ignored, 128 is no
	// repository (or another failure).
	var exitErr *exec.ExitError
	return errors.As(cmd.Run(), &exitErr) && exitErr.ExitCode() == 1
}

// gitCommittedBeadsConfig reports whether the config.yaml in beadsDir, as it
// is now, is committed: git tracks it and it matches HEAD. It answers for
// the file bd wrote, wherever .beads sits in the repository.
func gitCommittedBeadsConfig(beadsDir string) bool {
	git := func(args ...string) bool {
		cmd := exec.Command("git", args...) // #nosec G204 -- fixed arguments
		cmd.Dir = beadsDir
		cmd.Env = gitenv.ScrubRouting(os.Environ())
		return cmd.Run() == nil
	}
	return git("ls-files", "--error-unmatch", "--", "config.yaml") && git("diff", "--quiet", "HEAD", "--", "config.yaml")
}

// remoteURLHasCredentials reports whether url carries credentials, that is,
// whether redactRemoteURL changes it.
func remoteURLHasCredentials(url string) bool {
	return redactRemoteURL(url) != url
}

// The two warnings below follow the writes that record a remote URL as
// sync.remote in .beads/config.yaml, a file git tracks. The URL is recorded
// as given, so a URL with credentials in it (https://user:token@host/...,
// which CI setups commonly use) puts them in that file. A user name alone
// counts (redactRemoteURL drops it from an HTTP(S) URL: it can be a token),
// so the warnings say the URL may contain credentials. Each names the URL
// only as redactRemoteURL spells it, and stays silent for a URL that
// redactRemoteURL leaves as it is. Both print on stderr in every output mode
// (WarnError), so --json stdout is unchanged. The callers print them only
// where git tracks the file, and the first only where bd committed it.

// warnRemoteAddURLCredentials is `bd dolt remote add`'s warning for url, the
// URL of the remote name it recorded as sync.remote in beadsDir's
// config.yaml: the one that names the commit when the file is committed as
// written, the other when git only tracks it, and none where git does not.
func warnRemoteAddURLCredentials(beadsDir, name, url string) {
	if !remoteURLHasCredentials(url) {
		return
	}
	switch {
	case gitCommittedBeadsConfig(beadsDir):
		warnCommittedRemoteURLCredentials(name, url)
	case gitTracksBeadsConfig(beadsDir):
		warnRecordedRemoteURLCredentials(url)
	}
}

// warnCommittedRemoteURLCredentials is `bd dolt remote add`'s warning, printed
// once it has recorded url, the URL of the remote name, as sync.remote and
// committed config.yaml.
func warnCommittedRemoteURLCredentials(name, url string) {
	redacted := redactRemoteURL(url)
	if redacted == url {
		return
	}
	WarnError("the URL for %s (%s) may contain credentials. bd records it as sync.remote in .beads/config.yaml, which git tracks, and commits that file, so any credentials in it are now in your git history. Use a URL without credentials and supply them through the environment or a git credential helper.",
		name, remedy.PrintedValue(redacted))
}

// warnRecordedRemoteURLCredentials is the warning for the URL of the Dolt
// remote origin that bd recorded as sync.remote in a config.yaml git tracks:
// the git origin that `bd dolt push` (or `bd sync`) adopted, the remote
// `bd init` and `bd bootstrap` wire, and a `bd dolt remote add` that did not
// commit the file. It makes no claim about a commit.
func warnRecordedRemoteURLCredentials(url string) {
	redacted := redactRemoteURL(url)
	if redacted == url {
		return
	}
	WarnError("bd recorded origin's URL (%s) as sync.remote in .beads/config.yaml, which git tracks, and the URL may contain credentials. Use a URL without credentials and supply them through the environment or a git credential helper.",
		remedy.PrintedValue(redacted))
}

// warnRecordedRemoteURLCredentialsIn is warnRecordedRemoteURLCredentials for a
// write into beadsDir that did not commit config.yaml itself (bd init, bd
// bootstrap, the adoption, a remote add that committed nothing): it warns
// only where git tracks the file (gitTracksBeadsConfig), wherever .beads sits
// in the repository.
func warnRecordedRemoteURLCredentialsIn(beadsDir, url string) {
	if remoteURLHasCredentials(url) && gitTracksBeadsConfig(beadsDir) {
		warnRecordedRemoteURLCredentials(url)
	}
}

// normalizeRemoteURL converts a remote URL to a Dolt-compatible format.
// See doltremote.Normalize for the scheme rules - this wrapper adds nothing and
// exists only so call sites in this package read against one local name.
// Restating those rules here drifts: this comment still omitted s3:// after the
// source gained it, and named gitURLToDoltRemote as the converter when the call
// below goes to doltremote.Normalize directly.
func normalizeRemoteURL(url string) string {
	return doltremote.Normalize(url)
}

// doltRemoteURL returns the form of remote that bd hands to Dolt — for
// DOLT_CLONE, for DOLT_REMOTE('add', ...), and therefore for DOLT_PUSH.
//
// A git-forge URL must reach Dolt in its git+ form. Dolt's dbfactory routes by
// scheme: raw http(s):// goes to the remotesapi client, which speaks Dolt's
// wire protocol at github.com and retries indefinitely (#4421), while
// git+https/git+ssh goes to the git remote factory, which shells out to git
// and fails cleanly.
//
// Everything else is returned byte-identical. That preserves GH#3339: a
// user-configured Dolt remotesapi endpoint (http://myserver:7007/mydb) must
// never be rewritten to git+http://, and it never classifies as a forge URL.
//
// This is the single owner of that routing rule. bd init and bd bootstrap must
// both call it: if they disagree about the URL derived from one committed
// sync.remote, that is the #5743 class of skew all over again.
func doltRemoteURL(remote string) string {
	if isGitCodeRepoURL(remote) {
		return normalizeRemoteURL(remote)
	}
	return remote
}

// redactRemoteURL strips credentials from a remote URL so it is safe to echo
// into errors, hints, logs and JSON. CI commonly configures sync.remote as
// https://x-access-token:<token>@github.com/org/repo.git, and the clone funnel
// already scrubs userinfo before reporting (versioncontrolops.sanitizeURL);
// diagnostics must not be the hole in that convention.
//
// See doltremote.Redact for the rule (HTTP(S) userinfo is dropped whole, an SSH
// account is kept and only its password dropped). Like normalizeRemoteURL, this
// wrapper adds nothing: the storage layer redacts Dolt's transfer errors with
// the same function, so the rule has one copy to fix.
func redactRemoteURL(raw string) string {
	return doltremote.Redact(raw)
}

// redactRemoteURLs is urls with each through redactRemoteURL, for printing a
// list of remote URLs; nil stays nil, so JSON output keeps its shape.
func redactRemoteURLs(urls []string) []string {
	if urls == nil {
		return nil
	}
	out := make([]string, len(urls))
	for i, u := range urls {
		out[i] = redactRemoteURL(u)
	}
	return out
}

// displayConfigValue is value as bd prints the setting key: the value of a
// key that holds a remote URL (sync.remote, sync.git-remote,
// federation.remote) through redactRemoteURL, as every other place bd prints
// a remote URL, and any other value as it is. It is for display only: the
// setting itself is stored and read unchanged.
func displayConfigValue(key, value string) string {
	switch key {
	case "sync.remote", "sync.git-remote", "federation.remote":
		return redactRemoteURL(value)
	}
	return value
}

// displayConfigMap is settings with each value as displayConfigValue prints
// it, for the views that print a whole settings map. settings is not changed.
func displayConfigMap(settings map[string]string) map[string]string {
	out := make(map[string]string, len(settings))
	for k, v := range settings {
		out[k] = displayConfigValue(k, v)
	}
	return out
}

// scrubURLCredentials redacts credential-bearing URLs embedded anywhere in s,
// for example the git stderr line bootstrap folds into a probe error, which can
// echo the very remote (credentials and all) that git failed to reach. Each URL
// gets redactRemoteURL's rule, and text with no "userinfo@" URL is returned
// unchanged, so credential-free git diagnostics keep their full detail. See
// doltremote.RedactText.
func scrubURLCredentials(s string) string {
	return doltremote.RedactText(s)
}
