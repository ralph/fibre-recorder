package auth

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/ralph/fibre-recorder/internal/clock"
)

// A wait whose client is gone leaves the approval for the next one: nobody
// would get the token.
func TestWaitGoneKeepsApproval(t *testing.T) {
	q := NewRequests(clock.NewFake(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)))
	r, secret, number, err := q.Ask("Apple TV", "Ada", netip.MustParseAddr("192.168.1.10"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Check(r.ID, number); err != nil {
		t.Fatal(err)
	}
	if err := q.Approve(r.ID, Approval{}); err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, by, err := q.Wait(gone, r.ID, secret, time.Minute); err != nil || by != nil {
		t.Fatalf("a gone client: %v %v", by, err)
	}
	if _, by, err := q.Wait(t.Context(), r.ID, secret, time.Minute); err != nil || by == nil {
		t.Fatalf("the next wait: %v %v", by, err)
	}
	if _, _, err := q.Wait(t.Context(), r.ID, secret, time.Minute); err != ErrRequestGone {
		t.Fatalf("again: %v", err)
	}
}
