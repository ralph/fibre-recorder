package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// maxBody caps request bodies.
const maxBody = 64 << 10

// problemCode is a problem's stable, machine-readable reason. Every code is
// in problemCodes and in the Problem.code enum of api/openapi.yaml.
type problemCode string

const (
	codeInvalidRequest       problemCode = "invalid_request"
	codeBodyTooLarge         problemCode = "body_too_large"
	codeUnauthorized         problemCode = "unauthorized"
	codeTokenInvalid         problemCode = "token_invalid"
	codeTooManyFailures      problemCode = "too_many_failures"
	codePairingCodeInvalid   problemCode = "pairing_code_invalid"
	codePersonTaken          problemCode = "person_taken"
	codeDeviceUnknown        problemCode = "device_unknown"
	codePairRequestGone      problemCode = "pair_request_gone"
	codePairRequestDenied    problemCode = "pair_request_denied"
	codeNumberWrong          problemCode = "number_wrong"
	codeNotFound             problemCode = "not_found"
	codeLimitReached         problemCode = "limit_reached"
	codePublicAddressRefused problemCode = "public_address_refused"
	codeProxyRequired        problemCode = "proxy_required"
	codeHTTPSRequired        problemCode = "https_required"
	codeConflict             problemCode = "conflict"
	codeInvalidState         problemCode = "invalid_state"
	codeKeyReused            problemCode = "idempotency_key_reused"
	codePlaylistInUse        problemCode = "playlist_in_use"
	codeInternal             problemCode = "internal"
)

var problemCodes = []problemCode{
	codeInvalidRequest, codeBodyTooLarge, codeUnauthorized, codeTokenInvalid, codeTooManyFailures,
	codePairingCodeInvalid, codePersonTaken, codeDeviceUnknown, codePairRequestGone, codePairRequestDenied, codeNumberWrong, codeNotFound, codeLimitReached, codePublicAddressRefused, codeProxyRequired,
	codeHTTPSRequired, codeConflict, codeInvalidState, codeKeyReused, codePlaylistInUse, codeInternal,
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	writeTyped(w, status, "application/json", v)
}

func writeTyped(w http.ResponseWriter, status int, contentType string, v any) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// problem writes an RFC 9457 problem. detail is for people and never holds
// secrets or paths.
func problem(w http.ResponseWriter, status int, code problemCode, detail string) {
	problemWith(w, status, code, detail, nil)
}

// problemWith adds members of its own to a problem.
func problemWith(w http.ResponseWriter, status int, code problemCode, detail string, more map[string]any) {
	p := map[string]any{
		"type":   "about:blank",
		"title":  http.StatusText(status),
		"status": status,
		"detail": detail,
		"code":   code,
	}
	maps.Copy(p, more)
	writeTyped(w, status, "application/problem+json", p)
}

// internalError logs err and answers 500 without details. It logs the route
// pattern, never the path, which can hold a session token (spec §8.3).
func (s *server) internalError(w http.ResponseWriter, r *http.Request, err error) {
	s.Log.Error("request failed", "route", r.Pattern, "err", err)
	problem(w, http.StatusInternalServerError, codeInternal, "see the server log")
}

// tokenInvalid refuses a token that never was one or is none any more.
func tokenInvalid(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="fibre-recorder", error="invalid_token"`)
	problem(w, http.StatusUnauthorized, codeTokenInvalid, "the token is unknown or was revoked")
}

// tooManyFailures answers 429 for a client the limiter refuses.
func tooManyFailures(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", fmt.Sprint(int(math.Ceil(wait.Seconds()))))
	problem(w, http.StatusTooManyRequests, codeTooManyFailures, "too many failed attempts from this address; try again later")
}

// bodyTimeout is how long a client may take to send a JSON body: without it,
// a client that stops mid-body would hold its connection open.
const bodyTimeout = 10 * time.Second

// decodeJSON reads one JSON object into v, answering 400 itself on error.
// The details never quote the body: a client that puts a secret in the wrong
// place must not get it back in a response that may end up in a log.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyTimeout)) // not supported in tests
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil && dec.Decode(&struct{}{}) != io.EOF {
		err = errors.New("body must be a single JSON object")
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			problem(w, http.StatusRequestEntityTooLarge, codeBodyTooLarge, "request body is too large")
		} else {
			problem(w, http.StatusBadRequest, codeInvalidRequest, jsonProblem(err))
		}
		return false
	}
	return true
}

// jsonProblem describes a decoding error without quoting the body.
func jsonProblem(err error) string {
	var syntax *json.SyntaxError
	var wrongType *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntax):
		return fmt.Sprintf("invalid JSON at byte %d", syntax.Offset)
	case errors.As(err, &wrongType) && wrongType.Field != "":
		return fmt.Sprintf("field %q has the wrong type", wrongType.Field) // a field of ours, not the client's
	case errors.Is(err, io.EOF):
		return "the body is empty"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "the JSON ends early"
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return "the body has a field this endpoint doesn't take"
	case strings.HasPrefix(err.Error(), "body must be"):
		return err.Error()
	}
	return "the body must be a JSON object"
}

// Page sizes for lists (spec §7: cursor pagination with stable order).
const (
	defaultLimit = 50
	maxLimit     = 200
)

// parsePage reads ?limit= and ?cursor=, answering 400 itself on error. The
// cursor is opaque to clients: the base64url of the last row's sort key.
func parsePage(w http.ResponseWriter, r *http.Request) (after string, limit int, ok bool) {
	q := r.URL.Query()
	limit = defaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxLimit {
			problem(w, http.StatusBadRequest, codeInvalidRequest, "limit must be 1 to "+strconv.Itoa(maxLimit))
			return "", 0, false
		}
		limit = n
	}
	b, err := base64.RawURLEncoding.DecodeString(q.Get("cursor"))
	if err != nil {
		problem(w, http.StatusBadRequest, codeInvalidRequest, "cursor is invalid")
		return "", 0, false
	}
	return string(b), limit, true
}

// writePage answers with one page of rows. rows holds up to limit+1 entries
// (fetch one more than asked to learn whether another page follows); key is
// the sort key a cursor continues after.
func writePage[T any](w http.ResponseWriter, r *http.Request, rows []T, limit int, key func(T) string) {
	page := struct {
		Items      []T    `json:"items"`
		NextCursor string `json:"next_cursor,omitempty"`
	}{Items: rows}
	if len(rows) > limit {
		page.Items = rows[:limit]
		page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(key(rows[limit-1])))
	}
	if page.Items == nil {
		page.Items = []T{}
	}
	writeList(w, r, page)
}

// writeList answers with v and an ETag, or 304 if the client has it.
func writeList(w http.ResponseWriter, r *http.Request, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		panic(err) // only this package's own types get here
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	for _, t := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		if t = strings.TrimPrefix(strings.TrimSpace(t), "W/"); t == etag || t == "*" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(append(body, '\n'))
}
