package ratelimit

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ClientKey returns the limiter key for the caller of r: its IP address, taken
// from X-Forwarded-For only through the trusted proxies.
//
// The TCP peer is the address when it is not a trusted proxy (the header is then
// attacker controlled and ignored). When the peer is trusted, X-Forwarded-For is
// walked from the right, past every trusted hop, and the first address that is
// not trusted is the client. A malformed hop ends the walk at the last valid one.
// IPv6 clients are keyed by their /64, because a single subscriber holds the
// whole prefix and would otherwise own 2^64 buckets.
func ClientKey(r *http.Request, trusted []netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	cur, err := netip.ParseAddr(strings.Split(host, "%")[0])
	if err != nil {
		return host // not an IP (e.g. a unix socket): one bucket for it
	}
	cur = cur.Unmap()
	if isTrusted(cur, trusted) {
		hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
			if err != nil {
				break
			}
			cur = hop.Unmap()
			if !isTrusted(cur, trusted) {
				break
			}
		}
	}
	if cur.Is6() {
		return netip.PrefixFrom(cur, 64).Masked().String()
	}
	return cur.String()
}

func isTrusted(a netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
