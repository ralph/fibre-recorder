package clock

import (
	"testing"
	"time"
)

func TestFakeAfter(t *testing.T) {
	start := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	c := NewFake(start)
	ch := c.After(time.Minute)
	if c.Waiters() != 1 {
		t.Fatalf("waiters = %d, want 1", c.Waiters())
	}
	c.Advance(59 * time.Second)
	select {
	case <-ch:
		t.Fatal("fired early")
	default:
	}
	c.Advance(time.Second)
	select {
	case got := <-ch:
		if !got.Equal(start.Add(time.Minute)) {
			t.Errorf("fired with %v", got)
		}
	default:
		t.Fatal("didn't fire")
	}
	if c.Waiters() != 0 {
		t.Errorf("waiters = %d after firing", c.Waiters())
	}
	select {
	case <-c.After(0):
	default:
		t.Error("After(0) should fire at once")
	}
}
