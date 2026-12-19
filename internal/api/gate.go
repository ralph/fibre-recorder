package api

import (
	"context"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/ralph/fibre-recorder/internal/config"
	"github.com/ralph/fibre-recorder/internal/netaddr"
)

type clientKey struct{}

// clientIP is the client address the gate settled on.
func clientIP(r *http.Request) netip.Addr {
	ip, _ := r.Context().Value(clientKey{}).(netip.Addr)
	return ip
}

// gate applies the exposure mode (spec §8.1, decision 18) before any route:
//   - the client address is the TCP peer, or behind a trusted proxy the
//     right-most X-Forwarded-For entry that isn't a trusted proxy;
//   - exposure "lan" refuses public client addresses, unless they're in a
//     network the host is on (IPv6 at home);
//   - exposure "internet" with trusted_proxies is proxy-only: other peers are
//     refused (except /healthz from loopback, for the container health
//     check) and proxied requests must say X-Forwarded-Proto: https.
func (s *server) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.Config()
		peer := peerAddr(r)
		proxies := s.trustedProxies(cfg)
		fromProxy := contains(proxies, peer)
		// The container health check runs on loopback, also when the proxy does.
		healthCheck := r.URL.Path == "/healthz" && peer.IsLoopback()
		client := peer
		if fromProxy && !healthCheck {
			var ok bool
			if client, ok = forwardedClient(r.Header.Values("X-Forwarded-For"), proxies); !ok {
				problem(w, http.StatusBadRequest, codeInvalidRequest, "X-Forwarded-For must name the client's address")
				return
			}
		}

		switch {
		case healthCheck:
		case cfg.Exposure == "internet" && len(proxies) > 0 && !fromProxy:
			problem(w, http.StatusForbidden, codeProxyRequired, "this server is reached through its reverse proxy only")
			return
		case cfg.Exposure == "internet" && fromProxy && !strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"):
			problem(w, http.StatusForbidden, codeHTTPSRequired, "use https")
			return
		case cfg.Exposure == "lan" && netaddr.IsPublic(client) && !netaddr.OnLink(client, s.localNetworks()):
			problem(w, http.StatusForbidden, codePublicAddressRefused, `exposure is "lan": requests from public addresses are refused`)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientKey{}, client)))
	})
}

// localSet is the host's networks as seen at one time.
type localSet struct {
	at       time.Time
	prefixes []netip.Prefix
}

// localEvery is how long the host's networks are taken as they were: a new
// IPv6 prefix from the provider counts after that long.
const localEvery = 30 * time.Second

// localNetworks are the networks the host is on (Deps.LocalNetworks, or the
// interfaces', looked at every localEvery). Without them, none.
func (s *server) localNetworks() []netip.Prefix {
	if s.LocalNetworks != nil {
		return s.LocalNetworks()
	}
	now := s.Clock.Now()
	if l := s.local.Load(); l != nil && now.Sub(l.at) < localEvery {
		return l.prefixes
	}
	prefixes, err := netaddr.LocalNetworks()
	if err != nil {
		s.Log.Warn("can't list the network interfaces", "err", err)
	}
	s.local.Store(&localSet{at: now, prefixes: prefixes})
	return prefixes
}

func peerAddr(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

func contains(prefixes []netip.Prefix, ip netip.Addr) bool {
	return slices.ContainsFunc(prefixes, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// proxySet is trusted_proxies parsed, for one version of the settings.
type proxySet struct {
	cfg      *config.Config
	prefixes []netip.Prefix
}

// trustedProxies parses cfg.TrustedProxies once per settings version (a
// reload swaps the pointer). Config validation already rejected bad entries.
func (s *server) trustedProxies(cfg *config.Config) []netip.Prefix {
	if p := s.proxies.Load(); p != nil && p.cfg == cfg {
		return p.prefixes
	}
	var prefixes []netip.Prefix
	for _, p := range cfg.TrustedProxies {
		if pfx, err := netip.ParsePrefix(p); err == nil {
			prefixes = append(prefixes, pfx)
		}
	}
	s.proxies.Store(&proxySet{cfg, prefixes})
	return prefixes
}

// forwardedClient walks X-Forwarded-For from the right, skipping trusted
// proxies. The proxy must overwrite client-supplied values (spec §8.1).
// No client entry, or one that isn't an address, reports false: falling back
// to the proxy's own address would let a public client pass as private and
// put every client into one failure budget.
func forwardedClient(values []string, proxies []netip.Prefix) (netip.Addr, bool) {
	parts := strings.Split(strings.Join(values, ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		part := strings.TrimSpace(parts[i])
		if part == "" { // no header, or an empty element
			continue
		}
		ip, ok := parseForwarded(part)
		if !ok {
			return netip.Addr{}, false
		}
		if !contains(proxies, ip) {
			return ip, true
		}
	}
	return netip.Addr{}, false // no header, or only proxies
}

// parseForwarded reads "addr", "addr:port", "[v6]" or "[v6]:port".
func parseForwarded(s string) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap(), true
	}
	ip, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"))
	return ip.Unmap(), err == nil
}
