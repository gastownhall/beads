package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/uow"
)

// pushState tracks auto-push state in a local file (.beads/push-state.json)
// instead of the Dolt metadata table, to avoid merge conflicts on multi-machine
// setups (GH#2466).
type pushState struct {
	LastPush   string `json:"last_push"`   // RFC3339 timestamp
	LastCommit string `json:"last_commit"` // Dolt commit hash
}

type autoPushTarget interface {
	GetCurrentCommit(ctx context.Context) (string, error)
	Push(ctx context.Context) error
}

func pushStatePath() (string, error) {
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return "", fmt.Errorf("%s", activeWorkspaceNotFoundError())
	}
	return filepath.Join(beadsDir, "push-state.json"), nil
}

func loadPushState() (*pushState, error) {
	path, err := pushStatePath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is constructed internally
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ps pushState
	if err := json.Unmarshal(data, &ps); err != nil {
		return nil, err
	}
	return &ps, nil
}

func savePushState(ps *pushState) error {
	path, err := pushStatePath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data)
}

// autoPushTimeout bounds the st.Push() call that shells out to git fetch,
// which blocks indefinitely when the remote is unreachable (GH#3370).
const autoPushTimeout = 30 * time.Second

// isDoltAutoPushEnabled returns whether auto-push to Dolt remote should run.
// Returns true only when explicitly opted in via dolt.auto-push=true in
// .beads/config.yaml (or BD_DOLT_AUTO_PUSH=true env var).
//
// Previously the default was to auto-enable when an "origin" remote exists.
// That is unsafe at any concurrency above one writer: git+ssh remotes have no
// chunk-level upload atomicity, so concurrent dolt pushes race on the remote
// manifest and can leave it referencing chunks that were never uploaded. Any
// subsequent fetch/clone/push propagates the dangling reference. Set
// dolt.auto-push=true to restore the old behavior on single-writer setups.
func isDoltAutoPushEnabled(_ context.Context) bool {
	return config.GetBool("dolt.auto-push")
}

// pushWithContext is a caller-side guard. Push implementations should honor
// ctx directly, but this keeps auto-push from blocking forever if one does not.
func pushWithContext(ctx context.Context, target autoPushTarget) error {
	errCh := make(chan error, 1)
	go func() {
		errCh <- target.Push(ctx)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pushedCommitForState returns the commit to record as LastCommit after a
// successful auto-push. Push commits pending changes before pushing (GH#5433),
// so HEAD can move during the push call; reusing the pre-push value would leave
// LastCommit pointing at the parent of what was actually pushed, and the next
// tick would see a mismatch and push once redundantly before re-latching.
//
// A failed re-read is not a push failure -- the push already succeeded -- so
// fall back to the pre-push commit rather than leaving LastCommit unset and
// losing change detection entirely.
func pushedCommitForState(ctx context.Context, target autoPushTarget, prePush string) string {
	c, err := target.GetCurrentCommit(ctx)
	if err != nil {
		debug.Logf("dolt auto-push: failed to re-read commit after push: %v\n", err)
		return prePush
	}
	return c
}

// autoPushWanted reports whether this invocation may auto-push at all, on
// any route: not in sandbox mode, not under dolt.local-only, and only with
// dolt.auto-push opted in.
func autoPushWanted(ctx context.Context) bool {
	if isSandboxMode() {
		debug.Logf("dolt auto-push: skipped (sandbox mode)\n")
		return false
	}
	if isDoltLocalOnly() {
		debug.Logf("dolt auto-push: skipped (dolt.local-only=true)\n")
		return false
	}
	return isDoltAutoPushEnabled(ctx)
}

// maybeAutoPush pushes to the Dolt remote if enabled and the debounce interval has passed.
// Called from PersistentPostRun after auto-commit and auto-backup.
func maybeAutoPush(ctx context.Context) {
	if !autoPushWanted(ctx) {
		return
	}

	st := getStore()
	if st == nil {
		return
	}
	if lm, ok := storage.UnwrapStore(st).(storage.LifecycleManager); ok && lm.IsClosed() {
		return
	}
	runAutoPush(ctx, st, nil)
}

// maybeAutoPushProxied is maybeAutoPush for a proxied-server workspace,
// called from the proxied PersistentPostRunE branch before the provider
// closes. Before it, `dolt.auto-push=true` was silently ignored there:
// getStore() is nil in proxied mode. It pushes through proxiedAutoPushTarget,
// so only where `bd dolt push` is honored (managed-local), with the same
// debounce, change detection, timeout and push-state.json as the direct arm.
func maybeAutoPushProxied(ctx context.Context) {
	if !autoPushWanted(ctx) {
		return
	}
	ps, ok := proxiedAutoPushTarget(resolveProxiedTopology(beads.FindBeadsDir()), uowProvider)
	if !ok {
		return
	}
	runAutoPush(ctx, ps, ps.reportTransferFailure)
}

// proxiedAutoPushTarget returns the push target post-command auto-push uses
// on a proxied workspace of the given topology, or ok=false when it must not
// run. Auto-push is a `bd dolt push` nobody typed, so it runs exactly where
// that verb is honored (the "dolt push" registry row: managed-local only).
// Anywhere else it would push from a server bd does not own, with that
// server's credentials, which is what the explicit verb refuses by design.
// It never opens a provider of its own.
func proxiedAutoPushTarget(topology ProxyTopology, provider uow.UnitOfWorkProvider) (*proxiedRemoteStore, bool) {
	row, ok := LookupCapabilityRow("dolt push", "")
	if !ok || row.ruleFor(topology).Outcome != ProxyOutcomeHonored {
		debug.Logf("dolt auto-push: skipped (proxied topology %s does not honor dolt push)\n", topology)
		return nil, false
	}
	mp, ok := provider.(uow.MaintenanceProvider)
	if !ok {
		return nil, false
	}
	return newProxiedRemoteStore(mp, beads.FindBeadsDir()), true
}

// proxiedAutoPushRuns is the proxied post-run's gate for auto-push: the
// command classes the direct arm runs it for (runsPostCommandMaintenance, no
// preview, no migration freeze, not a read-only command, GH#2191).
func proxiedAutoPushRuns(cmd *cobra.Command, strictReadonly, frozen bool) bool {
	return runsPostCommandMaintenance(cmd.Name(), strictReadonly) && !isPreviewCommand(cmd) && !frozen &&
		!isReadOnlyCommand(cmd.Name())
}

// runAutoPush is auto-push's debounce, change detection, bounded push and
// push-state bookkeeping, on any target. afterFailure, when non-nil, runs
// after the guidance a failed push prints (the proxied route's
// server-environment note), only when that guidance is shown.
func runAutoPush(ctx context.Context, target autoPushTarget, afterFailure func(error)) {
	// Load local push state (file-based, not in Dolt metadata table).
	// This avoids merge conflicts on multi-machine setups (GH#2466).
	ps, err := loadPushState()
	if err != nil {
		debug.Logf("dolt auto-push: failed to load push state: %v\n", err)
		return
	}

	// Debounce: skip if we pushed recently
	interval := config.GetDuration("dolt.auto-push-interval")
	if interval == 0 {
		interval = 5 * time.Minute
	}

	if ps != nil && ps.LastPush != "" {
		lastPush, err := time.Parse(time.RFC3339, ps.LastPush)
		if err == nil && time.Since(lastPush) < interval {
			debug.Logf("dolt auto-push: throttled (last push %s ago, interval %s)\n",
				time.Since(lastPush).Round(time.Second), interval)
			return
		}
	}

	// Change detection: skip if nothing changed since last push
	currentCommit, err := target.GetCurrentCommit(ctx)
	if err != nil {
		debug.Logf("dolt auto-push: failed to get current commit: %v\n", err)
		return
	}
	if ps != nil && currentCommit == ps.LastCommit && ps.LastCommit != "" {
		debug.Logf("dolt auto-push: no changes since last push\n")
		return
	}

	// Push with a bounded timeout so an unreachable remote doesn't block
	// the CLI indefinitely (GH#3370). The timeout is configurable via
	// dolt.auto-push-timeout (default 30s).
	pushTimeout := config.GetDuration("dolt.auto-push-timeout")
	if pushTimeout == 0 {
		pushTimeout = autoPushTimeout
	}
	pushCtx, pushCancel := context.WithTimeout(ctx, pushTimeout)
	defer pushCancel()

	debug.Logf("dolt auto-push: pushing to origin (timeout %s)...\n", pushTimeout)
	if err := pushWithContext(pushCtx, target); err != nil {
		if !isQuiet() && !jsonOutput {
			if pushCtx.Err() == context.DeadlineExceeded {
				fmt.Fprintf(os.Stderr, "Warning: dolt auto-push timed out after %s (remote may be unreachable)\n", pushTimeout)
			} else {
				fmt.Fprintf(os.Stderr, "Warning: dolt auto-push failed: %v\n", err)
			}
			if isAncestorPKMismatchErr(err) {
				printAncestorPKMismatchGuidance(err)
			} else if isDivergedHistoryErr(err) {
				printDivergedHistoryGuidance("push")
			} else if isRemoteDanglingReferenceErr(err) {
				printRemoteDanglingReferenceGuidance(ctx, target, "")
			}
			if afterFailure != nil {
				afterFailure(err)
			}
		}
		debug.Logf("dolt auto-push: push error: %v\n", err)
		// Throttle retries after failure so a hanging remote doesn't make every
		// subsequent bd command pay the push timeout. We record the attempt
		// timestamp but NOT a new LastCommit, so when the remote recovers the
		// change-detection check (currentCommit != LastCommit) still triggers.
		if ps == nil {
			ps = &pushState{}
		}
		ps.LastPush = time.Now().UTC().Format(time.RFC3339)
		if saveErr := savePushState(ps); saveErr != nil {
			debug.Logf("dolt auto-push: failed to save push state after error: %v\n", saveErr)
		}
		return
	}

	// Record last push time and commit to local file.
	now := time.Now().UTC().Format(time.RFC3339)
	if err := savePushState(&pushState{LastPush: now, LastCommit: pushedCommitForState(ctx, target, currentCommit)}); err != nil {
		debug.Logf("dolt auto-push: failed to save push state: %v\n", err)
	}

	debug.Logf("dolt auto-push: pushed successfully\n")
}
