package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeMySQLAuthRecorder is a MySQL listener that completes only the first
// half of the handshake: it sends a mysql_native_password greeting, records
// the user and the length of the auth response each client sends, and then
// refuses the login with 1045. A client that holds a password sends a
// 20-byte scramble; a client with an empty password sends none.
type fakeMySQLAuthRecorder struct {
	ln    net.Listener
	mu    sync.Mutex
	users []string
	auths []int
}

func startFakeMySQLAuthRecorder(t *testing.T) *fakeMySQLAuthRecorder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	r := &fakeMySQLAuthRecorder{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go r.serve(c)
		}
	}()
	return r
}

func (r *fakeMySQLAuthRecorder) port() int { return r.ln.Addr().(*net.TCPAddr).Port }

func (r *fakeMySQLAuthRecorder) snapshot() ([]string, []int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.users...), append([]int(nil), r.auths...)
}

func writeFakeAuthPacket(w io.Writer, seq byte, payload []byte) error {
	hdr := []byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), seq}
	_, err := w.Write(append(hdr, payload...))
	return err
}

func (r *fakeMySQLAuthRecorder) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))

	const caps uint32 = 0x1 | 0x4 | 0x8 | 0x200 | 0x2000 | 0x8000 | 0x10000 | 0x20000 | 0x80000
	var g bytes.Buffer
	g.WriteByte(0x0a)
	g.WriteString("8.0.33\x00")
	_ = binary.Write(&g, binary.LittleEndian, uint32(1))
	g.WriteString("abcdefgh") // auth-plugin-data part 1
	g.WriteByte(0)
	_ = binary.Write(&g, binary.LittleEndian, uint16(caps&0xffff))
	g.WriteByte(0x21)
	_ = binary.Write(&g, binary.LittleEndian, uint16(0x0002))
	_ = binary.Write(&g, binary.LittleEndian, uint16(caps>>16))
	g.WriteByte(21)
	g.Write(make([]byte, 10))
	g.WriteString("ijklmnopqrst\x00") // auth-plugin-data part 2
	g.WriteString("mysql_native_password\x00")
	if err := writeFakeAuthPacket(c, 0, g.Bytes()); err != nil {
		return
	}

	hdr := make([]byte, 4)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	body := make([]byte, n)
	if _, err := io.ReadFull(c, body); err != nil {
		return
	}
	// HandshakeResponse41: caps(4) maxpkt(4) charset(1) reserved(23) user\0 authlen auth...
	if len(body) < 33 {
		return
	}
	rest := body[32:]
	nul := bytes.IndexByte(rest, 0)
	if nul < 0 || nul+1 >= len(rest) {
		return
	}
	user := string(rest[:nul])
	authLen := int(rest[nul+1])
	r.mu.Lock()
	r.users = append(r.users, user)
	r.auths = append(r.auths, authLen)
	r.mu.Unlock()

	var e bytes.Buffer
	e.WriteByte(0xff)
	_ = binary.Write(&e, binary.LittleEndian, uint16(1045))
	e.WriteString("#28000")
	e.WriteString(fmt.Sprintf("Access denied for user '%s'", user))
	_ = writeFakeAuthPacket(c, hdr[3]+1, e.Bytes())
}

// TestInitServerReadsCredentialsFilePassword (bd-lf41id, GH#8686): bd init
// --server against an external server must authenticate with the password the
// credentials file holds for [host:port], the same lookup every later command
// makes (configfile.ServerPasswordFor), not only with BEADS_DOLT_PASSWORD.
func TestInitServerReadsCredentialsFilePassword(t *testing.T) {
	bd := buildBDForInitTests(t)
	srv := startFakeMySQLAuthRecorder(t)

	root := t.TempDir()
	beadsDir := filepath.Join(root, ".beads")
	credFile := filepath.Join(t.TempDir(), "credentials")
	cred := fmt.Sprintf("[127.0.0.1:%d]\npassword=s3cret\n", srv.port())
	if err := os.WriteFile(credFile, []byte(cred), 0o600); err != nil {
		t.Fatalf("write credentials: %v", err)
	}

	env := append(removedBackendTestEnv(beadsDir),
		"BD_DISABLE_METRICS=1", "DO_NOT_TRACK=1", "BD_NON_INTERACTIVE=1",
		"BEADS_CREDENTIALS_FILE="+credFile,
		"HOME="+t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bd, "init", "--server", "--external",
		"--server-host", "127.0.0.1", "--server-port", strconv.Itoa(srv.port()),
		"--server-user", "beads", "--prefix", "test", "--quiet", "--skip-hooks", "--skip-agents")
	cmd.Dir = root
	cmd.Env = env
	out, _ := cmd.CombinedOutput()

	users, auths := srv.snapshot()
	if len(auths) == 0 {
		t.Fatalf("bd init never sent a login to the server:\n%s", out)
	}
	for i, n := range auths {
		if users[i] == "beads" && n > 0 {
			return
		}
	}
	t.Fatalf("bd init logged in as %v with auth-response lengths %v: no login carried the credentials-file password (an empty password sends 0 bytes)\noutput:\n%s", users, auths, out)
}
