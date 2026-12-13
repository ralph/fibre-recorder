package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/store"

	"github.com/google/uuid"
)

// Pairing and device rules (spec §8.1).
const (
	CodeTTL         = 5 * time.Minute
	maxCodeFailures = 5
	MaxDeviceName   = 64
	// last_seen_at is written at most this often per device, so a client that
	// polls doesn't keep a NAS's disks awake.
	lastSeenEvery = time.Hour
)

var (
	ErrNotFound    = errors.New("not found")
	ErrInvalidCode = errors.New("pairing code is wrong, used or expired")
	ErrBadToken    = errors.New("token is unknown or revoked")
	ErrDeviceName  = fmt.Errorf("device_name must be 1 to %d characters without control characters", MaxDeviceName)
)

// Device is a paired client. One device token per client: Fibre Tuner pairs
// once per iCloud account and syncs the token to that account's devices.
type Device struct {
	ID         string
	Name       string
	CreatedAt  time.Time
	LastSeenAt time.Time // zero until the token is first used
}

// Store keeps devices and pairing codes in the database.
type Store struct {
	db  *sql.DB
	clk clock.Clock
}

func New(db *sql.DB, clk clock.Clock) *Store { return &Store{db: db, clk: clk} }

// CleanDeviceName trims name and checks it: 1 to MaxDeviceName characters,
// no control characters.
func CleanDeviceName(name string) (string, error) {
	name = strings.TrimSpace(name)
	n := utf8.RuneCountInString(name)
	if n == 0 || n > MaxDeviceName || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return "", ErrDeviceName
	}
	return name, nil
}

// NewPairingCode makes a six-digit, single-use code valid for CodeTTL.
// byDevice is the device asking for it ("" for the admin): if it has been
// revoked meanwhile, the error is ErrBadToken.
func (s *Store) NewPairingCode(ctx context.Context, byDevice string) (string, time.Time, error) {
	tx, err := s.db.BeginTx(ctx, nil) // takes the write lock (_txlock=immediate)
	if err != nil {
		return "", time.Time{}, err
	}
	defer tx.Rollback()
	now := s.clk.Now()
	expires := now.Add(CodeTTL)
	if byDevice != "" { // a revocation may have committed since the request was authenticated
		var active int
		if err := tx.QueryRowContext(ctx,
			`SELECT count(*) FROM devices WHERE id = ? AND revoked_at IS NULL`, byDevice).Scan(&active); err != nil {
			return "", time.Time{}, err
		}
		if active == 0 {
			return "", time.Time{}, ErrBadToken
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pairing_codes WHERE expires_at <= ?`, store.Time(now)); err != nil {
		return "", time.Time{}, err
	}
	for range 20 {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return "", time.Time{}, err
		}
		code := fmt.Sprintf("%06d", n.Int64())
		var clash int
		if err := tx.QueryRowContext(ctx,
			`SELECT count(*) FROM pairing_codes WHERE code_hash = ? AND used_at IS NULL AND expires_at > ?`,
			hash(code), store.Time(now)).Scan(&clash); err != nil {
			return "", time.Time{}, err
		}
		if clash > 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO pairing_codes (code_hash, created_at, expires_at) VALUES (?, ?, ?)`,
			hash(code), store.Time(now), store.Time(expires)); err != nil {
			return "", time.Time{}, err
		}
		return code, expires, tx.Commit()
	}
	return "", time.Time{}, errors.New("no free pairing code: too many are active")
}

// DiscardPairingCodes voids every code not yet used.
func (s *Store) DiscardPairingCodes(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pairing_codes WHERE used_at IS NULL`)
	return err
}

// Pair redeems code for a new device named name and returns the device and
// its token, which is shown only here. A wrong code counts against every
// code that is valid now, so guessing voids them (five tries).
func (s *Store) Pair(ctx context.Context, code, name string) (Device, string, error) {
	name, err := CleanDeviceName(name)
	if err != nil {
		return Device{}, "", err
	}
	tx, err := s.db.BeginTx(ctx, nil) // takes the write lock (_txlock=immediate)
	if err != nil {
		return Device{}, "", err
	}
	defer tx.Rollback()
	now := s.clk.Now() // after waiting for the lock, so a code can't outlive its expiry
	var codeID int64
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM pairing_codes WHERE code_hash = ? AND used_at IS NULL AND expires_at > ? AND failures < ?`,
		hash(code), store.Time(now), maxCodeFailures).Scan(&codeID)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx,
			`UPDATE pairing_codes SET failures = failures + 1 WHERE used_at IS NULL AND expires_at > ?`,
			store.Time(now)); err != nil {
			return Device{}, "", err
		}
		if err := tx.Commit(); err != nil {
			return Device{}, "", err
		}
		return Device{}, "", ErrInvalidCode
	}
	if err != nil {
		return Device{}, "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pairing_codes SET used_at = ? WHERE id = ?`, store.Time(now), codeID); err != nil {
		return Device{}, "", err
	}
	d := Device{ID: uuid.Must(uuid.NewV7()).String(), Name: name, CreatedAt: now}
	token := newToken(devicePrefix)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO devices (id, name, token_hash, created_at) VALUES (?, ?, ?, ?)`,
		d.ID, d.Name, hash(token), store.Time(now)); err != nil {
		return Device{}, "", err
	}
	return d, token, tx.Commit()
}

// Authenticate finds the device that token belongs to.
func (s *Store) Authenticate(ctx context.Context, token string) (Device, error) {
	d, err := scanDevice(s.db.QueryRowContext(ctx,
		`SELECT `+deviceColumns+` FROM devices WHERE token_hash = ? AND revoked_at IS NULL`, hash(token)))
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, ErrBadToken
	}
	if err != nil {
		return Device{}, err
	}
	// Only write when the stored time is stale, so most requests don't write.
	if now := s.clk.Now(); now.Sub(d.LastSeenAt) >= lastSeenEvery {
		if _, err := s.db.ExecContext(ctx, `UPDATE devices SET last_seen_at = ? WHERE id = ?`, store.Time(now), d.ID); err != nil {
			return Device{}, err
		}
		d.LastSeenAt = now
	}
	return d, nil
}

// Devices lists paired devices that aren't revoked, oldest first, starting
// after the device with id after ("" for the start).
func (s *Store) Devices(ctx context.Context, after string, limit int) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+deviceColumns+` FROM devices WHERE revoked_at IS NULL AND id > ? ORDER BY id LIMIT ?`,
		after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Device{}
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// HasDevices reports whether any device is paired and not revoked.
func (s *Store) HasDevices(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM devices WHERE revoked_at IS NULL`).Scan(&n)
	return n > 0, err
}

// Revoke signs a device out: its token stops working at once.
func (s *Store) Revoke(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE devices SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, store.Time(s.clk.Now()), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Active reports whether a device is paired and not revoked.
func (s *Store) Active(ctx context.Context, id string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM devices WHERE id = ? AND revoked_at IS NULL`, id).Scan(&n)
	return n > 0, err
}

// deviceColumns are what scanDevice reads.
const deviceColumns = `id, name, created_at, last_seen_at`

func scanDevice(row interface{ Scan(...any) error }) (Device, error) {
	var d Device
	var created string
	var seen sql.NullString
	if err := row.Scan(&d.ID, &d.Name, &created, &seen); err != nil {
		return Device{}, err
	}
	var err error
	if d.CreatedAt, err = store.ParseTime(created); err != nil {
		return Device{}, err
	}
	if seen.Valid {
		d.LastSeenAt, err = store.ParseTime(seen.String)
	}
	return d, err
}
