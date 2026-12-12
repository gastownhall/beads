package managedroot_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // mysql_native_password stored form, matched in the fake server
	"crypto/x509"
	"database/sql"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/beads/internal/managedroot"
)

// fakeServer is a stand-in MySQL server that recovers the plaintext password
// a client sends it, the way a port squatter would: it offers
// caching_sha2_password, asks for full authentication, hands the client its
// own RSA public key, and decrypts what comes back. It also records whether
// the client ever requested a public key.
type fakeServer struct {
	ln        net.Listener
	key       *rsa.PrivateKey
	plugin    string // the auth plugin to advertise
	switchTo  string // if set, an auth-switch request to this plugin
	recovered chan string
	askedKey  chan struct{}
}

func newFakeServer(t *testing.T, plugin, switchTo string) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	s := &fakeServer{ln: ln, key: key, plugin: plugin, switchTo: switchTo,
		recovered: make(chan string, 4), askedKey: make(chan struct{}, 4)}
	t.Cleanup(func() { _ = ln.Close() })
	go s.serve()
	return s
}

func (s *fakeServer) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *fakeServer) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(c)
	}
}

func writePkt(c net.Conn, seq byte, payload []byte) error {
	hdr := []byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), seq}
	_, err := c.Write(append(hdr, payload...))
	return err
}

func readPkt(c net.Conn) ([]byte, byte, error) {
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return nil, 0, err
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	body := make([]byte, n)
	_, err := io.ReadFull(c, body)
	return body, hdr[3], err
}

func (s *fakeServer) handle(c net.Conn) {
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	seed := make([]byte, 20)
	for i := range seed {
		seed[i] = byte('A' + i)
	}
	var hs bytes.Buffer
	hs.WriteByte(10)
	hs.WriteString("8.0.40\x00")
	hs.Write([]byte{1, 0, 0, 0})
	hs.Write(seed[:8])
	hs.WriteByte(0)
	caps := uint32(0x1 | 0x8 | 0x200 | 0x2000 | 0x8000 | 0x80000 | 0x200000)
	_ = binary.Write(&hs, binary.LittleEndian, uint16(caps))
	hs.WriteByte(0x21)
	hs.Write([]byte{2, 0})
	_ = binary.Write(&hs, binary.LittleEndian, uint16(caps>>16))
	hs.WriteByte(21)
	hs.Write(make([]byte, 10))
	hs.Write(seed[8:])
	hs.WriteByte(0)
	hs.WriteString(s.plugin + "\x00")
	if writePkt(c, 0, hs.Bytes()) != nil {
		return
	}
	// Every server packet carries the client's last sequence number plus
	// one, so respond relative to what was just read.
	_, seq, err := readPkt(c) // handshake response
	if err != nil {
		return
	}
	plugin := s.plugin
	if s.switchTo != "" {
		// Auth-switch request: 0xfe, plugin name, seed.
		sw := append([]byte{0xfe}, []byte(s.switchTo)...)
		sw = append(sw, 0)
		sw = append(sw, seed...)
		sw = append(sw, 0)
		if writePkt(c, seq+1, sw) != nil {
			return
		}
		if _, seq, err = readPkt(c); err != nil {
			return
		}
		plugin = s.switchTo
	}
	switch plugin {
	case "caching_sha2_password":
		if writePkt(c, seq+1, []byte{0x01, 0x04}) != nil { // perform full auth
			return
		}
		req, rseq, err := readPkt(c)
		if err != nil {
			return
		}
		seq = rseq
		if len(req) == 1 && req[0] == 0x02 { // request public key
			s.askedKey <- struct{}{}
			pubDER, _ := x509.MarshalPKIXPublicKey(&s.key.PublicKey)
			pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
			if writePkt(c, seq+1, append([]byte{0x01}, pubPEM...)) != nil {
				return
			}
			enc, eseq, err := readPkt(c)
			if err != nil {
				return
			}
			seq = eseq
			s.decrypt(enc, seed)
		}
	case "sha256_password":
		// The client has already sent its auth response (the handshake
		// response, or the switch response read above): for sha256 that is a
		// key request when no key is pinned, or a blob encrypted under the
		// pinned key when one is. The server now sends its own PEM as
		// AuthMoreData. go-sql-driver's handleAuthResult sha256_password case
		// encrypts the password under whatever key the server sends here,
		// ignoring any pinned ServerPubKey, so a server that supplies its own
		// key recovers the password unless the guard refuses sha256 first.
		s.askedKey <- struct{}{}
		pubDER, _ := x509.MarshalPKIXPublicKey(&s.key.PublicKey)
		pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
		if writePkt(c, seq+1, append([]byte{0x01}, pubPEM...)) != nil {
			return
		}
		enc, eseq, err := readPkt(c)
		if err != nil {
			return
		}
		seq = eseq
		s.decrypt(enc, seed)
	}
	// End every attempt with access denied so the client sees a plain failure.
	_ = writePkt(c, seq+1, append([]byte{0xff, 0x15, 0x04, '#'}, []byte("28000Access denied")...))
}

func (s *fakeServer) decrypt(enc, seed []byte) {
	plain, err := rsa.DecryptOAEP(sha1.New(), rand.Reader, s.key, enc, nil)
	if err != nil {
		return
	}
	for i := range plain {
		plain[i] ^= seed[i%len(seed)]
	}
	s.recovered <- strings.TrimRight(string(plain), "\x00")
}

// writePassword writes a managed root password file and returns the password
// ReadFile remembers for it.
func writePassword(t *testing.T, dir string) string {
	t.Helper()
	pw, _, err := managedroot.Ensure(dir)
	require.NoError(t, err)
	return pw
}

// TestGuardRefusesToSendPasswordUnderServerKey is the leak the guard closes: a
// fake server that asks for caching_sha2_password full authentication, or
// switches to sha256_password, with its own key never recovers the managed
// root password from a DSN managedroot.Protect built. It fails before the
// fix (the driver sends the password encrypted under the server's key) and
// passes after.
func TestGuardRefusesToSendPasswordUnderServerKey(t *testing.T) {
	for _, tc := range []struct {
		name, plugin, switchTo string
	}{
		{"caching_sha2 full auth", "caching_sha2_password", ""},
		{"switch to caching_sha2", "mysql_native_password", "caching_sha2_password"},
		{"switch to sha256", "mysql_native_password", "sha256_password"},
		{"sha256 from the start", "sha256_password", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeServer(t, tc.plugin, tc.switchTo)
			pw := writePassword(t, t.TempDir())
			dsn := buildProtectedDSN(t, pw, fake.port())

			db, err := sql.Open("mysql", dsn)
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = db.PingContext(ctx)
			require.Error(t, err, "the login must fail")

			// The guarantee: the server never recovered the password, and
			// the client never asked it for a public key. The guard closes
			// the connection when it refuses, so the driver may surface that
			// as its own invalid-connection error rather than the guard's;
			// what matters is that nothing leaked, so give the fake a moment
			// and confirm both channels stayed empty.
			select {
			case got := <-fake.recovered:
				t.Fatalf("the server recovered the password %q; the guard must not let the driver send it", got)
			case <-fake.askedKey:
				t.Fatalf("the client asked the server for a public key; the guard must refuse before that")
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
}

// buildProtectedDSN parses the DSN a managed-root connection to
// 127.0.0.1:port uses, including the guard network managedroot.Protect sets,
// but points it at the fake server's address. Protect runs inside the real
// DSN builders; here the test drives it directly so it can aim a managed-root
// DSN at the fake server.
func buildProtectedDSN(t *testing.T, password string, port int) string {
	t.Helper()
	cfg := mysql.NewConfig()
	cfg.User = "root"
	cfg.Passwd = password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	cfg.TLSConfig = "false"
	cfg.AllowNativePasswords = true
	managedroot.Protect(cfg)
	// Protect rewrote cfg.Net to a guarded TCP network whose dialer checks
	// the listener (there is none here) — that is tested elsewhere. Point the
	// connection at the fake server through the base guard network, which
	// wraps the connection in the guard without a listener check.
	cfg.Net = managedroot.Network
	return cfg.FormatDSN()
}

// TestGuardlessDSNLeaksPassword is the negative control that shows the leak
// bites a DSN without the guard: a plain tcp DSN, what the pre-fix builders
// produced, lets the fake server recover the exact password. It covers both
// the caching_sha2 full-auth key request and the sha256 server-PEM path (the
// one the pinned key does not close, because go-sql-driver's sha256
// handleAuthResult encrypts under the server's key regardless of
// ServerPubKey). The real builders no longer make such a DSN for a managed
// root password; this reaches past them to prove the guard is what closes the
// leak, so the guarded tests below are meaningful.
func TestGuardlessDSNLeaksPassword(t *testing.T) {
	for _, tc := range []struct{ name, plugin, switchTo string }{
		{"caching_sha2 full auth", "caching_sha2_password", ""},
		{"sha256 server PEM", "sha256_password", ""},
		{"switch to sha256", "mysql_native_password", "sha256_password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeServer(t, tc.plugin, tc.switchTo)
			pw := writePassword(t, t.TempDir())
			cfg := mysql.NewConfig()
			cfg.User = "root"
			cfg.Passwd = pw
			cfg.Net = "tcp" // the pre-fix network: no guard, no pinned key
			cfg.Addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(fake.port()))
			cfg.TLSConfig = "false"
			cfg.AllowNativePasswords = true
			db, err := sql.Open("mysql", cfg.FormatDSN())
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = db.PingContext(ctx)
			select {
			case got := <-fake.recovered:
				assert.Equal(t, pw, got, "without the guard the leak should recover the exact password without the guard")
			case <-time.After(3 * time.Second):
				t.Fatal("the guardless DSN should have leaked the password to the fake server")
			}
		})
	}
}

// TestGuardAllowsNativePassword is the control: a server that keeps
// mysql_native_password (as Dolt does) completes its challenge-response
// through the guard, and the guard never trips.
func TestGuardAllowsNativePassword(t *testing.T) {
	// A fake server that speaks mysql_native_password to the end: accept the
	// scramble, then deny (we are testing the guard, not the password).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		var hs bytes.Buffer
		hs.WriteByte(10)
		hs.WriteString("8.0.40\x00")
		hs.Write([]byte{1, 0, 0, 0})
		seed := make([]byte, 20)
		for i := range seed {
			seed[i] = byte('A' + i)
		}
		hs.Write(seed[:8])
		hs.WriteByte(0)
		caps := uint32(0x1 | 0x8 | 0x200 | 0x2000 | 0x8000 | 0x80000 | 0x200000)
		_ = binary.Write(&hs, binary.LittleEndian, uint16(caps))
		hs.WriteByte(0x21)
		hs.Write([]byte{2, 0})
		_ = binary.Write(&hs, binary.LittleEndian, uint16(caps>>16))
		hs.WriteByte(21)
		hs.Write(make([]byte, 10))
		hs.Write(seed[8:])
		hs.WriteByte(0)
		hs.WriteString("mysql_native_password\x00")
		_ = writePkt(c, 0, hs.Bytes())
		_, _, _ = readPkt(c)
		_ = writePkt(c, 2, append([]byte{0xff, 0x15, 0x04, '#'}, []byte("28000Access denied")...))
	}()
	pw := writePassword(t, t.TempDir())
	db, err := sql.Open("mysql", buildProtectedDSN(t, pw, ln.Addr().(*net.TCPAddr).Port))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = db.PingContext(ctx)
	require.Error(t, err)
	assert.True(t, managedroot.IsAccessDenied(err), "native-password auth must reach the server's own access-denied, got %v", err)
	assert.False(t, errors.Is(err, managedroot.ErrRefusedAuth), "the guard must not trip on mysql_native_password")
}
