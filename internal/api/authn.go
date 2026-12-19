package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/ralph/fibre-recorder/internal/auth"
)

// Caller is who made a request: the admin token, or a paired device.
// Playback sessions remember it, so revoking a device ends them.
type Caller struct {
	DeviceID string
	Person   auth.Person
}

// String names the caller for logs.
func (c Caller) String() string {
	if c.Person.ID == auth.Admin {
		return "admin"
	}
	return "device " + c.DeviceID
}

type callerKey struct{}

// caller is the authenticated caller of a token route.
func caller(r *http.Request) Caller {
	c, _ := r.Context().Value(callerKey{}).(Caller)
	return c
}

// by is whose request it is.
func by(r *http.Request) string { return caller(r).Person.ID }

// limited refuses clients with too many failed attempts before anything
// else is looked at.
func (s *server) limited(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wait, blocked := s.Limiter.Blocked(clientIP(r)); blocked {
			tooManyFailures(w, wait)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authed lets a request through with the admin token or a device token.
func (s *server) authed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || token == "" { // the scheme is case-insensitive (RFC 9110)
			w.Header().Set("WWW-Authenticate", `Bearer realm="fibre-recorder"`)
			problem(w, http.StatusUnauthorized, codeUnauthorized, "send Authorization: Bearer <token>")
			return
		}
		c := Caller{Person: auth.Person{ID: auth.Admin, Name: auth.Admin}}
		if !s.Admin.Matches(token) {
			d, err := s.Auth.Authenticate(r.Context(), token)
			if errors.Is(err, auth.ErrBadToken) {
				s.failed(r)
				tokenInvalid(w)
				return
			}
			if err != nil {
				s.internalError(w, r, err)
				return
			}
			c = Caller{DeviceID: d.ID, Person: d.Person}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, c)))
	})
}

// failed counts a failed attempt and logs the one line fail2ban matches:
//
//	level=WARN msg="authentication failed" client=<address> route=<route>
//
// The route is the pattern, never the path (which can hold a session token).
func (s *server) failed(r *http.Request) {
	ip := clientIP(r)
	s.Limiter.Fail(ip)
	s.Log.Warn("authentication failed", "client", ip.String(), "route", r.Pattern)
}
