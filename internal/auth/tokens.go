// Package auth holds the admin token, paired devices, pairing codes and the
// limit on failed attempts (spec §8.1).
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"strings"

	"github.com/ralph/fibre-recorder/internal/fsutil"
)

// Token prefixes make leaked tokens easy to recognise (and to scan for).
const (
	adminPrefix  = "fra_"
	devicePrefix = "frd_"
)

// minAdminToken is the shortest admin token accepted from a file.
const minAdminToken = 32

// newToken returns prefix plus 256 random bits, base64url encoded.
func newToken(prefix string) string {
	b := make([]byte, 32)
	rand.Read(b) // never fails (crypto/rand panics if the system source does)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// newNumber returns six random digits, for pairing codes and pair requests.
func newNumber() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// hash is how tokens and codes are stored and compared.
func hash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

// AdminToken is the token for the CLI and curl. It never prints.
type AdminToken struct{ hash []byte }

// Matches reports, in constant time, whether token is the admin token.
func (a AdminToken) Matches(token string) bool {
	return len(a.hash) > 0 && subtle.ConstantTimeCompare(hash(token), a.hash) == 1
}

// LoadAdminToken reads the admin token from path. If the file doesn't exist
// and create is true, it makes a new token there (mode 0600) and reports
// created. A configured file (Docker secret) is never created.
func LoadAdminToken(path string, create bool) (tok AdminToken, created bool, err error) {
	if create { // the default file: ours to keep private
		if err := ensurePrivate(path); err != nil {
			return AdminToken{}, false, fmt.Errorf("admin token: %w", err)
		}
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && create {
		t := newToken(adminPrefix)
		werr := fsutil.WriteNew(path, []byte(t+"\n"))
		if werr == nil {
			return AdminToken{hash(t)}, true, nil
		}
		if !errors.Is(werr, fs.ErrExist) {
			return AdminToken{}, false, fmt.Errorf("admin token: %w", werr)
		}
		b, err = os.ReadFile(path) // another process made it first
	}
	if err != nil {
		return AdminToken{}, false, fmt.Errorf("admin token: %w", err)
	}
	t := strings.TrimSpace(string(b))
	if len(t) < minAdminToken {
		return AdminToken{}, false, fmt.Errorf("admin token in %s: needs at least %d characters", path, minAdminToken)
	}
	return AdminToken{hash(t)}, false, nil
}

// ensurePrivate makes an existing file at path owner-only (a restored backup
// may have lost its mode) and refuses anything but a regular file.
func ensurePrivate(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return os.Chmod(path, 0o600)
	}
	return nil
}
