package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/issueops"
)

// bd init --reinit-local on a proxied-server workspace (ADR-0002: it bypasses
// the LOCAL data-safety guard only). On v1.5.0 the proxied route refused over
// an existing database whatever --destroy-token or --force said
// (checkExistingProxiedServerDataAt ignored reinitLocal), and never read the
// token. On a managed-local workspace it now takes the direct route's destroy
// confirmation, then stops the proxy and moves the database aside, never
// deleting it; elsewhere it keeps refusing, and says why.

// proxiedReinitHoldingDir is the directory in a proxied root that
// --reinit-local moves replaced databases into. It is not itself a Dolt
// database, so the server serving the root does not load what it holds.
const proxiedReinitHoldingDir = ".reinit"

// proxiedReinitCountTimeout bounds the count's open, which may have to start
// the proxy and its dolt sql-server first.
const proxiedReinitCountTimeout = 2 * time.Minute

// proxiedInitTopology is the topology `bd init --proxied-server` runs
// against: what its flags name, else what the workspace's files say.
func proxiedInitTopology(in initProxiedServerInput, beadsDir string) ProxyTopology {
	switch {
	case in.teamServer:
		return ProxyTopologyTeamServer
	case in.externalConfig != nil && in.externalConfig.Socket != "":
		return ProxyTopologyExternalUnix
	case in.externalConfig != nil:
		return ProxyTopologyExternalTCP
	case beadsDir == "":
		return ProxyTopologyManagedLocal
	}
	return resolveProxiedTopology(beadsDir)
}

// proxiedReinitLocalRefusal is the existing-database refusal for
// --reinit-local on a proxied-server workspace whose database bd does not
// own. It keeps the plain refusal's first line.
func proxiedReinitLocalRefusal(beadsDir string, topology ProxyTopology) error {
	location := "the workspace's Dolt server"
	if root, err := resolveProxiedServerRootPath(beadsDir); err == nil {
		location = remedy.PrintedValue(root)
	}
	why := "bd does not drop a database on a Dolt server it does not own"
	switch topology {
	case ProxyTopologyTeamServer:
		why = "the database belongs to beads-team-server, which provisions and owns it, so bd does not drop it"
	case ProxyTopologyUnknown:
		why = "bd cannot tell where this workspace's database lives (its proxied-server sidecar could not be read), so it drops nothing"
	}
	return alreadyInitialized(`
⚠ Found existing Dolt database: %s

This proxied-server workspace is already initialized, and re-initializing it
in place does not apply here: %s.

To use the existing database:
  Just run bd commands normally (e.g., bd list)

Aborting.`, location, why)
}

// runProxiedReinitLocal replaces a managed-local proxied workspace's
// database for --reinit-local, once remote safety has passed: when
// <root>/<db> holds a database it asks for the destroy confirmation under
// init's exclusive workspace gate, then stops the proxy as `bd dolt stop`
// does and renames <root>/<db> to <root>/.reinit/<db>-<unix seconds>, so the
// fresh init path that follows creates a new database and the undo is a
// rename back. The holding directory is one level down on purpose: a
// directory directly in the root that holds .dolt is a database the
// server loads (and doctor, clean-databases and gc see), while .reinit holds
// no .dolt of its own, so neither the server nor doltserver.HasDoltDatabase
// counts it. Nothing else in the root (its control files, root_password,
// .doltcfg, the launch config, other databases) is touched. The returned
// release drops the gate; the caller holds it for the rest of init.
func runProxiedReinitLocal(ctx context.Context, beadsDir, dbName string, in initProxiedServerInput) (release func(), err error) {
	noop := func() {}
	root, dbDir, err := proxiedBootstrapTarget(beadsDir, dbName)
	if err != nil {
		return noop, fmt.Errorf("resolve proxied server root: %w", err)
	}
	if !proxiedDatabaseExists(dbDir) {
		return noop, nil
	}
	holding := filepath.Join(root, proxiedReinitHoldingDir)
	aside := filepath.Join(holding, fmt.Sprintf("%s-%d", dbName, time.Now().Unix()))
	beadsDirAbs, absErr := filepath.Abs(beadsDir)
	if absErr != nil {
		beadsDirAbs = filepath.Clean(beadsDir)
	}
	gate, err := acquireInitMutationGate(ctx, beadsDirAbs, root, func() error {
		return confirmInitReinitDestroy(proxiedReinitConfirmation(ctx, beadsDir, dbName, dbDir, aside, in))
	})
	if err != nil {
		return noop, err
	}
	release = func() { _ = gate.Release() }
	if err := proxy.Shutdown(root); err != nil {
		release()
		return noop, fmt.Errorf("could not stop the proxied Dolt server for %s before moving its database aside: %w; stop it with bd dolt stop and re-run bd init", remedy.PrintedValue(root), err)
	}
	if err := os.MkdirAll(holding, config.BeadsDirPerm); err != nil {
		release()
		return noop, fmt.Errorf("create %s: %w", remedy.PrintedValue(holding), err)
	}
	if _, err := os.Lstat(aside); err == nil {
		release()
		return noop, fmt.Errorf("cannot move %s aside: %s already exists; retry in a second", remedy.PrintedValue(dbDir), remedy.PrintedValue(aside))
	}
	if err := os.Rename(dbDir, aside); err != nil {
		release()
		return noop, fmt.Errorf("move %s aside: %w", remedy.PrintedValue(dbDir), err)
	}
	if !in.quiet {
		fmt.Fprintf(os.Stderr, "Moved the existing database %s aside to %s (to undo: bd dolt stop, then move it back).\n", //nolint:gosec // G705: stderr, not a browser context
			remedy.PrintedValue(dbDir), remedy.PrintedValue(aside))
	}
	return release, nil
}

// proxiedReinitConfirmation is the destroy confirmation for a managed-local
// proxied database. Unlike the direct route, a count that cannot be read
// takes the confirmation too: a proxied open that fails is no evidence that
// the database is empty, and reinit-local must stay usable for a database
// that will not open, so it neither refuses nor proceeds silently.
func proxiedReinitConfirmation(ctx context.Context, beadsDir, dbName, dbDir, aside string, in initProxiedServerInput) initReinitConfirmation {
	return initReinitConfirmation{
		prefix:       in.destroyTokenPrefix,
		destroyToken: in.destroyToken,
		count:        func() (int, error) { return countProxiedReinitIssues(ctx, beadsDir, dbName) },
		warn:         func(n int) { printProxiedReinitWarning(dbDir, aside, fmt.Sprintf("%d", n)) },
		warnUnknown: func(err error) {
			printProxiedReinitWarning(dbDir, aside, "unknown (they could not be counted: "+remedy.PrintedText(err.Error())+")")
		},
	}
}

// countProxiedReinitIssues counts the issues in dbName through the proxied
// provider (the plain store factories have no proxied route), opened as a
// preview: it neither creates nor migrates the database it is counting.
func countProxiedReinitIssues(ctx context.Context, beadsDir, dbName string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, proxiedReinitCountTimeout)
	defer cancel()
	provider, err := newProxiedServerUOWProviderAdopting(ctx, beadsDir, dbName, uow.WithPreview())
	if err != nil {
		return 0, err
	}
	defer func() { _ = provider.Close(ctx) }()
	src, ok := provider.(uow.CounterSource)
	if !ok {
		return 0, errors.New("the proxied-server provider does not offer the issue-count surface")
	}
	counter, err := src.Counter()
	if err != nil {
		return 0, err
	}
	res, err := counter.Count(ctx, issueops.CountRequest{})
	if err != nil {
		return 0, err
	}
	return int(res.Total), nil
}

// printProxiedReinitWarning is printInitReinitWarning for a managed-local
// proxied database, which is moved aside rather than destroyed.
func printProxiedReinitWarning(dbDir, aside, issues string) {
	fmt.Fprintf(os.Stderr, "\n%s Re-initializing will replace the existing database %s.\n\n", ui.RenderWarn("WARNING:"), remedy.PrintedValue(dbDir)) //nolint:gosec // G705: stderr, not a browser context
	fmt.Fprintf(os.Stderr, "  Existing issues: %s\n\n", issues)                                                                                      //nolint:gosec // G705: stderr, not a browser context
	fmt.Fprintf(os.Stderr, "  The database is moved aside to %s, not deleted;\n", remedy.PrintedValue(aside))                                        //nolint:gosec // G705: stderr, not a browser context
	fmt.Fprintf(os.Stderr, "  this workspace then starts from a new, empty database.\n\n")
	fmt.Fprintf(os.Stderr, "  Before proceeding, consider:\n")
	fmt.Fprintf(os.Stderr, "    bd export > issue-export.jsonl    # Export issue records, not full DB state\n\n")
}
