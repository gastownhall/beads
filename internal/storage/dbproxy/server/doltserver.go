package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/dolthub/dolt/go/libraries/doltcore/servercfg"
	"github.com/dolthub/dolt/go/libraries/utils/filesys"
	_ "github.com/go-sql-driver/mysql"
	"golang.org/x/sync/errgroup"

	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/procid"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/identity"
	"github.com/steveyegge/beads/internal/storage/dbproxy/pidfile"
	"github.com/steveyegge/beads/internal/storage/dbproxy/util"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/privfile"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

const defaultKeepAlivePeriod = 30 * time.Second

const (
	PIDFileName  = "proxy-child.pid"
	LockFileName = "proxy-child.lock"
)

// errBackendExited is the result of the supervising goroutine when the dolt
// sql-server exits on its own with status 0 (for example dolt's graceful
// shutdown on SIGTERM). errgroup cancels egCtx only for a non-nil result, and
// Running reads egCtx, so without it a cleanly exited backend would be
// reported as running forever.
var errBackendExited = errors.New("dolt sql-server exited")

// startReadyTimeout is a var so tests can shorten it.
var startReadyTimeout = 30 * time.Second

const (
	startReadyPollInterval = 50 * time.Millisecond
	startReadyDialTimeout  = 250 * time.Millisecond
)

// maxStartPortAttempts bounds how many listener ports one Start tries when
// its PortConflictPolicy lets it move off ports another process holds.
const maxStartPortAttempts = 5

// maxPortRedraws bounds how many times useRuntimePort asks pickFreePort for
// a port that is neither inUse nor one this Start has already launched on.
const maxPortRedraws = 32

// RuntimeConfigFileName is the config Start writes in the root directory when
// it runs the dolt sql-server on a different port than the operator config
// names (see SetPortConflictPolicy). It is the operator config with only
// listener.port changed, it exists only while that server runs, and the
// operator config itself is never modified. dolt sql-server has no
// command-line port override: with --config, -P/--port is silently ignored
// (verified against dolt 2.1.8 and 2.2.0), so the override has to be a file.
const RuntimeConfigFileName = "proxy-child.runtime-config.yaml"

// LaunchConfigFileName is the private snapshot of the operator config used
// for every dolt sql-server attempt: the operator's bytes, plus
// secure_file_priv naming the root's private directory when the operator
// config sets none (launchConfig).
const LaunchConfigFileName = "proxy-child.launch-config.yaml"

// ErrPortInUse reports that the dolt sql-server Start launched exited before
// it was ready because another process holds its listener port. Start
// returns it, wrapped, when no PortConflictPolicy is set, when the policy
// declines, or after maxStartPortAttempts ports.
var ErrPortInUse = doltserver.ErrPortInUse

// PortConflictPolicy decides whether Start may run the server on another port
// when the port configPath names (inUsePort) is held by another process. It
// returns nil to allow it, or an error saying why the port is pinned and what
// the operator can do; Start then fails with ErrPortInUse and that reason.
// Start asks once per Start, on the first conflict; ports it picked itself
// are its own to move again without asking.
type PortConflictPolicy func(configPath string, inUsePort int) error

// ConfigValidator checks the managed server configuration before launch.
type ConfigValidator func(servercfg.ServerConfig) error

// captureBirth is procid.Capture; tests replace it to make the capture lose
// the race with a child that exits at once.
var captureBirth = procid.Capture

// exitedOnItsOwn reports whether a reaped child ended by itself rather than
// by the Kill failSpawn sends. A killed child reports exit code -1 on unix;
// Windows reports an ordinary code for a killed process, so there an exit
// cannot be told from a kill and this reports false.
func exitedOnItsOwn(ps *os.ProcessState) bool {
	return ps != nil && runtime.GOOS != "windows" && ps.ExitCode() >= 0
}

// pickFreePort returns a loopback port that was free a moment ago. Tests
// replace it. (proxy.PickFreePort is the same allocator; this package cannot
// import proxy.)
var pickFreePort = func() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

type DoltServer struct {
	id              string
	doltBinExec     string
	rootDir         string
	configPath      string
	database        string
	config          servercfg.ServerConfig
	configRaw       []byte
	configValidator ConfigValidator
	keepAlivePeriod time.Duration

	logFile *os.File
	// listenerOwner is doltserver.ClassifyListener and ownerProvable is
	// doltserver.ListenerOwnershipProvable; tests replace them.
	listenerOwner func(pid, port int) doltserver.Ownership
	ownerProvable func() bool
	// portPolicy, when set, lets Start recover from a listener port another
	// process holds. See SetPortConflictPolicy.
	portPolicy PortConflictPolicy
	// launchedPorts is the set of ports this Start has already launched dolt
	// on: the operator port and every runtime port accepted after it. A port
	// reported in use is free again once its process exits, so useRuntimePort
	// keeps its pick out of this set. nil outside a Start.
	launchedPorts map[int]bool
	// launchConfigPath is the --config the current attempt passes to dolt:
	// configPath, or the runtime config when Start moved the port.
	launchConfigPath string
	eg               *errgroup.Group
	egCtx            context.Context
	cancel           context.CancelFunc
	pid              int
	// rootPassword is the password of the server's root account, kept in
	// RootPasswordFileName under rootDir. Start sets it; it stays "" for a
	// server that does not manage its root password (managesRoot).
	rootPassword string
	// securesRoot is SecuresRootPassword(rootDir): false for the shared
	// server's data directory, whose root account Start leaves as Dolt
	// creates it, as shared-server mode does.
	securesRoot bool
	// managesRoot is ManagesRootPassword, decided when the server is made,
	// before Start's dolt init: false for the shared data and for an
	// existing root an older bd left passwordless, whose root account Start
	// leaves as it is.
	managesRoot bool
	// applyRootPassword is managedroot.Apply, the step Start runs once the
	// server is ready; tests whose stand-in dolt speaks no MySQL replace it.
	applyRootPassword func(ctx context.Context, dsnFor func(password string) string, password string) (bool, error)
	// secureOffline is privfile.SecureOffline, the step Start runs before
	// it launches a server whose root account may have no password yet;
	// tests replace it.
	secureOffline func(ctx context.Context, c managedroot.OfflineCommand, password string) (bool, error)
}

var _ DatabaseServer = (*DoltServer)(nil)

func NewDoltServer(doltBinExec, rootDir, configPath, logFilePath string, keepAlivePeriod time.Duration, database string) (*DoltServer, error) {
	if doltBinExec == "" {
		return nil, errors.New("server: NewDoltServer: doltBinExec is required")
	}
	if rootDir == "" {
		return nil, errors.New("server: NewDoltServer: rootDir is required")
	}
	if configPath == "" {
		return nil, errors.New("server: NewDoltServer: configPath is required")
	}
	absDoltBinExec, err := filepath.Abs(doltBinExec)
	if err != nil {
		return nil, errors.New("server: NewDoltServer: failed to determine absolute path of doltBinExec")
	}
	absRootDir, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, errors.New("server: NewDoltServer: failed to determine absolute path of rootDir")
	}
	absConfigPath, err := filepath.Abs(configPath)
	if err != nil {
		return nil, errors.New("server: NewDoltServer: failed to determine absolute path of configPath")
	}
	cfg, err := servercfg.YamlConfigFromFile(filesys.LocalFS, configPath)
	if err != nil {
		return nil, fmt.Errorf("server: NewDoltServer: parse config %q: %w", configPath, err)
	}
	configRaw, err := os.ReadFile(configPath) //nolint:gosec // configPath is the operator-provided Dolt config
	if err != nil {
		return nil, fmt.Errorf("server: NewDoltServer: read config %q: %w", configPath, err)
	}
	var logFile *os.File
	if logFilePath != "" {
		absLogFilePath, err := filepath.Abs(logFilePath)
		if err != nil {
			return nil, errors.New("server: NewDoltServer: failed to determine absolute path of logFilePath")
		}
		logFile, err = os.OpenFile(absLogFilePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY|managedroot.OpenNoFollowFlag, 0o600) //nolint:gosec // logFilePath is caller-derived, not user-request input
		if err != nil {
			return nil, fmt.Errorf("server: NewDoltServer: open log %q: %w", logFilePath, err)
		}
	}
	if keepAlivePeriod == 0 {
		keepAlivePeriod = defaultKeepAlivePeriod
	}
	sum := sha256.Sum256([]byte(absRootDir))
	return &DoltServer{
		id:                hex.EncodeToString(sum[:]),
		doltBinExec:       absDoltBinExec,
		rootDir:           absRootDir,
		configPath:        absConfigPath,
		database:          database,
		config:            cfg,
		configRaw:         configRaw,
		keepAlivePeriod:   keepAlivePeriod,
		logFile:           logFile,
		listenerOwner:     doltserver.ClassifyListener,
		ownerProvable:     doltserver.ListenerOwnershipProvable,
		applyRootPassword: managedroot.Apply,
		secureOffline:     privfile.SecureOffline,
		securesRoot:       SecuresRootPassword(absRootDir),
		managesRoot:       ManagesRootPassword(absRootDir, absConfigPath),
	}, nil
}

func (s *DoltServer) ID(_ context.Context) string {
	return s.id
}

// RootPassword returns the password of the server's root account. It is set
// once Start has run.
func (s *DoltServer) RootPassword() string {
	return s.rootPassword
}

func (s *DoltServer) DSN(_ context.Context, database, user, password string) string {
	dsn := util.DoltServerDSN{
		User:        user,
		Password:    password,
		Database:    database,
		TLSRequired: s.config.RequireSecureTransport(),
		TLSCert:     s.config.TLSCert(),
		TLSKey:      s.config.TLSKey(),
	}
	if sock := s.config.Socket(); sock != "" {
		dsn.Socket = sock
	} else {
		dsn.Host = s.config.Host()
		dsn.Port = s.config.Port()
	}
	return dsn.String()
}

func (s *DoltServer) doltConfigure(ctx context.Context) error {
	probe := exec.CommandContext(ctx, s.doltBinExec, "config", "--global", "--get", "user.name")
	if out, err := probe.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		return nil
	}
	name, email := "beads", "beads@localhost"
	if out, err := exec.CommandContext(ctx, "git", "config", "user.name").Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			name = v
		}
	}
	if out, err := exec.CommandContext(ctx, "git", "config", "user.email").Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			email = v
		}
	}
	if out, err := exec.CommandContext(ctx, s.doltBinExec, "config", "--global", "--add", "user.name", name).CombinedOutput(); err != nil {
		return fmt.Errorf("server: DoltServer.doltConfigure: set user.name: %w\n%s", err, out)
	}
	if out, err := exec.CommandContext(ctx, s.doltBinExec, "config", "--global", "--add", "user.email", email).CombinedOutput(); err != nil {
		return fmt.Errorf("server: DoltServer.doltConfigure: set user.email: %w\n%s", err, out)
	}
	return nil
}

func (s *DoltServer) doltInit(ctx context.Context) error {
	if err := os.MkdirAll(s.rootDir, 0o755); err != nil {
		return fmt.Errorf("server: DoltServer.doltInit: mkdir %q: %w", s.rootDir, err)
	}

	cmd := exec.CommandContext(ctx, s.doltBinExec, "init")
	cmd.Dir = s.rootDir
	if out, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "already been initialized") {
			return doltserver.MarkDoltDirCompatible(s.rootDir)
		}
		return fmt.Errorf("server: DoltServer.doltInit: %w\n%s", err, out)
	}

	return doltserver.MarkDoltDirCompatible(s.rootDir)
}

var retryableDoltInitErrSubstrings = []string{
	"repository state is invalid",
}

func isRetryableDoltInitErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, s := range retryableDoltInitErrSubstrings {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func (s *DoltServer) doltInitWithRetries(ctx context.Context) error {
	const maxRetries = 4
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = 100 * time.Millisecond
	bo.MaxInterval = 1 * time.Second
	bo.MaxElapsedTime = 0

	op := func() error {
		err := s.doltInit(ctx)
		if err == nil {
			return nil
		}
		if !isRetryableDoltInitErr(err) {
			return backoff.Permanent(err)
		}
		return err
	}

	return backoff.Retry(op, backoff.WithMaxRetries(backoff.WithContext(bo, ctx), maxRetries))
}

// SetPortConflictPolicy installs fn to recover from a listener port another
// process holds. When the dolt sql-server Start launched exits because its
// port is in use and fn allows it, Start picks a free port, writes
// RuntimeConfigFileName (the config with only listener.port changed), and
// launches again from that file, up to maxStartPortAttempts ports. The
// operator config is never modified. Without a policy Start returns
// ErrPortInUse. Call it before Start.
func (s *DoltServer) SetPortConflictPolicy(fn PortConflictPolicy) {
	s.portPolicy = fn
}

func (s *DoltServer) runtimeConfigPath() string {
	return filepath.Join(s.rootDir, RuntimeConfigFileName)
}

func (s *DoltServer) launchSnapshotPath() string {
	return filepath.Join(s.rootDir, LaunchConfigFileName)
}

// SetConfigValidator installs a validation step for the launch snapshot.
func (s *DoltServer) SetConfigValidator(fn ConfigValidator) {
	s.configValidator = fn
}

// ErrFileConfinement matches (errors.Is) a refusal to launch a managed
// proxied server whose SQL file access bd cannot confine: an operator config
// bd cannot add secure_file_priv to, or one that, read as dolt reads it,
// leaves the setting empty or sets it more than once. A retry would refuse
// again: the config has to change first.
var ErrFileConfinement = errors.New("cannot confine the SQL file access of the dolt sql-server")

// confinementError marks err as ErrFileConfinement and keeps its message.
type confinementError struct{ err error }

func (e confinementError) Error() string        { return e.err.Error() }
func (e confinementError) Unwrap() error        { return e.err }
func (e confinementError) Is(target error) bool { return target == ErrFileConfinement }

// launchConfig returns raw, an operator config for the proxied root rootDir,
// as the managed proxied server is launched from it: with secure_file_priv set
// to dir (the root's private directory), added or put in place of whatever
// the config sets, as a textual edit that keeps every other byte
// (doltsecure.InjectIntoConfig). Only with doltsecure.KeepEnv set to "keep"
// is a value of the config's own kept, and then it must pass
// doltsecure.CheckKeptValue (workspace is the directory that holds the
// root; "" skips that part); warning is set when it is wide
// (doltsecure.WideValue). It fails, matching ErrFileConfinement, unless the
// result, read as dolt reads it, sets secure_file_priv exactly once.
// configPath names the config in errors.
func launchConfig(configPath string, raw []byte, workspace, dir string) (launch []byte, warning string, err error) {
	keep := doltsecure.KeepOperatorValue()
	replace := func(string) bool { return !keep }
	launch, injected, err := doltsecure.InjectIntoConfig(raw, dir, replace)
	if err != nil {
		return nil, "", confinementError{fmt.Errorf("config %q: %w", configPath, err)}
	}
	cfg, err := parseAsDolt(configPath, launch)
	if err != nil {
		if injected {
			return nil, "", confinementError{fmt.Errorf("parse config %q with %s added: %w", configPath, doltsecure.Variable, err)}
		}
		return nil, "", fmt.Errorf("parse config %q: %w", configPath, err)
	}
	if err := requireConfined(cfg, dir, injected); err != nil {
		return nil, "", confinementError{fmt.Errorf("config %q: %w", configPath, err)}
	}
	if !injected {
		value, _, _ := doltsecure.ConfiguredValue(cfg.SystemVars())
		if !keep {
			if s, ok := value.(string); !ok || s != dir {
				return nil, "", confinementError{fmt.Errorf("config %q: bd could not set %s in it; not starting dolt sql-server", configPath, doltsecure.Variable)}
			}
			return launch, "", nil
		}
		if err := doltsecure.CheckKeptValue(value, workspace, configPath); err != nil {
			return nil, "", confinementError{fmt.Errorf("config %q: %w; not starting dolt sql-server", configPath, err)}
		}
		if why := doltsecure.WideValue(value.(string)); why != "" {
			warning = fmt.Sprintf("Warning: %s sets %s to %s (kept: %s=keep), and %s: SQL on the proxied server can read and write files there.\n",
				configPath, doltsecure.Variable, value, doltsecure.KeepEnv, why)
		}
	}
	return launch, warning, nil
}

// PreflightFileConfinement makes Start's file-confinement check of the
// operator config raw, read from configPath, without starting anything, so
// that a bd about to spawn the proxy child can refuse at once with the
// reason. A refusal matches ErrFileConfinement. A wide operator value is
// warned about on w, once per process per config. Start checks again, and
// also checks the root's private directory.
func PreflightFileConfinement(w io.Writer, configPath string, raw []byte) error {
	if _, _, err := doltsecure.Root(); err != nil {
		return confinementError{err}
	}
	// Only the config is judged; any absolute root and directory stand in
	// for the real ones, and nothing is created.
	root := filepath.Join(os.TempDir(), "bd-proxied-server-root")
	_, warning, err := launchConfig(configPath, raw, "", filepath.Join(root, "files"))
	if err != nil && !errors.Is(err, ErrFileConfinement) {
		return nil // Start reports a config dolt cannot parse
	}
	if err == nil && warning != "" {
		doltsecure.WarnOnce(w, "operator-value:"+configPath, remedy.PrintedText(warning))
	}
	return err
}

// checkRootParent checks the directory that holds rootDir as
// doltsecure.CheckRootParent does (another user who could write it could
// replace the root).
func checkRootParent(rootDir string) (warning string, err error) {
	warning, err = doltsecure.CheckRootParent(filepath.Dir(rootDir))
	if err != nil {
		return "", confinementError{err}
	}
	return warning, nil
}

// parseAsDolt parses body, a config read from configPath, as dolt sql-server
// reads its --config file: placeholders expanded, then strict YAML.
func parseAsDolt(configPath string, body []byte) (servercfg.ServerConfig, error) {
	name := filepath.Base(configPath)
	return servercfg.YamlConfigFromFile(filesys.NewInMemFS(nil, map[string][]byte{name: body}, ""), name)
}

// requireConfined fails unless cfg, a parsed launch config (placeholders
// expanded, as dolt reads it), sets secure_file_priv exactly once: to dir
// when bd added it (injected), to a value of the operator's own otherwise.
func requireConfined(cfg servercfg.ServerConfig, dir string, injected bool) error {
	got, ok, err := doltsecure.ConfiguredValue(cfg.SystemVars())
	switch {
	case err != nil:
		return fmt.Errorf("%w (placeholders expanded); not starting dolt sql-server", err)
	case !ok:
		return fmt.Errorf("with its placeholders expanded, the config sets an empty %s; not starting dolt sql-server: "+
			"set system_variables.%s to a directory, or leave it out and bd sets its own", doltsecure.Variable, doltsecure.Variable)
	case injected && got != dir:
		return fmt.Errorf("the launch config sets %s to %v, not %s; not starting dolt sql-server", doltsecure.Variable, got, dir)
	}
	return nil
}

func (s *DoltServer) Start(ctx context.Context) error {
	if s.eg != nil || s.egCtx != nil {
		return fmt.Errorf("server: DoltServer.Start: server already started")
	}
	if err := os.MkdirAll(s.rootDir, 0o755); err != nil {
		return fmt.Errorf("server: DoltServer.Start: create root %q: %w", s.rootDir, err)
	}
	lock, err := util.TryLock(filepath.Join(s.rootDir, LockFileName))
	if err != nil {
		return fmt.Errorf("server: DoltServer.Start: acquire %s: %w", LockFileName, err)
	}
	// A runtime config left by an earlier run is stale: every Start begins
	// from the operator config's own port and a fresh launch snapshot.
	_ = os.Remove(s.runtimeConfigPath())
	_ = os.Remove(s.launchSnapshotPath())
	raw, err := os.ReadFile(s.configPath) //nolint:gosec // s.configPath is the operator-provided Dolt config
	if err != nil {
		lock.Unlock()
		return fmt.Errorf("server: DoltServer.Start: read config %q: %w", s.configPath, err)
	}
	// The server is confined even when the operator config sets no
	// secure_file_priv (a config an earlier bd generated sets none, and bd
	// never rewrites it): the snapshot gets the setting, the operator file
	// does not. Judged before anything is written or spawned.
	warning, err := checkRootParent(s.rootDir)
	if err != nil {
		lock.Unlock()
		return fmt.Errorf("server: DoltServer.Start: %w", err)
	}
	if warning != "" {
		_, _ = fmt.Fprint(os.Stderr, remedy.PrintedText(warning))
	}
	dir, err := doltsecure.EnsureDir(s.rootDir)
	if err != nil {
		lock.Unlock()
		return fmt.Errorf("server: DoltServer.Start: %w", confinementError{err})
	}
	launch, valueWarning, err := launchConfig(s.configPath, raw, filepath.Dir(s.rootDir), dir)
	if err != nil {
		lock.Unlock()
		return fmt.Errorf("server: DoltServer.Start: %w", err)
	}
	if valueWarning != "" {
		_, _ = fmt.Fprint(os.Stderr, remedy.PrintedText(valueWarning))
	}
	raw = launch
	if err := writeFileAtomic(s.launchSnapshotPath(), raw); err != nil {
		lock.Unlock()
		return fmt.Errorf("server: DoltServer.Start: snapshot config %q: %w", s.configPath, err)
	}
	// Read back from the file dolt is launched with, so what is checked
	// below is what dolt reads.
	cfg, err := servercfg.YamlConfigFromFile(filesys.LocalFS, s.launchSnapshotPath())
	if err != nil {
		_ = os.Remove(s.launchSnapshotPath())
		lock.Unlock()
		return fmt.Errorf("server: DoltServer.Start: parse config %q: %w", s.configPath, err)
	}
	if err := requireConfined(cfg, "", false); err != nil {
		_ = os.Remove(s.launchSnapshotPath())
		lock.Unlock()
		return fmt.Errorf("server: DoltServer.Start: %w", confinementError{fmt.Errorf("%s: %w", s.launchSnapshotPath(), err)})
	}
	if s.configValidator != nil {
		if err := s.configValidator(cfg); err != nil {
			_ = os.Remove(s.launchSnapshotPath())
			lock.Unlock()
			return fmt.Errorf("server: DoltServer.Start: validate config %q: %w", s.configPath, err)
		}
	}
	s.configRaw = raw
	s.config = cfg
	s.launchConfigPath = s.launchSnapshotPath()
	err = s.startWithPortRecovery(ctx, lock)
	if err != nil {
		cleanupLock, lockErr := util.TryLock(filepath.Join(s.rootDir, LockFileName))
		if lockErr == nil {
			_ = os.Remove(s.runtimeConfigPath())
			_ = os.Remove(s.launchSnapshotPath())
			cleanupLock.Unlock()
		}
	}
	return err
}

func (s *DoltServer) startWithPortRecovery(ctx context.Context, lock *util.Lock) error {
	// The policy judges the operator config, so it is asked once, about the
	// port that config names. Later conflicts are on ports Start picked
	// itself, which are Start's to move again.
	operatorPort := s.config.Port()
	// Remember every port this Start launches on: a port whose dolt just
	// exited as in use is free again for the next draw, so without this a
	// retry could be handed back a port an earlier attempt already used.
	s.launchedPorts = make(map[int]bool, maxStartPortAttempts)
	defer func() { s.launchedPorts = nil }()
	for attempt := 1; ; attempt++ {
		s.launchedPorts[s.config.Port()] = true
		keepLockOnPortConflict := s.portPolicy != nil && attempt < maxStartPortAttempts
		err := s.startAttempt(ctx, attempt == 1, lock, keepLockOnPortConflict)
		if err == nil || !errors.Is(err, ErrPortInUse) {
			return err
		}
		inUse := s.config.Port()
		if s.portPolicy == nil {
			return fmt.Errorf("%w; %s", err, portInUseRemedy(s.configPath, inUse))
		}
		if attempt >= maxStartPortAttempts {
			return fmt.Errorf("%w (gave up after %d ports, the last %d; something on this host keeps taking them)", err, attempt, inUse)
		}
		if attempt == 1 {
			if perr := s.portPolicy(s.configPath, operatorPort); perr != nil {
				lock.Unlock()
				return fmt.Errorf("%w; not moving off port %d: %v", err, inUse, perr)
			}
		}
		if rerr := s.useRuntimePort(inUse); rerr != nil {
			lock.Unlock()
			return fmt.Errorf("%w; could not move off port %d: %v", err, inUse, rerr)
		}
	}
}

// portInUseRemedy says what an operator can do about a pinned port.
func portInUseRemedy(configPath string, port int) string {
	return fmt.Sprintf("free port %d, or set listener.port in %s to a free port", port, configPath)
}

// useRuntimePort writes RuntimeConfigFileName: the operator config with
// listener.port moved to a fresh port (never inUse, and never one this Start
// has already launched on), and makes it the config the next attempt launches
// with and the server dials.
func (s *DoltServer) useRuntimePort(inUse int) error {
	// Parse the raw bytes, not YamlConfigFromFile's env-interpolated text:
	// dolt interpolates the runtime file when it reads it, so placeholders
	// (and "$$" escapes) must reach it unexpanded, and their values never
	// land on disk.
	yc, err := servercfg.NewYamlConfig(s.configRaw)
	if err != nil {
		return fmt.Errorf("parse %s: %w", s.configPath, err)
	}
	port := inUse
	for draws := 0; ; draws++ {
		if draws >= maxPortRedraws {
			return fmt.Errorf("pick free port: no port this start has not already tried after %d draws", maxPortRedraws)
		}
		picked, err := pickFreePort()
		if err != nil {
			return fmt.Errorf("pick free port: %w", err)
		}
		if picked != inUse && !s.launchedPorts[picked] {
			port = picked
			break
		}
	}
	rcfg := *yc
	rcfg.ListenerConfig.PortNumber = &port
	body := []byte("# Written by Beads: " + s.configPath + " with listener.port moved to a free port for this run\n" +
		"# because another process held " + strconv.Itoa(inUse) + ". Removed when the server stops; edit the file above, not this one.\n" +
		rcfg.String())
	cfg, err := servercfg.NewYamlConfig(body)
	if err != nil {
		return fmt.Errorf("render runtime config: %w", err)
	}
	if cfg.Port() != port {
		return fmt.Errorf("render runtime config: port %d, want %d", cfg.Port(), port)
	}
	if err := writeFileAtomic(s.runtimeConfigPath(), body); err != nil {
		return fmt.Errorf("write %s: %w", s.runtimeConfigPath(), err)
	}
	// Dial and DSN need the values dolt will see, so read the file back the
	// way dolt does, with interpolation.
	effective, err := servercfg.YamlConfigFromFile(filesys.LocalFS, s.runtimeConfigPath())
	if err != nil {
		return fmt.Errorf("re-read %s: %w", s.runtimeConfigPath(), err)
	}
	// The launch snapshot it was rendered from confines the server's SQL file
	// access (launchConfig); the moved config must too.
	if err := requireConfined(effective, "", false); err != nil {
		return fmt.Errorf("%s: %w", s.runtimeConfigPath(), err)
	}
	s.config = effective
	s.launchConfigPath = s.runtimeConfigPath()
	return nil
}

// writeFileAtomic writes body to path (mode 0600) through a temp file and a
// rename, so dolt never reads a partial config.
func writeFileAtomic(path string, body []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// startAttempt launches dolt sql-server once and waits until it is ready.
// Only the first attempt runs the dolt config/init preparation; a retry after
// a port conflict reuses it.
//
// lock is Start's root lock. startAttempt returns with it still held only
// when it succeeds (the supervising goroutine then releases it when the
// child exits) or when keepLockOnPortConflict is set and it fails with
// ErrPortInUse (Start retries under it); every other return releases it.
func (s *DoltServer) startAttempt(ctx context.Context, prepare bool, lock *util.Lock, keepLockOnPortConflict bool) error {
	if prepare {
		if err := s.doltConfigure(ctx); err != nil {
			lock.Unlock()
			return err
		}

		if err := s.doltInitWithRetries(ctx); err != nil {
			lock.Unlock()
			return err
		}
	}

	// The shared server's data directory gets no managed root password in
	// this release (SecuresRootPassword): the server starts with the
	// environment shared-server mode uses and its root account is left as
	// Dolt creates it.
	rootEnv := doltserver.ServerSpawnEnv()
	rootPassword := ""
	securedOffline := false
	if s.managesRoot {
		pw, err := EnsureRootPassword(s.rootDir, s.resolvePath(s.config.PrivilegeFilePath()))
		if err != nil {
			lock.Unlock()
			return fmt.Errorf("server: DoltServer.Start: %w", &managedroot.ApplyError{Err: err})
		}
		rootPassword = pw
		// A crash between linking root_password into place and removing
		// its temp file leaves a second name for the live password; this
		// attempt holds the root lock, so clear old ones on every start.
		managedroot.SweepStaleTemps(s.rootDir)
		// Dolt reads DOLT_ROOT_PASSWORD only when it creates the root
		// account, which it does when its privileges file does not exist
		// yet. A file an older bd's server wrote may hold a passwordless
		// root, which would accept an empty login from the moment this
		// server is ready until applyRootPassword below changes it; set the
		// password in the file first, with no server running (this attempt
		// holds the root lock).
		rootEnv = managedroot.WithoutRootPasswordEnv(rootEnv)
		privFile := s.resolvePath(s.config.PrivilegeFilePath())
		marker := managedroot.SecuredMarkerPath(s.rootDir)
		if _, statErr := os.Stat(privFile); statErr != nil {
			rootEnv = managedroot.Env(rootEnv, rootPassword)
		} else if managedroot.OfflineSecureNeeded(privFile, marker) {
			// The privileges file does not match the last secured state (an
			// older bd wrote it, a GRANT or a downgrade rewrote it, or a
			// clear left it): a server started on it would accept root with
			// an empty password until Apply closes it online. Close it now,
			// offline, with no server running (this attempt holds the root
			// lock). This is fatal: launching and racing Apply is exactly
			// the window this step exists to remove.
			changed, oerr := s.secureOffline(ctx, s.offlineCommand(privFile), rootPassword)
			if oerr != nil {
				lock.Unlock()
				return fmt.Errorf("server: DoltServer.Start: securing the root account before start: %w", &managedroot.ApplyError{Err: oerr})
			}
			if merr := managedroot.WriteSecuredMarker(privFile, marker); merr != nil {
				s.logf("Warning: could not record the secured-root marker (the offline step will run again next start): %v", merr)
			}
			securedOffline = changed
		}
	} else if s.securesRoot {
		// An existing root an older bd left passwordless
		// (ManagesRootPassword): the server starts as an older bd starts
		// it, and its root account is left as it is until the workspace
		// opts in (bd dolt secure-root).
		s.logf("Note: %s has no managed root password (an existing workspace); its root account is left as it is. Run bd dolt secure-root to set one", s.rootDir)
	} else {
		// Record the shared-root fact (when this process itself sees the
		// shared data here) so a later bd in any environment agrees and never
		// secures this shared data (SecuresRootPassword).
		if doltserver.IsSharedDoltRoot(s.rootDir) || doltserver.SharedRootMarked(s.rootDir) {
			// A bd that did not see this as the shared data may have set a
			// managed password on it; shared-server clients log in with
			// none. This attempt holds the root lock.
			if cleared, cerr := doltserver.ClearManagedRootPasswordOnSharedData(s.rootDir, s.resolvePath(s.config.PrivilegeFilePath())); cerr != nil {
				lock.Unlock()
				return fmt.Errorf("server: DoltServer.Start: clearing a managed root password on the shared data: %w", &managedroot.ApplyError{Err: cerr})
			} else if cleared {
				s.logf("Note: took a managed root password off %s, the shared server's data, which shared-server mode serves without one", s.rootDir)
			}
		}
		MarkSharedRoot(s.rootDir)
		s.logf("Note: %s is the shared server's data directory; its root account gets no managed password in this release, as in shared-server mode", s.rootDir)
	}
	s.rootPassword = rootPassword

	args := []string{
		"sql-server",
		"--config", s.launchConfigPath,
	}

	managedCtx, cancel := context.WithCancel(context.Background())
	eg, egCtx := errgroup.WithContext(managedCtx)
	s.eg = eg
	s.egCtx = egCtx
	s.cancel = cancel

	cmd := exec.CommandContext(managedCtx, s.doltBinExec, args...)
	cmd.Dir = s.rootDir
	cmd.Stdin = nil
	// Both streams go through one watcher, which forwards to the log file
	// and spots the ready line and a port conflict for waitReady.
	//
	// The streams are a pipe into this process rather than the log file
	// itself, so a dolt sql-server whose proxy died takes SIGPIPE on its next
	// write; the proxy's shutdown and force-stop paths reap such a backend
	// anyway. WaitDelay keeps a grandchild that inherited the pipe from
	// holding cmd.Wait (and so Stop) open.
	watch := newStartupWatch(s.logFile, s.config.Port())
	cmd.Stdout = watch
	cmd.Stderr = watch
	cmd.WaitDelay = 5 * time.Second

	// The proxied server runs CALL DOLT_PUSH/FETCH in-process; see
	// doltserver.ServerSpawnEnv for the guards it needs (GH#4272).
	//
	// DOLT_ROOT_PASSWORD gives the root account its password when this
	// server creates the account (rootEnv carries it only then);
	// secureOffline above and applyRootPassword below cover an account
	// created before the password existed.
	cmd.Env = rootEnv

	if err := cmd.Start(); err != nil {
		s.eg, s.egCtx, s.cancel = nil, nil, nil
		cancel()
		lock.Unlock()
		return fmt.Errorf("server: DoltServer.Start: spawn dolt: %w", err)
	}

	s.pid = cmd.Process.Pid
	// failSpawn tears down a child that Start gave up on before handing it
	// to the supervising goroutine. A dolt sql-server that finds its port
	// taken can exit within milliseconds, before the identity capture or
	// pid record below gets to it, and then those steps fail only because
	// the child is already gone. So once the child is reaped (cmd.Wait also
	// drains its output into the watcher), its own exit decides the error:
	// ErrPortInUse when it reported its port taken, so Start's normal
	// recovery runs; "exited before ready" when it exited by itself; the
	// step's error only when the child was still alive and we killed it.
	failSpawn := func(step string, stepErr error) error {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		s.eg, s.egCtx, s.cancel = nil, nil, nil
		cancel()
		if watch.SawPortInUse() {
			if !keepLockOnPortConflict {
				lock.Unlock()
			}
			s.pid = 0
			return fmt.Errorf("server: DoltServer.Start: %w", s.exitedBeforeReady(watch))
		}
		lock.Unlock()
		if exitedOnItsOwn(cmd.ProcessState) {
			code := cmd.ProcessState.ExitCode()
			s.pid = 0
			return fmt.Errorf("server: DoltServer.Start: dolt sql-server exited (status %d) before startup completed (%s: %v)", code, step, stepErr)
		}
		s.pid = 0
		return fmt.Errorf("server: DoltServer.Start: %s: %w", step, stepErr)
	}
	birth, err := captureBirth(s.pid)
	if err != nil {
		return failSpawn("capture child birth identity", err)
	}
	rootID, err := identity.RootID(s.rootDir)
	if err != nil {
		return failSpawn("resolve proxy root identity", err)
	}

	if err := pidfile.Write(s.rootDir, PIDFileName, pidfile.PidFile{
		Pid:    s.pid,
		Port:   s.config.Port(),
		Schema: pidfile.SchemaV2,
		Kind:   pidfile.KindDoltBackend,
		Birth:  string(birth),
		RootID: rootID,
	}); err != nil {
		return failSpawn("write pidfile", err)
	}

	// The root lock has one owner at a time, so it is released exactly once.
	// Until waitReady settles, this attempt owns it, whenever the child
	// exits: on failure it either releases it or, for a port conflict Start
	// retries (the child saying its port is taken, or waitReady proving the
	// listener another process's, which the child never reports), keeps it
	// for the next attempt. Once the server is ready, the supervising
	// goroutine owns it and releases it when the child exits.
	var (
		lockMu       sync.Mutex
		handedOff    bool // the server is ready: the goroutine releases the lock
		exitedBefore bool // the child exited before the hand-off
	)
	eg.Go(func() error {
		defer func() {
			lockMu.Lock()
			defer lockMu.Unlock()
			if handedOff {
				lock.Unlock()
				return
			}
			exitedBefore = true
		}()
		if err := cmd.Wait(); err != nil {
			return err
		}
		return errBackendExited
	})

	if err := s.waitReady(ctx, watch); err != nil {
		cancel()
		_ = s.eg.Wait()
		s.eg, s.egCtx, s.cancel, s.pid = nil, nil, nil, 0
		_ = pidfile.Remove(s.rootDir, PIDFileName)
		if !keepLockOnPortConflict || !errors.Is(err, ErrPortInUse) {
			lock.Unlock()
		}
		return fmt.Errorf("server: DoltServer.Start: %w", err)
	}
	if s.managesRoot {
		// Fail closed: a server whose root account cannot be given the
		// stored password (and refuse the empty one) is not handed to any
		// client. This attempt still owns the root lock here, so it
		// releases it on failure.
		dsnFor := func(password string) string {
			return s.DSN(ctx, "", RootUser, password)
		}
		changed, err := s.applyRootPassword(ctx, dsnFor, rootPassword)
		if err != nil {
			cancel()
			_ = s.eg.Wait()
			s.eg, s.egCtx, s.cancel, s.pid = nil, nil, nil, 0
			_ = pidfile.Remove(s.rootDir, PIDFileName)
			lock.Unlock()
			return fmt.Errorf("server: DoltServer.Start: %w", &managedroot.ApplyError{Err: err})
		}
		// Record the privileges file's identity now that root is secured, so
		// the next start's offline check can tell it has not changed since.
		if marker := managedroot.SecuredMarkerPath(s.rootDir); true {
			if merr := managedroot.WriteSecuredMarker(s.resolvePath(s.config.PrivilegeFilePath()), marker); merr != nil {
				s.logf("Warning: could not record the secured-root marker: %v", merr)
			}
		}
		if changed || securedOffline {
			// The root account had no password until now: any local user
			// could have used it to add accounts of their own. Record it in
			// the server log and, so the user and not only the log sees it,
			// in a pending-audit file the opening bd process surfaces to
			// stderr (managedroot.FlushPendingAudit).
			if warning := managedroot.UnexpectedAccountsWarningAt(ctx, dsnFor(rootPassword), s.rootDir); warning != "" {
				s.logf("%s", warning)
				if werr := managedroot.WritePendingAudit(s.rootDir, warning); werr != nil {
					s.logf("Warning: could not record the account audit for the opening process: %v", werr)
				}
			}
		}
	}
	lockMu.Lock()
	handedOff = true
	if exitedBefore {
		// The child exited between waitReady's last look and here; Running
		// reports it, and nothing is left to release the lock but this.
		lock.Unlock()
	}
	lockMu.Unlock()
	return nil
}

// waitReady waits until the dolt sql-server this Start launched is accepting
// connections on its configured listener.
//
// A successful dial is not enough on its own: the port is chosen before dolt
// binds it, and if another process takes it in between, the dial reaches that
// process while dolt fails to bind and exits. So when the config's log level
// lets dolt log its ready line (info or more verbose), the dial only counts
// after that line has appeared on this child's own output. Under a quieter
// log level (warning, which Beads generates only where it can prove
// listener ownership, so dolt does not log every connection) there is no
// such line, and the dial counts once the listener is shown to belong to the
// child's process tree (doltserver.ClassifyListener); a listener shown to
// be another process's (see ownsListener) ends the wait with ErrPortInUse,
// and where ownership cannot be told the dial alone decides. The quieter
// level is also the escape hatch for a dolt whose output never carries the
// line (a wrapper that filters it, a reworded release), which otherwise
// fails after startReadyTimeout with an error naming the missing line.
// Either way, a child that exits first is reported, as ErrPortInUse when it
// said its port was taken.
//
// There is deliberately no "answered for a while, accept anyway" fallback:
// dolt only reaches its port check after its own startup, which under load
// can take longer than any grace period, and until then a foreign listener
// answers exactly like a ready server.
func (s *DoltServer) waitReady(ctx context.Context, watch *doltserver.StartupWatch) error {
	needReadyLine := doltserver.LogLevelEmitsReadyLine(s.config.LogLevel())
	deadline := time.Now().Add(startReadyTimeout)
	var lastErr error
	answered := false
	for {
		if s.egCtx.Err() != nil {
			return s.exitedBeforeReady(watch)
		}

		dctx, dcancel := context.WithTimeout(ctx, startReadyDialTimeout)
		conn, err := s.Dial(dctx)
		dcancel()
		if err == nil {
			_ = conn.Close()
			answered = true
		}
		switch {
		case err == nil && needReadyLine && watch.IsReady():
			if s.egCtx.Err() != nil {
				return s.exitedBeforeReady(watch)
			}
			return nil
		case err == nil && !needReadyLine:
			owned, known := s.ownsListener()
			if s.egCtx.Err() != nil {
				return s.exitedBeforeReady(watch)
			}
			if owned || !known {
				return nil
			}
			return fmt.Errorf("%w: another process (not dolt sql-server pid %d) holds %s", ErrPortInUse, s.pid, remedy.PrintedValue(s.listenAddr()))
		case err != nil:
			lastErr = err
		default:
			lastErr = nil
		}

		if time.Now().After(deadline) {
			if needReadyLine && !watch.IsReady() {
				what := "and nothing answered on " + remedy.PrintedValue(s.listenAddr())
				if answered {
					what = "although something answered on " + remedy.PrintedValue(s.listenAddr())
				}
				return fmt.Errorf("dolt sql-server (pid %d) never logged %q within %s %s; readiness needs that line on dolt's own output: "+
					"if a wrapper filters dolt's stdout/stderr or this dolt words it differently, set log_level to warning in %s: readiness then needs the listener to belong to this dolt's process tree, or only the dial where that cannot be determined",
					s.pid, doltserver.DoltReadyLine, startReadyTimeout, what, s.configPath)
			}
			return fmt.Errorf("listener not ready after %s: %w", startReadyTimeout, lastErr)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.egCtx.Done():
			return s.exitedBeforeReady(watch)
		case <-watch.ReadyCh():
		case <-time.After(startReadyPollInterval):
		}
	}
}

// ownsListener reports whether the TCP listener the dial reached belongs to
// the launched child. A unix socket listener has no port to look up, so its
// ownership is unknown.
//
// A listener the host lists no holder for (doltserver.OwnershipUnlisted)
// counts as another process's where the host is shown to list this
// process's own listeners (doltserver.ListenerOwnershipProvable): the child
// runs as this user in this network namespace, so its listener would be
// listed, and what answered is another user's socket (darwin) or a listener
// reached through a forward (WSL2's mirrored networking), which dolt cannot
// bind past. Where the host lists no sockets at all (WSL1, some sandboxes),
// such a listener's ownership is unknown. Only this rare path runs the probe.
func (s *DoltServer) ownsListener() (owned, known bool) {
	if s.config.Socket() != "" || s.listenerOwner == nil {
		return false, false
	}
	switch s.listenerOwner(s.pid, s.config.Port()) {
	case doltserver.OwnershipOwned:
		return true, true
	case doltserver.OwnershipForeign:
		return false, true
	case doltserver.OwnershipUnlisted:
		return false, s.ownerProvable != nil && s.ownerProvable()
	}
	return false, false
}

// resolvePath resolves path, a path in the server's config, the way the
// server does: relative to its working directory, rootDir.
func (s *DoltServer) resolvePath(path string) string {
	return resolveIn(s.rootDir, path)
}

// resolveIn resolves path, a path in a managed server's config, the way the
// server rooted at rootDir does: relative to its working directory, rootDir.
func resolveIn(rootDir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(rootDir, path)
}

// offlineCommand names the privileges file privfile.SecureOffline edits
// for this server.
func (s *DoltServer) offlineCommand(privFile string) managedroot.OfflineCommand {
	return managedroot.OfflineCommand{PrivFile: privFile}
}

func (s *DoltServer) logWriter() io.Writer {
	if s.logFile != nil {
		return s.logFile
	}
	return os.Stderr
}

func (s *DoltServer) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.logWriter(), format+"\n", args...)
}

// listenAddr is the address Dial and the DSN reach the server at, joined by
// doltutil.ServerAddr as they join it, so a listener.host written "[::1]"
// names [::1]:port, not [[::1]]:port.
func (s *DoltServer) listenAddr() string {
	if sock := s.config.Socket(); sock != "" {
		return sock
	}
	return doltutil.ServerAddr(s.config.Host(), s.config.Port())
}

// exitedBeforeReady is waitReady's error for a child that exited first. The
// supervising goroutine's cmd.Wait returns only after the output copy has
// finished, so by the time egCtx is done the watcher has seen everything the
// child wrote.
func (s *DoltServer) exitedBeforeReady(watch *doltserver.StartupWatch) error {
	if watch.SawPortInUse() {
		return fmt.Errorf("%w: dolt sql-server could not bind %s and exited", ErrPortInUse, remedy.PrintedValue(s.listenAddr()))
	}
	return errors.New("dolt sql-server exited before listener became ready")
}

// newStartupWatch watches the child's output, forwarding it to logFile.
func newStartupWatch(logFile *os.File, port int) *doltserver.StartupWatch {
	if logFile == nil {
		return doltserver.NewStartupWatch(nil, port)
	}
	return doltserver.NewStartupWatch(logFile, port)
}

func (s *DoltServer) Stop(ctx context.Context) error {
	gcErr := s.runShutdownGC(ctx)
	if gcErr != nil {
		gcErr = fmt.Errorf("server: DoltServer.Stop: %w", gcErr)
	}

	if s.cancel != nil {
		s.cancel()
	}
	var waitErr error
	if s.eg != nil {
		waitErr = s.eg.Wait()
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) || errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, errBackendExited) {
			waitErr = nil
		}
	}
	if waitErr != nil {
		waitErr = fmt.Errorf("server: DoltServer.Stop: %w", waitErr)
	}
	var closeErr error
	if s.logFile != nil {
		closeErr = s.logFile.Close()
		s.logFile = nil
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("server: DoltServer.Stop: close log: %w", closeErr)
	}
	var rmErr error
	if s.pid != 0 {
		rmErr = pidfile.Remove(s.rootDir, PIDFileName)
		s.pid = 0
	}
	if err := os.Remove(s.runtimeConfigPath()); err != nil && !os.IsNotExist(err) {
		rmErr = errors.Join(rmErr, err)
	}
	if err := os.Remove(s.launchSnapshotPath()); err != nil && !os.IsNotExist(err) {
		rmErr = errors.Join(rmErr, err)
	}
	if rmErr != nil {
		rmErr = fmt.Errorf("server: DoltServer.Stop: remove pidfile: %w", rmErr)
	}
	return errors.Join(gcErr, waitErr, closeErr, rmErr)
}

func (s *DoltServer) runShutdownGC(ctx context.Context) (retErr error) {
	if s.database == "" || !s.Running(ctx) {
		return nil
	}
	db, err := sql.Open("mysql", s.DSN(ctx, s.database, RootUser, s.rootPassword))
	if err != nil {
		return fmt.Errorf("open gc connection: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, db.Close()) }()

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire gc connection: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, conn.Close()) }()

	if err := versioncontrolops.DoltGC(ctx, conn); err != nil {
		retErr = errors.Join(retErr, err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_STATS_GC()"); err != nil {
		retErr = errors.Join(retErr, fmt.Errorf("dolt_stats_gc: %w", err))
	}
	return retErr
}

func (s *DoltServer) Running(_ context.Context) bool {
	if s.egCtx == nil {
		return false
	}
	return s.egCtx.Err() == nil
}

func (s *DoltServer) Dial(ctx context.Context) (net.Conn, error) {
	network, addr := "tcp", doltutil.ServerAddr(s.config.Host(), s.config.Port())
	if sock := s.config.Socket(); sock != "" {
		network, addr = "unix", sock
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("server: DoltServer.Dial: %w", err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(s.keepAlivePeriod)
	}
	return conn, nil
}
