package dolt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/doltutil"
)

// openWithEnvEndpointFallback opens cfg through open and, when the endpoint
// the environment named (BEADS_DOLT_SERVER_PORT) serves another project's
// database, retries once on the endpoint the project's own .beads declares.
//
// An agent session carries its own workspace's server in its environment, and
// the environment outranks config.yaml and metadata.json, so a checkout that
// declares its own server is opened against the session's server instead and
// the identity gate refuses it (bd-wwnw0a, PR #7561). The precedence itself
// is deliberate (be-9tju, be-wf9a.1) and stays: the retry runs only after
// that typed refusal.
//
// On a successful retry it reports the switch on notes, one line, reflects
// the endpoint it used in cfg, and records the connection on the store it
// returns (DeclaredEndpointConnection). When the retry fails it returns the
// original refusal, the identical error, and prints nothing.
func openWithEnvEndpointFallback(ctx context.Context, cfg *Config, open serverOpener, notes io.Writer) (*DoltStore, error) {
	// Snapshot the endpoint as resolved, before open normalizes or clears
	// any of it.
	first := *cfg
	store, err := openGuarded(ctx, cfg, open)
	var mismatch *projectIdentityMismatch
	if err == nil || !errors.As(err, &mismatch) {
		return store, err
	}
	retry, declared, ok := declaredEndpointRetryConfig(&first)
	if !ok {
		return store, err
	}
	// Under BEADS_TEST_MODE the declared endpoint gets the same production-port
	// guard the resolved one got in applyConfigDefaults. A production D is not
	// dialed at all (the guard's rewrite to port 1 would only fail later with
	// a less useful error, and openGuarded would panic on it unrewritten).
	declaredPort := retry.ServerPort
	applyTestModePortGuard(retry)
	if retry.ServerPort != declaredPort {
		return store, err
	}
	alt, altErr := openGuarded(ctx, retry, open)
	if altErr != nil {
		// The refusal names the problem the user hit; the retry was bd's
		// own guess. Whatever stopped it (another project there too, no
		// server, no database, a schema failure), the original refusal
		// stands, and a direct open of the declared endpoint still reports
		// its own error.
		return store, err
	}
	adoptRetryEndpoint(cfg, retry)
	if alt != nil {
		alt.declaredEndpoint = &ServerConnection{
			Host:     retry.ServerHost,
			Port:     retry.ServerPort,
			User:     retry.ServerUser,
			Password: retry.ServerPassword,
			TLS:      retry.ServerTLS,
		}
	}
	fmt.Fprintf(notes,
		"Note: the Dolt server at %s (from the environment) serves another project's database; using this project's declared server at %s (%s)\n",
		remedy.PrintedValue(doltutil.ServerAddr(first.ServerHost, first.ServerPort)),
		remedy.PrintedValue(doltutil.ServerAddr(retry.ServerHost, retry.ServerPort)),
		declared.portFrom)
	return alt, nil
}

// ServerConnection is the TCP connection a server-mode open made to its Dolt
// SQL server: the endpoint, and the user, password and TLS setting it
// presented there.
type ServerConnection struct {
	Host     string
	Port     int
	User     string
	Password string //nolint:gosec // G117: the in-process connection's password, handed to the provider that dials the same server; never serialized
	TLS      bool
}

// DeclaredEndpointConnection reports whether New opened s on the project's
// declared endpoint because the endpoint the environment named served another
// project's database (openWithEnvEndpointFallback), and returns the
// connection that open made. Any other connection the process makes to this
// project's database must use it: resolving the endpoint again puts the
// environment's first and lands on the other project's database. bd serve's
// unit-of-work provider, which a server-mode workspace builds apart from its
// store, is that case.
func (s *DoltStore) DeclaredEndpointConnection() (ServerConnection, bool) {
	if s == nil || s.declaredEndpoint == nil {
		return ServerConnection{}, false
	}
	return *s.declaredEndpoint, true
}

// declaredEndpoint is the server a project's .beads directory declares.
type declaredEndpoint struct {
	host     string
	port     int
	source   doltserver.PortSource
	portFrom string // the declaration the port came from, for the note
	user     string // metadata.json dolt_server_user, else the default
}

// declaredEndpointRetryConfig returns the config of the retry on the
// project's declared endpoint for an open of first, or false when there is
// none to retry on.
func declaredEndpointRetryConfig(first *Config) (*Config, declaredEndpoint, bool) {
	beadsDir := first.BeadsDir
	if beadsDir == "" && first.Path != "" {
		beadsDir = filepath.Dir(first.Path)
	}
	if !envEndpointFallbackEligible(first, beadsDir) {
		return nil, declaredEndpoint{}, false
	}
	declared, ok := readProjectDeclaredEndpoint(beadsDir)
	if !ok || sameEndpoint(first.ServerHost, first.ServerPort, declared.host, declared.port) {
		return nil, declaredEndpoint{}, false
	}
	retry := *first
	retry.BeadsDir = beadsDir
	retry.ServerHost = declared.host
	retry.ServerPort = declared.port
	retry.ServerPortSource = declared.source
	retry.ServerPortSharedServer = false
	// The credentials the original open presented (the caller's, the
	// environment's or a credential command's) were meant for the endpoint it
	// named. D gets only the project's own user and the password the
	// credentials file holds for D's host:port.
	retry.ServerUser = declared.user
	retry.ServerPassword = configfile.LookupCredentialsPassword(declared.host, declared.port)
	// The retry uses a server and database that already exist: it neither
	// creates the database nor starts a server (nor writes a port file, which
	// only an auto-starting open does), and it accepts the database only on
	// proof that it is this project's, checked before any schema work.
	retry.CreateIfMissing = false
	retry.AutoStart = false
	retry.DisableAutoStart = true
	retry.requireProvenProjectIdentity = true
	return &retry, declared, true
}

// envEndpointFallbackEligible reports whether an open of first, as resolved
// before it ran, may retry on the declared endpoint: its TCP port came from
// the environment, and it is a plain server-mode open of a project database.
// A socket, a gateway, a proxied server, bd init's own open, the shared
// server (by port provenance or by mode, process-wide or in beadsDir's
// config.yaml) and the global database each own their endpoint some other
// way, so their refusal stands as it is.
func envEndpointFallbackEligible(first *Config, beadsDir string) bool {
	return first.ServerPortSource == doltserver.PortSourceEnv &&
		first.ServerSocket == "" &&
		!first.Gateway &&
		!first.ProxiedServer &&
		!first.OpenedByInit &&
		!first.ServerPortSharedServer &&
		first.Database != doltserver.GlobalDatabaseName &&
		!doltserver.IsSharedServerMode() &&
		!doltserver.IsSharedServerModeForDir(beadsDir)
}

// readProjectDeclaredEndpoint reads the server beadsDir's own files declare,
// without the environment, user-wide config or the process's loaded
// configuration (which may be another workspace's):
//
//   - port: a valid config.yaml dolt.port, else a valid metadata.json
//     dolt_server_port; with neither there is no declaration;
//   - host: metadata.json dolt_server_host, else config.yaml dolt.host, else
//     loopback, the order the normal host chain takes once the environment
//     and user-wide settings are set aside;
//   - user: metadata.json dolt_server_user, else the default user.
//
// bd's own port file and the Dolt server's listener.port are bookkeeping,
// not a declaration of where the project's server is, so they never count.
func readProjectDeclaredEndpoint(beadsDir string) (declaredEndpoint, bool) {
	if beadsDir == "" {
		return declaredEndpoint{}, false
	}
	meta, err := configfile.LoadForDiscovery(beadsDir)
	if err != nil {
		meta = nil
	}
	var d declaredEndpoint
	if p, ok := parseDeclaredPort(config.GetStringFromDir(beadsDir, "dolt.port")); ok {
		d.port, d.source, d.portFrom = p, doltserver.PortSourceConfigYaml, "config.yaml dolt.port"
	} else if meta != nil && validDeclaredPort(meta.DoltServerPort) {
		d.port, d.source, d.portFrom = meta.DoltServerPort, doltserver.PortSourceMetadataJSON, "metadata.json dolt_server_port"
	} else {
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
	d.host = configfile.UnbracketHost(host)
	d.user = configfile.DefaultDoltServerUser
	if meta != nil && strings.TrimSpace(meta.DoltServerUser) != "" {
		d.user = strings.TrimSpace(meta.DoltServerUser)
	}
	return d, true
}

// parseDeclaredPort parses a declared port, accepting only a TCP port.
func parseDeclaredPort(raw string) (int, bool) {
	p, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || !validDeclaredPort(p) {
		return 0, false
	}
	return p, true
}

func validDeclaredPort(p int) bool { return p > 0 && p <= 65535 }

// sameEndpoint reports whether two host:port pairs name the same endpoint as
// written; an IPv6 literal may be bracketed or bare. No DNS is consulted.
func sameEndpoint(hostA string, portA int, hostB string, portB int) bool {
	return portA == portB && strings.EqualFold(configfile.UnbracketHost(hostA), configfile.UnbracketHost(hostB))
}

// adoptRetryEndpoint reflects the endpoint a successful retry used in the
// caller's config.
func adoptRetryEndpoint(cfg, retry *Config) {
	cfg.BeadsDir = retry.BeadsDir
	cfg.ServerSocket = retry.ServerSocket
	cfg.ServerHost = retry.ServerHost
	cfg.ServerPort = retry.ServerPort
	cfg.ServerPortSource = retry.ServerPortSource
	cfg.ServerPortSharedServer = retry.ServerPortSharedServer
	cfg.ServerUser = retry.ServerUser
	cfg.ServerPassword = retry.ServerPassword
}
