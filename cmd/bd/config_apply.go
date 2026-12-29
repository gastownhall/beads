package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/git"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/storage/doltutil"
)

// ApplyResult represents the outcome of a single apply action.
type ApplyResult struct {
	Check   string `json:"check"`
	Action  string `json:"action"`
	Status  string `json:"status"` // "applied", "dry_run", "skipped", "error", "ok"
	Message string `json:"message"`
	Error   string `json:"error,omitempty"`
}

const (
	applyStatusApplied = "applied"
	applyStatusDryRun  = "dry_run"
	applyStatusSkipped = "skipped"
	applyStatusError   = "error"
	applyStatusOK      = "ok"
)

var configApplyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Reconcile system state to match configuration",
	Long: `Reconcile actual system state to match declared configuration.

Runs drift detection and then fixes any mismatches it finds:

  - hooks     Reinstall git hooks if missing or outdated
  - remote    Add/update Dolt origin remote to match federation.remote
  - server    Start Dolt server if dolt.shared-server is enabled

This command is idempotent — safe to run multiple times. Use --dry-run
to preview what would change without making modifications.

Examples:
  bd config apply
  bd config apply --dry-run
  bd config apply --json`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		evt := metrics.NewCommandEvent("config-apply")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		dryRun, _ := cmd.Flags().GetBool("dry-run")
		results := runApply(dryRun)

		if jsonOutput {
			if err := outputJSON(results); err != nil {
				return err
			}
		} else {
			printApplyResults(results)
		}

		for _, r := range results {
			if r.Status == applyStatusError {
				return SilentExit()
			}
		}
		return nil
	},
}

func init() {
	configApplyCmd.Flags().Bool("dry-run", false, "Show what would change without making modifications")
	configCmd.AddCommand(configApplyCmd)
}

// runApply detects drift and fixes each category.
func runApply(dryRun bool) []ApplyResult {
	driftItems := runDriftChecks()

	// Group drift items by check domain to avoid duplicate actions
	// (e.g., multiple hook items should trigger only one reinstall).
	hasDrift := driftDomains(driftItems)

	var results []ApplyResult
	results = append(results, applyHooks(hasDrift["hooks"], dryRun))
	serverResult := applyServer(hasDrift["server"], dryRun)
	results = append(results, serverResult)
	results = append(results, remoteApplyResult(driftItems, serverResult, dryRun, checkRemoteDrift))
	return results
}

func shouldRecheckRemoteAfterServerStart(remoteSkipped bool, serverResult ApplyResult) bool {
	return remoteSkipped && serverResult.Check == "server" && serverResult.Status == applyStatusApplied
}

func remoteApplyResult(driftItems []DriftItem, serverResult ApplyResult, dryRun bool, recheckRemote func() []DriftItem) ApplyResult {
	remoteItems := driftItems
	if shouldRecheckRemoteAfterServerStart(skippedDriftDomain(remoteItems, "remote"), serverResult) {
		remoteItems = recheckRemote()
	}
	if skipped := skippedDriftItem(remoteItems, "remote"); skipped != nil {
		return skippedRemoteApplyResult(*skipped)
	}
	return applyRemote(driftDomains(remoteItems)["remote"], dryRun)
}

func driftDomains(items []DriftItem) map[string]bool {
	hasDrift := map[string]bool{}
	for _, item := range items {
		if item.Status == driftStatusDrift {
			hasDrift[driftDomain(item.Check)] = true
		}
	}
	return hasDrift
}

func skippedDriftDomain(items []DriftItem, domain string) bool {
	return skippedDriftItem(items, domain) != nil
}

func skippedDriftItem(items []DriftItem, domain string) *DriftItem {
	for _, item := range items {
		if item.Status == driftStatusSkipped && driftDomain(item.Check) == domain {
			skipped := item
			return &skipped
		}
	}
	return nil
}

func driftDomain(check string) string {
	if before, _, ok := strings.Cut(check, "."); ok {
		return before
	}
	return check
}

func skippedRemoteApplyResult(item DriftItem) ApplyResult {
	return ApplyResult{
		Check:   "remote",
		Action:  "none",
		Status:  applyStatusSkipped,
		Message: item.Message,
	}
}

func remoteApplyStoreConfig(dryRun bool) *dolt.Config {
	return &dolt.Config{
		ReadOnly:         dryRun,
		DisableAutoStart: true,
	}
}

func remoteURLMatchesConfig(currentURL, configuredURL string) bool {
	return doltutil.RemoteURLsMatch(currentURL, configuredURL)
}

// applyHooks reinstalls git hooks if drift was detected.
func applyHooks(drifted bool, dryRun bool) ApplyResult {
	// Checked before the drift flag: a repository that manages its own hooks
	// is reported as such, never as "up to date" and never repaired.
	if !config.HooksManaged("") {
		return ApplyResult{
			Check:   "hooks",
			Action:  "none",
			Status:  applyStatusSkipped,
			Message: hooksNotManagedDriftMessage,
		}
	}
	if !drifted {
		return ApplyResult{
			Check:   "hooks",
			Action:  "none",
			Status:  applyStatusOK,
			Message: "Git hooks are up to date",
		}
	}

	if dryRun {
		return ApplyResult{
			Check:   "hooks",
			Action:  "reinstall",
			Status:  applyStatusDryRun,
			Message: "Would reinstall git hooks",
		}
	}

	// Verify we're in a git repo
	if _, err := git.GetGitHooksDir(); err != nil {
		return ApplyResult{
			Check:   "hooks",
			Action:  "reinstall",
			Status:  applyStatusSkipped,
			Message: "Not a git repository",
		}
	}

	if err := installHooksWithOptions(managedHookNames, false, false, false, false); err != nil {
		return ApplyResult{
			Check:   "hooks",
			Action:  "reinstall",
			Status:  applyStatusError,
			Message: "Failed to reinstall git hooks",
			Error:   err.Error(),
		}
	}

	return ApplyResult{
		Check:   "hooks",
		Action:  "reinstall",
		Status:  applyStatusApplied,
		Message: fmt.Sprintf("Reinstalled git hooks (%d hooks updated)", len(managedHookNames)),
	}
}

// applyRemote ensures the Dolt origin remote matches federation.remote config.
// originRemoteEvidence is the store surface currentOriginRemoteURL needs:
// the SQL-visible remotes plus the on-disk persisted enumeration. The
// concrete *dolt.DoltStore that applyRemote opens satisfies both directly —
// no decorator peel needed here (unlike cmd paths holding the wired store).
type originRemoteEvidence interface {
	ListRemotes(ctx context.Context) ([]storage.RemoteInfo, error)
	PersistedRemoteInfos() []storage.RemoteInfo
}

// currentOriginRemoteURL resolves the origin remote's URL from evidence, not
// from the SQL listing alone: a freshly (auto-)started sql-server can report
// an empty dolt_remotes while the remote is persisted on disk in
// .dolt/repo_state.json (GH#2118, wy-6k7f7). Recovering the persisted URL
// routes `bd config apply` into the same consistent/update legs it would
// take after the window, instead of blind-adding over an invisible remote.
// A failed listing returns the error — it is never evidence of "no remote".
func currentOriginRemoteURL(ctx context.Context, st originRemoteEvidence) (string, error) {
	current, err := currentOriginRemote(ctx, st)
	return current.URL, err
}

// currentOriginRemote is currentOriginRemoteURL with the remote's git data
// ref, so a replacement can keep it. A missing origin is the zero value.
func currentOriginRemote(ctx context.Context, st originRemoteEvidence) (storage.RemoteInfo, error) {
	remotes, err := st.ListRemotes(ctx)
	if err != nil {
		return storage.RemoteInfo{}, err
	}
	for _, r := range remotes {
		if r.Name == "origin" {
			return r, nil
		}
	}
	for _, r := range st.PersistedRemoteInfos() {
		if r.Name == "origin" {
			return r, nil
		}
	}
	return storage.RemoteInfo{}, nil
}

// originRemoteWriter is the store surface replaceOriginRemote needs.
type originRemoteWriter interface {
	RemoveRemote(ctx context.Context, name string) error
	AddRemoteWithRef(ctx context.Context, name, url, ref string) error
}

// replaceOriginRef is the ref origin moves to along with newURL: the ref it
// lives on when newURL can carry one, checked against the new repository by
// the target guard, since the guard that admitted the ref ran against the
// old one and a branch of that name on the new repository may hold source.
func replaceOriginRef(current storage.RemoteInfo, newURL string) (string, error) {
	ref, _ := refForAdoptedRemote(newURL, current.Ref)
	if err := refuseGitDataRefTarget(newURL, ref, replaceOriginRemedies); err != nil {
		return "", err
	}
	return ref, nil
}

// replaceOriginRemote moves origin from current to newURL on ref, the value
// replaceOriginRef admitted. removed reports whether the old remote was
// taken down: a failed add restores it on its own URL and ref before
// returning the error.
func replaceOriginRemote(ctx context.Context, st originRemoteWriter, current storage.RemoteInfo, newURL, ref string) (removed bool, err error) {
	if err := st.RemoveRemote(ctx, "origin"); err != nil {
		return false, err
	}
	if err := st.AddRemoteWithRef(ctx, "origin", newURL, ref); err != nil {
		_ = st.AddRemoteWithRef(ctx, "origin", current.URL, current.Ref)
		return true, err
	}
	return true, nil
}

// dryRunRemoteApply is the dry run of applyRemote's remote step for an
// origin currently at current (none when current.URL is empty) and a
// configured federationRemote. It runs the same target guard as the live
// run, a read-only git ls-remote, so it reports the refusal the live run
// would make instead of promising an add; a refusal is an error result, so
// the dry run exits non-zero as the live run would.
func dryRunRemoteApply(current storage.RemoteInfo, federationRemote string) ApplyResult {
	if current.URL == "" {
		ref, err := guardedSyncRemoteRef(federationRemote, remoteAddRemedies)
		if err != nil {
			return ApplyResult{
				Check:   "remote",
				Action:  "add_remote",
				Status:  applyStatusError,
				Message: "Would refuse to add Dolt origin remote",
				Error:   err.Error(),
			}
		}
		return ApplyResult{
			Check:   "remote",
			Action:  "add_remote",
			Status:  applyStatusDryRun,
			Message: fmt.Sprintf("Would add Dolt origin remote: %s", describeAppliedRemote(federationRemote, ref)),
		}
	}
	if remoteURLMatchesConfig(current.URL, federationRemote) {
		return ApplyResult{
			Check:   "remote",
			Action:  "none",
			Status:  applyStatusOK,
			Message: "Dolt remote configuration is consistent",
		}
	}
	ref, err := replaceOriginRef(current, federationRemote)
	if err != nil {
		return ApplyResult{
			Check:   "remote",
			Action:  "update_remote",
			Status:  applyStatusError,
			Message: "Would refuse to move Dolt origin remote onto its git data ref",
			Error:   err.Error(),
		}
	}
	return ApplyResult{
		Check:   "remote",
		Action:  "update_remote",
		Status:  applyStatusDryRun,
		Message: fmt.Sprintf("Would update Dolt origin remote from %s to %s", describeAppliedRemote(current.URL, current.Ref), describeAppliedRemote(federationRemote, ref)),
	}
}

func applyRemote(drifted bool, dryRun bool) ApplyResult {
	if !drifted {
		return ApplyResult{
			Check:   "remote",
			Action:  "none",
			Status:  applyStatusOK,
			Message: "Dolt remote configuration is consistent",
		}
	}

	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return ApplyResult{
			Check:   "remote",
			Action:  "configure",
			Status:  applyStatusSkipped,
			Message: "No active beads workspace found",
		}
	}

	federationRemote := config.GetString("federation.remote")
	if federationRemote == "" {
		return ApplyResult{
			Check:   "remote",
			Action:  "configure",
			Status:  applyStatusSkipped,
			Message: "federation.remote is not set in config",
		}
	}
	// A committed config.yaml can set federation.remote, and the Dolt remote
	// added from it is what every later push and pull dials.
	if err := checkRemoteNotOption("federation.remote", federationRemote); err != nil {
		return ApplyResult{
			Check:   "remote",
			Action:  "configure",
			Status:  applyStatusError,
			Message: "federation.remote is not a usable remote URL",
			Error:   err.Error(),
		}
	}

	ctx := context.Background()
	st, err := dolt.NewFromConfigWithOptions(ctx, beadsDir, remoteApplyStoreConfig(dryRun))
	if err != nil {
		return ApplyResult{
			Check:   "remote",
			Action:  "configure",
			Status:  applyStatusError,
			Message: "Failed to open Dolt store",
			Error:   err.Error(),
		}
	}
	defer func() { _ = st.Close() }()

	current, err := currentOriginRemote(ctx, st)
	currentURL := current.URL
	if err != nil {
		return ApplyResult{
			Check:   "remote",
			Action:  "configure",
			Status:  applyStatusError,
			Message: "Failed to list Dolt remotes",
			Error:   err.Error(),
		}
	}

	if dryRun {
		return dryRunRemoteApply(current, federationRemote)
	}

	if currentURL == "" {
		ref, err := addOriginRemote(ctx, st, federationRemote)
		if err != nil {
			return ApplyResult{
				Check:   "remote",
				Action:  "add_remote",
				Status:  applyStatusError,
				Message: "Failed to add Dolt origin remote",
				Error:   err.Error(),
			}
		}
		return ApplyResult{
			Check:   "remote",
			Action:  "add_remote",
			Status:  applyStatusApplied,
			Message: fmt.Sprintf("Added Dolt origin remote: %s", describeAppliedRemote(federationRemote, ref)),
		}
	}

	if remoteURLMatchesConfig(currentURL, federationRemote) {
		return ApplyResult{
			Check:   "remote",
			Action:  "none",
			Status:  applyStatusOK,
			Message: "Dolt remote configuration is consistent",
		}
	}

	oldURL := currentURL
	ref, err := replaceOriginRef(current, federationRemote)
	if err != nil {
		return ApplyResult{
			Check:   "remote",
			Action:  "update_remote",
			Status:  applyStatusError,
			Message: "Refused to move Dolt origin remote onto its git data ref (nothing was changed)",
			Error:   err.Error(),
		}
	}
	removed, err := replaceOriginRemote(ctx, st, current, federationRemote, ref)
	if err != nil && !removed {
		return ApplyResult{
			Check:   "remote",
			Action:  "update_remote",
			Status:  applyStatusError,
			Message: "Failed to remove old Dolt origin remote",
			Error:   err.Error(),
		}
	}
	if err != nil {
		return ApplyResult{
			Check:   "remote",
			Action:  "update_remote",
			Status:  applyStatusError,
			Message: "Failed to add new Dolt origin remote (old remote restored)",
			Error:   err.Error(),
		}
	}

	return ApplyResult{
		Check:   "remote",
		Action:  "update_remote",
		Status:  applyStatusApplied,
		Message: fmt.Sprintf("Updated Dolt origin remote from %s to %s", describeAppliedRemote(oldURL, current.Ref), describeAppliedRemote(federationRemote, ref)),
	}
}

// originRemoteAdder is the store surface addOriginRemote needs.
type originRemoteAdder interface {
	AddRemoteWithRef(ctx context.Context, name, url, ref string) error
}

// addOriginRemote wires a fresh origin at url on the configured
// sync.remote-ref, like every other path that creates one (init, bootstrap,
// push-time adoption), and like them it runs the target guard first. apply
// never prompts, so the remote's default branch, a ref that already exists,
// or a ref the probe cannot read is refused and nothing is added.
func addOriginRemote(ctx context.Context, st originRemoteAdder, url string) (ref string, err error) {
	ref, err = guardedSyncRemoteRef(url, remoteAddRemedies)
	if err != nil {
		return "", err
	}
	if err := st.AddRemoteWithRef(ctx, "origin", url, ref); err != nil {
		return "", err
	}
	return ref, nil
}

// describeAppliedRemote renders a remote URL with its git data ref when one
// is set.
func describeAppliedRemote(url, ref string) string {
	if ref == "" {
		return url
	}
	return url + " (ref " + ref + ")"
}

// applyServer starts the Dolt server if config says it should be running but it isn't.
// Does NOT stop a running server if config says it shouldn't be — that's too destructive.
func applyServer(drifted bool, dryRun bool) ApplyResult {
	if !drifted {
		return ApplyResult{
			Check:   "server",
			Action:  "none",
			Status:  applyStatusOK,
			Message: "Server state is consistent with config",
		}
	}

	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return ApplyResult{
			Check:   "server",
			Action:  "start",
			Status:  applyStatusSkipped,
			Message: "No active beads workspace found",
		}
	}

	// Only start if config says server should be running
	wantServer := config.GetString("dolt.shared-server") == "true"
	if !wantServer {
		// Server is running but config doesn't want it — report but don't stop
		return ApplyResult{
			Check:   "server",
			Action:  "none",
			Status:  applyStatusSkipped,
			Message: "Server is running but dolt.shared-server is not enabled; not stopping (use 'bd dolt stop' manually)",
		}
	}

	// Reconciliation must honor the same auto-start policy as implicit storage
	// opens. A disabled auto-start means the server is externally managed; keep
	// Action="start" to describe the skipped reconciliation action consistently.
	if doltserver.IsAutoStartDisabled() {
		return ApplyResult{
			Check:   "server",
			Action:  "start",
			Status:  applyStatusSkipped,
			Message: "Dolt shared server not started because auto-start is disabled; the server is externally managed",
		}
	}

	serverDir := doltserver.ResolveServerDir(beadsDir)

	if dryRun {
		return ApplyResult{
			Check:   "server",
			Action:  "start",
			Status:  applyStatusDryRun,
			Message: "Would start Dolt shared server",
		}
	}

	state, err := doltserver.Start(serverDir)
	if err != nil {
		return ApplyResult{
			Check:   "server",
			Action:  "start",
			Status:  applyStatusError,
			Message: "Failed to start Dolt server",
			Error:   err.Error(),
		}
	}

	return ApplyResult{
		Check:   "server",
		Action:  "start",
		Status:  applyStatusApplied,
		Message: fmt.Sprintf("Started Dolt server (PID %d, port %d)", state.PID, state.Port),
	}
}

// printApplyResults renders apply results in human-readable format.
func printApplyResults(results []ApplyResult) {
	if len(results) == 0 {
		fmt.Println("No actions to apply")
		return
	}

	statusIcon := map[string]string{
		applyStatusApplied: "✓",
		applyStatusDryRun:  "~",
		applyStatusSkipped: "–",
		applyStatusError:   "✗",
		applyStatusOK:      "✓",
	}

	for _, r := range results {
		icon := statusIcon[r.Status]
		if icon == "" {
			icon = "?"
		}
		fmt.Fprintf(os.Stdout, "  %s %s: %s\n", icon, r.Check, r.Message)
		if r.Error != "" {
			fmt.Fprintf(os.Stdout, "      error: %s\n", r.Error)
		}
	}
}
