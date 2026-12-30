package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/ui"
)

// bd init --proxied-server and a remote with Dolt history (ADR-0002).
//
// On v1.5.0 this route never probed or cloned: it opened the managed-local
// store fresh, minted a new identity and wired origin, so a fresh clone of a
// project whose remote already had refs/dolt/data got an unrelated history,
// and its first push failed with "no common ancestor" (the bd-q83 class
// ADR-0002 closed for the direct route). It also skipped CheckRemoteSafety,
// which ADR-0002 invariant 3 says no init route may do. A managed-local
// proxied init now resolves and probes the remote the way runInit's early
// block does, before any workspace write, and clones it into the proxied
// root (cloneIntoProxiedRoot) when the decision is to adopt it. External and
// team-server proxied inits keep their remote handling.

// proxiedInitRemote is what the managed-local proxied route does with the
// workspace's remote.
type proxiedInitRemote struct {
	url     string // wired as Dolt remote origin (and recorded as sync.remote); "" for none
	source  initSyncRemoteSource
	derived bool // url came from git origin, not --remote or sync.remote
	clone   bool // clone url into the proxied root instead of starting fresh
	// prompted records that the adoption prompt already named the URL.
	prompted bool
}

// proxiedInitManagedLocal reports whether `bd init --proxied-server` runs
// against a managed-local workspace: no external server named by the flags
// or the existing sidecar, and not team-server managed. Only those get the
// remote handling of the direct route.
func proxiedInitManagedLocal(in initProxiedServerInput, beadsDir string) bool {
	if in.externalConfig != nil || in.teamServer {
		return false
	}
	return beadsDir == "" || resolveProxiedTopology(beadsDir) == ProxyTopologyManagedLocal
}

// proxiedInitRemoteFacts is what the probes found.
type proxiedInitRemoteFacts struct {
	source       initSyncRemoteSource
	derived      bool
	hasData      bool // refs/dolt/data, fail-closed: an unknown probe reads true
	probeUnknown bool // the git-origin probe failed
}

// proxiedInitRemoteSafetyInput is the CheckRemoteSafety input of the proxied
// route: the same flags and observations runInit's early block passes.
func proxiedInitRemoteSafetyInput(in initProxiedServerInput, prefix string, f proxiedInitRemoteFacts, consented, interactiveTTY bool) RemoteSafetyInput {
	return RemoteSafetyInput{
		Force:             in.force,
		ReinitLocal:       in.reinitLocal,
		FromJSONL:         in.fromJSONL,
		DiscardRemote:     in.discardRemote,
		DestroyToken:      in.destroyToken,
		ExpectedToken:     FormatDestroyToken(prefix),
		RemoteHasDoltData: f.hasData,
		IsInteractive:     interactiveTTY,

		DerivedFromGitOrigin: f.derived,
		RemoteProbeUnknown:   f.probeUnknown,
		AdoptionDisabled:     f.derived && initSkipsDerivedRemote(in.noAdopt),
		AdoptionConsented:    consented,
		AdoptionInteractive:  !in.nonInteractive && !jsonOutput,
	}
}

// proxiedInitClones reports whether a decision clones the remote, as the
// direct route's late checkpoint does: an adoption clones unless it was
// decided on a git-origin probe that failed (warn and start fresh, nothing
// anyone could see is imported), and an explicit --remote is clone intent
// without a probe. Every other proceeding action starts fresh.
func proxiedInitClones(d RemoteSafetyDecision, f proxiedInitRemoteFacts) bool {
	switch d.Action {
	case ActionBootstrap:
		return !(f.derived && f.probeUnknown)
	case ActionNoRemoteData:
		return f.source == initSyncRemoteExplicit
	}
	return false
}

// decideProxiedInitRemote resolves the managed-local proxied route's remote
// and routes it through CheckRemoteSafety before any workspace write. A
// refusal is returned as the error the direct route returns (exit 1, 10 or
// 12). dbDir is the proxied database the divergence refusal names.
func decideProxiedInitRemote(ctx context.Context, workDir string, in initProxiedServerInput, prefix, dbDir string) (proxiedInitRemote, error) {
	r := proxiedInitRemote{url: resolveProxiedInitRemoteURL(ctx, workDir, in)}
	_, r.source = resolveInitConfiguredSyncRemote(in.initRemote, in.initRemoteChanged, resolveSyncRemote)
	r.derived = r.source == initSyncRemoteNone && r.url != ""
	if r.url == "" {
		return r, nil
	}

	f := proxiedInitRemoteFacts{source: r.source, derived: r.derived}
	var note string
	switch {
	case r.source == initSyncRemoteExplicit:
		// An explicit --remote is clone intent, not proof of history; the
		// clone itself tells an empty remote apart (runInitRemoteClone).
	default:
		// A configured sync.remote is probed rather than trusted (GH#4861);
		// so is a git origin. Both fail closed.
		hasData, err := gitRemoteHasDoltDataRefStatus(r.url)
		f.probeUnknown = r.derived && err != nil
		f.hasData, note = resolveRemoteHasDoltDataProbe(r.url, hasData, err)
	}
	if note != "" {
		fmt.Fprintf(os.Stderr, "%s %s\n", ui.RenderWarn("!"), note)
	}

	consent := initAdoptionConsent{assumeYes: in.assumeYes}
	tty := term.IsTerminal(int(os.Stdin.Fd()))
	decision := CheckRemoteSafety(proxiedInitRemoteSafetyInput(in, prefix, f, consent.grants(r.url), tty))
	if handled, err := handleInitAdoptionDecision(decision, r.url, false, &consent); handled {
		if err != nil {
			return r, err
		}
		// A yes at the prompt is consent for this URL.
		decision = CheckRemoteSafety(proxiedInitRemoteSafetyInput(in, prefix, f, consent.grants(r.url), tty))
		r.prompted = consent.prompted
	}
	if decision.Action == ActionRefuseDivergence {
		decision.UserMessage += proxiedInitDivergenceNote(dbDir)
	}
	confirmed := false
	if _, err := handleRemoteSafetyDecision(decision, prefix, r.url, in.destroyToken, func() (bool, error) {
		return gitRemoteHasDoltDataRefStatus(r.url)
	}, f.hasData, &confirmed); err != nil {
		return r, err
	}
	r.clone = proxiedInitClones(decision, f)
	if !in.quiet {
		switch {
		case decision.Action == ActionBootstrap && !r.clone:
			fmt.Printf("  %s Could not verify the git origin's Dolt history; initialized a fresh local database\n", ui.RenderWarn("!"))
		case decision.Action == ActionNoRemoteData && r.source == initSyncRemoteConfigured:
			fmt.Printf("  %s Remote has no Dolt data yet; initialized a fresh local database\n", ui.RenderWarn("!"))
		}
	}
	return r, nil
}

// proxiedInitDivergenceNote is the one line the proxied route adds to the
// ADR-0002 divergence refusal: bd bootstrap clones only into a root that
// does not hold the database yet, so taking the remote's history here means
// moving the local one aside first. Like the refusal it extends, it names no
// destructive invocation.
func proxiedInitDivergenceNote(dbDir string) string {
	return "\n\n  On this proxied-server workspace, to take the remote's history instead:\n" +
		"      bd dolt stop, move " + remedy.PrintedValue(dbDir) + " aside, then bd bootstrap"
}

// cloneProxiedInitRemote clones the adopted remote into the proxied root
// after the workspace files are written. An empty remote falls back to the
// fresh path, as on the direct route. It reports whether the database was
// cloned.
func cloneProxiedInitRemote(ctx context.Context, beadsDir, dbName string, r proxiedInitRemote, quiet bool) (bool, error) {
	if !r.clone {
		return false, nil
	}
	if r.derived && !r.prompted && !quiet {
		// --yes consented ahead of time: still name the source (GH#6099).
		fmt.Fprintf(os.Stderr, "Adopting Dolt issue history from git origin: %s\n", remedy.PrintedValue(redactRemoteURL(r.url)))
	}
	// A raw https:// forge URL would reach Dolt's remotesapi client (#4421).
	cloneURL := doltRemoteURL(r.url)
	disposition, err := runInitRemoteClone(cloneURL, func(u string) error {
		return cloneIntoProxiedRoot(ctx, beadsDir, u, dbName, "bd init", quiet || quietFlag)
	})
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "Error: failed to clone remote %q: %s\n", redactRemoteURL(cloneURL), remedy.PrintedText(scrubURLCredentials(err.Error())))
		if isNoBranchesCloneError(err) {
			fmt.Fprintf(os.Stderr, "Hint: the remote is a git repository with no branches, and Dolt keeps its data beside a branch: push an initial commit to it (for example to main), then re-run bd init.\n")
		} else {
			fmt.Fprintf(os.Stderr, "Hint: verify the URL is reachable and any credentials are valid, or omit --remote to initialize a fresh local database.\n")
		}
		return false, &exitError{Code: 1}
	case disposition == initRemoteCloneFresh:
		if !quiet {
			fmt.Printf("  %s Remote has no Dolt data yet; initialized a fresh local database\n", ui.RenderWarn("!"))
		}
		return false, nil
	}
	// The operator's init is consent for the cloned database's schema, as on
	// the direct route; the remote-migrate gate is unaffected.
	schema.SetLocalMigrateConsent(true)
	if !quiet {
		fmt.Printf("  %s Bootstrapped from remote: %s\n", ui.RenderPass("✓"), remedy.PrintedValue(redactRemoteURL(cloneURL)))
	}
	return true, nil
}

// isNoBranchesCloneError reports Dolt's refusal to clone a git remote that
// has no branch at all ("git remote has no branches"), as opposed to one with
// branches and no refs/dolt/data, which is an empty remote.
func isNoBranchesCloneError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "git remote has no branches")
}

// proxiedInitOpenError is the error for a failed open of the init's store.
// A remote-migrate gate refusal on a database init just cloned gets the
// remote-behind guidance: re-running init cannot help.
func proxiedInitOpenError(err error, cloned bool, remoteURL string) error {
	var gateErr *schema.RemoteMigrateGateError
	if cloned && errors.As(err, &gateErr) {
		printBootstrapRemoteBehindGuidance(os.Stderr, gateErr, remoteURL, "bd init")
		return fmt.Errorf("clone from %s succeeded, but the database needs %d schema migration(s) (v%d -> v%d) that bd will not auto-apply to a remote-backed database (#4259)",
			remedy.PrintedValue(redactRemoteURL(remoteURL)), gateErr.Pending, gateErr.CurrentVersion, gateErr.LatestVersion)
	}
	return fmt.Errorf("failed to open uow provider: %v", err)
}
