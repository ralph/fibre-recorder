package auth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/events"

	"github.com/google/uuid"
)

// Pairing and device rules (spec §8.1).
const (
	CodeTTL         = 5 * time.Minute
	maxCodeFailures = 5
	MaxDeviceName   = 64
	MaxPersonName   = 64
	// seen is written at most this often per device, so a client that polls
	// doesn't keep a NAS's disks awake.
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

// Store is the people and their devices, as their events add up (decision
// 47), and the pairing codes, which live only in memory.
type Store struct {
	w   *events.Writer
	clk clock.Clock

	mu      sync.RWMutex
	people  map[string]Person
	devices map[string]*device // revoked ones too
	tokens  map[string]string  // token hash → device, of those not revoked
	codes   map[string]*code   // code hash → code
}

type device struct {
	Device
	tokenHash []byte
	revoked   bool
}

// code is a pairing code: who made it, until when it's good, and how many
// wrong ones were tried while it was.
type code struct {
	person   string
	expires  time.Time
	failures int
}

// New returns the Store of a stream. It's read when the stream starts.
func New(w *events.Writer, clk clock.Clock) *Store {
	s := &Store{w: w, clk: clk, people: map[string]Person{Admin: {Admin, Admin}}, devices: map[string]*device{},
		tokens: map[string]string{}, codes: map[string]*code{}}
	w.Project(s.apply)
	return s
}

// The events of people and devices. Fields can be added; what a field means
// can't change.
const (
	topicPerson = "person"
	topicDevice = "device"
)

// joined is a new person.
type joined struct {
	Name string `json:"name"`
}

// paired is a new device of a person. Only the token's hash is kept.
type paired struct {
	Person    string `json:"person"`
	Name      string `json:"name"`
	TokenHash []byte `json:"token_hash"`
}

// seen is a device that used its token, at most once an hour.
type seen struct{}

// revoked is a device that was signed out.
type revoked struct{}

// apply takes over a commit.
func (s *Store) apply(c events.Commit) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range c.Events {
		switch {
		case e.Topic == topicPerson && e.Kind == "joined":
			var j joined
			if err := json.Unmarshal(e.Data, &j); err != nil {
				return fmt.Errorf("joined: %w", err)
			}
			s.people[e.ID] = Person{e.ID, j.Name}
		case e.Topic == topicDevice && e.Kind == "paired":
			var p paired
			if err := json.Unmarshal(e.Data, &p); err != nil {
				return fmt.Errorf("paired: %w", err)
			}
			s.devices[e.ID] = &device{Device: Device{ID: e.ID, Name: p.Name, Person: Person{ID: p.Person}, CreatedAt: c.At}, tokenHash: p.TokenHash}
			s.tokens[string(p.TokenHash)] = e.ID
		case e.Topic == topicDevice && e.Kind == "seen":
			if d := s.devices[e.ID]; d != nil {
				d.LastSeenAt = c.At
			}
		case e.Topic == topicDevice && e.Kind == "revoked":
			if d := s.devices[e.ID]; d != nil {
				d.revoked = true
				delete(s.tokens, string(d.tokenHash))
			}
		}
	}
	return nil
}

// commit is one command's events about one person or device.
func commit(by string, at time.Time, topic, id, kind string, data any) events.Commit {
	b, err := json.Marshal(data)
	if err != nil {
		panic(err) // only our own types
	}
	return events.Commit{ID: uuid.Must(uuid.NewV7()).String(), By: by, At: at,
		Events: []events.Event{{Topic: topic, ID: id, Kind: kind, Data: b}}}
}

// device returns a copy of a device as clients see it. s.mu is held.
func (s *Store) device(d *device) Device {
	out := d.Device
	out.Person = s.people[d.Person.ID]
	return out
}

// Name is what a person is called; "" for one there isn't.
func (s *Store) Name(id string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.people[id].Name
}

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
func (s *Store) NewPairingCode(_ context.Context, byDevice string) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clk.Now()
	by := Admin
	if byDevice != "" { // a revocation may have come since the request was authenticated
		d := s.devices[byDevice]
		if d == nil || d.revoked {
			return "", time.Time{}, ErrBadToken
		}
		by = d.Person.ID
	}
	maps.DeleteFunc(s.codes, func(_ string, c *code) bool { return !now.Before(c.expires) })
	for range 20 {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return "", time.Time{}, err
		}
		c := fmt.Sprintf("%06d", n.Int64())
		if s.codes[string(hash(c))] != nil {
			continue
		}
		expires := now.Add(CodeTTL)
		s.codes[string(hash(c))] = &code{person: by, expires: expires}
		return c, expires, nil
	}
	return "", time.Time{}, errors.New("no free pairing code: too many are active")
}

// DiscardPairingCodes voids every code not yet used.
func (s *Store) DiscardPairingCodes(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.codes)
	return nil
}

// valid returns the code that is good now, or nil. A wrong one counts
// against every code that is good now, so guessing voids them (five tries).
// s.mu is held.
func (s *Store) valid(c string, now time.Time) *code {
	maps.DeleteFunc(s.codes, func(_ string, c *code) bool { return !now.Before(c.expires) || c.failures >= maxCodeFailures })
	if k := s.codes[string(hash(c))]; k != nil {
		return k
	}
	for _, k := range s.codes {
		k.failures++
	}
	return nil
}

// Pair redeems code for a new device of somebody and returns the device and
// its token, which is shown only here. A wrong code counts against every
// code that is valid now, so guessing voids them (five tries). With an
// ErrPersonTaken, the code can be used again.
func (s *Store) Pair(ctx context.Context, c, name, person string) (Device, string, error) {
	name, ok := cleanName(name, MaxDeviceName)
	if !ok {
		return Device{}, "", ErrDeviceName
	}
	if person, ok = cleanName(person, MaxPersonName); !ok {
		return Device{}, "", ErrPersonName
	}
	if err := s.w.Lock(ctx); err != nil {
		return Device{}, "", err
	}
	defer s.w.Unlock()
	now := s.clk.Now() // after waiting for the lock, so a code can't outlive its expiry
	s.mu.Lock()
	k := s.valid(c, now)
	if k == nil {
		s.mu.Unlock()
		return Device{}, "", ErrInvalidCode
	}
	who, isNew, err := s.claim(person, k.person)
	s.mu.Unlock()
	if err != nil {
		return Device{}, "", err
	}
	var commits []events.Commit
	if isNew {
		commits = append(commits, commit(k.person, now, topicPerson, who.ID, "joined", joined{who.Name}))
	}
	d := Device{ID: uuid.Must(uuid.NewV7()).String(), Name: name, Person: who, CreatedAt: now}
	token := newToken(devicePrefix)
	commits = append(commits, commit(k.person, now, topicDevice, d.ID, "paired", paired{who.ID, d.Name, hash(token)}))
	if err := s.w.Write(ctx, commits...); err != nil {
		return Device{}, "", err
	}
	s.mu.Lock()
	delete(s.codes, string(hash(c))) // used
	s.mu.Unlock()
	return d, token, nil
}

// claim returns the person with a name, however it's capitalized, or a new
// one. A code that somebody made is good for themselves and for new people;
// the admin's is good for everybody but the admin. s.mu is held.
func (s *Store) claim(name, madeBy string) (p Person, isNew bool, err error) {
	var same []Person
	for _, p := range s.people {
		if strings.EqualFold(p.Name, name) {
			same = append(same, p)
		}
	}
	slices.SortFunc(same, func(a, b Person) int { return strings.Compare(a.ID, b.ID) })
	for _, p := range same {
		if p.ID != Admin && (madeBy == p.ID || madeBy == Admin) {
			return p, false, nil
		}
	}
	if len(same) > 0 {
		return Person{}, false, ErrPersonTaken
	}
	return Person{uuid.Must(uuid.NewV7()).String(), name}, true, nil
}

// Authenticate finds the device that token belongs to.
func (s *Store) Authenticate(ctx context.Context, token string) (Device, error) {
	d, stale, ok := s.lookUp(token)
	if !ok {
		return Device{}, ErrBadToken
	}
	if !stale {
		return d, nil
	}
	// Only written when it's stale, so most requests don't write.
	if err := s.w.Lock(ctx); err != nil {
		return Device{}, err
	}
	defer s.w.Unlock()
	if d, stale, ok = s.lookUp(token); !ok {
		return Device{}, ErrBadToken
	}
	if stale {
		now := s.clk.Now()
		if err := s.w.Write(ctx, commit(d.Person.ID, now, topicDevice, d.ID, "seen", seen{})); err != nil {
			return Device{}, err
		}
		d.LastSeenAt = now
	}
	return d, nil
}

// lookUp finds the device of a token, and whether it's time to note that it
// was seen.
func (s *Store) lookUp(token string) (d Device, stale, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.tokens[string(hash(token))]
	if !ok {
		return Device{}, false, false
	}
	d = s.device(s.devices[id])
	return d, s.clk.Now().Sub(d.LastSeenAt) >= lastSeenEvery, true
}

// Devices lists paired devices that aren't revoked, oldest first, starting
// after the device with id after ("" for the start).
func (s *Store) Devices(_ context.Context, after string, limit int) ([]Device, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []Device{}
	for _, id := range slices.Sorted(maps.Keys(s.devices)) {
		if d := s.devices[id]; !d.revoked && id > after && len(out) < limit {
			out = append(out, s.device(d))
		}
	}
	return out, nil
}

// HasDevices reports whether any device is paired and not revoked.
func (s *Store) HasDevices(context.Context) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.tokens) > 0, nil
}

// Revoke signs a device out: its token stops working at once, and so do the
// codes that could bring it back as the same person.
func (s *Store) Revoke(ctx context.Context, id string) error {
	if err := s.w.Lock(ctx); err != nil {
		return err
	}
	defer s.w.Unlock()
	s.mu.RLock()
	d := s.devices[id]
	s.mu.RUnlock()
	if d == nil || d.revoked {
		return ErrNotFound
	}
	if err := s.w.Write(ctx, commit(Admin, s.clk.Now(), topicDevice, id, "revoked", revoked{})); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.codes, func(_ string, c *code) bool { return c.person == d.Person.ID })
	return nil
}
