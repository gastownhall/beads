package managedroot

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

// The MySQL authentication methods a managed-root connection takes part in.
// Both send the password only as a challenge response, from which a listener
// that is not bd's server learns nothing it can use offline against a
// 256-bit random password. caching_sha2_password's full authentication,
// which sends the password itself, is refused separately.
const (
	pluginNative      = "mysql_native_password"
	pluginCachingSHA2 = "caching_sha2_password"
)

// MySQL protocol bytes the guard reads.
const (
	pktOK           = 0x00
	pktAuthMoreData = 0x01
	pktAuthSwitch   = 0xfe
	pktErr          = 0xff
	// minProtocolVersion is the handshake version the driver requires.
	minProtocolVersion = 10
	// cachingSHA2FullAuth is the AuthMoreData byte with which a server asks
	// for caching_sha2_password full authentication.
	cachingSHA2FullAuth = 0x04
	// sslRequestLen is the payload length of the client's SSLRequest packet;
	// a handshake response is always longer.
	sslRequestLen = 32
	// maxAuthPacket bounds a packet the guard reads before authentication
	// ends; handshake and authentication packets are a few hundred bytes.
	maxAuthPacket = 1 << 16
)

// ErrRefusedAuth is the guard refusing a server that asked a managed-root
// connection for the password itself.
var ErrRefusedAuth = errors.New("managed root: refusing to send the root password itself")

// guard states.
const (
	stateHandshake   = iota // before the server's handshake packet
	stateAuth               // between the handshake and the end of authentication
	statePassthrough        // authentication is over, or TLS protects it
)

// Guard wraps conn, a connection about to present a managed root password,
// so that the server can authenticate it only by challenge response. Until
// authentication ends it reads the server's packets one at a time, before
// the driver sees them, and fails the read (closing conn, so nothing more is
// sent) when the server names an authentication method other than
// mysql_native_password or caching_sha2_password (sha256_password, which the
// MySQL driver answers with the password under any RSA key the server sends;
// mysql_clear_password; mysql_old_password) or asks for caching_sha2
// full authentication. Once authentication is over, or the client has
// started TLS, it passes everything through.
func Guard(conn net.Conn) net.Conn {
	return &guardConn{Conn: conn}
}

type guardConn struct {
	net.Conn

	mu          sync.Mutex
	state       int
	plugin      string
	pending     []byte // a checked server packet not yet read by the driver
	clientSpoke bool
}

func (c *guardConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		c.mu.Unlock()
		return n, nil
	}
	state := c.state
	c.mu.Unlock()
	if state == statePassthrough {
		return c.Conn.Read(p)
	}

	pkt, err := readAuthPacket(c.Conn)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.inspect(pkt[4:]); err != nil {
		_ = c.Conn.Close()
		return 0, err
	}
	n := copy(p, pkt)
	c.pending = pkt[n:]
	return n, nil
}

func (c *guardConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.state == stateAuth && !c.clientSpoke {
		c.clientSpoke = true
		// The client's first packet after the handshake is its SSLRequest
		// when it starts TLS; what follows is TLS records, which carry the
		// rest of the exchange under the TLS the client verifies.
		if len(p) >= 4 && int(p[0])|int(p[1])<<8|int(p[2])<<16 == sslRequestLen {
			c.state = statePassthrough
		}
	}
	c.mu.Unlock()
	return c.Conn.Write(p)
}

// inspect checks one server packet's payload for the guard's current state,
// and advances the state. c.mu is held.
func (c *guardConn) inspect(payload []byte) error {
	if len(payload) == 0 {
		return c.refuse("an empty packet")
	}
	switch c.state {
	case stateHandshake:
		if payload[0] == pktErr {
			// The server refused the connection before authentication
			// (too many connections, a host it blocks): the driver reports
			// its error.
			c.state = statePassthrough
			return nil
		}
		plugin, err := handshakePlugin(payload)
		if err != nil {
			return c.refuse(err.Error())
		}
		if plugin == "" {
			plugin = pluginNative
		}
		if !allowedPlugin(plugin) {
			return c.refuse(fmt.Sprintf("the %s authentication method", printable(plugin)))
		}
		c.plugin = plugin
		c.state = stateAuth
	case stateAuth:
		switch payload[0] {
		case pktOK, pktErr:
			c.state = statePassthrough
		case pktAuthSwitch:
			if len(payload) == 1 {
				return c.refuse("the mysql_old_password authentication method")
			}
			plugin := payload[1:]
			if i := bytes.IndexByte(plugin, 0); i >= 0 {
				plugin = plugin[:i]
			}
			if !allowedPlugin(string(plugin)) {
				return c.refuse(fmt.Sprintf("the %s authentication method", printable(string(plugin))))
			}
			c.plugin = string(plugin)
		case pktAuthMoreData:
			if c.plugin == pluginCachingSHA2 && len(payload) >= 2 && payload[1] == cachingSHA2FullAuth {
				return c.refuse("caching_sha2_password full authentication, which sends the password itself")
			}
		}
	}
	return nil
}

func (c *guardConn) refuse(what string) error {
	return fmt.Errorf("%w: %s asked for %s. bd presents the root password of the Dolt server it manages only as a mysql_native_password challenge response, "+
		"so whatever is listening there is not that server (another process may hold its port)", ErrRefusedAuth, c.Conn.RemoteAddr(), what)
}

func allowedPlugin(plugin string) bool {
	return plugin == pluginNative || plugin == pluginCachingSHA2
}

// handshakePlugin reads the authentication method a protocol-10 handshake
// packet names, as the MySQL driver reads it (readHandshakePacket): "" when
// the packet ends before the method.
func handshakePlugin(payload []byte) (string, error) {
	if payload[0] < minProtocolVersion {
		return "", fmt.Errorf("a handshake of protocol version %d", payload[0])
	}
	end := bytes.IndexByte(payload[1:], 0)
	if end < 0 {
		return "", errors.New("a malformed handshake")
	}
	// version, NUL, connection id [4], auth data part 1 [8], filler [1]
	pos := 1 + end + 1 + 4 + 8 + 1
	// capability flags, lower half [2]
	if len(payload) < pos+2 {
		return "", errors.New("a malformed handshake")
	}
	pos += 2
	if len(payload) == pos {
		return "", nil
	}
	// charset [1], status [2], capability flags, upper half [2], auth data
	// length [1], reserved [10], auth data part 2 [12] and its NUL
	pos += 3 + 2 + 7 + 4 + 13
	if len(payload) < pos {
		return "", errors.New("a malformed handshake")
	}
	plugin := payload[pos:]
	if i := bytes.IndexByte(plugin, 0); i >= 0 {
		plugin = plugin[:i]
	}
	return string(plugin), nil
}

// readAuthPacket reads one whole MySQL packet, header included.
func readAuthPacket(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	if n > maxAuthPacket {
		return nil, fmt.Errorf("%w: the server sent a %d-byte packet during authentication", ErrRefusedAuth, n)
	}
	pkt := make([]byte, 4+n)
	copy(pkt, hdr[:])
	if _, err := io.ReadFull(r, pkt[4:]); err != nil {
		return nil, err
	}
	return pkt, nil
}

// printable is s with anything but printable ASCII escaped, as a server-sent
// name is printed.
func printable(s string) string {
	q := fmt.Sprintf("%q", s)
	return q[1 : len(q)-1]
}
