package api

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
)

// cgnat is 100.64.0.0/10 (RFC 6598): carrier and Tailscale addresses, not public.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

type clientKey struct{}

// clientIP is the client address the gate settled on.
func clientIP(r *http.Request) netip.Addr {
	ip, _ := r.Context().Value(clientKey{}).(netip.Addr)
	return ip
}

// public reports whether ip is a public address (spec §8.1: refused in LAN mode).
func public(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !cgnat.Contains(ip)
}

// gate applies the exposure mode (spec §8.1, decision 18) before any route:
//   - the client address is the TCP peer, or behind a trusted proxy the
//     right-most X-Forwarded-For entry that isn't a trusted proxy;
//   - exposure "lan" refuses public client addresses;
//   - exposure "internet" with trusted_proxies is proxy-only: other peers are
//     refused (except /healthz from loopback, for the container health
//     check) and proxied requests must say X-Forwarded-Proto: https.
func (s *server) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.Config()
		peer := peerAddr(r)
		var proxies []netip.Prefix
		for _, p := range cfg.TrustedProxies {
			if pfx, err := netip.ParsePrefix(p); err == nil { // validated at load
				proxies = append(proxies, pfx)
			}
		}
		fromProxy := contains(proxies, peer)
		client := peer
		if fromProxy {
			client = forwardedClient(r.Header.Values("X-Forwarded-For"), proxies, peer)
		}

		switch {
		case cfg.Exposure == "internet" && len(proxies) > 0 && !fromProxy:
			if !(r.URL.Path == "/healthz" && peer.IsLoopback()) {
				problem(w, http.StatusForbidden, "proxy_required", "this server is reached through its reverse proxy only")
				return
			}
		case cfg.Exposure == "internet" && fromProxy && !strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"):
			problem(w, http.StatusForbidden, "https_required", "use https")
			return
		case cfg.Exposure == "lan" && public(client):
			problem(w, http.StatusForbidden, "public_address_refused", `exposure is "lan": requests from public addresses are refused`)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientKey{}, client)))
	})
}

func peerAddr(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

func contains(prefixes []netip.Prefix, ip netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// forwardedClient walks X-Forwarded-For from the right, skipping trusted
// proxies. The proxy must overwrite client-supplied values (spec §8.1).
func forwardedClient(values []string, proxies []netip.Prefix, peer netip.Addr) netip.Addr {
	parts := strings.Split(strings.Join(values, ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		ip, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
		if err != nil {
			return peer
		}
		if ip = ip.Unmap(); !contains(proxies, ip) {
			return ip
		}
	}
	return peer
}
