package auth

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"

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
	answered bool
	by       *Approval     // once answered; nil: turned down
	settled  chan struct{} // closed once it's answered or gone
	waiter   chan struct{} // closed when another wait takes over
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
	if !r.answered {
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
	open, mine := 0, 0
	for _, r := range q.all {
		numbers[r.number] = true
		if r.answered { // gone once its device waits; a paired device answered it
			continue
		}
		open++
		if key(r.Client) == key(client) {
			mine++
		}
	}
	if open >= MaxRequests || mine >= maxRequestsPerClient {
		return Request{}, "", "", ErrTooManyRequests
	}
	var number string
	for number == "" || numbers[number] { // unique, so an approval can't hit another one
		var err error
		if number, err = newNumber(); err != nil {
			return Request{}, "", "", err
		}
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
		if !r.answered {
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
	if r == nil || r.answered {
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
func (q *Requests) Approve(id string, by Approval) error { return q.answer(id, &by) }

// Deny turns a request down. Its device learns that when it waits next.
func (q *Requests) Deny(id string) error { return q.answer(id, nil) }

func (q *Requests) answer(id string, by *Approval) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	r, err := q.open(id)
	if err != nil {
		return err
	}
	r.answered, r.by = true, by
	close(r.settled)
	q.changed()
	return nil
}

// Wait waits up to max for the request's answer, for its device, which
// proves itself with the secret. Approved, it returns the request and the
// approval, once: the request is gone then, and the caller pairs the device.
// Still open, the approval is nil. One wait at a time: a new one ends the one
// before, which then is still open. So does ctx ending, as nobody is there
// to get the token.
func (q *Requests) Wait(ctx context.Context, id, secret string, max time.Duration) (Request, *Approval, error) {
	q.mu.Lock()
	q.sweep()
	r := q.all[id]
	if r == nil || subtle.ConstantTimeCompare(hash(secret), r.secret) != 1 {
		q.mu.Unlock()
		return Request{}, nil, ErrRequestGone
	}
	if r.waiter != nil {
		close(r.waiter)
	}
	mine := make(chan struct{})
	r.waiter = mine
	max = min(max, r.ExpiresAt.Sub(q.clk.Now()))
	q.mu.Unlock()
	select {
	case <-r.settled:
	case <-mine:
	case <-q.clk.After(max):
	case <-ctx.Done():
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sweep()
	if q.all[id] != r { // expired, or taken by another call
		return Request{}, nil, ErrRequestGone
	}
	if r.waiter != mine || ctx.Err() != nil {
		return r.Request, nil, nil
	}
	r.waiter = nil
	if !r.answered {
		return r.Request, nil, nil
	}
	delete(q.all, id)
	if r.by == nil {
		return Request{}, nil, ErrDenied
	}
	return r.Request, r.by, nil
}
