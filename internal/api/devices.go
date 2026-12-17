package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/events"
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

type proofJSON struct {
	ServerID string `json:"server_id"`
	Proof    string `json:"proof"`
	Revoked  bool   `json:"revoked"`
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
	// Only where public clients are refused: through the internet's way in,
	// whoever names the home address as Host could pass an app's question on.
	if s.Config().Exposure != "lan" {
		problem(w, http.StatusNotFound, codeNotFound, `proofs are given with exposure = "lan" only`)
		return
	}
	proof, revoked, err := s.Auth.Proof(s.ServerID, req.DeviceID, r.Host, req.Nonce)
	switch {
	case errors.Is(err, auth.ErrBadNonce):
		problem(w, http.StatusBadRequest, codeInvalidRequest, err.Error())
	case errors.Is(err, auth.ErrNotFound):
		s.failed(r)
		problem(w, http.StatusNotFound, codeDeviceUnknown, "no device with this id")
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, proofJSON{s.ServerID, proof, revoked})
	}
}

func (s *server) newPairingCode(w http.ResponseWriter, r *http.Request) {
	code, expires, err := s.Auth.NewPairingCode(caller(r).DeviceID)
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
	devices := s.Auth.Devices(after, limit+1)
	rows := make([]deviceJSON, len(devices))
	for i, d := range devices {
		rows[i] = deviceJSON(d)
	}
	writePage(w, r, rows, limit, func(d deviceJSON) string { return d.ID })
}

func (s *server) revokeDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Its sessions have to end as well, also if the client doesn't wait.
	err := s.Auth.Revoke(context.WithoutCancel(r.Context()), by(r), id)
	if errors.Is(err, events.ErrUnsure) {
		// It may be revoked, and then a retry finds nothing to revoke: its
		// sessions end now.
		s.Playback.EndDevice(id)
		s.channels.endDevice(id)
	}
	switch {
	case errors.Is(err, auth.ErrNotFound):
		problem(w, http.StatusNotFound, codeNotFound, "no such device")
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.Playback.EndDevice(id)
		s.channels.endDevice(id)
		s.Log.Info("device revoked", "device", id, "by", caller(r).String())
		w.WriteHeader(http.StatusNoContent)
	}
}
