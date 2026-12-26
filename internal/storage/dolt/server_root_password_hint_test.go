package dolt

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mysql "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/doltserver"
)

// TestServerModeRootPasswordHint pins that a server-mode open which fails with
// Error 1045 for root on bd's own server, where the data directory holds a
// root_password (proxied-server mode set the password, and the workspace left
// proxied-server mode without the migration that clears it), gets a hint
// naming the file, the migration back to proxied-server mode and the one that
// then clears the password, and that bd never presents the password here. In
// this release server mode does not protect root, so the fix is to clear
// the password, not to send it.
func TestServerModeRootPasswordHint(t *testing.T) {
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	dataDir := t.TempDir()
	stored := strings.Repeat("ab", 32)
	if err := os.WriteFile(filepath.Join(dataDir, doltserver.RootPasswordFileName), []byte(stored+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	access := &mysql.MySQLError{Number: 1045, Message: "Access denied for user 'root'"}
	cfg := &Config{ServerMode: true, ServerHost: "127.0.0.1", ServerUser: "root", Path: dataDir}

	got := serverModeRootPasswordHint(cfg, access)
	msg := got.Error()
	if !strings.Contains(msg, filepath.Join(dataDir, doltserver.RootPasswordFileName)) {
		t.Errorf("hint must name the root_password path; got %q", msg)
	}
	for _, want := range []string{"bd dolt stop", "bd migrate from-server-to-proxied-server", "bd migrate from-proxied-server-to-server"} {
		if !strings.Contains(msg, want) {
			t.Errorf("hint must name %q; got %q", want, msg)
		}
	}
	if strings.Contains(msg, stored) {
		t.Errorf("hint must never contain the password")
	}
	if !errors.Is(got, access) {
		t.Errorf("the original error must be wrapped")
	}

	// No hint when there is no root_password file.
	plain := serverModeRootPasswordHint(&Config{ServerMode: true, ServerHost: "127.0.0.1", ServerUser: "root", Path: t.TempDir()}, access)
	if plain != access {
		t.Errorf("no file: the error must be returned unchanged, got %q", plain.Error())
	}
	// No hint for a non-1045 error, a non-root user, a non-bd host, or a
	// non-server-mode open.
	other := errors.New("boom")
	if serverModeRootPasswordHint(cfg, other) != other {
		t.Error("a non-1045 error must be unchanged")
	}
	if serverModeRootPasswordHint(&Config{ServerMode: true, ServerHost: "127.0.0.1", ServerUser: "reader", Path: dataDir}, access) != access {
		t.Error("a non-root user must get no hint")
	}
	if serverModeRootPasswordHint(&Config{ServerMode: true, ServerHost: "db.example.com", ServerUser: "root", Path: dataDir}, access) != access {
		t.Error("a host bd does not run its server at must get no hint")
	}
	if serverModeRootPasswordHint(&Config{ServerMode: true, ProxiedServer: true, ServerHost: "127.0.0.1", ServerUser: "root", Path: dataDir}, access) != access {
		t.Error("proxied mode must get no hint from this server-mode helper")
	}

	// A shared-server workspace is told the shared migrations, which clear
	// a password another bd version set (1.4.1 never sets one on the shared
	// server's data).
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	shared := serverModeRootPasswordHint(cfg, access).Error()
	for _, want := range []string{"Shared-server mode", "bd dolt stop", "takes a password it set itself back off", "privileges file"} {
		if !strings.Contains(shared, want) {
			t.Errorf("shared hint must name %q; got %q", want, shared)
		}
	}
	if strings.Contains(shared, stored) {
		t.Errorf("shared hint must never contain the password")
	}
}
