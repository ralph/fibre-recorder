package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ralph/fibre-recorder/internal/config"
)

func TestGate(t *testing.T) {
	var lan func(*config.Config) // the defaults
	lanBehindProxy := func(c *config.Config) { c.TrustedProxies = []string{"192.168.1.2/32"} }
	proxyOnly := func(c *config.Config) {
		c.Exposure = "internet"
		c.TrustedProxies = []string{"192.168.1.2/32", "fd00::2/128"}
	}
	loopbackProxy := func(c *config.Config) {
		c.Exposure = "internet"
		c.TrustedProxies = []string{"127.0.0.1/32"}
	}
	ownTLS := func(c *config.Config) {
		c.Exposure = "internet"
		c.TLS = config.TLS{CertFile: "/c.pem", KeyFile: "/k.pem"}
	}
	cases := []struct {
		name   string
		cfg    func(*config.Config)
		path   string
		peer   string
		hdr    map[string]string
		status int
		code   string
	}{
		{"lan: private client", lan, "/healthz", "192.168.1.10:1", nil, 200, ""},
		{"lan: tailscale client", lan, "/healthz", "100.101.102.103:1", nil, 200, ""},
		{"lan: ULA client", lan, "/healthz", "[fd12::5]:1", nil, 200, ""},
		{"lan: public client", lan, "/healthz", "203.0.113.9:1", nil, 403, "public_address_refused"},
		{"lan: public IPv6 client at home", lan, "/healthz", "[2001:db8:1:2::9]:1", nil, 200, ""},
		{"lan: public IPv6 client next door", lan, "/healthz", "[2001:db8:1:3::9]:1", nil, 403, "public_address_refused"},
		{"lan: mapped public client", lan, "/healthz", "[::ffff:203.0.113.9]:1", nil, 403, "public_address_refused"},
		{"lan: forwarded public client", lanBehindProxy, "/healthz", "192.168.1.2:1", map[string]string{"X-Forwarded-For": "203.0.113.9"}, 403, "public_address_refused"},
		{"lan: spoofed header from a non-proxy", lan, "/healthz", "192.168.1.10:1", map[string]string{"X-Forwarded-For": "203.0.113.9"}, 200, ""},
		{"proxy-only: via proxy", proxyOnly, "/healthz", "192.168.1.2:1", map[string]string{"X-Forwarded-For": "203.0.113.9", "X-Forwarded-Proto": "https"}, 200, ""},
		{"proxy-only: via IPv6 proxy", proxyOnly, "/healthz", "[fd00::2]:1", map[string]string{"X-Forwarded-For": "203.0.113.9", "X-Forwarded-Proto": "https"}, 200, ""},
		{"proxy-only: plain http through proxy", proxyOnly, "/healthz", "192.168.1.2:1", map[string]string{"X-Forwarded-For": "203.0.113.9", "X-Forwarded-Proto": "http"}, 403, "https_required"},
		{"proxy-only: proxy names no client", proxyOnly, "/api/v1/info", "192.168.1.2:1", map[string]string{"X-Forwarded-Proto": "https"}, 400, "invalid_request"},
		{"proxy-only: only proxies forwarded", proxyOnly, "/api/v1/info", "192.168.1.2:1", map[string]string{"X-Forwarded-For": "fd00::2", "X-Forwarded-Proto": "https"}, 400, "invalid_request"},
		{"lan: proxy names no client", lanBehindProxy, "/api/v1/info", "192.168.1.2:1", nil, 400, "invalid_request"},
		{"proxy-only: around the proxy", proxyOnly, "/api/v1/info", "192.168.1.10:1", nil, 403, "proxy_required"},
		{"proxy-only: health check from loopback", proxyOnly, "/healthz", "127.0.0.1:1", nil, 200, ""},
		{"proxy-only: health check with a loopback proxy", loopbackProxy, "/healthz", "127.0.0.1:1", nil, 200, ""},
		{"proxy-only: API through a loopback proxy still needs https", loopbackProxy, "/api/v1/info", "127.0.0.1:1", map[string]string{"X-Forwarded-For": "203.0.113.9"}, 403, "https_required"},
		{"lan: forwarded public client with port", lanBehindProxy, "/healthz", "192.168.1.2:1", map[string]string{"X-Forwarded-For": "203.0.113.9:4711"}, 403, "public_address_refused"},
		{"lan: forwarded bracketed IPv6", lanBehindProxy, "/healthz", "192.168.1.2:1", map[string]string{"X-Forwarded-For": "[2001:db8::9]"}, 403, "public_address_refused"},
		{"lan: forwarded garbage", lanBehindProxy, "/healthz", "192.168.1.2:1", map[string]string{"X-Forwarded-For": "unknown"}, 400, "invalid_request"},
		{"proxy-only: readyz from loopback", proxyOnly, "/readyz", "127.0.0.1:1", nil, 403, "proxy_required"},
		{"internet with own TLS: public client", ownTLS, "/healthz", "203.0.113.9:1", nil, 200, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, c.cfg)
			change := []func(*http.Request){from(c.peer)}
			for k, v := range c.hdr {
				change = append(change, header(k, v))
			}
			rec := f.do("GET", c.path, "", "", change...)
			if c.code != "" {
				wantProblem(t, rec, c.status, c.code)
			} else if rec.Code != c.status {
				t.Fatalf("got %d %s, want %d", rec.Code, rec.Body, c.status)
			}
		})
	}
}

func TestForwardedClient(t *testing.T) {
	f := newFixture(t, func(c *config.Config) { c.TrustedProxies = []string{"192.168.1.2/32", "192.168.1.3/32"} })
	// Two proxies in a chain: the client is the right-most untrusted entry, and
	// that's whom failures are counted against.
	rec := f.do("GET", "/api/v1/info", "frd_wrong", "", from("192.168.1.2:1"),
		header("X-Forwarded-For", "10.9.9.9, 192.168.1.77, 192.168.1.3"))
	wantProblem(t, rec, http.StatusUnauthorized, "token_invalid")
	if want := "client=192.168.1.77"; !strings.Contains(f.logs.String(), want) {
		t.Errorf("log %q lacks %s", f.logs.String(), want)
	}
}
