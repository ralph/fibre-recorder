package api

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/ralph/fibre-recorder/internal/auth"
)

// waitFor is how long one wait for an approval lasts at most.
const waitFor = 25 * time.Second

var sixDigits = regexp.MustCompile(`^[0-9]{6}$`)

type pairRequestJSON struct {
	ID         string    `json:"id"`
	DeviceName string    `json:"device_name"`
	PersonName string    `json:"person_name"`
	Client     string    `json:"client"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

func toPairRequestJSON(r auth.Request) pairRequestJSON {
	return pairRequestJSON{r.ID, r.DeviceName, r.PersonName, r.Client.String(), r.CreatedAt.UTC(), r.ExpiresAt.UTC()}
}

// pairRequestsOff answers for a recorder that takes no requests, as
// pairing.requests_from_internet decides (decision 51g).
func (s *server) pairRequestsOff(w http.ResponseWriter) bool {
	if s.Config().PairRequests() {
		return false
	}
	problem(w, http.StatusNotFound, codeNotFound, `pair requests need exposure = "lan" or pairing.requests_from_internet = true`)
	return true
}

// askToPair is a new device asking to be paired (decision 51a). Each request
// counts against the client like a failed attempt, which bounds how many
// one address can make.
func (s *server) askToPair(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceName string `json:"device_name"`
		PersonName string `json:"person_name"`
	}
	if !decodeJSON(w, r, &req) || s.pairRequestsOff(w) {
		return
	}
	ip := clientIP(r)
	asked, secret, number, err := s.Requests.Ask(req.DeviceName, req.PersonName, ip)
	switch {
	case errors.Is(err, auth.ErrDeviceName), errors.Is(err, auth.ErrPersonName):
		problem(w, http.StatusBadRequest, codeInvalidRequest, err.Error())
	case errors.Is(err, auth.ErrTooManyRequests):
		problem(w, http.StatusConflict, codeLimitReached, err.Error())
	case err != nil:
		s.internalError(w, r, err)
	default:
		// Not s.failed: that logs the line fail2ban bans on, for an honest ask.
		s.Limiter.Fail(ip)
		s.Log.Info("pair request", "request", asked.ID, "name", asked.DeviceName, "client", ip.String())
		writeJSON(w, http.StatusCreated, map[string]any{
			"id": asked.ID, "secret": secret, "number": number, "expires_at": asked.ExpiresAt.UTC(),
		})
	}
}

// waitToPair waits for a request's approval, for its device (decision 51d).
func (s *server) waitToPair(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Secret string `json:"secret"`
	}
	if !decodeJSON(w, r, &req) || s.pairRequestsOff(w) {
		return
	}
	if req.Secret == "" {
		problem(w, http.StatusBadRequest, codeInvalidRequest, "secret is missing")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() { // a recorder that stops ends the wait, as the client going does
		select {
		case <-s.Done:
			cancel()
		case <-ctx.Done():
		}
	}()
	asked, by, err := s.Requests.Wait(ctx, r.PathValue("id"), req.Secret, waitFor)
	switch {
	case errors.Is(err, auth.ErrRequestGone):
		s.failed(r)
		requestGone(w)
	case errors.Is(err, auth.ErrDenied):
		problem(w, http.StatusForbidden, codePairRequestDenied, err.Error())
	case err != nil:
		s.internalError(w, r, err)
	case by == nil:
		writeJSON(w, http.StatusOK, map[string]any{"status": "pending", "expires_at": asked.ExpiresAt.UTC()})
	case !s.pairRequestsOff(w): // switched off meanwhile: the approval is spent
		s.pairApproved(w, r, asked, *by)
	}
}

// pairApproved pairs the device of an approved request, and answers it with
// the token.
func (s *server) pairApproved(w http.ResponseWriter, r *http.Request, asked auth.Request, by auth.Approval) {
	// The client may go meanwhile: the approval is spent either way.
	d, token, err := s.Auth.PairApproved(context.WithoutCancel(r.Context()), asked, by)
	switch {
	case errors.Is(err, auth.ErrPersonTaken):
		problem(w, http.StatusConflict, codePersonTaken, err.Error())
	case errors.Is(err, auth.ErrBadToken): // the approver was revoked meanwhile
		problem(w, http.StatusForbidden, codePairRequestDenied, "the device that approved it was revoked")
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.Log.Info("device paired", "device", d.ID, "name", d.Name, "person", d.Person.ID, "client", clientIP(r).String(), "request", asked.ID)
		writeJSON(w, http.StatusCreated, map[string]any{"device_id": d.ID, "token": token, "person": d.Person})
	}
}

func requestGone(w http.ResponseWriter) {
	problem(w, http.StatusNotFound, codePairRequestGone, "no such pair request: it expired, was answered, or the recorder restarted")
}

func (s *server) listPairRequests(w http.ResponseWriter, _ *http.Request) {
	if s.pairRequestsOff(w) {
		return
	}
	open := s.Requests.Open()
	items := make([]pairRequestJSON, len(open))
	for i, r := range open {
		items[i] = toPairRequestJSON(r)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// approvePairRequest is a paired device letting a new one in, with the
// number the new one shows (decision 51c).
func (s *server) approvePairRequest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Number string `json:"number"`
	}
	if !decodeJSON(w, r, &req) || s.pairRequestsOff(w) {
		return
	}
	if !sixDigits.MatchString(req.Number) {
		problem(w, http.StatusBadRequest, codeInvalidRequest, "number must be six digits")
		return
	}
	id := r.PathValue("id")
	switch err := s.approve(r, id, req.Number); {
	case errors.Is(err, auth.ErrRequestGone):
		requestGone(w)
	case errors.Is(err, auth.ErrWrongNumber):
		problem(w, http.StatusForbidden, codeNumberWrong, "that is not the number the new device shows; after 3 wrong ones the request is gone")
	case errors.Is(err, auth.ErrPersonTaken):
		problem(w, http.StatusConflict, codePersonTaken, "somebody else has this name: only they or the admin can let a device of theirs in")
	case errors.Is(err, auth.ErrBadToken):
		tokenInvalid(w)
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.Log.Info("pair request approved", "request", id, "by", caller(r).String())
		w.WriteHeader(http.StatusNoContent)
	}
}

// approve checks the number, whether the caller may let somebody of that name
// in, and approves the request.
func (s *server) approve(r *http.Request, id, number string) error {
	asked, err := s.Requests.Check(id, number)
	if err != nil {
		return err
	}
	by := auth.Approval{Device: caller(r).DeviceID}
	if err := s.Auth.MayApprove(r.Context(), asked.PersonName, by); err != nil {
		return err
	}
	return s.Requests.Approve(id, by)
}

func (s *server) denyPairRequest(w http.ResponseWriter, r *http.Request) {
	if s.pairRequestsOff(w) {
		return
	}
	id := r.PathValue("id")
	if err := s.Requests.Deny(id); err != nil {
		requestGone(w)
		return
	}
	s.Log.Info("pair request turned down", "request", id, "by", caller(r).String())
	w.WriteHeader(http.StatusNoContent)
}
