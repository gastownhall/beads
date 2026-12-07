package dolt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/doltutil"
)

// serverOpener is New's low-level open: newServerMode in production, a fake
// in tests. openWithEnvEndpointFallback applies New's guards around every
// call of it, so a second endpoint cannot bypass them.
type serverOpener func(context.Context, *Config) (*DoltStore, error)

// guardedOpen is New's guarded tail around one low-level open: the
// BEADS_TEST_MODE production-port panic, the test-database firewall, and the
// endpoint-trust check for a configured password. openWithEnvEndpointFallback
// runs it for the environment's endpoint and, on a project identity mismatch
// it is eligible to answer, the project's declared one.
func guardedOpen(ctx context.Context, cfg *Config, open serverOpener) (*DoltStore, error) {
	// Hard guard: tests must NEVER connect to the production Dolt server.
	// applyConfigDefaults rewrites a production port to 1 in BEADS_TEST_MODE=1
	// for fail-loud-but-continue behavior; this panic is defense-in-depth for
	// any path that bypasses or post-edits the rewrite. Generalized via
	// isProductionPort so non-3307 production deployments are covered.
	if os.Getenv("BEADS_TEST_MODE") == "1" && isProductionPort(cfg) {
		panic(buildTestModeProductionPortPanic(cfg))
	}

	// Database-name firewall: refuse to open a test-named database on any
	// server unless the operator opted in via BEADS_TEST_SERVER=1. This is
	// the second of two AD-01 defenses (the first is the production-port
	// guard above). Returning an error (not panic) lets tests assert on it.
	if isTestDatabaseName(cfg.Database) && os.Getenv("BEADS_TEST_SERVER") != "1" {
		addr := doltutil.ServerAddr(cfg.ServerHost, cfg.ServerPort)
		if cfg.ServerSocket != "" {
			addr = cfg.ServerSocket
		}
		return nil, fmt.Errorf(
			"refusing to connect test database %q to server %s: "+
				"set BEADS_TEST_SERVER=1 on a dedicated test server, "+
				"or use test helpers in internal/storage/dolt/testserver",
			cfg.Database, remedy.PrintedValue(addr))
	}

	// Pin the server endpoint before presenting cfg.ServerPassword to it. Every
	// store open funnels through New (NewFromConfig* end with New), so this is the
	// one place that covers direct dolt.New callers too — bd doctor's federation,
	// validation, maintenance and migration checks open the store this way with
	// a password resolved from the shared-config host (doltServerConfig), which
	// the PR's applyResolvedConfig gate does not reach. A no-op for bd's own
	// local server and the vendor default; it refuses a shared-config host
	// (metadata.json dolt_server_host / config.yaml dolt.host) the workspace
	// never pinned, so a committed endpoint cannot harvest BEADS_DOLT_PASSWORD
	// (GH#7886). The credentials-file password is already keyed to [host:port],
	// so a swapped host finds no entry and sends nothing; this adds the check for
	// BEADS_DOLT_PASSWORD, which is sent to whatever host is configured.
	if cfg.ServerPassword != "" {
		if err := doltserver.CheckEndpointTrust(cfg.BeadsDir, nil, cfg.ServerHost, cfg.ServerPort, cfg.ServerSocket); err != nil {
			return nil, err
		}
	}

	return open(ctx, cfg)
}

// openWithEnvEndpointFallback is New's open path: guardedOpen, plus exactly
// one alternate attempt on the project's declared endpoint.
//
// A session (an agent, an orchestrator) can carry its own workspace's Dolt
// server in the environment: BEADS_DOLT_SERVER_PORT outranks the project's
// config.yaml and metadata.json (ResolveServerPort), so running bd in a
// different checkout dials the inherited endpoint, finds another project's
// database there, and the identity guard refuses — the checkout becomes
// unusable from that session (bd-wwnw0a). When that refusal is the typed
// project identity mismatch, the port came from the environment, no mode is
// excluded, and the project's own .beads declares a different endpoint, the
// wrapper retries once on the declared endpoint. The retry is verified like
// any other open: on a match bd proceeds (with a note on stderr naming the
// switch); when the declared endpoint serves another project too, the
// original refusal stands.
func openWithEnvEndpointFallback(ctx context.Context, cfg *Config, open serverOpener) (*DoltStore, error) {
	// Eligibility is judged on the config as New received it, not as the
	// first open leaves it: the opener can mutate cfg while it works (a
	// socket it took over gets cleared, endpoints get rewritten), and none
	// of that may retroactively make the environment's endpoint yield. A
	// socket the first open cleared was still a socket bd was asked to use.
	snap := *cfg
	store, err := guardedOpen(ctx, cfg, open)
	if err == nil {
		return store, nil
	}
	var mismatch *projectIdentityMismatch
	if !errors.As(err, &mismatch) {
		return nil, err
	}
	ownDir := snap.BeadsDir
	if ownDir == "" && snap.Path != "" {
		ownDir = filepath.Dir(snap.Path) // snap.Path is .beads/dolt → parent is .beads/
	}
	if !envEndpointFallbackEligible(&snap, ownDir) {
		return nil, err
	}
	declared, ok := resolveProjectDeclaredEndpoint(ownDir)
	if !ok || envEndpointMatches(cfg, declared) {
		return nil, err
	}
	retry := *cfg
	retry.ServerHost = declared.host
	retry.ServerPort = declared.port
	retry.ServerPortSource = declared.portSource
	retry.ServerPortSharedServer = false
	retry.ServerSocket = ""
	retry.BeadsDir = ownDir
	// The fallback is an attempt to use an existing server and database: it
	// must not provision a database, start a server, or touch the port file.
	retry.CreateIfMissing = false
	retry.AutoStart = false
	retry.DisableAutoStart = true
	// Scoped credentials: the retry presents only what is scoped to the
	// declared endpoint — the user its own metadata names (dolt_server_user,
	// else the default) and the credentials-file entry keyed to exactly its
	// host:port. Anything the original endpoint's config carries — a user
	// from the environment, BEADS_DOLT_PASSWORD, E's credentials-file entry,
	// a credential command's token — is never presented to D. TLS and the
	// database selection stay as resolved.
	retry.ServerUser = declared.user
	retry.ServerPassword = configfile.LookupCredentialsPassword(declared.host, declared.port)
	// The retry's identity gate is strict: the declared endpoint must
	// positively prove it serves this project's database, or the original
	// refusal stands (the wrapper collapses the gate's refusal either way).
	retry.fallbackStrictIdentity = true
	// Reapply New's test-mode port guard to the retry's endpoint. The guard
	// New applied (applyConfigDefaults) judged E's port; D's port enters
	// after it. Under BEADS_TEST_MODE=1 a declared production port — 3307,
	// an operator's BEADS_PRODUCTION_PORT, the target's own port file — must
	// fail as a refusal, not as the panic the guarded open would raise
	// mid-dial; a guard that rewrites the port means production, so dial
	// nothing and keep the original refusal.
	portBefore := retry.ServerPort
	applyTestModePortGuard(&retry)
	if retry.ServerPort != portBefore {
		return nil, err
	}
	retryStore, retryErr := guardedOpen(ctx, &retry, open)
	if retryErr != nil {
		// The declared endpoint did not answer with this project's store —
		// unreachable, missing, another project's, or a schema bd cannot
		// open. Whichever it is, the question the user asked was about the
		// endpoint the environment picked, so the original refusal, byte
		// for byte, is the answer; the declared endpoint's error stays an
		// implementation detail of the fallback attempt.
		return nil, err
	}
	printEnvEndpointFallbackNote(cfg, &retry)
	adoptDeclaredEndpoint(cfg, &retry)
	return retryStore, nil
}

// envEndpointFallbackEligible reports whether an open that refused with the
// typed project identity mismatch may retry on the project's declared
// endpoint: only an endpoint the environment supplied (PortSourceEnv), in no
// mode the fallback must not answer for. Every other port source — a port the
// caller asserted, config.yaml, metadata.json, the port file, Dolt's
// listener.port — keeps its refusal: the user configured that endpoint
// deliberately, or bd owns the bookkeeping. snap is the config as New
// received it, before the first open could mutate it.
func envEndpointFallbackEligible(snap *Config, ownDir string) bool {
	if snap.ServerPortSource != doltserver.PortSourceEnv {
		return false
	}
	if snap.ServerSocket != "" || snap.Gateway || snap.ProxiedServer || snap.OpenedByInit {
		return false
	}
	if snap.ServerPortSharedServer || snap.Database == doltserver.GlobalDatabaseName {
		return false
	}
	// Effective shared-server mode — the process environment, the merged
	// config, or the target workspace's own config — routes every project to
	// one server; a per-project endpoint would fight that arrangement.
	if doltserver.IsSharedServerMode() {
		return false
	}
	if ownDir != "" && doltserver.IsSharedServerModeForDir(ownDir) {
		return false
	}
	return true
}

// declaredEndpoint is the endpoint the project declares for itself, read from
// its own .beads: the port from config.yaml's dolt.port, else metadata.json's
// dolt_server_port, each recorded with the source it came from. The host is
// metadata.json's dolt_server_host, else config.yaml's dolt.host, else
// loopback — the design's precedence, which points the dial at the endpoint
// the workspace pinned (metadata.json is bd's own record) before anything a
// hand-edited YAML says. user is the endpoint's own MySQL user: metadata.json's
// dolt_server_user, else the default.
type declaredEndpoint struct {
	host       string
	port       int
	portSource doltserver.PortSource
	user       string
}

// validDeclaredPort parses and range-checks one declared port candidate: a
// declaration names a real TCP port, 1..65535, or it declares nothing and the
// next source gets its turn.
func validDeclaredPort(s string) int {
	p, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || p < 1 || p > 65535 {
		return 0
	}
	return p
}

// resolveProjectDeclaredEndpoint reads the project's own endpoint declaration
// from beadsDir. This is deliberately just the two declaration formats — the
// environment, user-wide config, bd's port-file bookkeeping and Dolt's
// listener.port are not declarations and do not authorize the fallback's
// dial. It returns ok=false when no valid port is declared.
func resolveProjectDeclaredEndpoint(beadsDir string) (declaredEndpoint, bool) {
	if beadsDir == "" {
		return declaredEndpoint{}, false
	}
	meta, metaErr := configfile.LoadForDiscovery(beadsDir)
	if metaErr != nil {
		meta = nil
	}
	var port int
	var source doltserver.PortSource
	if p := validDeclaredPort(config.GetStringFromDir(beadsDir, "dolt.port")); p != 0 {
		port, source = p, doltserver.PortSourceConfigYaml
	} else if meta != nil {
		if p := validDeclaredPort(strconv.Itoa(meta.DoltServerPort)); p != 0 {
			port, source = p, doltserver.PortSourceMetadataJSON
		}
	}
	if port == 0 {
		return declaredEndpoint{}, false
	}
	host := ""
	if meta != nil {
		host = strings.TrimSpace(meta.DoltServerHost)
	}
	if host == "" {
		host = strings.TrimSpace(config.GetStringFromDir(beadsDir, "dolt.host"))
	}
	if host == "" {
		host = configfile.DefaultDoltServerHost
	}
	user := configfile.DefaultDoltServerUser
	if meta != nil {
		if u := strings.TrimSpace(meta.DoltServerUser); u != "" {
			user = u
		}
	}
	return declaredEndpoint{host: host, port: port, portSource: source, user: user}, true
}

// envEndpointMatches reports whether the project's declaration names the same
// endpoint the environment supplied — nothing to yield to. Hosts are compared
// bracket-normalized, so "[::1]" and "::1" are one endpoint.
func envEndpointMatches(cfg *Config, declared declaredEndpoint) bool {
	return configfile.UnbracketHost(cfg.ServerHost) == configfile.UnbracketHost(declared.host) &&
		cfg.ServerPort == declared.port
}

// adoptDeclaredEndpoint copies the effective connection of a successful
// fallback open back into the caller's config, so the caller sees the endpoint
// — and the credentials that endpoint was actually opened with — the store it
// holds is connected to.
func adoptDeclaredEndpoint(cfg *Config, retry *Config) {
	cfg.ServerHost = retry.ServerHost
	cfg.ServerPort = retry.ServerPort
	cfg.ServerPortSource = retry.ServerPortSource
	cfg.ServerPortSharedServer = retry.ServerPortSharedServer
	cfg.ServerSocket = retry.ServerSocket
	cfg.ServerUser = retry.ServerUser
	cfg.ServerPassword = retry.ServerPassword
}

// printEnvEndpointFallbackNote says on stderr, once per successful fallback,
// which endpoint the environment supplied and which the project declares.
// Both addresses go through the remedy printer: they are file-derived values.
func printEnvEndpointFallbackNote(orig *Config, retry *Config) {
	fmt.Fprintf(os.Stderr,
		"Note: the Dolt endpoint from the environment (%s) serves a different project; using this project's declared endpoint %s instead\n",
		doltutil.PrintedServerAddr(orig.ServerHost, orig.ServerPort),
		doltutil.PrintedServerAddr(retry.ServerHost, retry.ServerPort))
}
