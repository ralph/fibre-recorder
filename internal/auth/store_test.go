package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/events"
)

var t0 = time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)

func newStore(t *testing.T) (*Store, *clock.Fake) {
	t.Helper()
	ev, err := events.Open(t.Context(), events.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ev.Close)
	clk := clock.NewFake(t0)
	return reopen(t, ev, clk), clk
}

// reopen reads the people and devices from the stream, as after a restart.
func reopen(t *testing.T, ev *events.Log, clk clock.Clock) *Store {
	t.Helper()
	w := events.NewWriter(ev)
	s := New(w, clk)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

// What was paired, seen and revoked is there again after a restart; the
// codes are not.
func TestRestart(t *testing.T) {
	ctx := context.Background()
	ev, err := events.Open(t.Context(), events.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	clk := clock.NewFake(t0)
	s := reopen(t, ev, clk)
	pair := func(name string) (Device, string) {
		code, _, err := s.NewPairingCode("")
		if err != nil {
			t.Fatal(err)
		}
		d, token, err := s.Pair(ctx, code, name, name)
		if err != nil {
			t.Fatal(err)
		}
		return d, token
	}
	ada, adaToken := pair("Ada")
	ben, benToken := pair("Ben")
	clk.Advance(2 * time.Hour)
	if _, err := s.Authenticate(ctx, adaToken); err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(ctx, Admin, ben.ID); err != nil {
		t.Fatal(err)
	}
	code, _, err := s.NewPairingCode("")
	if err != nil {
		t.Fatal(err)
	}

	s = reopen(t, ev, clk)
	got, err := s.Authenticate(ctx, adaToken)
	if err != nil || got.ID != ada.ID || got.Person.Name != "Ada" || !got.LastSeenAt.Equal(t0.Add(2*time.Hour)) || !got.CreatedAt.Equal(t0) {
		t.Errorf("%+v, %v", got, err)
	}
	if _, err := s.Authenticate(ctx, benToken); !errors.Is(err, ErrBadToken) {
		t.Errorf("revoked: %v", err)
	}
	if _, revoked, err := s.Proof("srv", ben.ID, "h", strings.Repeat("A", 22)); err != nil || !revoked {
		t.Errorf("proof of the revoked one: %v, %v", revoked, err)
	}
	if _, _, err := s.Pair(ctx, code, "Again", "Cy"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("a code from before: %v", err)
	}
	if s.Name(ada.Person.ID) != "Ada" || s.Name(Admin) != Admin {
		t.Errorf("names: %q, %q", s.Name(ada.Person.ID), s.Name(Admin))
	}
}

func TestPairAndAuthenticate(t *testing.T) {
	ctx := context.Background()
	s, clk := newStore(t)
	if s.HasDevices() {
		t.Fatal("fresh database has devices")
	}
	code, expires, err := s.NewPairingCode("")
	if err != nil || len(code) != 6 || !expires.Equal(t0.Add(CodeTTL)) {
		t.Fatalf("code %q, expires %v, %v", code, expires, err)
	}
	d, token, err := s.Pair(ctx, code, "  Fibre Tuner  ", "Ada")
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "Fibre Tuner" || !strings.HasPrefix(token, devicePrefix) {
		t.Errorf("device %+v, token %q", d, token)
	}
	if _, _, err := s.Pair(ctx, code, "again", "Ada"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("reusing a code: %v, want ErrInvalidCode", err)
	}
	clk.Advance(time.Hour)
	got, err := s.Authenticate(ctx, token)
	if err != nil || got.ID != d.ID || !got.LastSeenAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("Authenticate: %+v, %v", got, err)
	}
	if _, err := s.Authenticate(ctx, token+"x"); !errors.Is(err, ErrBadToken) {
		t.Errorf("wrong token: %v", err)
	}
	if !s.HasDevices() {
		t.Error("HasDevices after pairing")
	}
	if err := s.Revoke(ctx, Admin, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, token); !errors.Is(err, ErrBadToken) {
		t.Errorf("revoked token: %v", err)
	}
	if err := s.Revoke(ctx, Admin, d.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoking twice: %v", err)
	}
}

func TestPairingCodeExpires(t *testing.T) {
	ctx := context.Background()
	s, clk := newStore(t)
	code, _, _ := s.NewPairingCode("")
	clk.Advance(CodeTTL)
	if _, _, err := s.Pair(ctx, code, "late", "Ada"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("expired code: %v", err)
	}
}

func TestWrongTriesVoidCodes(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	code, _, _ := s.NewPairingCode("")
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	for range maxCodeFailures {
		if _, _, err := s.Pair(ctx, wrong, "guess", "Ada"); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("wrong code: %v", err)
		}
	}
	if _, _, err := s.Pair(ctx, code, "owner", "Ada"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("after %d wrong tries the code must be void: %v", maxCodeFailures, err)
	}
	fresh, _, _ := s.NewPairingCode("")
	if _, _, err := s.Pair(ctx, fresh, "owner", "Ada"); err != nil {
		t.Errorf("a new code works again: %v", err)
	}
}

func TestPairChecksName(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	code, _, _ := s.NewPairingCode("")
	for _, name := range []string{"", "   ", "a\nb", strings.Repeat("x", MaxDeviceName+1)} {
		if _, _, err := s.Pair(ctx, code, name, "Ada"); err == nil || errors.Is(err, ErrInvalidCode) {
			t.Errorf("name %q: %v, want a name error", name, err)
		}
	}
	if _, _, err := s.Pair(ctx, code, strings.Repeat("ü", MaxDeviceName), "Ada"); err != nil {
		t.Errorf("a bad name must not use up the code: %v", err)
	}
}

func TestDevicesPagesInOrder(t *testing.T) {
	ctx := context.Background()
	s, clk := newStore(t)
	var ids []string
	for i := range 5 {
		code, _, _ := s.NewPairingCode("")
		d, _, err := s.Pair(ctx, code, string(rune('a'+i)), "Ada")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
		clk.Advance(time.Millisecond)
	}
	s.Revoke(ctx, Admin, ids[1])
	first := s.Devices("", 2)
	if len(first) != 2 || first[0].ID != ids[0] || first[1].ID != ids[2] {
		t.Fatalf("first page %+v", first)
	}
	rest := s.Devices(first[1].ID, 10)
	if len(rest) != 2 || rest[0].ID != ids[3] || rest[1].ID != ids[4] {
		t.Fatalf("second page %+v", rest)
	}
}

func TestNewPairingCodeByRevokedDevice(t *testing.T) {
	ctx := t.Context()
	s, _ := newStore(t)
	code, _, _ := s.NewPairingCode("")
	d, _, err := s.Pair(ctx, code, "phone", "Ada")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.NewPairingCode(d.ID); err != nil {
		t.Fatalf("active device: %v", err)
	}
	if err := s.Revoke(ctx, Admin, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.NewPairingCode(d.ID); !errors.Is(err, ErrBadToken) {
		t.Errorf("revoked device: %v, want ErrBadToken", err)
	}
}

func TestPairPerson(t *testing.T) {
	ctx := t.Context()
	s, _ := newStore(t)
	// pair has somebody pair with a code by a device, or by the recorder.
	pair := func(by, name string) (Device, string, error) {
		t.Helper()
		code, _, err := s.NewPairingCode(by)
		if err != nil {
			t.Fatal(err)
		}
		d, _, err := s.Pair(ctx, code, "Fibre Tuner", name)
		return d, code, err
	}
	must := func(by, name string) Device {
		t.Helper()
		d, _, err := pair(by, name)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	ada := must("", " Ada ")
	if ada.Person.Name != "Ada" || ada.Person.ID == "" || ada.Person.ID == ada.ID {
		t.Errorf("a new person: %+v", ada)
	}
	ben := must(ada.ID, "Ben")
	if ben.Person.ID == ada.Person.ID || ben.Person.Name != "Ben" {
		t.Errorf("another one: %+v", ben)
	}
	for i, c := range []struct{ by, name string }{{ada.ID, "Ben"}, {ada.ID, "bEN"}, {ben.ID, "ADA"}, {ada.ID, "Admin"}, {"", "admin"}} {
		_, code, err := pair(c.by, c.name)
		if !errors.Is(err, ErrPersonTaken) {
			t.Errorf("%q with a code by %q: %v", c.name, c.by, err)
		}
		if d, _, err := s.Pair(ctx, code, "Fibre Tuner", fmt.Sprint("Other ", i)); err != nil || d.Person.Name != fmt.Sprint("Other ", i) {
			t.Errorf("the code must be good for another name: %+v, %v", d, err)
		}
	}
	if d := must(ada.ID, "ada"); d.Person != ada.Person || d.ID == ada.ID {
		t.Errorf("one's own code: %+v", d)
	}
	if err := s.Revoke(ctx, Admin, ben.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pair(ada.ID, "Ben"); !errors.Is(err, ErrPersonTaken) {
		t.Errorf("a person without devices: %v", err)
	}
	d := must("", "ben")
	if d.Person != ben.Person {
		t.Errorf("after a revocation: %+v, want %+v", d.Person, ben.Person)
	}
	if list := s.Devices(d.ID, 1); len(list) != 0 {
		t.Errorf("%v", list)
	}
	for _, name := range []string{"", " ", "a\nb", strings.Repeat("x", MaxPersonName+1)} {
		if _, _, err := pair("", name); !errors.Is(err, ErrPersonName) {
			t.Errorf("name %q: %v", name, err)
		}
	}
}

// A code made just before a device was revoked mustn't bring it back.
func TestRevokeVoidsCodes(t *testing.T) {
	ctx := t.Context()
	s, _ := newStore(t)
	first, _, _ := s.NewPairingCode("")
	d, _, err := s.Pair(ctx, first, "phone", "Ada")
	if err != nil {
		t.Fatal(err)
	}
	code, _, _ := s.NewPairingCode(d.ID)
	other, _, _ := s.NewPairingCode("")
	if err := s.Revoke(ctx, Admin, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Pair(ctx, code, "phone", "Ada"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("its code: %v", err)
	}
	if _, _, err := s.Pair(ctx, other, "phone", "Ada"); err != nil {
		t.Errorf("the recorder's: %v", err)
	}
}

// seen is a hint: a request whose seen can't be written still gets in, and
// the next one writes it.
func TestSeenFails(t *testing.T) {
	ctx := context.Background()
	ev, err := events.Open(t.Context(), events.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	clk := clock.NewFake(t0)
	w := events.NewWriter(ev)
	s := New(w, clk)
	if err := w.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	code, _, _ := s.NewPairingCode("")
	d, token, err := s.Pair(ctx, code, "phone", "Ada")
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(2 * time.Hour)
	w.Append = func(context.Context, uint64, events.Commit) (uint64, error) { return 0, errors.New("disk full") }
	got, err := s.Authenticate(ctx, token)
	if err != nil || got.ID != d.ID || !got.LastSeenAt.IsZero() {
		t.Fatalf("while seen can't be written: %+v, %v", got, err)
	}
	w.Append = ev.Append
	if got, err = s.Authenticate(ctx, token); err != nil || !got.LastSeenAt.Equal(t0.Add(2*time.Hour)) {
		t.Errorf("afterwards: %+v, %v", got, err)
	}
	if got := s.Devices("", 1); len(got) != 1 || !got[0].LastSeenAt.Equal(t0.Add(2*time.Hour)) {
		t.Errorf("seen wasn't written: %+v", got)
	}
}

// A code that a device gets while it's being revoked doesn't bring it back.
func TestCodeWhileRevoking(t *testing.T) {
	ctx := context.Background()
	ev, err := events.Open(t.Context(), events.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	w := events.NewWriter(ev)
	s := New(w, clock.NewFake(t0))
	if err := w.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	first, _, _ := s.NewPairingCode("")
	d, _, err := s.Pair(ctx, first, "phone", "Ada")
	if err != nil {
		t.Fatal(err)
	}
	var code string
	w.Append = func(ctx context.Context, last uint64, c events.Commit) (uint64, error) {
		if c.Events[0].Kind == "revoked" {
			if code, _, err = s.NewPairingCode(d.ID); err != nil {
				t.Errorf("before the revocation is written: %v", err)
			}
		}
		return ev.Append(ctx, last, c)
	}
	if err := s.Revoke(ctx, d.Person.ID, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Pair(ctx, code, "phone", "Ada"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("the code from meanwhile: %v", err)
	}
}
