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

// ErrUnknownDevice is a device id the recorder never paired.
var ErrUnknownDevice = errors.New("no device with this id")

// Proof shows a device that this is the recorder that paired it, before the
// device sends its token there (decision 35): an HMAC keyed with the stored
// hash of the device's token, over the server id, the device id, the address
// the request came to and the device's nonce. A revoked device gets one too,
// so it can believe that it was revoked.
func (s *Store) Proof(ctx context.Context, serverID, deviceID, host, nonce string) (proof string, revoked bool, err error) {
	var key []byte
	err = s.db.QueryRowContext(ctx, `SELECT token_hash, revoked_at IS NOT NULL FROM devices WHERE id = ?`, deviceID).
		Scan(&key, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, ErrUnknownDevice
	}
	if err != nil {
		return "", false, err
	}
	return ProofFor(key, serverID, deviceID, host, nonce), revoked, nil
}

// ProofFor is the proof for a token's hash, as the device works it out too.
func ProofFor(tokenHash []byte, serverID, deviceID, host, nonce string) string {
	mac := hmac.New(sha256.New, tokenHash)
	mac.Write([]byte(strings.Join([]string{"fibre-recorder proof v1", serverID, deviceID, strings.ToLower(host), nonce}, "\n")))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// TokenHash is what the recorder stores of a token, and the key of its proofs.
func TokenHash(token string) []byte { return hash(token) }
