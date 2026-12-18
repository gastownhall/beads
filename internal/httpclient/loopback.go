package httpclient

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"golang.org/x/net/http/httpproxy"

	"github.com/steveyegge/beads/internal/configfile"
)

// IsStrictLoopbackHost reports whether host names this machine's loopback:
// "localhost" (with or without a trailing dot), 127.0.0.0/8 or ::1, including
// their IPv4-mapped IPv6 forms. A host carrying an IPv6 zone is not loopback,
// and neither is an address literal with a trailing dot ("127.0.0.1."): the
// dialer resolves that spelling as a name, through DNS.
//
// It is deliberately narrower than configfile.IsLocalHostString, which also
// counts the unspecified addresses 0.0.0.0 and [::] as local because they are
// valid Dolt bind addresses. As a dial target an unspecified address is not
// loopback: net/http's proxy rules forward it to HTTP_PROXY like any other
// host. Every plaintext-credential decision in the http backend (the guard,
// the bearer warning, `bd connect`'s refusal) and the transports' proxy
// bypass use this one predicate, so a host is treated as local in all of them
// or in none. configfile.IsLocalHostString stays as it is for its Dolt
// callers.
func IsStrictLoopbackHost(host string) bool {
	host = strings.ToLower(configfile.UnbracketHost(host))
	if host == "localhost" || host == "localhost." {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == "" && addr.Unmap().IsLoopback()
}

// isUnspecifiedHost reports whether host is 0.0.0.0 or [::] (or an
// IPv4-mapped spelling of 0.0.0.0): a bind address, which a refusal should
// steer toward 127.0.0.1 or [::1] rather than toward a plaintext grant.
func isUnspecifiedHost(host string) bool {
	addr, err := netip.ParseAddr(configfile.UnbracketHost(host))
	return err == nil && addr.Zone() == "" && addr.Unmap().IsUnspecified()
}

// UnspecifiedHostAdvice is the refusal text for a plain-http target on an
// unspecified address, or "" when host is not one. 0.0.0.0 and [::] are bind
// addresses: the fix is to dial loopback, never to grant plaintext.
func UnspecifiedHostAdvice(host string) string {
	if !isUnspecifiedHost(host) {
		return ""
	}
	loop := "127.0.0.1"
	if addr, err := netip.ParseAddr(configfile.UnbracketHost(host)); err == nil && addr.Is6() && !addr.Is4In6() {
		loop = "[::1]"
	}
	return fmt.Sprintf("%s is a bind address, not loopback, and a proxy forwards it like any other host; to reach a bd serve on this machine, connect to %s instead", host, loop)
}

// proxyFunc is the shape of http.Transport.Proxy.
type proxyFunc func(*http.Request) (*url.URL, error)

// directForLoopback wraps a transport's proxy func so a request for a host
// IsStrictLoopbackHost accepts is always dialed directly. net/http already
// bypasses the proxy for "localhost" and loopback IP literals, but not for
// every spelling this package treats as loopback ("localhost.", for one); the
// plaintext guard lets a credential through to a loopback host, so that host
// must never be handed to a proxy.
func directForLoopback(next proxyFunc) proxyFunc {
	return func(req *http.Request) (*url.URL, error) {
		if req != nil && req.URL != nil && IsStrictLoopbackHost(req.URL.Hostname()) {
			return nil, nil
		}
		return next(req)
	}
}

// envProxy is http.ProxyFromEnvironment without its process-wide cache: it
// reads HTTP_PROXY, HTTPS_PROXY and NO_PROXY on every call.
func envProxy(req *http.Request) (*url.URL, error) {
	return httpproxy.FromEnvironment().ProxyFunc()(req.URL)
}
