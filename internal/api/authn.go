package api

import (
	"errors"
	"net/http"
	"strings"

	"fibre-recorder/internal/auth"
)

// authed lets a request through with the admin token or a device token.
// Clients with too many failures are refused before their token is looked at.
func (s *server) authed(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wait, blocked := s.Limiter.Blocked(clientIP(r)); blocked {
			tooManyFailures(w, wait)
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="fibre-recorder"`)
			problem(w, http.StatusUnauthorized, "unauthorized", "send Authorization: Bearer <token>")
			return
		}
		if s.Admin.Matches(token) {
			h(w, r)
			return
		}
		_, err := s.Auth.Authenticate(r.Context(), token)
		if errors.Is(err, auth.ErrBadToken) {
			s.failed(r)
			w.Header().Set("WWW-Authenticate", `Bearer realm="fibre-recorder", error="invalid_token"`)
			problem(w, http.StatusUnauthorized, "token_invalid", "the token is unknown or was revoked")
			return
		}
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		h(w, r)
	})
}

// failed counts a failed attempt and logs the one line fail2ban matches:
//
//	level=WARN msg="authentication failed" client=<address> path=<path>
func (s *server) failed(r *http.Request) {
	ip := clientIP(r)
	s.Limiter.Fail(ip)
	s.Log.Warn("authentication failed", "client", ip.String(), "path", r.URL.Path)
}
