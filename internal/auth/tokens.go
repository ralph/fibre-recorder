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
	"os"
	"path/filepath"
	"strings"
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
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && create {
		t := newToken(adminPrefix)
		if err := writeNew(path, t+"\n"); err != nil {
			return AdminToken{}, false, fmt.Errorf("admin token: %w", err)
		}
		return AdminToken{hash(t)}, true, nil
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

// writeNew writes a new file atomically, refusing to replace one.
func writeNew(path, text string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".admin-token-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}
