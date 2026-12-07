package dolt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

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
// On a successful retry it reports the switch on notes, one line, and
// reflects the endpoint it used in cfg.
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
	alt, altErr := openGuarded(ctx, retry, open)
	if altErr != nil {
		return nil, altErr
	}
	adoptRetryEndpoint(cfg, retry)
	fmt.Fprintf(notes,
		"Note: the Dolt server at %s (from the environment) serves another project's database; using this project's declared server at %s (%s)\n",
		remedy.PrintedValue(doltutil.ServerAddr(first.ServerHost, first.ServerPort)),
		remedy.PrintedValue(doltutil.ServerAddr(retry.ServerHost, retry.ServerPort)),
		declared.portFrom)
	return alt, nil
}

// declaredEndpoint is the server a project's .beads directory declares.
type declaredEndpoint struct {
	host     string
	port     int
	source   doltserver.PortSource
	portFrom string // the declaration the port came from, for the note
}

// declaredEndpointRetryConfig returns the config of the retry on the
// project's declared endpoint for an open of first, or false when there is
// none to retry on.
func declaredEndpointRetryConfig(first *Config) (*Config, declaredEndpoint, bool) {
	beadsDir := first.BeadsDir
	if beadsDir == "" && first.Path != "" {
		beadsDir = filepath.Dir(first.Path)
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
	return &retry, declared, true
}

// readProjectDeclaredEndpoint reads the server beadsDir's own files declare.
func readProjectDeclaredEndpoint(beadsDir string) (declaredEndpoint, bool) {
	if beadsDir == "" {
		return declaredEndpoint{}, false
	}
	meta, err := configfile.LoadForDiscovery(beadsDir)
	if err != nil || meta == nil || meta.DoltServerPort <= 0 {
		return declaredEndpoint{}, false
	}
	host := meta.DoltServerHost
	if host == "" {
		host = configfile.DefaultDoltServerHost
	}
	return declaredEndpoint{
		host:     configfile.UnbracketHost(host),
		port:     meta.DoltServerPort,
		source:   doltserver.PortSourceMetadataJSON,
		portFrom: "metadata.json dolt_server_port",
	}, true
}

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
