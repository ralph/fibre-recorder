package config

import (
	"testing"
	"time"
)

func TestDurationUnmarshal(t *testing.T) {
	var d Duration
	if err := d.UnmarshalText([]byte("10m")); err != nil || d.Duration != 10*time.Minute {
		t.Fatalf("got %v, %v", d.Duration, err)
	}
	if err := d.UnmarshalText([]byte("ten")); err == nil {
		t.Fatal("want error for \"ten\"")
	}
}

func TestByteSizeUnmarshal(t *testing.T) {
	cases := map[string]ByteSize{"2GB": 2 * GB, "500mb": 500 * MB, " 1 TB ": TB, "7B": 7, "3KB": 3 * KB}
	for in, want := range cases {
		var s ByteSize
		if err := s.UnmarshalText([]byte(in)); err != nil || s != want {
			t.Errorf("%q: got %d, %v; want %d", in, s, err, want)
		}
	}
	for _, in := range []string{"2", "GB", "-1GB", "1.5GB", "2GiB", "10000000TB"} {
		var s ByteSize
		if err := s.UnmarshalText([]byte(in)); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}

func TestSyncUnmarshal(t *testing.T) {
	for in, want := range map[string]time.Duration{"2m": 2 * time.Minute, "always": 0, " 30s ": 30 * time.Second} {
		s := Sync{time.Hour}
		if err := s.UnmarshalText([]byte(in)); err != nil || s.Duration != want {
			t.Errorf("%q: got %v, %v; want %v", in, s.Duration, err, want)
		}
	}
	for _, in := range []string{"0s", "-1m", "1ms", "never", "Always", ""} {
		var s Sync
		if err := s.UnmarshalText([]byte(in)); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}
