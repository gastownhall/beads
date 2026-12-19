package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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
		}
	} else {
		if err := installHooksWithContext(managedHookNames, false, false, false, true, hooks); err != nil && !quiet {
			fmt.Fprintf(os.Stderr, "\n%s Failed to install git hooks to .beads/hooks/: %v\n", ui.RenderWarn("⚠"), err)
			fmt.Fprintf(os.Stderr, "You can try again with: %s\n\n", ui.RenderAccent("bd hooks install --beads"))
		} else if !quiet {
			fmt.Printf("  Hooks installed to: .beads/hooks/\n")
		}
	}
}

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

// jjHookNames is the shared inventory for standalone and selected init adapters.
var jjHookNames = []string{"pre-commit", "post-merge"}

// installJJHooks installs marker-managed hooks for colocated jujutsu+git repos.
// This path intentionally avoids .old sidecar chaining and uses the same section
// injection behavior as regular hook installs.
func installJJHooks() error {
	return installHooksWithOptions(jjHookNames, false, false, false, false)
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
