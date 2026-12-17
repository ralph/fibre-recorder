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
	id, name, person     string
	created, lastSeen    time.Time
	tokenHash            []byte
	revoked, seenPending bool // seenPending: a request is writing seen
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

// apply takes over a commit. seen and revoked have no data.
func (s *Store) apply(c events.Commit) error {
	if t := c.Events[0].Topic; t != topicPerson && t != topicDevice { // a commit is about one thing
		return nil
	}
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
			s.devices[e.ID] = &device{id: e.ID, name: p.Name, person: p.Person, created: c.At, tokenHash: p.TokenHash}
			s.tokens[string(p.TokenHash)] = e.ID
		case e.Topic == topicDevice && e.Kind == "seen":
			if d := s.devices[e.ID]; d != nil {
				d.lastSeen = c.At
			}
		case e.Topic == topicDevice && e.Kind == "revoked":
			if d := s.devices[e.ID]; d != nil {
				d.revoked = true
				delete(s.tokens, string(d.tokenHash))
				// Also the codes made until now, while it was being
				// revoked: none of them may bring it back as the same person.
				maps.DeleteFunc(s.codes, func(_ string, c *code) bool { return c.person == d.person })
			}
		}
	}
	return nil
}

// commit is one command's event about one person or device.
func commit(by string, at time.Time, topic, id, kind string, data any) events.Commit {
	var b json.RawMessage
	if data != nil {
		var err error
		if b, err = json.Marshal(data); err != nil {
			panic(err) // only our own types
		}
	}
	return events.Commit{By: by, At: at, Events: []events.Event{{Topic: topic, ID: id, Kind: kind, Data: b}}}
}

// public returns a device as clients see it. s.mu is held.
func (s *Store) public(d *device) Device {
	return Device{ID: d.id, Name: d.name, Person: s.people[d.person], CreatedAt: d.created, LastSeenAt: d.lastSeen}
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
func (s *Store) NewPairingCode(byDevice string) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clk.Now()
	by := Admin
	if byDevice != "" { // a revocation may have come since the request was authenticated
		d := s.devices[byDevice]
		if d == nil || d.revoked {
			return "", time.Time{}, ErrBadToken
		}
		by = d.person
	}
	s.prune(now)
	for range 20 {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return "", time.Time{}, err
		}
		c := fmt.Sprintf("%06d", n.Int64())
		if h := hash(c); s.codes[string(h)] == nil {
			expires := now.Add(CodeTTL)
			s.codes[string(h)] = &code{person: by, expires: expires}
			return c, expires, nil
		}
	}
	return "", time.Time{}, errors.New("no free pairing code: too many are active")
}

// prune forgets the codes that are no longer good. s.mu is held.
func (s *Store) prune(now time.Time) {
	maps.DeleteFunc(s.codes, func(_ string, c *code) bool { return !now.Before(c.expires) || c.failures >= maxCodeFailures })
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
	var d Device
	token := newToken(devicePrefix)
	err := s.w.Do(ctx, func() ([]events.Commit, error) {
		now := s.clk.Now() // after waiting for the lock, so a code can't outlive its expiry
		s.mu.Lock()
		defer s.mu.Unlock()
		s.prune(now)
		h := hash(c)
		k := s.codes[string(h)]
		if k == nil {
			for _, k := range s.codes {
				k.failures++
			}
			return nil, ErrInvalidCode
		}
		who, isNew, err := s.claim(person, k.person)
		if err != nil {
			return nil, err
		}
		delete(s.codes, string(h)) // used, also if writing fails
		var commits []events.Commit
		if isNew {
			commits = append(commits, commit(k.person, now, topicPerson, who.ID, "joined", joined{who.Name}))
		}
		d = Device{ID: uuid.Must(uuid.NewV7()).String(), Name: name, Person: who, CreatedAt: now}
		return append(commits, commit(k.person, now, topicDevice, d.ID, "paired", paired{who.ID, d.Name, hash(token)})), nil
	})
	if err != nil {
		return Device{}, "", err
	}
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

// Authenticate finds the device that token belongs to. Once an hour it
// notes that the device was seen: one request writes that, and the others
// meanwhile don't wait for it.
func (s *Store) Authenticate(ctx context.Context, token string) (Device, error) {
	h := hash(token)
	now := s.clk.Now()
	s.mu.Lock()
	id, ok := s.tokens[string(h)]
	if !ok {
		s.mu.Unlock()
		return Device{}, ErrBadToken
	}
	d := s.devices[id]
	out := s.public(d)
	write := !d.seenPending && now.Sub(d.lastSeen) >= lastSeenEvery
	d.seenPending = d.seenPending || write
	s.mu.Unlock()
	if !write {
		return out, nil
	}
	err := s.w.Do(ctx, func() ([]events.Commit, error) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if d.revoked {
			return nil, ErrBadToken
		}
		if now.Sub(d.lastSeen) < lastSeenEvery { // an earlier write was unsure, but went in
			return nil, nil
		}
		return []events.Commit{commit(d.person, now, topicDevice, id, "seen", nil)}, nil
	})
	s.mu.Lock()
	d.seenPending = false
	s.mu.Unlock()
	switch {
	case errors.Is(err, ErrBadToken): // revoked meanwhile
		return Device{}, err
	case err == nil:
		out.LastSeenAt = now
	}
	// seen is a hint: if it can't be written, the next request tries again.
	return out, nil
}

// Devices lists paired devices that aren't revoked, oldest first, starting
// after the device with id after ("" for the start).
func (s *Store) Devices(after string, limit int) []Device {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []Device{}
	for _, id := range slices.Sorted(maps.Keys(s.devices)) {
		if len(out) == limit {
			break
		}
		if d := s.devices[id]; !d.revoked && id > after {
			out = append(out, s.public(d))
		}
	}
	return out
}

// HasDevices reports whether any device is paired and not revoked.
func (s *Store) HasDevices() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.tokens) > 0
}

// Revoke signs a device out, as person by: its token stops working at once,
// and so do the codes that could bring it back as the same person.
func (s *Store) Revoke(ctx context.Context, by, id string) error {
	return s.w.Do(ctx, func() ([]events.Commit, error) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if d := s.devices[id]; d == nil || d.revoked {
			return nil, ErrNotFound
		}
		return []events.Commit{commit(by, s.clk.Now(), topicDevice, id, "revoked", nil)}, nil
	})
}

// Active reports whether a device is paired and not revoked.
func (s *Store) Active(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d := s.devices[id]
	return d != nil && !d.revoked
}
