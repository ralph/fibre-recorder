package auth

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"slices"
	"sync"
	"time"

	"fibre-recorder/internal/clock"

	"github.com/google/uuid"
)

// Pair requests (decision 51): a new device asks, a paired one approves it
// by typing the number the new one shows.
const (
	RequestTTL           = 10 * time.Minute
	MaxRequests          = 10
	maxRequestsPerClient = 3
	maxWrongNumbers      = 3
)

var (
	// ErrTooManyRequests means that MaxRequests are open, or that this
	// client has as many as it may.
	ErrTooManyRequests = errors.New("too many pair requests are open")
	// ErrRequestGone is a request that doesn't exist (any more): it expired,
	// was turned down or taken, or the recorder restarted. Also a wrong
	// secret, so the two can't be told apart.
	ErrRequestGone = errors.New("no such pair request")
	// ErrWrongNumber is an approval with another number than the new
	// device shows.
	ErrWrongNumber = errors.New("the number is not the one the new device shows")
	// ErrDenied is a request that a paired device turned down.
	ErrDenied = errors.New("the pair request was turned down")
)

// Request is a pair request as paired devices see it, without its number.
type Request struct {
	ID         string
	DeviceName string
	PersonName string
	Client     netip.Addr
	CreatedAt  time.Time
	ExpiresAt  time.Time
}

// Approval is who approved a request: their device, "" for the admin. Their
// person counts as the maker of a pairing code (decision 34b).
type Approval struct {
	Device string
}

type request struct {
	Request
	secret   []byte // its hash
	number   string
	wrong    int
	approval *Approval
	denied   bool
	settled  chan struct{} // closed once it's approved, turned down or gone
}

// Requests keeps the open pair requests in memory: a restart voids them, and
// nothing is written for them.
type Requests struct {
	clk  clock.Clock
	mu   sync.Mutex
	all  map[string]*request
	wake chan struct{} // closed and replaced when the open ones change
}

func NewRequests(clk clock.Clock) *Requests {
	return &Requests{clk: clk, all: map[string]*request{}, wake: make(chan struct{})}
}

// Changed is closed once the open requests change.
func (q *Requests) Changed() <-chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.wake
}

// changed wakes whoever waits on Changed. q.mu is held.
func (q *Requests) changed() {
	close(q.wake)
	q.wake = make(chan struct{})
}

// sweep forgets the requests that expired. q.mu is held.
func (q *Requests) sweep() {
	now := q.clk.Now()
	for id, r := range q.all {
		if !now.Before(r.ExpiresAt) {
			q.drop(id)
		}
	}
}

// drop forgets a request. q.mu is held.
func (q *Requests) drop(id string) {
	r := q.all[id]
	delete(q.all, id)
	if r.approval == nil && !r.denied {
		close(r.settled)
		q.changed()
	}
}

// Ask makes a request for a new device of somebody, from client. It returns
// the request, the secret the new device waits with, and the number it shows.
func (q *Requests) Ask(device, person string, client netip.Addr) (Request, string, string, error) {
	device, ok := cleanName(device, MaxDeviceName)
	if !ok {
		return Request{}, "", "", ErrDeviceName
	}
	if person, ok = cleanName(person, MaxPersonName); !ok {
		return Request{}, "", "", ErrPersonName
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sweep()
	numbers := map[string]bool{}
	mine := 0
	for _, r := range q.all {
		numbers[r.number] = true
		if key(r.Client) == key(client) {
			mine++
		}
	}
	if len(q.all) >= MaxRequests || mine >= maxRequestsPerClient {
		return Request{}, "", "", ErrTooManyRequests
	}
	var number string
	for number == "" || numbers[number] { // unique, so an approval can't hit another one
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return Request{}, "", "", err
		}
		number = fmt.Sprintf("%06d", n.Int64())
	}
	now := q.clk.Now()
	secret := newToken("")
	r := &request{
		Request: Request{ID: uuid.Must(uuid.NewV7()).String(), DeviceName: device, PersonName: person,
			Client: client, CreatedAt: now, ExpiresAt: now.Add(RequestTTL)},
		secret: hash(secret), number: number, settled: make(chan struct{}),
	}
	q.all[r.ID] = r
	q.changed()
	return r.Request, secret, number, nil
}

// Open lists the requests that wait for an approval, oldest first.
func (q *Requests) Open() []Request {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sweep()
	var out []Request
	for _, r := range q.all {
		if r.approval == nil && !r.denied {
			out = append(out, r.Request)
		}
	}
	slices.SortFunc(out, func(a, b Request) int { return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID)) })
	return out
}

// open finds a request that waits for an approval. q.mu is held.
func (q *Requests) open(id string) (*request, error) {
	q.sweep()
	r := q.all[id]
	if r == nil || r.approval != nil || r.denied {
		return nil, ErrRequestGone
	}
	return r, nil
}

// Check reports whether number is the one the request's device shows. Wrong
// numbers count, and after maxWrongNumbers the request is gone.
func (q *Requests) Check(id, number string) (Request, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	r, err := q.open(id)
	if err != nil {
		return Request{}, err
	}
	if subtle.ConstantTimeCompare([]byte(number), []byte(r.number)) != 1 {
		if r.wrong++; r.wrong >= maxWrongNumbers {
			q.drop(id)
		}
		return Request{}, ErrWrongNumber
	}
	return r.Request, nil
}

// Approve lets the request's device pair. Check its number first.
func (q *Requests) Approve(id string, by Approval) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	r, err := q.open(id)
	if err != nil {
		return err
	}
	r.approval = &by
	close(r.settled)
	q.changed()
	return nil
}

// Deny turns a request down. Its device learns that when it waits next.
func (q *Requests) Deny(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	r, err := q.open(id)
	if err != nil {
		return err
	}
	r.denied = true
	close(r.settled)
	q.changed()
	return nil
}

// Wait waits for the request until ctx ends, for its device, which proves
// itself with the secret. Approved, it returns the request and the approval,
// once: the request is gone then, and the caller pairs the device. Still
// open, the approval is nil.
func (q *Requests) Wait(ctx context.Context, id, secret string) (Request, *Approval, error) {
	q.mu.Lock()
	q.sweep()
	r := q.all[id]
	if r == nil || subtle.ConstantTimeCompare(hash(secret), r.secret) != 1 {
		q.mu.Unlock()
		return Request{}, nil, ErrRequestGone
	}
	q.mu.Unlock()
	select {
	case <-r.settled:
	case <-q.clk.After(r.ExpiresAt.Sub(q.clk.Now())):
	case <-ctx.Done():
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sweep()
	if q.all[id] != r { // expired, or taken by another call
		return Request{}, nil, ErrRequestGone
	}
	switch {
	case r.denied:
		delete(q.all, id)
		return Request{}, nil, ErrDenied
	case r.approval != nil:
		delete(q.all, id)
		return r.Request, r.approval, nil
	}
	return r.Request, nil, nil
}
