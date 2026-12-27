package ratelimit

import (
	"net/http/httptest"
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

func TestClientKey(t *testing.T) {
	trusted := prefixes("10.0.0.0/8", "192.168.1.1/32")
	tests := []struct {
		name    string
		remote  string
		xff     []string
		trusted []netip.Prefix
		want    string
	}{
		{"direct peer, no proxies configured", "203.0.113.9:5000", nil, nil, "203.0.113.9"},
		{"untrusted peer: header ignored", "203.0.113.9:5000", []string{"1.2.3.4"}, trusted, "203.0.113.9"},
		{"trusted peer without header", "10.1.1.1:80", nil, trusted, "10.1.1.1"},
		{"trusted peer, client in header", "10.1.1.1:80", []string{"198.51.100.7"}, trusted, "198.51.100.7"},
		{"spoofed left entry ignored", "10.1.1.1:80", []string{"6.6.6.6, 198.51.100.7"}, trusted, "198.51.100.7"},
		{"chain of trusted hops", "10.1.1.1:80", []string{"198.51.100.7, 10.2.2.2, 192.168.1.1"}, trusted, "198.51.100.7"},
		{"split header lines", "10.1.1.1:80", []string{"6.6.6.6", "198.51.100.7, 10.2.2.2"}, trusted, "198.51.100.7"},
		{"all hops trusted: leftmost", "10.1.1.1:80", []string{"10.3.3.3, 10.2.2.2"}, trusted, "10.3.3.3"},
		{"malformed hop ends the walk", "10.1.1.1:80", []string{"198.51.100.7, garbage, 10.2.2.2"}, trusted, "10.2.2.2"},
		{"malformed only hop", "10.1.1.1:80", []string{"garbage"}, trusted, "10.1.1.1"},
		{"v4-mapped peer", "[::ffff:10.1.1.1]:80", []string{"198.51.100.7"}, trusted, "198.51.100.7"},
		{"ipv6 client keyed by /64", "10.1.1.1:80", []string{"2001:db8:1:2:aaaa:bbbb:cccc:dddd"}, trusted, "2001:db8:1:2::/64"},
		{"ipv6 peer with zone", "[fe80::1%eth0]:80", nil, nil, "fe80::/64"},
		{"remote without port", "203.0.113.9", nil, nil, "203.0.113.9"},
		{"non-ip remote", "@", nil, nil, "@"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = tc.remote
			for _, x := range tc.xff {
				r.Header.Add("X-Forwarded-For", x)
			}
			if got := ClientKey(r, tc.trusted); got != tc.want {
				t.Fatalf("ClientKey = %q, want %q", got, tc.want)
			}
		})
	}
}
