package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
)

// ErrBadNonce is a nonce that isn't 16 to 64 bytes, base64url without padding.
var ErrBadNonce = errors.New("the nonce must be 16 to 64 bytes, base64url without padding")

// Proof shows a device that this is the recorder that paired it, before the
// device sends its token there (decision 35). A revoked device gets one too,
// so it can believe that it was revoked; an unknown one is ErrNotFound.
func (s *Store) Proof(ctx context.Context, serverID, deviceID, host, nonce string) (proof string, revoked bool, err error) {
	var buf [64]byte
	if len(nonce) > base64.RawURLEncoding.EncodedLen(len(buf)) {
		return "", false, ErrBadNonce
	}
	// Strict and canonical: one spelling for each nonce, and no line breaks in the signed lines.
	n, err := base64.RawURLEncoding.Strict().Decode(buf[:], []byte(nonce))
	if err != nil || n < 16 || base64.RawURLEncoding.EncodeToString(buf[:n]) != nonce {
		return "", false, ErrBadNonce
	}
	// Revoked devices included, unlike Authenticate: their hash stays stored.
	var key []byte
	err = s.db.QueryRowContext(ctx, `SELECT token_hash, revoked_at IS NOT NULL FROM devices WHERE id = ?`, deviceID).
		Scan(&key, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, ErrNotFound
	}
	if err != nil {
		return "", false, err
	}
	return proofFor(key, serverID, deviceID, host, nonce, revoked), revoked, nil
}

// ProofFor is the proof as the device works it out from its token.
func ProofFor(token, serverID, deviceID, host, nonce string, revoked bool) string {
	return proofFor(hash(token), serverID, deviceID, host, nonce, revoked)
}

// proofFor is HMAC-SHA256, keyed with the token's hash, over the format's
// name, the server id, the device id, the Host, the nonce and whether the
// device is revoked, one per line: nobody in between can change any of them.
func proofFor(tokenHash []byte, serverID, deviceID, host, nonce string, revoked bool) string {
	status := "active"
	if revoked {
		status = "revoked"
	}
	mac := hmac.New(sha256.New, tokenHash)
	mac.Write([]byte(strings.Join([]string{"fibre-recorder proof v1", serverID, deviceID, strings.ToLower(host), nonce, status}, "\n")))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
