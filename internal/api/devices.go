package api

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"fibre-recorder/internal/auth"
)

type deviceJSON struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Person     auth.Person `json:"person"`
	CreatedAt  time.Time   `json:"created_at"`
	LastSeenAt time.Time   `json:"last_seen_at,omitzero"`
}

// pair is the one call without a token: a pairing code buys a device token.
func (s *server) pair(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code       string `json:"code"`
		DeviceName string `json:"device_name"`
		PersonName string `json:"person_name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	d, token, err := s.Auth.Pair(r.Context(), req.Code, req.DeviceName, req.PersonName)
	switch {
	case errors.Is(err, auth.ErrDeviceName), errors.Is(err, auth.ErrPersonName):
		problem(w, http.StatusBadRequest, codeInvalidRequest, err.Error())
	case errors.Is(err, auth.ErrInvalidCode):
		s.failed(r)
		problem(w, http.StatusForbidden, codePairingCodeInvalid, "the pairing code is wrong, used or expired")
	case errors.Is(err, auth.ErrPersonTaken):
		problem(w, http.StatusConflict, codePersonTaken, err.Error())
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.Log.Info("device paired", "device", d.ID, "name", d.Name, "person", d.Person.ID, "client", clientIP(r).String())
		writeJSON(w, http.StatusCreated, map[string]any{"device_id": d.ID, "token": token, "person": d.Person})
	}
}

// proof shows a device that this is its recorder, before it sends its token
// (decision 35). Without a token; an unknown device counts as a failure.
func (s *server) proof(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID string `json:"device_id"`
		Nonce    string `json:"nonce"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	nonce, err := base64.RawURLEncoding.DecodeString(req.Nonce)
	if req.DeviceID == "" || err != nil || len(nonce) < 16 || len(nonce) > 64 {
		problem(w, http.StatusBadRequest, codeInvalidRequest, "send a device_id and a nonce of 16 to 64 bytes, base64url without padding")
		return
	}
	proof, revoked, err := s.Auth.Proof(r.Context(), s.ServerID, req.DeviceID, r.Host, req.Nonce)
	switch {
	case errors.Is(err, auth.ErrUnknownDevice):
		s.failed(r)
		problem(w, http.StatusNotFound, codeDeviceUnknown, "no device with this id")
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"server_id": s.ServerID, "proof": proof, "revoked": revoked})
	}
}

func (s *server) newPairingCode(w http.ResponseWriter, r *http.Request) {
	code, expires, err := s.Auth.NewPairingCode(r.Context(), caller(r).DeviceID)
	if errors.Is(err, auth.ErrBadToken) {
		tokenInvalid(w)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"code": code, "expires_at": expires.UTC()})
}

func (s *server) listDevices(w http.ResponseWriter, r *http.Request) {
	after, limit, ok := parsePage(w, r)
	if !ok {
		return
	}
	devices, err := s.Auth.Devices(r.Context(), after, limit+1)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	rows := make([]deviceJSON, len(devices))
	for i, d := range devices {
		rows[i] = deviceJSON(d)
	}
	writePage(w, r, rows, limit, func(d deviceJSON) string { return d.ID })
}

func (s *server) revokeDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Its sessions have to end as well, also if the client doesn't wait.
	err := s.Auth.Revoke(context.WithoutCancel(r.Context()), id)
	switch {
	case errors.Is(err, auth.ErrNotFound):
		problem(w, http.StatusNotFound, codeNotFound, "no such device")
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.Playback.EndDevice(id)
		s.Log.Info("device revoked", "device", id, "by", caller(r).String())
		w.WriteHeader(http.StatusNoContent)
	}
}
