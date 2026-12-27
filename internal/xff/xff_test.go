package xff

import (
	"net/netip"
	"testing"
)

func prefixes(ss ...string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range ss {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

func TestClientIP(t *testing.T) {
	trusted := prefixes("10.0.0.0/8", "2001:db8::/32")
	tests := []struct {
		name    string
		remote  string
		xff     []string
		trusted []netip.Prefix
		want    string
	}{
		{"no trust list ignores header", "198.51.100.1:5000", []string{"1.2.3.4"}, nil, "198.51.100.1"},
		{"untrusted peer ignores header", "198.51.100.1:5000", []string{"1.2.3.4"}, trusted, "198.51.100.1"},
		{"trusted peer, one hop", "10.0.0.5:5000", []string{"203.0.113.9"}, trusted, "203.0.113.9"},
		{"trusted peer, no header", "10.0.0.5:5000", nil, trusted, "10.0.0.5"},
		{"skips trusted hops from the right", "10.0.0.5:1", []string{"203.0.113.9, 10.1.1.1, 10.2.2.2"}, trusted, "203.0.113.9"},
		{"spoofed left entry not used", "10.0.0.5:1", []string{"6.6.6.6, 203.0.113.9"}, trusted, "203.0.113.9"},
		{"several header lines", "10.0.0.5:1", []string{"6.6.6.6", "203.0.113.9, 10.9.9.9"}, trusted, "203.0.113.9"},
		{"all trusted gives leftmost", "10.0.0.5:1", []string{"10.3.3.3, 10.4.4.4"}, trusted, "10.3.3.3"},
		{"garbage stops at last trusted hop", "10.0.0.5:1", []string{"203.0.113.9, junk, 10.7.7.7"}, trusted, "10.7.7.7"},
		{"garbage right after peer gives peer", "10.0.0.5:1", []string{"203.0.113.9, junk"}, trusted, "10.0.0.5"},
		{"hop with port", "10.0.0.5:1", []string{"203.0.113.9:4711"}, trusted, "203.0.113.9"},
		{"ipv6 hop with port", "10.0.0.5:1", []string{"[2001:db9::1]:80"}, trusted, "2001:db9::1"},
		{"ipv6 trusted peer", "[2001:db8::7]:443", []string{"203.0.113.9"}, trusted, "203.0.113.9"},
		{"mapped peer is unmapped", "[::ffff:10.0.0.5]:1", []string{"203.0.113.9"}, trusted, "203.0.113.9"},
		{"mapped hop is unmapped", "10.0.0.5:1", []string{"::ffff:203.0.113.9"}, trusted, "203.0.113.9"},
		{"peer without port", "10.0.0.5", []string{"203.0.113.9"}, trusted, "203.0.113.9"},
		{"non-ip peer with port", "pipe:1", []string{"203.0.113.9"}, trusted, "pipe"},
		{"non-ip peer", "@", nil, trusted, "@"},
	}
	for _, tc := range tests {
		if got := ClientIP(tc.remote, tc.xff, tc.trusted); got != tc.want {
			t.Errorf("%s: ClientIP = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPeerTrusted(t *testing.T) {
	trusted := prefixes("10.0.0.0/8")
	for remote, want := range map[string]bool{
		"10.0.0.1:1":          true,
		"[::ffff:10.0.0.1]:1": true,
		"11.0.0.1:1":          false,
		"garbage":             false,
		"10.255.255.255":      true,
	} {
		if got := PeerTrusted(remote, trusted); got != want {
			t.Errorf("PeerTrusted(%q) = %v, want %v", remote, got, want)
		}
	}
	if PeerTrusted("10.0.0.1:1", nil) {
		t.Error("empty list must trust nobody")
	}
}

func TestClientKey(t *testing.T) {
	proxy := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tc := range []struct{ remote, header, want string }{
		{"192.0.2.7:1", "", "192.0.2.7"},
		{"[2001:db8:1:2:3:4:5:6]:1", "", "2001:db8:1:2::/64"},
		{"[2001:db8:1:2:ffff::9]:1", "", "2001:db8:1:2::/64"},
		{"[2001:db8:1:3::9]:1", "", "2001:db8:1:3::/64"},
		{"[::ffff:192.0.2.7]:1", "", "192.0.2.7"},
		{"[fe80::1%eth0]:1", "", "fe80::/64"},
		{"10.0.0.1:1", "2001:db8:1:2::77", "2001:db8:1:2::/64"},
		{"pipe", "", "pipe"},
	} {
		if got := ClientKey(tc.remote, []string{tc.header}, proxy); got != tc.want {
			t.Errorf("ClientKey(%s, %q) = %s, want %s", tc.remote, tc.header, got, tc.want)
		}
	}
}
