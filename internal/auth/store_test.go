package auth

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/store"
)

var t0 = time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)

func newStore(t *testing.T) (*Store, *clock.Fake) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	clk := clock.NewFake(t0)
	return New(st.DB(), clk), clk
}

func TestPairAndAuthenticate(t *testing.T) {
	ctx := context.Background()
	s, clk := newStore(t)
	if has, _ := s.HasDevices(ctx); has {
		t.Fatal("fresh database has devices")
	}
	code, expires, err := s.NewPairingCode(ctx, "")
	if err != nil || len(code) != 6 || !expires.Equal(t0.Add(CodeTTL)) {
		t.Fatalf("code %q, expires %v, %v", code, expires, err)
	}
	d, token, err := s.Pair(ctx, code, "  Fibre Tuner  ")
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "Fibre Tuner" || !strings.HasPrefix(token, devicePrefix) {
		t.Errorf("device %+v, token %q", d, token)
	}
	if _, _, err := s.Pair(ctx, code, "again"); !errors.Is(err, ErrInvalidCode) {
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
	if has, _ := s.HasDevices(ctx); !has {
		t.Error("HasDevices after pairing")
	}
	if err := s.Revoke(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, token); !errors.Is(err, ErrBadToken) {
		t.Errorf("revoked token: %v", err)
	}
	if err := s.Revoke(ctx, d.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoking twice: %v", err)
	}
}

func TestPairingCodeExpires(t *testing.T) {
	ctx := context.Background()
	s, clk := newStore(t)
	code, _, _ := s.NewPairingCode(ctx, "")
	clk.Advance(CodeTTL)
	if _, _, err := s.Pair(ctx, code, "late"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("expired code: %v", err)
	}
}

func TestWrongTriesVoidCodes(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	code, _, _ := s.NewPairingCode(ctx, "")
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	for range maxCodeFailures {
		if _, _, err := s.Pair(ctx, wrong, "guess"); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("wrong code: %v", err)
		}
	}
	if _, _, err := s.Pair(ctx, code, "owner"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("after %d wrong tries the code must be void: %v", maxCodeFailures, err)
	}
	fresh, _, _ := s.NewPairingCode(ctx, "")
	if _, _, err := s.Pair(ctx, fresh, "owner"); err != nil {
		t.Errorf("a new code works again: %v", err)
	}
}

func TestPairChecksName(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	code, _, _ := s.NewPairingCode(ctx, "")
	for _, name := range []string{"", "   ", "a\nb", strings.Repeat("x", MaxDeviceName+1)} {
		if _, _, err := s.Pair(ctx, code, name); err == nil || errors.Is(err, ErrInvalidCode) {
			t.Errorf("name %q: %v, want a name error", name, err)
		}
	}
	if _, _, err := s.Pair(ctx, code, strings.Repeat("ü", MaxDeviceName)); err != nil {
		t.Errorf("a bad name must not use up the code: %v", err)
	}
}

func TestDevicesPagesInOrder(t *testing.T) {
	ctx := context.Background()
	s, clk := newStore(t)
	var ids []string
	for i := range 5 {
		code, _, _ := s.NewPairingCode(ctx, "")
		d, _, err := s.Pair(ctx, code, string(rune('a'+i)))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
		clk.Advance(time.Millisecond)
	}
	s.Revoke(ctx, ids[1])
	first, _ := s.Devices(ctx, "", 2)
	if len(first) != 2 || first[0].ID != ids[0] || first[1].ID != ids[2] {
		t.Fatalf("first page %+v", first)
	}
	rest, _ := s.Devices(ctx, first[1].ID, 10)
	if len(rest) != 2 || rest[0].ID != ids[3] || rest[1].ID != ids[4] {
		t.Fatalf("second page %+v", rest)
	}
}

func TestNewPairingCodeByRevokedDevice(t *testing.T) {
	ctx := t.Context()
	s, _ := newStore(t)
	code, _, _ := s.NewPairingCode(ctx, "")
	d, _, err := s.Pair(ctx, code, "phone")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.NewPairingCode(ctx, d.ID); err != nil {
		t.Fatalf("active device: %v", err)
	}
	if err := s.Revoke(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.NewPairingCode(ctx, d.ID); !errors.Is(err, ErrBadToken) {
		t.Errorf("revoked device: %v, want ErrBadToken", err)
	}
}

func TestDiscardPairingCodes(t *testing.T) {
	ctx := t.Context()
	s, _ := newStore(t)
	code, _, _ := s.NewPairingCode(ctx, "")
	if err := s.DiscardPairingCodes(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Pair(ctx, code, "phone"); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("discarded code: %v, want ErrInvalidCode", err)
	}
}
