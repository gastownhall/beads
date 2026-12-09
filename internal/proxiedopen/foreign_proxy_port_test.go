package proxiedopen

import (
	"context"
	"database/sql"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
)

// TestManagedServerNeverReachesAnotherWorkspacesProxyOnItsRecordedPort
// reproduces GH#8705: workspace A's generated config records listener.port P
// (beads-chosen-listener-port), A's server is idle-stopped, and workspace
// B's proxy is handed P as its ephemeral listen port. When A's proxy starts
// A's dolt server again, the server must not treat B's proxy as itself:
// A's DoltServer must come up on a port of its own, and its Dial and DSN must
// reach A's dolt, never the listener on P.
func TestManagedServerNeverReachesAnotherWorkspacesProxyOnItsRecordedPort(t *testing.T) {
	bin, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not on PATH: %v", err)
	}
	t.Setenv("HOME", t.TempDir())

	// Workspace B's proxy: listening on 127.0.0.1 at an ephemeral port that
	// becomes workspace A's recorded server port.
	foreign, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreign.Close() }()
	var foreignAccepts atomic.Int64
	go func() {
		for {
			c, err := foreign.Accept()
			if err != nil {
				return
			}
			foreignAccepts.Add(1)
			// B's proxy answers and holds the connection like a live server.
			go func() { time.Sleep(30 * time.Second); _ = c.Close() }()
		}
	}()
	held := foreign.Addr().(*net.TCPAddr).Port

	// Workspace A: the config Beads generates, recording port held.
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	body, err := RenderConfig(held)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	rootDir := t.TempDir()
	s, err := server.NewDoltServer(bin, rootDir, cfgPath, filepath.Join(t.TempDir(), "server.log"), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	s.SetPortConflictPolicy(ManagedPortConflictPolicy)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("A's server Start with B's proxy on its recorded port %d: %v", held, err)
	}
	defer func() {
		sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer scancel()
		_ = s.Stop(sctx)
	}()

	before := foreignAccepts.Load()
	conn, err := s.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial A's server: %v", err)
	}
	remote := conn.RemoteAddr().(*net.TCPAddr).Port
	_ = conn.Close()
	if remote == held {
		t.Fatalf("A's backend Dial reached port %d, which B's proxy holds (wrong workspace's server)", held)
	}

	db, err := sql.Open("mysql", s.DSN(ctx, "", "root", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var one int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("A's DSN does not reach a dolt server: one=%d err=%v", one, err)
	}
	if got := foreignAccepts.Load() - before; got != 0 {
		t.Fatalf("A's server dial/DSN reached B's proxy %d times", got)
	}
}
