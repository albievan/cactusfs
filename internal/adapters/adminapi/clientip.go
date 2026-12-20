package adminapi

import (
	"fmt"
	"net/http"
	"net/netip"
	"strings"
)

// The client's address behind a proxy (PLAN AT.10a, ADR-0051 item 12; open
// questions 29 and 119). Behind Cloudflare, Traefik or a load balancer, the
// TCP peer of the admin listener is the proxy, and the audit trail, the
// per-address limits of sign-in and password reset, and the aws:SourceIp
// condition would all see the proxy. An operator names the proxies they run
// in front of the listener; a header is believed only when the peer is one
// of them. With no proxy named - the default - no header is read and the
// address is the peer's, as before.

// The headers a trusted proxy may name the client in.
const (
	// ClientIPHeaderForwardedFor is X-Forwarded-For: a list of addresses,
	// each proxy appending the address it was reached from. It is read from
	// the right; the first address that is not a trusted proxy is the
	// client, so that what the client wrote itself at the left is never
	// believed.
	ClientIPHeaderForwardedFor = "x-forwarded-for"
	// ClientIPHeaderCFConnectingIP is CF-Connecting-IP: the one address
	// Cloudflare saw the client at. A trusted proxy must set or overwrite
	// it - Cloudflare does - or a client can name any address.
	ClientIPHeaderCFConnectingIP = "cf-connecting-ip"
)

// maxForwardedHops bounds how much of X-Forwarded-For is read.
const maxForwardedHops = 32

// ClientAddresses decides the address a request of the admin listener
// comes from. The zero value trusts no proxy: the address is the TCP
// peer's.
type ClientAddresses struct {
	// TrustedProxies are the ranges of the proxies in front of the
	// listener. A header is read only from a peer in one of them.
	TrustedProxies []netip.Prefix
	// Header is the header those proxies name the client in:
	// ClientIPHeaderForwardedFor or ClientIPHeaderCFConnectingIP.
	Header string
}

// Validate reports whether the setting can be used: ranges written from
// their first address, and a header this listener reads.
func (c ClientAddresses) Validate() error {
	for _, prefix := range c.TrustedProxies {
		if !prefix.IsValid() || prefix != prefix.Masked() {
			return fmt.Errorf("trusted proxy range %s: write it from its first address", prefix)
		}
	}
	switch c.Header {
	case ClientIPHeaderForwardedFor, ClientIPHeaderCFConnectingIP:
		return nil
	case "":
		if len(c.TrustedProxies) == 0 {
			return nil
		}
	}
	return fmt.Errorf("client IP header %q: want %s or %s", c.Header, ClientIPHeaderForwardedFor, ClientIPHeaderCFConnectingIP)
}

// trusted reports whether addr is a proxy in front of the listener.
func (c ClientAddresses) trusted(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	for _, prefix := range c.TrustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// Of returns the address r comes from: the TCP peer's, unless the peer is
// a trusted proxy and the header names the client. An address that cannot
// be read is never taken: the last address that could be is. The zero
// address means the peer could not be read either.
func (c ClientAddresses) Of(r *http.Request) netip.Addr {
	var peer netip.Addr
	if addrPort, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		peer = addrPort.Addr().Unmap()
	}
	if !c.trusted(peer) {
		return peer
	}
	switch c.Header {
	case ClientIPHeaderForwardedFor:
		return c.forwardedFor(peer, r.Header.Values("X-Forwarded-For"))
	case ClientIPHeaderCFConnectingIP:
		values := r.Header.Values("CF-Connecting-IP")
		if len(values) != 1 {
			return peer
		}
		if addr, ok := parseHop(values[0]); ok {
			return addr
		}
	}
	return peer
}

// forwardedFor walks X-Forwarded-For from the right, from the peer: while
// the address is a trusted proxy, the hop to its left is where it was
// reached from. The first hop that is no trusted proxy is the client; a
// hop that cannot be read ends the walk at the proxy that wrote it.
func (c ClientAddresses) forwardedFor(peer netip.Addr, values []string) netip.Addr {
	var hops []string
	for _, value := range values {
		hops = append(hops, strings.Split(value, ",")...)
	}
	current := peer
	for i, read := len(hops)-1, 0; i >= 0 && read < maxForwardedHops; i, read = i-1, read+1 {
		hop, ok := parseHop(hops[i])
		if !ok {
			return current
		}
		if !c.trusted(hop) {
			return hop
		}
		current = hop
	}
	return current
}

// parseHop reads one address of a header: an IP address, or one with a
// port, as some proxies write it; IPv4 written as IPv6 is IPv4.
func parseHop(raw string) (netip.Addr, bool) {
	raw = strings.TrimSpace(raw)
	if addr, err := netip.ParseAddr(raw); err == nil && addr.Zone() == "" {
		return addr.Unmap(), true
	}
	if addrPort, err := netip.ParseAddrPort(raw); err == nil && addrPort.Addr().Zone() == "" {
		return addrPort.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}
