package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	embeddeddoltversion "github.com/dolthub/dolt/go/cmd/dolt/doltversion"
	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/doltversion"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/storage/schema"
)

var (
	// Version is the current version of bd (overridden by ldflags at build time)
	Version = "1.3.4"
	// Build can be set via ldflags at compile time
	Build = "dev"
	// Commit and branch the git revision the binary was built from (optional ldflag)
	Commit = ""
	Branch = ""
)

var versionCmd = &cobra.Command{
	Use:           "version",
	Short:         "Print version information",
	SilenceUsage:  true,
	SilenceErrors: true,
	// Accept args only so the "did you mean bd versions" guard below can see
	// them. `bd version` names bd's own build; `bd versions <id>` lists a
	// bead's recorded versions. One character apart, unrelated meanings --
	// without this a mistyped `bd version bd-123` silently prints the build
	// and looks like the bead simply has no versions.
	Args: cobra.ArbitraryArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("version")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		if len(args) > 0 {
			return HandleErrorRespectJSON(
				"bd version prints bd's own version information and takes no arguments.\n"+
					"Did you mean:  bd versions %s", args[0])
		}

		commit := resolveCommitHash()
		branch := resolveBranch()

		if jsonOutput {
			// latest_schema_migration and latest_ignored_schema_migration are
			// the newest migration this binary embeds in each series: the
			// number a database's schema_migrations and
			// ignored_schema_migrations cursors reach once this binary has
			// migrated it. They come from the embedded migration files, so a
			// script can compare a candidate binary with a database's cursor
			// before any command of that binary opens the database. (The
			// schema_version key outputJSON adds is the JSON contract version,
			// not a database schema version.) embedded_dolt_version is the
			// release of the Dolt engine linked into this binary, the one
			// embedded mode runs whatever dolt CLI is installed.
			result := map[string]interface{}{
				"version":                         Version,
				"build":                           Build,
				"latest_schema_migration":         schema.LatestVersion(),
				"latest_ignored_schema_migration": schema.LatestIgnoredVersion(),
				"embedded_dolt_version":           embeddeddoltversion.Version,
			}
			if commit != "" {
				result["commit"] = commit
			}
			if branch != "" {
				result["branch"] = branch
			}
			if err := outputJSON(result); err != nil {
				return err
			}
		} else {
			if commit != "" && branch != "" {
				fmt.Printf("bd version %s (%s: %s@%s)\n", Version, Build, branch, shortCommit(commit))
			} else if commit != "" {
				fmt.Printf("bd version %s (%s: %s)\n", Version, Build, shortCommit(commit))
			} else {
				fmt.Printf("bd version %s (%s)\n", Version, Build)
			}
		}

		if note := embeddedDoltBehindCLINote(cmd.Context()); note != "" {
			fmt.Fprintf(os.Stderr, "\n%s\n", note)
		}

		// Check for multiple bd binaries in PATH
		if dups := findDuplicateBinaries(); len(dups) > 1 {
			fmt.Fprintf(os.Stderr, "\nWarning: multiple 'bd' binaries found in PATH:\n")
			for _, p := range dups {
				fmt.Fprintf(os.Stderr, "  %s\n", p)
			}
			fmt.Fprintf(os.Stderr, "The first one is being used. Remove duplicates to avoid confusion.\n")
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(versionCmd)
}

// embeddedDoltBehindCLINote returns a notice when the dolt CLI on PATH is a
// newer Dolt release than the engine linked into bd, and "" otherwise
// (including when there is no dolt on PATH or its version cannot be read).
// Package managers keep that CLI current, so a user can see a recent Dolt and
// assume embedded mode runs it; embedded mode runs only the linked engine.
func embeddedDoltBehindCLINote(ctx context.Context) string {
	path, err := exec.LookPath("dolt")
	if err != nil {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cli, err := doltversion.Probe(ctx, path)
	if err != nil {
		return ""
	}
	return embeddedDoltNote(path, cli.Version, embeddeddoltversion.Version)
}

// embeddedDoltNote is embeddedDoltBehindCLINote's decision, separated so it is
// testable without a dolt binary.
func embeddedDoltNote(cliPath string, cli doltversion.Version, embedded string) string {
	linked, err := doltversion.ParseVersion("dolt version " + embedded)
	if err != nil || len(cli.Segments) == 0 || linked.AtLeast(cli) {
		return ""
	}
	return fmt.Sprintf("Note: the dolt CLI at %s is Dolt %s, newer than the Dolt %s engine built into this bd.\n"+
		"Embedded mode always runs the built-in engine, so Dolt fixes after %s do not reach it until bd is rebuilt\n"+
		"against a newer Dolt; server and proxied-server modes run the CLI.",
		cliPath, cli, linked, linked)
}

func resolveCommitHash() string {
	if Commit != "" {
		return Commit
	}

	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				return setting.Value
			}
		}
	}

	return ""
}

func shortCommit(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

func resolveBranch() string {
	if Branch != "" {
		return Branch
	}

	// Try to get branch from build info (build-time VCS detection)
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.branch" && setting.Value != "" {
				return setting.Value
			}
		}
	}

	// Fallback: try to get branch from git at runtime
	// Use symbolic-ref to work in fresh repos without commits
	// Uses CWD repo context since this shows user's current branch
	if rc, err := beads.GetRepoContext(); err == nil {
		cmd := rc.GitCmdCWD(context.Background(), "symbolic-ref", "--short", "HEAD")
		if output, err := cmd.Output(); err == nil {
			if branch := strings.TrimSpace(string(output)); branch != "" && branch != "HEAD" {
				return branch
			}
		}
	}

	return ""
}

// findDuplicateBinaries searches PATH for all "bd" executables.
// Returns their full paths. If len > 1, there are duplicates.
func findDuplicateBinaries() []string {
	name := "bd"
	if runtime.GOOS == "windows" {
		name = "bd.exe"
	}

	seen := make(map[string]bool)
	var paths []string

	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		candidate := filepath.Join(dir, name)
		// Resolve symlinks so we don't double-count
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			// Try the raw path (might be a valid binary without symlinks)
			resolved = candidate
		}
		info, err := os.Stat(candidate)
		if err != nil {
			continue
		}
		if info.IsDir() {
			continue
		}
		if !seen[resolved] {
			seen[resolved] = true
			paths = append(paths, candidate)
		}
	}
	return paths
}
