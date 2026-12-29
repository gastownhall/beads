package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/cmd/bd/doctor"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remedy"
)

// CheckResult represents the result of a single preflight check.
type CheckResult struct {
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Skipped bool   `json:"skipped,omitempty"`
	Warning bool   `json:"warning,omitempty"`
	Output  string `json:"output,omitempty"`
	Command string `json:"command"`
	// Dir is the directory Command was resolved and run in. The --check probes
	// do not all share one scope: lint and format run at the repository root
	// while tests run in the caller's working directory, so a run started from
	// a subdirectory mixes a repo-wide verdict with a subtree-only one.
	// Reporting the directory keeps the two distinguishable and makes the
	// reported command reproducible from somewhere other than the root.
	Dir string `json:"dir,omitempty"`
}

// PreflightResult represents the overall preflight check results.
type PreflightResult struct {
	Checks  []CheckResult `json:"checks"`
	Passed  bool          `json:"passed"`
	Summary string        `json:"summary"`
}

var preflightCmd = &cobra.Command{
	Use:     "preflight",
	GroupID: "maint",
	Short:   "Show PR readiness checklist",
	Long: `Display a checklist of common pre-PR checks for contributors.

This command helps catch common issues before pushing to CI:
- Tests not run locally
- Lint errors
- Unformatted Go files
- .beads/issues.jsonl pollution
- Stale nix vendorHash
- Version mismatches

Examples:
  bd preflight              # Show checklist
  bd preflight --check      # Run checks automatically
  bd preflight --check --json  # JSON output for programmatic use
  bd preflight --check --skip-lint  # Explicitly skip lint check
`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runPreflight,
}

const beadsPRLintDriverCommand = "go run -mod=readonly -tags=gms_pure_go ./scripts/pr-lint"

// lintCancellationGrace bounds how long Wait keeps reading the output pipe
// after the lint deadline fires. Descendants of the driver can hold the write
// end open indefinitely, so this is what turns the deadline into a real bound
// on the call rather than only on the direct child.
const lintCancellationGrace = 10 * time.Second

func init() {
	preflightCmd.Flags().Bool("check", false, "Run checks automatically")
	preflightCmd.Flags().Bool("fix", false, "Auto-fix issues where possible (vendorHash)")
	preflightCmd.Flags().Bool("skip-lint", false, "Skip lint check explicitly")

	rootCmd.AddCommand(preflightCmd)
}

func runPreflight(cmd *cobra.Command, args []string) error {
	evt := metrics.NewCommandEvent("preflight")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	check, _ := cmd.Flags().GetBool("check")
	fix, _ := cmd.Flags().GetBool("fix")
	skipLint, _ := cmd.Flags().GetBool("skip-lint")

	if fix {
		return runFixes(jsonOutput)
	}

	if check {
		return runChecks(jsonOutput, skipLint)
	}

	// Static checklist mode — tailor the checklist to the detected project
	// stack so non-Go projects don't get a misleading Go/Nix checklist (GH#4364).
	root := preflightProjectRoot()

	fmt.Println("PR Readiness Checklist:")
	fmt.Println()
	for _, item := range buildPreflightChecklist(root) {
		fmt.Printf("[ ] %s\n", item)
	}
	fmt.Println()
	fmt.Println("Run 'bd preflight --check' to validate automatically.")
	return nil
}

// fileExists reports whether name exists directly under dir.
func fileExists(dir, name string) bool {
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// buildPreflightChecklist returns PR-readiness checklist items tailored to the
// project's language stack, detected from standard marker files in dir. A
// project with no recognized stack gets a generic reminder rather than a
// misleading Go checklist, and the repo's own Go+Nix specific items
// (gms_pure_go build tags, nix vendorHash, released metadata versions) only
// appear where they apply (GH#4364).
func buildPreflightChecklist(dir string) []string {
	// Preserve the exact rich checklist when run inside the beads repo itself
	// (its primary audience), so the gms_pure_go build tags and nix/version
	// reminders beads contributors rely on are not lost.
	if isBeadsRepo(dir) {
		return []string{
			"Tests pass: go test -tags gms_pure_go -short ./...",
			"Lint passes: make ci-pr-lint",
			"Formatting: gofmt -l .",
			"No beads pollution: check .beads/issues.jsonl diff",
			"Nix hash current: go.sum unchanged or vendorHash updated",
			"Version sync: released metadata matches version.go",
		}
	}

	var items []string
	switch {
	case fileExists(dir, "go.mod"):
		items = append(items,
			"Tests pass: go test ./...",
			"Lint passes: golangci-lint run ./...",
			"Formatting: gofmt -l .",
		)
	case fileExists(dir, "package.json"):
		items = append(items,
			"Tests pass: npm test",
			"Types check: tsc --noEmit",
		)
	case fileExists(dir, "pyproject.toml"), fileExists(dir, "setup.py"):
		items = append(items,
			"Tests pass: pytest",
			"Lint passes: ruff check",
		)
	case fileExists(dir, "Cargo.toml"):
		items = append(items,
			"Tests pass: cargo test",
			"Lint passes: cargo clippy",
		)
	default:
		items = append(items, "Tests pass: run your project's test suite, linter, and formatter")
	}

	// Relevant to any beads workspace, regardless of language.
	if fileExists(dir, ".beads") {
		items = append(items, "No beads pollution: check .beads/issues.jsonl diff")
	}

	return items
}

// isBeadsRepo reports whether dir is the beads source repo, detected by the
// module path in go.mod. Used to keep preflight's repo-specific checklist.
func isBeadsRepo(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod")) //nolint:gosec // path is constructed internally (repo root + fixed filename)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module ")) == "github.com/steveyegge/beads"
		}
	}
	return false
}

// runChecks executes all preflight checks and reports results.
func runChecks(jsonOutput, skipLint bool) error {
	var results []CheckResult

	// Run test check
	testResult := runTestCheck()
	results = append(results, testResult)

	// Run lint check
	lintResult := runLintCheck(skipLint)
	results = append(results, lintResult)

	// Run formatting check
	fmtResult := runFmtCheck()
	results = append(results, fmtResult)

	// Run beads pollution check
	beadsResult := runBeadsPollutionCheck()
	results = append(results, beadsResult)

	// Run nix hash check
	nixResult := runNixHashCheck()
	results = append(results, nixResult)

	// Run version sync check
	versionResult := runVersionSyncCheck()
	results = append(results, versionResult)

	// Run AGENTS.md / CLAUDE.md divergence check
	divergenceResult := runAgentDocDivergenceCheck()
	results = append(results, divergenceResult)

	// Calculate overall result
	allPassed := true
	passCount := 0
	skipCount := 0
	warnCount := 0
	for _, r := range results {
		if r.Skipped {
			skipCount++
		} else if r.Warning {
			warnCount++
			// Warnings don't fail the overall result but count as "not passed"
		} else if r.Passed {
			passCount++
		} else {
			allPassed = false
		}
	}

	runCount := len(results) - skipCount
	summary := fmt.Sprintf("%d/%d checks passed", passCount, runCount)
	if warnCount > 0 {
		summary += fmt.Sprintf(", %d warning(s)", warnCount)
	}
	if skipCount > 0 {
		summary += fmt.Sprintf(" (%d skipped)", skipCount)
	}

	if jsonOutput {
		result := PreflightResult{
			Checks:  results,
			Passed:  allPassed,
			Summary: summary,
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			return HandleError("encoding preflight result: %v", err)
		}
		if !allPassed {
			return SilentExit()
		}
		return nil
	}
	for _, r := range results {
		if r.Skipped {
			fmt.Printf("⚠ %s (skipped)\n", r.Name)
		} else if r.Warning {
			fmt.Printf("⚠ %s\n", r.Name)
		} else if r.Passed {
			fmt.Printf("✓ %s\n", r.Name)
		} else {
			fmt.Printf("✗ %s\n", r.Name)
		}
		fmt.Printf("  Command: %s\n", r.Command)
		if r.Dir != "" {
			fmt.Printf("  Directory: %s\n", r.Dir)
		}
		if r.Skipped && r.Output != "" {
			fmt.Printf("  Reason: %s\n", r.Output)
		} else if r.Warning && r.Output != "" {
			fmt.Printf("  Warning: %s\n", r.Output)
		} else if !r.Passed && r.Output != "" {
			output := truncateOutput(r.Output, 500)
			fmt.Printf("  Output:\n")
			for _, line := range strings.Split(output, "\n") {
				fmt.Printf("    %s\n", line)
			}
		}
		fmt.Println()
	}
	fmt.Println(summary)

	if !allPassed {
		return SilentExit()
	}
	return nil
}

// runTestCheck runs go test -short ./... and returns the result. Unlike the
// lint and format checks it is deliberately left in the caller's working
// directory, so ./... stays the subtree the caller asked about; the reported
// Dir is what keeps that narrower scope visible beside the rooted checks.
func runTestCheck() CheckResult {
	command := "go test -tags gms_pure_go -short ./..."
	cmd := exec.Command("go", "test", "-tags", "gms_pure_go", "-short", "./...")
	output, err := cmd.CombinedOutput()

	dir, err2 := os.Getwd()
	if err2 != nil {
		dir = "."
	}

	return CheckResult{
		Name:    "Tests pass",
		Passed:  err == nil,
		Output:  string(output),
		Command: command,
		Dir:     dir,
	}
}

type lintInvocation struct {
	display    string
	executable string
	args       []string
	dir        string
	timeout    time.Duration
}

// runLintCheck runs the checkout-owned Beads lint driver in the Beads source
// tree and retains a direct, generic golangci-lint check elsewhere.
func runLintCheck(skipLint bool) CheckResult {
	return runLintCheckAt(preflightProjectRoot(), skipLint)
}

func runLintCheckAt(root string, skipLint bool) CheckResult {
	invocation := lintInvocationForRoot(root)
	if skipLint {
		return CheckResult{
			Name:    "Lint passes",
			Passed:  false,
			Skipped: true,
			Warning: true,
			Output:  "lint check explicitly skipped by --skip-lint",
			Command: invocation.display,
			Dir:     invocation.dir,
		}
	}

	if _, err := exec.LookPath(invocation.executable); err != nil {
		return CheckResult{
			Name:    "Lint passes",
			Passed:  false,
			Output:  fmt.Sprintf("%s not found in PATH (install it or rerun with --skip-lint)", invocation.executable),
			Command: invocation.display,
			Dir:     invocation.dir,
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), invocation.timeout)
	defer cancel()
	// Cancellation targets the direct command. For the Beads go run invocation,
	// it does not provide process-tree ownership: descendants may outlive it.
	cmd := exec.CommandContext(ctx, invocation.executable, invocation.args...)
	cmd.Dir = invocation.dir
	// CombinedOutput collects through a pipe that every descendant inherits, so
	// killing the direct child on deadline does not close the write end while a
	// linter grandchild (golangci-lint, or bazel under the Beads driver) still
	// holds it. Without a WaitDelay the deadline therefore cannot bound this
	// call at all, and the message appended below never prints in the one case
	// it exists to report.
	cmd.WaitDelay = lintCancellationGrace
	output, err := cmd.CombinedOutput()
	// Report the deadline only when it actually decided the result: a child that
	// wins the race exits cleanly just as the context expires, and that is a
	// pass, not a timeout.
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		output = append(output, []byte(fmt.Sprintf("\nlint check exceeded %s", invocation.timeout))...)
	}

	return CheckResult{
		Name:    "Lint passes",
		Passed:  err == nil,
		Output:  string(output),
		Command: invocation.display,
		Dir:     invocation.dir,
	}
}

func lintInvocationForRoot(root string) lintInvocation {
	if isBeadsRepo(root) {
		return lintInvocation{
			display:    beadsPRLintDriverCommand,
			executable: "go",
			args:       []string{"run", "-mod=readonly", "-tags=gms_pure_go", "./scripts/pr-lint"},
			dir:        root,
			timeout:    13 * time.Minute,
		}
	}
	return lintInvocation{
		display:    "golangci-lint run ./...",
		executable: "golangci-lint",
		args:       []string{"run", "./..."},
		dir:        root,
		timeout:    6 * time.Minute,
	}
}

func preflightProjectRoot() string {
	if root := git.GetRepoRoot(); root != "" {
		return root
	}
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

// runFmtCheck runs gofmt -l and fails if any files need formatting.
func runFmtCheck() CheckResult {
	return runFmtCheckAt(preflightProjectRoot())
}

func runFmtCheckAt(root string) CheckResult {
	gofmt := selectGofmt(root)
	result := CheckResult{Name: "Formatting", Command: gofmtCommand(runtime.GOOS, gofmt.path), Dir: root}
	// The note leads the output so that truncation cannot drop it.
	note := ""
	if gofmt.fallback != "" {
		note = fmt.Sprintf("Using gofmt from PATH, which may format differently from the project toolchain: %s\n", gofmt.fallback)
	}

	// Check if gofmt is available
	if gofmt.path == "gofmt" {
		if _, err := exec.LookPath(gofmt.path); err != nil {
			result.Output = note + "gofmt not found in PATH (install Go toolchain)"
			return result
		}
	}

	cmd := exec.Command(gofmt.path, "-l", ".")
	cmd.Dir = root
	output, err := cmd.CombinedOutput()

	if err != nil {
		// A formatter that never started has no output of its own.
		if len(output) == 0 {
			output = []byte(remedy.PrintedError(err).Error())
		}
		result.Output = note + string(output)
		return result
	}

	if unformatted := strings.TrimSpace(string(output)); unformatted != "" {
		result.Output = fmt.Sprintf("%sUnformatted files:\n%s\n%s", note, unformatted, gofmtRepair(runtime.GOOS, gofmt.path))
		return result
	}

	result.Passed = true
	result.Warning = note != ""
	result.Output = strings.TrimSpace(note)
	return result
}

// gofmtChoice is the formatter preflight runs for one project root.
type gofmtChoice struct {
	path     string // executable to run
	fallback string // why the project's toolchain could not supply it
}

// selectGofmt picks the gofmt for root. GOFMT overrides everything. A Go
// project gets the gofmt of the toolchain it selects, as scripts/ci/gofmt-bin.sh
// does for this repository, and otherwise the one on PATH.
func selectGofmt(root string) gofmtChoice {
	if override := os.Getenv("GOFMT"); override != "" {
		return gofmtChoice{path: override}
	}
	choice := gofmtChoice{path: "gofmt"}
	if !fileExists(root, "go.mod") && !fileExists(root, "go.work") {
		return choice
	}
	path, err := toolchainGofmt(root, pinnedGoToolchain(root))
	if err != nil {
		choice.fallback = err.Error()
		return choice
	}
	return gofmtChoice{path: path}
}

// pinnedGoToolchain returns the toolchain that root's go.mod pins, or "" to
// leave the choice to Go. A toolchain directive pins. A go directive is only a
// minimum, except in Beads, which is checked at exactly that version when it
// has no toolchain directive. go.work is not read, so a go.mod pin also holds
// in a workspace that names a newer toolchain.
func pinnedGoToolchain(root string) string {
	data, err := os.ReadFile(filepath.Join(root, "go.mod")) //nolint:gosec // path is constructed internally (repo root + fixed filename)
	if err != nil {
		return ""
	}
	minimum := ""
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch {
		// "toolchain default" names no version.
		case fields[0] == "toolchain" && strings.HasPrefix(fields[1], "go"):
			return fields[1]
		case fields[0] == "go":
			minimum = fields[1]
		}
	}
	if minimum == "" || !isBeadsRepo(root) {
		return ""
	}
	// Toolchain names carry a patch number; "go 1.26" is a legal directive.
	if strings.Count(minimum, ".") == 1 {
		minimum += ".0"
	}
	return "go" + minimum
}

// toolchainGofmt returns the gofmt of the toolchain Go selects in root, or of
// pin when it is not empty. It never downloads a toolchain: a check should not
// install software.
func toolchainGofmt(root, pin string) (string, error) {
	toolchain := "the project's Go toolchain"
	if pin != "" {
		toolchain = "the project's " + pin + " toolchain"
	}
	cmd := exec.Command("go", "env", "GOROOT")
	cmd.Dir = root
	cmd.Env = append(cmd.Environ(), "GOPROXY=off")
	if pin != "" {
		cmd.Env = append(cmd.Env, "GOTOOLCHAIN="+pin)
	}
	output, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			lines := strings.Split(strings.TrimSpace(string(exit.Stderr)), "\n")
			if last := lines[len(lines)-1]; last != "" {
				err = errors.New(last)
			}
		}
		return "", fmt.Errorf("go env GOROOT could not select %s without downloading it: %w", toolchain, err)
	}
	path, err := exec.LookPath(filepath.Join(strings.TrimSpace(string(output)), "bin", "gofmt"))
	if err != nil {
		return "", fmt.Errorf("%s has no usable gofmt: %w", toolchain, err)
	}
	return path, nil
}

// formatterWord spells the formatter's path as the first word of a command
// printed for goos. When the shells there would not all read it back unchanged
// it reports false, and returns the path escaped, to be named and not pasted.
func formatterWord(goos, path string) (string, bool) {
	// Git Bash reads an unquoted backslash as an escape, so a Windows drive path
	// is spelled with forward slashes.
	if goos == "windows" && len(path) > 2 && path[1] == ':' && path[2] == '\\' {
		path = strings.ReplaceAll(path, `\`, "/")
	}
	if goos != "windows" {
		// Go keeps a downloaded toolchain under a toolchain@version directory,
		// which needs no quoting.
		if remedy.IsPlainWord(strings.ReplaceAll(path, "/toolchain@", "/toolchain-")) {
			return path, true
		}
		// Double quotes where they keep the path literal, as for any path with a
		// space. ShellWord single-quotes or refuses the rest.
		if remedy.PrintsAsItself(path) && !strings.ContainsAny(path, "\"\u201c\u201d\u201e$`\\!") {
			return `"` + path + `"`, true
		}
	}
	if word, ok := remedy.ShellWord(goos, path); ok {
		return word, true
	}
	return remedy.EscapedValue(path), false
}

// gofmtCommand is the formatting check's command as preflight reports it.
func gofmtCommand(goos, path string) string {
	word, ok := formatterWord(goos, path)
	if !ok {
		return "no pasteable command for formatter " + word
	}
	return word + " -l ."
}

// gofmtRepair is the advice to rewrite files with the formatter at path.
// cmd.exe and Git Bash run a quoted path as it is, PowerShell only after the
// call operator, and no one line suits all three, so Windows gets both.
func gofmtRepair(goos, path string) string {
	word, ok := formatterWord(goos, path)
	if !ok {
		return "No command to paste: a shell would not read this formatter path back unchanged. Rewrite the files with -w using " + word
	}
	advice := "Run: " + word + " -w ."
	if goos == "windows" && strings.HasPrefix(word, `"`) {
		advice += "\nIn PowerShell: & " + word + " -w ."
	}
	return advice
}

// runBeadsPollutionCheck detects .beads/issues.jsonl modifications vs merge base.
func runBeadsPollutionCheck() CheckResult {
	command := "git diff -- .beads/issues.jsonl"

	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return CheckResult{
			Name:    "No beads pollution",
			Passed:  true,
			Command: command,
		}
	}

	// git diff requires a path relative to the worktree root.
	// If beadsDir points outside the worktree (shared .beads in a
	// worktree setup), convert to a relative path. When the path is
	// outside the worktree, the pollution check is skipped since git
	// cannot diff paths outside the working tree.
	issuesPath := filepath.Join(beadsDir, "issues.jsonl")
	if filepath.IsAbs(issuesPath) {
		repoRoot := git.GetRepoRoot()
		if repoRoot == "" {
			return CheckResult{
				Name:    "No beads pollution",
				Passed:  true,
				Command: command,
			}
		}
		rel, err := filepath.Rel(repoRoot, issuesPath)
		if err != nil || isPathOutsideRepo(rel) {
			return CheckResult{
				Name:    "No beads pollution",
				Passed:  true,
				Command: command,
				Output:  "Skipped: .beads is outside working tree (worktree setup)",
			}
		}
		issuesPath = rel
	}

	branchCmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	branchOut, err := branchCmd.Output()
	if err != nil {
		return CheckResult{
			Name:    "No beads pollution",
			Passed:  false,
			Skipped: true,
			Output:  fmt.Sprintf("Cannot determine branch: %v", err),
			Command: command,
		}
	}
	branch := strings.TrimSpace(string(branchOut))

	var diffOutput []byte
	if branch != "main" && branch != "HEAD" {
		cmd := exec.Command("git", "diff", "origin/main...HEAD", "--", issuesPath)
		diffOutput, _ = cmd.Output()
	} else {
		cmd := exec.Command("git", "diff", "HEAD", "--", issuesPath)
		out1, _ := cmd.Output()
		cmd2 := exec.Command("git", "diff", "--cached", "--", issuesPath)
		out2, _ := cmd2.Output()
		diffOutput = append(out1, out2...)
	}

	if len(strings.TrimSpace(string(diffOutput))) > 0 {
		return CheckResult{
			Name:    "No beads pollution",
			Passed:  false,
			Output:  ".beads/issues.jsonl has been modified — revert changes before pushing",
			Command: command,
		}
	}

	return CheckResult{
		Name:    "No beads pollution",
		Passed:  true,
		Command: command,
	}
}

// isPathOutsideRepo checks if a relative path (from filepath.Rel) points
// outside the base directory by inspecting the first path segment.
func isPathOutsideRepo(rel string) bool {
	if rel == "" {
		return false
	}
	first := rel
	if i := strings.IndexAny(rel, "/\\"); i > 0 {
		first = rel[:i]
	}
	return first == ".."
}

// runNixHashCheck checks if go.sum has uncommitted changes that may require vendorHash update.
func runNixHashCheck() CheckResult {
	command := "git diff HEAD -- go.sum"

	// Check for unstaged changes to go.sum
	cmd := exec.Command("git", "diff", "--name-only", "HEAD", "--", "go.sum")
	output, _ := cmd.Output()

	// Check for staged changes to go.sum
	stagedCmd := exec.Command("git", "diff", "--name-only", "--cached", "--", "go.sum")
	stagedOutput, _ := stagedCmd.Output()

	hasChanges := len(strings.TrimSpace(string(output))) > 0 || len(strings.TrimSpace(string(stagedOutput))) > 0

	if hasChanges {
		return CheckResult{
			Name:    "Nix hash current",
			Passed:  false,
			Warning: true,
			Output:  "go.sum has uncommitted changes - vendorHash in default.nix may need updating",
			Command: command,
		}
	}

	return CheckResult{
		Name:    "Nix hash current",
		Passed:  true,
		Output:  "",
		Command: command,
	}
}

// runVersionSyncCheck checks that all version files are in sync. Beads uses the
// shared Go authority; unrelated repositories retain the generic Go/Nix check.
func runVersionSyncCheck() CheckResult {
	root, found, rootFailure := resolveBeadsVersionRoot(".")
	if rootFailure.Name != "" {
		return rootFailure
	}
	if found {
		return runBeadsVersionSyncCheck(root)
	}

	// Generic fallback: inline comparison of version.go and default.nix.
	command := "Compare cmd/bd/version.go and default.nix"

	// Read version.go
	versionGoContent, err := os.ReadFile("cmd/bd/version.go")
	if err != nil {
		return CheckResult{
			Name:    "Version sync",
			Passed:  false,
			Skipped: true,
			Output:  fmt.Sprintf("Cannot read cmd/bd/version.go: %v", err),
			Command: command,
		}
	}

	// Extract version from version.go
	versionGoRe := regexp.MustCompile(`Version\s*=\s*"([^"]+)"`)
	versionGoMatch := versionGoRe.FindSubmatch(versionGoContent)
	if versionGoMatch == nil {
		return CheckResult{
			Name:    "Version sync",
			Passed:  false,
			Skipped: true,
			Output:  "Cannot parse version from version.go",
			Command: command,
		}
	}
	goVersion := string(versionGoMatch[1])

	// Read default.nix
	nixContent, err := os.ReadFile("default.nix")
	if err != nil {
		return CheckResult{
			Name:    "Version sync",
			Passed:  true,
			Skipped: true,
			Output:  "default.nix not found (skipping nix version check)",
			Command: command,
		}
	}

	// Extract version from default.nix
	nixRe := regexp.MustCompile(`version\s*=\s*"([^"]+)"`)
	nixMatch := nixRe.FindSubmatch(nixContent)
	if nixMatch == nil {
		return CheckResult{
			Name:    "Version sync",
			Passed:  false,
			Skipped: true,
			Output:  "Cannot parse version from default.nix",
			Command: command,
		}
	}
	nixVersion := string(nixMatch[1])

	if goVersion != nixVersion {
		return CheckResult{
			Name:    "Version sync",
			Passed:  false,
			Output:  fmt.Sprintf("Version mismatch: version.go=%s, default.nix=%s", goVersion, nixVersion),
			Command: command,
		}
	}

	return CheckResult{
		Name:    "Version sync",
		Passed:  true,
		Output:  fmt.Sprintf("Versions match: %s", goVersion),
		Command: command,
	}
}

// runAgentDocDivergenceCheck flags drift between AGENTS.md and CLAUDE.md
// user-authored regions so the inconsistency is caught pre-PR rather than in
// review.
func runAgentDocDivergenceCheck() CheckResult {
	command := "bd doctor (Agent Doc Divergence)"

	repoRoot := git.GetRepoRoot()
	if repoRoot == "" {
		repoRoot = "."
	}
	check := doctor.CheckAgentDocDivergence(repoRoot)
	if check.Status == doctor.StatusOK {
		return CheckResult{
			Name:    "AGENTS.md/CLAUDE.md in sync",
			Passed:  true,
			Command: command,
		}
	}
	output := check.Message
	if check.Detail != "" {
		output += "\n" + check.Detail
	}
	if check.Fix != "" {
		output += "\n" + check.Fix
	}
	return CheckResult{
		Name:    "AGENTS.md/CLAUDE.md in sync",
		Passed:  false,
		Warning: true,
		Output:  output,
		Command: command,
	}
}

// truncateOutput truncates output to maxLen characters, adding ellipsis if truncated.
func truncateOutput(s string, maxLen int) string {
	if len(s) <= maxLen {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(s[:maxLen]) + "\n... (truncated)"
}

// fixResult reports the outcome of one auto-fix operation.
type fixResult struct {
	Name    string `json:"name"`
	Fixed   bool   `json:"fixed"`
	Skipped bool   `json:"skipped,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Error   string `json:"error,omitempty"`
}

// runFixes executes auto-fix operations for fixable preflight checks.
func runFixes(jsonOutput bool) error {
	var results []fixResult
	hasError := false

	nixFixed, nixOld, nixNew, nixErr := fixNixHash()
	nr := fixResult{Name: "Nix vendorHash"}
	if nixErr != nil {
		nr.Error = nixErr.Error()
		hasError = true
	} else if nixFixed {
		nr.Fixed = true
		nr.Detail = fmt.Sprintf("%s → %s", nixOld, nixNew)
	} else {
		nr.Skipped = true
	}
	results = append(results, nr)

	if jsonOutput {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(results); err != nil {
			fmt.Fprintf(os.Stderr, "Error encoding fix results: %v\n", err)
		}
		if hasError {
			return SilentExit()
		}
		return nil
	}

	for _, r := range results {
		switch {
		case r.Error != "":
			fmt.Printf("✗ %s\n  %s\n\n", r.Name, r.Error)
		case r.Fixed:
			fmt.Printf("✓ %s\n", r.Name)
			if r.Detail != "" {
				fmt.Printf("  %s\n", r.Detail)
			}
			fmt.Println()
		default:
			fmt.Printf("- %s (nothing to fix)\n\n", r.Name)
		}
	}

	if hasError {
		return SilentExit()
	}
	return nil
}

// fixNixHash computes and updates the vendorHash in default.nix.
// It uses a sentinel hash to trigger nix to report the correct hash.
// Returns (fixed, oldHash, newHash, err).
func fixNixHash() (bool, string, string, error) {
	// Check if go.sum has uncommitted changes (same heuristic as runNixHashCheck)
	cmd1 := exec.Command("git", "diff", "--name-only", "HEAD", "--", "go.sum")
	out1, _ := cmd1.Output()
	cmd2 := exec.Command("git", "diff", "--name-only", "--cached", "--", "go.sum")
	out2, _ := cmd2.Output()
	if len(strings.TrimSpace(string(out1))) == 0 && len(strings.TrimSpace(string(out2))) == 0 {
		return false, "", "", nil
	}

	if _, err := exec.LookPath("nix"); err != nil {
		return false, "", "", fmt.Errorf(
			"nix not found in PATH\n  Manual fix:\n" +
				"    1. Edit default.nix: set vendorHash = \"sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\"\n" +
				"    2. Run: nix build .#default\n" +
				"    3. Copy the 'got:' hash from the error into default.nix",
		)
	}

	nixPath := "default.nix"
	nixInfo, err := os.Stat(nixPath)
	if err != nil {
		return false, "", "", fmt.Errorf("cannot stat default.nix: %v", err)
	}
	nixPerm := nixInfo.Mode().Perm()

	content, err := os.ReadFile(nixPath)
	if err != nil {
		return false, "", "", fmt.Errorf("cannot read default.nix: %v", err)
	}

	re := regexp.MustCompile(`(vendorHash\s*=\s*)"([^"]+)"`)
	loc := re.FindSubmatchIndex(content)
	if loc == nil {
		return false, "", "", fmt.Errorf("vendorHash not found in default.nix")
	}
	oldHash := string(content[loc[4]:loc[5]])

	const sentinel = "sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	probed := append(append([]byte{}, content[:loc[4]]...), append([]byte(sentinel), content[loc[5]:]...)...)
	if err := os.WriteFile(nixPath, probed, nixPerm); err != nil {
		return false, "", "", fmt.Errorf("cannot write default.nix: %v", err)
	}

	restored := false
	defer func() {
		if !restored {
			_ = os.WriteFile(nixPath, content, nixPerm)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	nixCmd := exec.CommandContext(ctx, "nix", "build", ".#default", "--no-link")
	nixOut, _ := nixCmd.CombinedOutput()

	// Nix prints the correct hash in lines like "got:    sha256-..."
	hashRe := regexp.MustCompile(`got:\s+(sha256-[A-Za-z0-9+/]+=)`)
	m := hashRe.FindSubmatch(nixOut)
	if m == nil {
		// Fallback: pick any sha256-... that isn't our sentinel
		altRe := regexp.MustCompile(`sha256-([A-Za-z0-9+/]+=)`)
		for _, am := range altRe.FindAllSubmatch(nixOut, -1) {
			h := "sha256-" + string(am[1])
			if h != sentinel {
				m = [][]byte{nil, []byte(h)}
				break
			}
		}
	}
	if m == nil {
		return false, oldHash, "", fmt.Errorf("could not parse correct hash from nix output:\n%s", string(nixOut))
	}
	newHash := string(m[1])

	if newHash == oldHash {
		_ = os.WriteFile(nixPath, content, nixPerm)
		restored = true
		return false, oldHash, newHash, nil
	}

	updated := append(append([]byte{}, content[:loc[4]]...), append([]byte(newHash), content[loc[5]:]...)...)
	if err := os.WriteFile(nixPath, updated, nixPerm); err != nil {
		return false, oldHash, newHash, fmt.Errorf("cannot update default.nix: %v", err)
	}
	restored = true
	return true, oldHash, newHash, nil
}
