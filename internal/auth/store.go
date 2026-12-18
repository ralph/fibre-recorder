package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"slices"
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
	MaxPersonName   = 64
	// last_seen_at is written at most this often per device, so a client that
	// polls doesn't keep a NAS's disks awake.
	lastSeenEvery = time.Hour
)

var (
	ErrNotFound    = errors.New("not found")
	ErrInvalidCode = errors.New("pairing code is wrong, used or expired")
	ErrBadToken    = errors.New("token is unknown or revoked")
	ErrDeviceName  = fmt.Errorf("device_name must be 1 to %d characters without control characters", MaxDeviceName)
	ErrPersonName  = fmt.Errorf("person_name must be 1 to %d characters without control characters", MaxPersonName)
	// ErrPersonTaken is a name that somebody has, with a code that doesn't
	// prove it's them.
	ErrPersonTaken = errors.New("somebody has this name already: take another one, or a pairing code from their device or from the recorder itself")
)

// Admin is the person with the admin token.
const Admin = "admin"

// Person is whom recordings and playlists belong to (decision 34). Their
// devices come and go.
type Person struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Device is a paired client. One device token per client: Fibre Tuner pairs
// once per iCloud account and syncs the token to that account's devices.
type Device struct {
	ID         string
	Name       string
	Person     Person
	CreatedAt  time.Time
	LastSeenAt time.Time // zero until the token is first used
}

// Store keeps devices and pairing codes in the database.
type Store struct {
	db  *sql.DB
	clk clock.Clock
}

func New(db *sql.DB, clk clock.Clock) *Store { return &Store{db: db, clk: clk} }

// cleanName trims name and checks it: 1 to max characters, no control
// characters.
func cleanName(name string, max int) (string, bool) {
	name = strings.TrimSpace(name)
	n := utf8.RuneCountInString(name)
	return name, n > 0 && n <= max && utf8.ValidString(name) && !strings.ContainsFunc(name, unicode.IsControl)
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
	by, err := approver(ctx, tx, Approval{Device: byDevice}) // it may have been revoked since the request was authenticated
	if err != nil {
		return "", time.Time{}, err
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
			`INSERT INTO pairing_codes (code_hash, person_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
			hash(code), by, store.Time(now), store.Time(expires)); err != nil {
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

// Pair redeems code for a new device of somebody and returns the device and
// its token, which is shown only here. A wrong code counts against every
// code that is valid now, so guessing voids them (five tries). With an
// ErrPersonTaken, the code can be used again.
func (s *Store) Pair(ctx context.Context, code, device, person string) (Device, string, error) {
	device, ok := cleanName(device, MaxDeviceName)
	if !ok {
		return Device{}, "", ErrDeviceName
	}
	if person, ok = cleanName(person, MaxPersonName); !ok {
		return Device{}, "", ErrPersonName
	}
	tx, err := s.db.BeginTx(ctx, nil) // takes the write lock (_txlock=immediate)
	if err != nil {
		return Device{}, "", err
	}
	defer tx.Rollback()
	now := s.clk.Now() // after waiting for the lock, so a code can't outlive its expiry
	var codeID int64
	var madeBy string
	err = tx.QueryRowContext(ctx,
		`SELECT id, person_id FROM pairing_codes WHERE code_hash = ? AND used_at IS NULL AND expires_at > ? AND failures < ?`,
		hash(code), store.Time(now), maxCodeFailures).Scan(&codeID, &madeBy)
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
	who, err := claim(ctx, tx, person, madeBy, now)
	if err != nil {
		return Device{}, "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pairing_codes SET used_at = ? WHERE id = ?`, store.Time(now), codeID); err != nil {
		return Device{}, "", err
	}
	return addDevice(ctx, tx, device, who, now)
}

// addDevice adds a device of somebody, and commits.
func addDevice(ctx context.Context, tx *sql.Tx, name string, who Person, now time.Time) (Device, string, error) {
	d := Device{ID: uuid.Must(uuid.NewV7()).String(), Name: name, Person: who, CreatedAt: now}
	token := newToken(devicePrefix)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO devices (id, person_id, name, token_hash, created_at) VALUES (?, ?, ?, ?, ?)`,
		d.ID, who.ID, d.Name, hash(token), store.Time(now)); err != nil {
		return Device{}, "", err
	}
	return d, token, tx.Commit()
}

// approver returns the person of an approver, who is the maker of a code
// (decision 34b). A device that was revoked meanwhile is ErrBadToken.
func approver(ctx context.Context, tx *sql.Tx, by Approval) (string, error) {
	if by.Device == "" {
		return Admin, nil
	}
	var person string
	err := tx.QueryRowContext(ctx, `SELECT person_id FROM devices WHERE id = ? AND revoked_at IS NULL`, by.Device).Scan(&person)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrBadToken
	}
	return person, err
}

// MayApprove reports whether by may let a device of person pair: with
// ErrPersonTaken if the name is somebody else's (decision 34b).
func (s *Store) MayApprove(ctx context.Context, person string, by Approval) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // claim may add the person: only for a moment
	madeBy, err := approver(ctx, tx, by)
	if err != nil {
		return err
	}
	_, err = claim(ctx, tx, person, madeBy, s.clk.Now())
	return err
}

// PairApproved pairs the device of a request that by approved (decision 51),
// and returns it and its token, which is shown only here.
func (s *Store) PairApproved(ctx context.Context, r Request, by Approval) (Device, string, error) {
	tx, err := s.db.BeginTx(ctx, nil) // takes the write lock (_txlock=immediate)
	if err != nil {
		return Device{}, "", err
	}
	defer tx.Rollback()
	madeBy, err := approver(ctx, tx, by)
	if err != nil {
		return Device{}, "", err
	}
	now := s.clk.Now()
	who, err := claim(ctx, tx, r.PersonName, madeBy, now)
	if err != nil {
		return Device{}, "", err
	}
	return addDevice(ctx, tx, r.DeviceName, who, now)
}

// claim returns the person with a name, however it's capitalized, or a new
// one. A code that somebody made is good for themselves and for new people;
// the admin's is good for everybody but the admin.
func claim(ctx context.Context, tx *sql.Tx, name, madeBy string, now time.Time) (Person, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name FROM people ORDER BY id`)
	people, err := store.Collect(rows, err, func(row store.Scanner) (p Person, err error) { err = row.Scan(&p.ID, &p.Name); return p, err })
	if err != nil {
		return Person{}, err
	}
	people = slices.DeleteFunc(people, func(p Person) bool { return !strings.EqualFold(p.Name, name) })
	for _, p := range people {
		if p.ID != Admin && (madeBy == p.ID || madeBy == Admin) {
			return p, nil
		}
	}
	if len(people) > 0 {
		return Person{}, ErrPersonTaken
	}
	p := Person{uuid.Must(uuid.NewV7()).String(), name}
	_, err = tx.ExecContext(ctx, `INSERT INTO people (id, name, created_at) VALUES (?, ?, ?)`, p.ID, p.Name, store.Time(now))
	return p, err
}

// Authenticate finds the device that token belongs to.
func (s *Store) Authenticate(ctx context.Context, token string) (Device, error) {
	d, err := scanDevice(s.db.QueryRowContext(ctx,
		`SELECT `+deviceColumns+` FROM devices d WHERE token_hash = ? AND revoked_at IS NULL`, hash(token)))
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
		`SELECT `+deviceColumns+` FROM devices d WHERE revoked_at IS NULL AND id > ? ORDER BY id LIMIT ?`,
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

// Active reports whether a device is paired and not revoked.
func (s *Store) Active(ctx context.Context, id string) (bool, error) {
	var active bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM devices WHERE id = ? AND revoked_at IS NULL)`, id).Scan(&active)
	return active, err
}

// HasDevices reports whether any device is paired and not revoked.
func (s *Store) HasDevices(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM devices WHERE revoked_at IS NULL`).Scan(&n)
	return n > 0, err
}

// Revoke signs a device out: its token stops working at once, and so do the
// codes that could bring it back as the same person.
func (s *Store) Revoke(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var person string
	err = tx.QueryRowContext(ctx,
		`UPDATE devices SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL RETURNING person_id`, store.Time(s.clk.Now()), id).Scan(&person)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pairing_codes WHERE used_at IS NULL AND person_id = ?`, person); err != nil {
		return err
	}
	return tx.Commit()
}

// deviceColumns are what scanDevice reads.
const deviceColumns = `id, name, person_id, (SELECT name FROM people WHERE id = d.person_id), created_at, last_seen_at`

func scanDevice(row interface{ Scan(...any) error }) (Device, error) {
	var d Device
	var created string
	var seen sql.NullString
	if err := row.Scan(&d.ID, &d.Name, &d.Person.ID, &d.Person.Name, &created, &seen); err != nil {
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
