package server

import (
	"net/http"
	"net/netip"
)

// clientIP returns the address the request really came from. CF-Connecting-IP is believed only
// when the TCP peer is inside a trusted proxy range (Cloudflare's published ranges in
// production); anyone else could forge the header to dodge per-IP limits.
func clientIP(r *http.Request, trusted []netip.Prefix) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	peer := ap.Addr().Unmap()
	if !inAny(peer, trusted) {
		return peer
	}
	if h := r.Header.Get("CF-Connecting-IP"); h != "" {
		if ip, err := netip.ParseAddr(h); err == nil {
			return ip.Unmap()
		}
	}
	return peer
}

func inAny(ip netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
