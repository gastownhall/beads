package server_test

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dolthub/dolt/go/libraries/doltcore/servercfg"
	"github.com/dolthub/dolt/go/libraries/utils/filesys"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/proxiedopen"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
)

// proxiedWorkspace is a workspace on the default proxied root
// (<beadsDir>/dolt), with that root's config path, the secure_file_priv
// directory its server is launched with (doltsecure.Dir, in a private parent
// outside the workspace), and the one a config an earlier bd generated for it
// names (dolt-server-files beside the root).
type proxiedWorkspace struct {
	beadsDir, root, configPath, filesDir, legacyDir string
}

func newProxiedWorkspace(t *testing.T) proxiedWorkspace {
	t.Helper()
	t.Setenv("BEADS_PROXIED_SERVER_CONFIG", "")
	t.Setenv("BEADS_PROXIED_SERVER_ROOT_PATH", "dolt")
	t.Setenv("BEADS_DOLT_DATA_DIR", "")
	beadsDir := t.TempDir()
	root, err := proxiedopen.ResolveRootPath(beadsDir)
	require.NoError(t, err)
	configPath, isCustom, err := proxiedopen.ResolveConfigPath(beadsDir)
	require.NoError(t, err)
	require.False(t, isCustom)
	filesDir, err := doltsecure.Dir(root)
	require.NoError(t, err)
	return proxiedWorkspace{
		beadsDir:   beadsDir,
		root:       root,
		configPath: configPath,
		filesDir:   filesDir,
		legacyDir:  filepath.Join(beadsDir, doltserver.ServerFilesDirName),
	}
}

// startFakeProxiedServer starts the workspace's managed proxied server the
// way the proxy child does (NewDoltServer on the root and its config), with
// this test binary standing in for dolt.
func startFakeProxiedServer(t *testing.T, ws proxiedWorkspace) *server.DoltServer {
	t.Helper()
	t.Setenv("BEADS_TEST_FAKE_DOLT", "ready")
	s, err := server.NewDoltServer(os.Args[0], ws.root, ws.configPath, filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	server.SkipRootPasswordForFakeDolt(s) // the fake speaks no MySQL
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	require.NoError(t, s.Start(context.Background()))
	return s
}

// launchSnapshot reads the config the started server was launched with, and
// that config as dolt reads it.
func launchSnapshot(t *testing.T, root string) ([]byte, servercfg.ServerConfig) {
	t.Helper()
	path := filepath.Join(root, server.LaunchConfigFileName)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	cfg, err := servercfg.YamlConfigFromFile(filesys.LocalFS, path)
	require.NoError(t, err)
	return body, cfg
}

// configsGeneratedBeforeSecureFilePriv are the configs earlier bd versions
// generated for a proxied root, which set no secure_file_priv: the one from
// before the port record (RenderLegacyConfig, byte for byte), and the one with
// the record, as RenderConfig wrote it until it took a directory.
func configsGeneratedBeforeSecureFilePriv(t *testing.T, port int) map[string][]byte {
	t.Helper()
	legacy, err := proxiedopen.RenderLegacyConfig(port)
	require.NoError(t, err)
	current, err := proxiedopen.RenderConfig(port, filepath.Join(t.TempDir(), doltserver.ServerFilesDirName))
	require.NoError(t, err)
	// The marker line and the port record line, then the same YAML body
	// without system_variables.
	header := current[:bytes.IndexByte(current[len(proxiedopen.ManagedConfigMarker):], '\n')+len(proxiedopen.ManagedConfigMarker)+1]
	require.True(t, bytes.HasPrefix(header[len(proxiedopen.ManagedConfigMarker):], []byte(proxiedopen.ManagedPortRecordPrefix)))
	withRecord := append(append([]byte{}, header...), legacy[len(proxiedopen.ManagedConfigMarker):]...)
	for name, body := range map[string][]byte{"legacy": legacy, "with the port record": withRecord} {
		require.NotContains(t, string(body), "secure_file_priv", name)
	}
	return map[string][]byte{"legacy": legacy, "with the port record": withRecord}
}

// TestProxiedServerStartConfinesAConfigGeneratedBeforeSecureFilePriv: a
// proxied workspace whose config an earlier bd generated, without
// secure_file_priv, is confined at its next server start. bd still never
// rewrites that config: the server is launched from a snapshot of it that adds
// one line, secure_file_priv naming the root's private directory, and the
// operator's file keeps every byte. The directory itself is not created.
func TestProxiedServerStartConfinesAConfigGeneratedBeforeSecureFilePriv(t *testing.T) {
	for name, operator := range configsGeneratedBeforeSecureFilePriv(t, freePort(t)) {
		t.Run(name, func(t *testing.T) {
			ws := newProxiedWorkspace(t)
			require.NoError(t, os.MkdirAll(ws.root, 0o750))
			require.NoError(t, os.WriteFile(ws.configPath, operator, 0o600))
			// Opening the workspace keeps the existing config as it is.
			path, err := proxiedopen.EnsureConfig(ws.beadsDir)
			require.NoError(t, err)
			require.Equal(t, ws.configPath, path)

			startFakeProxiedServer(t, ws)

			body, cfg := launchSnapshot(t, ws.root)
			assert.Equal(t, ws.filesDir, cfg.SystemVars()["secure_file_priv"],
				"the launch config must confine SQL file access to the root's private directory")
			assert.Equal(t, 1, strings.Count(string(body), "secure_file_priv"), "the setting is added exactly once:\n%s", body)
			assert.Equal(t, string(operator), withoutLineContaining(t, string(body), "secure_file_priv"),
				"the launch config is the operator config plus one line")

			after, err := os.ReadFile(ws.configPath)
			require.NoError(t, err)
			assert.Equal(t, string(operator), string(after), "the operator config must never be modified")
			assert.NoDirExists(t, ws.filesDir, "bd does not create the directory")
			assert.NoDirExists(t, ws.legacyDir)
			// The port the config records is still Beads' own to move: the
			// policy reads the untouched operator file.
			assert.NoError(t, proxiedopen.ManagedPortConflictPolicy(ws.configPath, cfg.Port()))
		})
	}
}

// TestProxiedServerStartReplacesTheGeneratedSiblingDirectory: a config bd
// generated with secure_file_priv naming dolt-server-files beside the root
// (proxiedopen.RenderConfig, as an earlier bd wrote it) is launched with that one value replaced by the
// root's private directory, and nothing else changed; the operator file keeps
// every byte. A value of the operator's own is kept
// (TestDoltServerStartKeepsAnOperatorSecureFilePriv).
func TestProxiedServerStartReplacesTheGeneratedSiblingDirectory(t *testing.T) {
	ws := newProxiedWorkspace(t)
	written, err := proxiedopen.RenderConfig(freePort(t), ws.legacyDir)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(ws.root, 0o750))
	require.NoError(t, os.WriteFile(ws.configPath, written, 0o600))
	path, err := proxiedopen.EnsureConfig(ws.beadsDir)
	require.NoError(t, err)
	require.Equal(t, ws.configPath, path)
	operator, err := os.ReadFile(path)
	require.NoError(t, err)
	generated, err := servercfg.NewYamlConfig(operator)
	require.NoError(t, err)
	require.Equal(t, ws.legacyDir, generated.SystemVars()["secure_file_priv"])

	startFakeProxiedServer(t, ws)

	body, cfg := launchSnapshot(t, ws.root)
	assert.Equal(t, ws.filesDir, cfg.SystemVars()["secure_file_priv"])
	assert.Equal(t, 1, strings.Count(string(body), "secure_file_priv"), "set exactly once:\n%s", body)
	assert.Equal(t, withoutLineContaining(t, string(operator), "secure_file_priv"), withoutLineContaining(t, string(body), "secure_file_priv"),
		"only the secure_file_priv line differs")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(operator), string(after), "the operator config must never be modified")
}

// withoutLineContaining is body with the one line that contains s taken out.
func withoutLineContaining(t *testing.T, body, s string) string {
	t.Helper()
	lines := strings.SplitAfter(body, "\n")
	for i, line := range lines {
		if strings.Contains(line, s) {
			return strings.Join(append(lines[:i:i], lines[i+1:]...), "")
		}
	}
	t.Fatalf("no line contains %q:\n%s", s, body)
	return ""
}

// TestProxiedServerConfinesAConfigGeneratedBeforeSecureFilePriv runs a real
// dolt from a config an earlier bd generated (RenderLegacyConfig, no
// secure_file_priv): the server reports the root's private directory as its
// secure_file_priv and refuses LOAD_FILE of a file outside it, and the
// operator config keeps every byte.
func TestProxiedServerConfinesAConfigGeneratedBeforeSecureFilePriv(t *testing.T) {
	bin := requireDolt(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	ws := newProxiedWorkspace(t)
	operator, err := proxiedopen.RenderLegacyConfig(freePort(t))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(ws.root, 0o750))
	require.NoError(t, os.WriteFile(ws.configPath, operator, 0o600))
	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("not for SQL"), 0o600))

	s, err := server.NewDoltServer(bin, ws.root, ws.configPath, filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	verifiedStopCleanup(t, s, ws.root)
	ctx := context.Background()
	require.NoError(t, s.Start(ctx))
	// The managed root has a password (internal/managedroot).
	db, err := sql.Open("mysql", s.DSN(ctx, "", "root", s.RootPassword()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	var priv sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, "SELECT @@secure_file_priv").Scan(&priv))
	assert.Equal(t, ws.filesDir, priv.String)
	var content sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, "SELECT LOAD_FILE(?)", outside).Scan(&content))
	assert.False(t, content.Valid, "LOAD_FILE of a file outside the directory must return NULL, got %q", content.String)

	after, err := os.ReadFile(ws.configPath)
	require.NoError(t, err)
	assert.Equal(t, string(operator), string(after), "the operator config must never be modified")
}

// TestProxiedServerStartConfinesANewlyGeneratedConfig: a config EnsureConfig
// generates now sets no secure_file_priv, and its launch gets the root's
// private directory added.
func TestProxiedServerStartConfinesANewlyGeneratedConfig(t *testing.T) {
	ws := newProxiedWorkspace(t)
	path, err := proxiedopen.EnsureConfig(ws.beadsDir)
	require.NoError(t, err)
	operator, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(operator), "secure_file_priv")
	startFakeProxiedServer(t, ws)
	body, cfg := launchSnapshot(t, ws.root)
	assert.Equal(t, ws.filesDir, cfg.SystemVars()["secure_file_priv"])
	assert.Equal(t, string(operator), withoutLineContaining(t, string(body), "secure_file_priv"))
}
