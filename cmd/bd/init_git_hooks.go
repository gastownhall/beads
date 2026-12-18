package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/gitenv"
	"github.com/steveyegge/beads/internal/storage/domain"
	domaingit "github.com/steveyegge/beads/internal/storage/domain/git"
	"github.com/steveyegge/beads/internal/ui"
)

// runEmbeddedInitHooks uses the project for Git and the captured storage for hooks.
func runEmbeddedInitHooks(ctx context.Context, workDir, beadsDir string, skip, quiet bool) {
	if skip {
		return
	}
	gitUC := domain.NewGitUseCase(workDir, domaingit.NewInitGitRepository(workDir))
	isColocated := gitUC.IsColocatedJJGit(ctx)
	if gitUC.IsJujutsuRepo(ctx) && !isColocated {
		if !quiet {
			printJJAliasInstructions()
		}
		return
	}
	if !isColocated && !gitUC.IsGitRepo(ctx) {
		return
	}
	hooks, err := resolveInitHooksContext(workDir, beadsDir)
	if err != nil {
		if !quiet {
			fmt.Fprintf(os.Stderr, "\n%s Failed to resolve git hooks: %v\n", ui.RenderWarn("⚠"), err)
		}
		return
	}
	if skipUnmanagedInitHooks(hooks, quiet) {
		return
	}
	hooksExist := hooks.installed()
	if hooksExist && !hooks.needsUpdate() {
		return
	}
	if hooksExist && !quiet {
		fmt.Printf("  Updating hooks to version %s...\n", Version)
	}
	if isColocated {
		if err := installHooksWithContext(jjHookNames, false, false, false, false, hooks); err != nil && !quiet {
			fmt.Fprintf(os.Stderr, "\n%s Failed to install jj hooks: %v\n", ui.RenderWarn("⚠"), err)
			fmt.Fprintf(os.Stderr, "You can try again with: %s\n\n", ui.RenderAccent("bd doctor --fix"))
		} else if !quiet {
			fmt.Printf("  Hooks installed (jujutsu mode - no staging)\n")
			warnHookPATHBinary()
		}
	} else {
		if err := installHooksWithContext(managedHookNames, false, false, false, true, hooks); err != nil && !quiet {
			fmt.Fprintf(os.Stderr, "\n%s Failed to install git hooks to .beads/hooks/: %v\n", ui.RenderWarn("⚠"), err)
			fmt.Fprintf(os.Stderr, "You can try again with: %s\n\n", ui.RenderAccent("bd hooks install --beads"))
		} else if !quiet {
			fmt.Printf("  Hooks installed to: .beads/hooks/\n")
			warnHookPATHBinary()
		}
	}
}

// preCommitFrameworkPattern matches pre-commit or prek framework hooks.
// Uses same patterns as hookManagerPatterns in doctor/fix/hooks.go for consistency.
// Includes all detection patterns: pre-commit run, prek run/hook-impl, config file refs, and pre-commit env vars.
var preCommitFrameworkPattern = regexp.MustCompile(`(?i)(pre-commit\s+run|prek\s+run|prek\s+hook-impl|\.pre-commit-config|INSTALL_PYTHON|PRE_COMMIT)`)

// hooksInstalled checks if bd git hooks are installed
func hooksInstalled() bool {
	hooksDir, err := git.GetGitHooksDir()
	if err != nil {
		return false
	}
	return hooksInstalledAt(hooksDir)
}

func hooksInstalledAt(hooksDir string) bool {
	preCommit := filepath.Join(hooksDir, "pre-commit")
	postMerge := filepath.Join(hooksDir, "post-merge")

	// Check if both hooks exist
	_, err1 := os.Stat(preCommit)
	_, err2 := os.Stat(postMerge)

	if err1 != nil || err2 != nil {
		return false
	}

	// Verify they're bd hooks by checking for signature comment or section marker
	// #nosec G304 - controlled path from git directory
	preCommitContent, err := os.ReadFile(preCommit)
	if err != nil {
		return false
	}
	preCommitStr := string(preCommitContent)
	if !strings.Contains(preCommitStr, "bd (beads) pre-commit hook") &&
		!strings.Contains(preCommitStr, hookSectionBeginPrefix) {
		return false
	}

	// #nosec G304 - controlled path from git directory
	postMergeContent, err := os.ReadFile(postMerge)
	if err != nil {
		return false
	}
	postMergeStr := string(postMergeContent)
	if !strings.Contains(postMergeStr, "bd (beads) post-merge hook") &&
		!strings.Contains(postMergeStr, hookSectionBeginPrefix) {
		return false
	}

	// Verify hooks are executable
	preCommitInfo, err := os.Stat(preCommit)
	if err != nil {
		return false
	}
	if preCommitInfo.Mode().Perm()&0111 == 0 {
		return false // Not executable
	}

	postMergeInfo, err := os.Stat(postMerge)
	if err != nil {
		return false
	}
	if postMergeInfo.Mode().Perm()&0111 == 0 {
		return false // Not executable
	}

	return true
}

// hooksNeedUpdate checks if installed bd hooks are outdated and need updating.
// Delegates to CheckGitHooks() which handles version comparison, shim detection,
// and inline hook detection consistently.
func hooksNeedUpdate() bool {
	return hookStatusesNeedUpdate(CheckGitHooks())
}

func hookStatusesNeedUpdate(statuses []HookStatus) bool {
	for _, s := range statuses {
		if s.Outdated {
			return true
		}
	}
	return false
}

// hookInfo contains information about an existing hook
type hookInfo struct {
	name                 string
	path                 string
	exists               bool
	isBdHook             bool
	isPreCommitFramework bool // true for pre-commit or prek
	content              string
}

// detectExistingHooks scans for existing git hooks
func detectExistingHooks() []hookInfo {
	hooksDir, err := git.GetGitHooksDir()
	if err != nil {
		return nil
	}
	hooks := []hookInfo{
		{name: "pre-commit", path: filepath.Join(hooksDir, "pre-commit")},
		{name: "post-merge", path: filepath.Join(hooksDir, "post-merge")},
		{name: "pre-push", path: filepath.Join(hooksDir, "pre-push")},
	}

	for i := range hooks {
		content, err := os.ReadFile(hooks[i].path)
		if err == nil {
			hooks[i].exists = true
			hooks[i].content = string(content)
			hooks[i].isBdHook = strings.Contains(hooks[i].content, "bd (beads)") ||
				strings.Contains(hooks[i].content, hookSectionBeginPrefix)
			// Only detect pre-commit/prek framework if not a bd hook
			// Use regex for consistency with DetectActiveHookManager patterns
			if !hooks[i].isBdHook {
				hooks[i].isPreCommitFramework = preCommitFrameworkPattern.MatchString(hooks[i].content)
			}
		}
	}

	return hooks
}

// installGitHooks installs git hooks inline (no external dependencies)
func installGitHooks() error {
	hooksDir, err := git.GetGitHooksDir()
	if err != nil {
		return err
	}

	// Ensure hooks directory exists
	if err := os.MkdirAll(hooksDir, 0750); err != nil {
		return fmt.Errorf("failed to create hooks directory: %w", err)
	}

	// Detect existing hooks
	existingHooks := detectExistingHooks()

	// Check if any non-bd hooks exist
	hasExistingHooks := false
	for _, hook := range existingHooks {
		if hook.exists && !hook.isBdHook {
			hasExistingHooks = true
			break
		}
	}

	// Default to chaining with existing hooks (no prompting)
	chainHooks := hasExistingHooks
	if chainHooks {
		// Chain mode - rename existing hooks to .old so they can be called
		for _, hook := range existingHooks {
			if hook.exists && !hook.isBdHook {
				oldPath := hook.path + ".old"
				if err := os.Rename(hook.path, oldPath); err != nil {
					fmt.Fprintf(os.Stderr, "%s Failed to chain with existing %s hook: %v\n", ui.RenderWarn("⚠"), hook.name, err)
					if usesSQLServer() {
						fmt.Fprintf(os.Stderr, "You can resolve this with: %s\n", ui.RenderAccent("bd doctor --fix"))
					}
					continue
				}
				fmt.Printf("  Chained with existing %s hook\n", hook.name)
			}
		}
	}

	// pre-commit hook
	preCommitPath := filepath.Join(hooksDir, "pre-commit")
	preCommitContent := buildPreCommitHook(chainHooks, existingHooks)

	// post-merge hook
	postMergePath := filepath.Join(hooksDir, "post-merge")
	postMergeContent := buildPostMergeHook(chainHooks, existingHooks)

	// Normalize line endings to LF — on Windows/NTFS, Go string literals
	// are fine but concatenated content from other sources may have CRLF.
	// Git hooks with CRLF fail: /usr/bin/env: 'sh\r': No such file or directory
	preCommitContent = strings.ReplaceAll(preCommitContent, "\r\n", "\n")
	postMergeContent = strings.ReplaceAll(postMergeContent, "\r\n", "\n")

	// Write pre-commit hook (executable scripts need 0700)
	// #nosec G306 - git hooks must be executable
	if err := os.WriteFile(preCommitPath, []byte(preCommitContent), 0700); err != nil {
		return fmt.Errorf("failed to write pre-commit hook: %w", err)
	}

	// Write post-merge hook (executable scripts need 0700)
	// #nosec G306 - git hooks must be executable
	if err := os.WriteFile(postMergePath, []byte(postMergeContent), 0700); err != nil {
		return fmt.Errorf("failed to write post-merge hook: %w", err)
	}

	if chainHooks {
		fmt.Printf("%s Chained bd hooks with existing hooks\n", ui.RenderPass("✓"))
	}

	return nil
}

// buildPreCommitHook generates the pre-commit hook content using section markers (GH#1380).
// If chainHooks is true, chained hooks (.old) are called before the beads section.
func buildPreCommitHook(chainHooks bool, existingHooks []hookInfo) string {
	section := generateHookSection("pre-commit")

	if chainHooks {
		var existingPreCommit string
		for _, hook := range existingHooks {
			if hook.name == "pre-commit" && hook.exists && !hook.isBdHook {
				existingPreCommit = hook.path + ".old"
				break
			}
		}

		return "#!/bin/sh\n" +
			"# Run existing hook first\n" +
			"if [ -x \"" + existingPreCommit + "\" ]; then\n" +
			"    \"" + existingPreCommit + "\" \"$@\"\n" +
			"    EXIT_CODE=$?\n" +
			"    if [ $EXIT_CODE -ne 0 ]; then\n" +
			"        exit $EXIT_CODE\n" +
			"    fi\n" +
			"fi\n\n" +
			section
	}

	return "#!/bin/sh\n" + section
}

// buildPostMergeHook generates the post-merge hook content using section markers (GH#1380).
func buildPostMergeHook(chainHooks bool, existingHooks []hookInfo) string {
	section := generateHookSection("post-merge")

	if chainHooks {
		var existingPostMerge string
		for _, hook := range existingHooks {
			if hook.name == "post-merge" && hook.exists && !hook.isBdHook {
				existingPostMerge = hook.path + ".old"
				break
			}
		}

		return "#!/bin/sh\n" +
			"# Run existing hook first\n" +
			"if [ -x \"" + existingPostMerge + "\" ]; then\n" +
			"    \"" + existingPostMerge + "\" \"$@\"\n" +
			"    EXIT_CODE=$?\n" +
			"    if [ $EXIT_CODE -ne 0 ]; then\n" +
			"        exit $EXIT_CODE\n" +
			"    fi\n" +
			"fi\n\n" +
			section
	}

	return "#!/bin/sh\n" + section
}

// jjHookNames is the shared inventory for standalone and selected init adapters.
var jjHookNames = []string{"pre-commit", "post-merge"}

// installJJHooks installs marker-managed hooks for colocated jujutsu+git repos.
// This path intentionally avoids .old sidecar chaining and uses the same section
// injection behavior as regular hook installs.
func installJJHooks() error {
	return installHooksWithOptions(jjHookNames, false, false, false, false)
}

// buildJJPreCommitHook generates the pre-commit hook for jujutsu repos using section markers (GH#1380).
func buildJJPreCommitHook(chainHooks bool, existingHooks []hookInfo) string {
	// jj uses the same shim as git — bd hooks run handles the differences internally
	section := generateHookSection("pre-commit")

	if chainHooks {
		var existingPreCommit string
		for _, hook := range existingHooks {
			if hook.name == "pre-commit" && hook.exists && !hook.isBdHook {
				existingPreCommit = hook.path + ".old"
				break
			}
		}

		return "#!/bin/sh\n" +
			"# Run existing hook first\n" +
			"if [ -x \"" + existingPreCommit + "\" ]; then\n" +
			"    \"" + existingPreCommit + "\" \"$@\"\n" +
			"    EXIT_CODE=$?\n" +
			"    if [ $EXIT_CODE -ne 0 ]; then\n" +
			"        exit $EXIT_CODE\n" +
			"    fi\n" +
			"fi\n\n" +
			section
	}

	return "#!/bin/sh\n" + section
}

// printJJAliasInstructions prints setup instructions for pure jujutsu repos.
// Since jj doesn't have native hooks yet, users need to set up aliases.
func printJJAliasInstructions() {
	fmt.Printf("\n%s Jujutsu repository detected (not colocated with git)\n\n", ui.RenderWarn("⚠"))
	fmt.Printf("Jujutsu doesn't support hooks yet. To auto-export beads on push,\n")
	fmt.Printf("add this alias to your jj config (~/.config/jj/config.toml):\n\n")
	fmt.Printf("  %s\n", ui.RenderAccent("[aliases]"))
	fmt.Printf("  %s\n", ui.RenderAccent(`push = ["util", "exec", "--", "sh", "-c", "bd dolt commit && bd dolt push && jj git push \"$@\"", ""]`))
	fmt.Printf("\nThen use %s instead of %s\n\n", ui.RenderAccent("jj push"), ui.RenderAccent("jj git push"))
	fmt.Printf("For more details, see: https://github.com/gastownhall/beads/blob/main/docs/reference/git-integration.md#branchless-workflows-jujutsu--jj\n\n")
}

// initHooksContext keeps the selected Git project separate from Beads storage.
// Its paths and both environments are captured once; tracking fallback supplies
// refusal evidence only, never a destination for writing hooks or configuration.
type initHooksContext struct {
	workDir, beadsDir string
	paths             git.HooksContext
	env, inheritedEnv []string
	// pinnedEnv is the GIT_DIR/GIT_COMMON_DIR/GIT_WORK_TREE-pinned environment
	// resolveStandaloneHooksContext used to compute paths, kept so a caller can
	// re-resolve the hooks directory after a config change (e.g. clearing
	// core.hooksPath) without falling back to ambient, ScrubRouting-only
	// resolution — the same inherited-config risk this pinning exists to avoid
	// in the first place. Nil for contexts with no repository config authority
	// (the absolute-path fallback; see resolveStandaloneHooksContext).
	pinnedEnv []string
}

func resolveInitHooksContext(workDir, beadsDir string) (*initHooksContext, error) {
	workDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	inherited := os.Environ()
	env := gitenv.ScrubRouting(inherited)
	paths, err := git.ResolveHooksContext(workDir, env)
	if err != nil {
		// A repository whose work tree does not resolve -- a bare repository, or
		// a directory such as <repo>/.git that Git answers from -- has no work
		// tree to anchor, but it does have a hooks directory, and bd installed
		// into it before this resolver existed. Resolving that shape here keeps
		// the selected, scrubbed context instead of turning a supported
		// repository into a warning and no install at all. Any other failure is
		// still a failure: the work-tree-less resolver rejects non-repositories
		// and directories inside a work tree.
		workTreeless, workTreelessErr := git.ResolveWorkTreelessHooksContext(workDir, env)
		if workTreelessErr != nil {
			return nil, err
		}
		paths = workTreeless
	}
	if beadsDir != "" && !filepath.IsAbs(beadsDir) {
		beadsDir = filepath.Join(workDir, beadsDir)
	}
	return &initHooksContext{workDir: workDir, beadsDir: beadsDir, paths: paths, env: env, inheritedEnv: inherited}, nil
}

// selectedBeadsDir is the .beads directory whose hooks.manage governs an
// install through c: the workspace init is creating, or "" (the workspace this
// process loaded) for a nil context or one that names no storage.
func (c *initHooksContext) selectedBeadsDir() string {
	if c == nil {
		return ""
	}
	return c.beadsDir
}

// skipUnmanagedInitHooks reports whether init must leave git hooks alone
// because hooks.manage is false for the workspace being initialized, printing
// the one informational line init shows for it.
func skipUnmanagedInitHooks(c *initHooksContext, quiet bool) bool {
	if config.HooksManaged(c.selectedBeadsDir()) {
		return false
	}
	if !quiet {
		fmt.Printf("  %s\n", hooksNotManagedNote)
	}
	return true
}

func (c *initHooksContext) installed() bool {
	if c == nil {
		return hooksInstalled()
	}
	return hooksInstalledAt(c.paths.HooksDir)
}

func (c *initHooksContext) needsUpdate() bool {
	if c == nil {
		return hooksNeedUpdate()
	}
	return hookStatusesNeedUpdate(checkGitHooksAt(c.paths.HooksDir))
}

// resolveEffectiveHooksDir re-resolves the hooks directory a selected
// context's own repository config currently makes effective, using the same
// pinned (not ambient-inherited) environment resolveStandaloneHooksContext
// resolved paths with. A caller that changes a selected context's
// core.hooksPath (e.g. uninstall clearing a beads-managed value) needs this
// to find out whether a different directory becomes effective as a result,
// without resorting to ambient resolution (git.GetGitHooksDir(), scoped only
// by cwd/os.Environ()) that can pick up another repository's cached or
// inherited config instead of this one's (GH#7531).
func (c *initHooksContext) resolveEffectiveHooksDir() (string, error) {
	if c == nil || c.pinnedEnv == nil {
		// No repository config authority to re-resolve against (the
		// absolute-path fallback in resolveStandaloneHooksContext) — the
		// originally resolved directory is the only one there is.
		if c == nil {
			return "", nil
		}
		return c.paths.HooksDir, nil
	}
	paths, err := git.ResolveHooksContext(c.workDir, c.pinnedEnv)
	if err != nil {
		return "", err
	}
	return paths.HooksDir, nil
}

func (c *initHooksContext) configureHooksPath(hooksDir string) error {
	// #nosec G702 -- no shell is involved: the binary is the literal "git" and
	// every path is passed as its own argv element, so neither c.paths.CommonDir
	// nor hooksDir can inject a command. Both reach here from the selected hooks
	// context and are absolute, and this mirrors the pre-existing
	// configureBeadsHooksPath in hooks.go.
	cmd := exec.Command("git", "--git-dir", c.paths.CommonDir, "config", "--local", "core.hooksPath", hooksDir)
	cmd.Dir, cmd.Env = c.workDir, c.env
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git config failed: %w (output: %s)", err, string(output))
	}
	return nil
}
