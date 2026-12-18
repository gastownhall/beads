package httpclient

import (
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"golang.org/x/net/http/httpproxy"

	"github.com/steveyegge/beads/internal/configfile"
)

// IsStrictLoopbackHost reports whether host names this machine's loopback:
// "localhost" (with or without a trailing dot), 127.0.0.0/8 or ::1, including
// their IPv4-mapped IPv6 forms. A host carrying an IPv6 zone is not loopback.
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
	host = strings.TrimSuffix(strings.ToLower(configfile.UnbracketHost(host)), ".")
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == "" && addr.Unmap().IsLoopback()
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
