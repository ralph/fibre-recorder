package api

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"time"

	"fibre-recorder/internal/auth"
)

type deviceJSON struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
}

func toDeviceJSON(d auth.Device) deviceJSON {
	j := deviceJSON{ID: d.ID, Name: d.Name, CreatedAt: d.CreatedAt.UTC()}
	if !d.LastSeenAt.IsZero() {
		t := d.LastSeenAt.UTC()
		j.LastSeenAt = &t
	}
	return j
}

// pair is the one call without a token: a pairing code buys a device token.
func (s *server) pair(w http.ResponseWriter, r *http.Request) {
	if wait, blocked := s.Limiter.Blocked(clientIP(r)); blocked {
		tooManyFailures(w, wait)
		return
	}
	var req struct {
		Code       string `json:"code"`
		DeviceName string `json:"device_name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	d, token, err := s.Auth.Pair(r.Context(), req.Code, req.DeviceName)
	switch {
	case errors.Is(err, auth.ErrDeviceName):
		problem(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, auth.ErrInvalidCode):
		s.failed(r)
		problem(w, http.StatusForbidden, "pairing_code_invalid", "the pairing code is wrong, used or expired")
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.Log.Info("device paired", "device", d.ID, "name", d.Name, "client", clientIP(r).String())
		writeJSON(w, http.StatusCreated, map[string]string{"device_id": d.ID, "token": token})
	}
}

func (s *server) newPairingCode(w http.ResponseWriter, r *http.Request) {
	code, expires, err := s.Auth.NewPairingCode(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"code": code, "expires_at": expires.UTC()})
}

// Page sizes for lists.
const (
	defaultLimit = 50
	maxLimit     = 200
)

func (s *server) listDevices(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := defaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxLimit {
			problem(w, http.StatusBadRequest, "invalid_request", "limit must be 1 to "+strconv.Itoa(maxLimit))
			return
		}
		limit = n
	}
	var after string
	if c := q.Get("cursor"); c != "" {
		b, err := base64.RawURLEncoding.DecodeString(c)
		if err != nil {
			problem(w, http.StatusBadRequest, "invalid_request", "cursor is invalid")
			return
		}
		after = string(b)
	}
	devices, err := s.Auth.Devices(r.Context(), after, limit+1)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	resp := struct {
		Items      []deviceJSON `json:"items"`
		NextCursor string       `json:"next_cursor,omitempty"`
	}{Items: []deviceJSON{}}
	if len(devices) > limit {
		devices = devices[:limit]
		resp.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(devices[limit-1].ID))
	}
	for _, d := range devices {
		resp.Items = append(resp.Items, toDeviceJSON(d))
	}
	writeList(w, r, resp)
}

func (s *server) revokeDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.Auth.Revoke(r.Context(), id)
	switch {
	case errors.Is(err, auth.ErrNotFound):
		problem(w, http.StatusNotFound, "not_found", "no such device")
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.Log.Info("device revoked", "device", id)
		w.WriteHeader(http.StatusNoContent)
	}
}
