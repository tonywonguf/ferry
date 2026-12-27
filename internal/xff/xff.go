// Package xff finds the client address of a request behind trusted proxies.
//
// ferry trusts X-Forwarded-For only from peers in the trusted_proxies list.
// For any other peer the header is ignored and dropped, because a client can
// write any value into it. For a trusted peer, the client is the rightmost
// address in X-Forwarded-For that is not itself a trusted proxy.
package xff

import (
	"net"
	"net/netip"
	"strings"
)

// PeerAddr returns the IP address of a "host:port" remote address. ok is
// false when it is not an IP address.
func PeerAddr(remoteAddr string) (netip.Addr, bool) {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// Contains reports whether a is inside one of the prefixes.
func Contains(trusted []netip.Prefix, a netip.Addr) bool {
	for _, p := range trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// PeerTrusted reports whether the direct peer of a request is a trusted proxy.
func PeerTrusted(remoteAddr string, trusted []netip.Prefix) bool {
	a, ok := PeerAddr(remoteAddr)
	return ok && Contains(trusted, a)
}

// ClientIP returns the client address of a request. remoteAddr is the direct
// peer, header holds the X-Forwarded-For values in order. When the peer is not
// trusted, the result is the peer address. Otherwise the X-Forwarded-For
// entries are read from right to left and the first one that is not a trusted
// proxy wins. An entry that does not parse ends the walk: the last trusted hop
// is returned, because nothing to its left can be believed. When every entry is
// trusted, the leftmost one is returned.
func ClientIP(remoteAddr string, header []string, trusted []netip.Prefix) string {
	peer, ok := PeerAddr(remoteAddr)
	if !ok {
		if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
			return h
		}
		return remoteAddr
	}
	if !Contains(trusted, peer) {
		return peer.String()
	}
	var hops []string
	for _, h := range header {
		hops = append(hops, strings.Split(h, ",")...)
	}
	client := peer
	for i := len(hops) - 1; i >= 0; i-- {
		a, ok := parseHop(strings.TrimSpace(hops[i]))
		if !ok {
			break
		}
		client = a
		if !Contains(trusted, a) {
			break
		}
	}
	return client.String()
}

// ClientKey returns the rate-limit key of a client: its IPv4 address, or its
// IPv6 /64 network, because one IPv6 host owns all addresses of a /64.
func ClientKey(remoteAddr string, header []string, trusted []netip.Prefix) string {
	ip := ClientIP(remoteAddr, header, trusted)
	if a, err := netip.ParseAddr(ip); err == nil && a.Is6() {
		p, _ := a.WithZone("").Prefix(64)
		return p.String()
	}
	return ip
}

// parseHop reads one X-Forwarded-For entry: an address, optionally with a
// port ("192.0.2.1:80", "[2001:db8::1]:80").
func parseHop(s string) (netip.Addr, bool) {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}
