package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultsAreValid(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		if err := Defaults(goos, "/Users/test").Validate(); err != nil {
			t.Errorf("%s: %v", goos, err)
		}
	}
	if got := Defaults("darwin", "/Users/test").Paths.Recordings; got != "/Users/test/Movies/Fibre Recorder" {
		t.Errorf("darwin recordings = %q", got)
	}
}

func TestLoadPrecedence(t *testing.T) {
	file := writeFile(t, "[recording]\nmax_concurrent = 3\npadding_after = \"15m\"\n")
	env := []string{"FIBRE_RECORDER_RECORDING_MAX_CONCURRENT=4", "PATH=/bin"}
	cfg, err := Load(Defaults("linux", ""), file, env, []string{"recording.padding_before=1m"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Recording.MaxConcurrent != 4 {
		t.Errorf("env should beat file: max_concurrent = %d", cfg.Recording.MaxConcurrent)
	}
	if cfg.Recording.PaddingAfter.Duration != 15*time.Minute {
		t.Errorf("file should beat default: padding_after = %v", cfg.Recording.PaddingAfter)
	}
	if cfg.Recording.PaddingBefore.Duration != time.Minute {
		t.Errorf("--set should apply: padding_before = %v", cfg.Recording.PaddingBefore)
	}
	if cfg.Listen != ":8080" {
		t.Errorf("untouched default changed: listen = %q", cfg.Listen)
	}

	cfg, err = Load(Defaults("linux", ""), file, env, []string{"recording.max_concurrent=5"})
	if err != nil || cfg.Recording.MaxConcurrent != 5 {
		t.Errorf("--set should beat env: %d, %v", cfg.Recording.MaxConcurrent, err)
	}
}

func TestLoadTypes(t *testing.T) {
	env := []string{
		"FIBRE_RECORDER_SOURCES_ALLOW_PRIVATE=false",
		"FIBRE_RECORDER_TRUSTED_PROXIES=10.0.0.0/8, 192.168.1.2/32",
		"FIBRE_RECORDER_RECORDING_DISK_RESERVE=5GB",
		"FIBRE_RECORDER_EXPOSURE=internet",
	}
	cfg, err := Load(Defaults("linux", ""), "", env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sources.AllowPrivate || cfg.Recording.DiskReserve != 5*GB || len(cfg.TrustedProxies) != 2 || cfg.TrustedProxies[1] != "192.168.1.2/32" {
		t.Errorf("got %+v", cfg)
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	file := writeFile(t, "listen = \":9000\"\n[recording]\nmax_concurent = 3\n")
	_, err := Load(Defaults("linux", ""), file, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "recording.max_concurent") {
		t.Fatalf("want unknown-key error naming the key, got %v", err)
	}
	if _, err := Load(Defaults("linux", ""), "", nil, []string{"nope=1"}); err == nil {
		t.Fatal("want error for unknown --set key")
	}
}

func TestLoadIgnoresRetiredSettings(t *testing.T) {
	file := writeFile(t, "listen = \":9000\"\n[storage]\nsync = \"2m\"\nother = 1\n")
	cfg, err := Load(Defaults("linux", ""), file, nil, nil)
	if err != nil || cfg.Listen != ":9000" {
		t.Fatalf("got %q, %v", cfg.Listen, err)
	}
	if _, err := Load(Defaults("linux", ""), writeFile(t, "[Storage]\nsync = \"2m\"\n"), nil, []string{"storage.sync=2m"}); err != nil {
		t.Fatalf("[Storage] and --set storage.sync: %v", err)
	}
}

func TestLoadReportsBadValues(t *testing.T) {
	_, err := Load(Defaults("linux", ""), "", []string{"FIBRE_RECORDER_RECORDING_MAX_CONCURRENT=two"}, nil)
	if err == nil || !strings.Contains(err.Error(), "FIBRE_RECORDER_RECORDING_MAX_CONCURRENT") {
		t.Fatalf("want error naming the variable, got %v", err)
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name string
		set  []string
		want string // substring of the error; "" means valid
	}{
		{"internet without TLS", []string{"exposure=internet"}, "needs tls.cert_file"},
		{"internet with proxy", []string{"exposure=internet", "trusted_proxies=192.168.1.2/32"}, ""},
		{"internet with cert", []string{"exposure=internet", "tls.cert_file=/c.pem", "tls.key_file=/k.pem"}, ""},
		{"cert without key", []string{"tls.cert_file=/c.pem"}, "both cert_file and key_file"},
		{"bad exposure", []string{"exposure=wan"}, `"wan"`},
		{"bad proxy", []string{"trusted_proxies=proxy.local"}, "proxy.local"},
		{"bad public url", []string{"public_url=tv.example.invalid"}, "public_url"},
		{"good public url", []string{"public_url=https://tv.example.invalid"}, ""},
		{"zero concurrency", []string{"recording.max_concurrent=0"}, "at least 1"},
		{"negative padding", []string{"recording.padding_after=-1m"}, "negative"},
		{"record now too long", []string{"recording.now_without_guide=13h"}, "at most max_duration"},
		{"transcode", []string{"transcode.video=h264"}, "only \"off\""},
		{"no height limit", []string{"sources.max_height=0"}, ""},
		{"negative height", []string{"sources.max_height=-1"}, "sources.max_height"},
		{"tiny refresh", []string{"refresh.guide=10s"}, "at least 1m"},
		{"tiny guide_min", []string{"refresh.guide_min=10s"}, "at least 1m"},
	}
	for _, c := range cases {
		_, err := Load(Defaults("linux", ""), "", nil, c.set)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want error containing %q, got %v", c.name, c.want, err)
		}
	}
}

func TestLoadRefusesNonRegularFile(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), FileName)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	if _, err := Load(Defaults("linux", ""), fifo, nil, nil); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("got %v, want a refusal without blocking", err)
	}
}

func TestAdminTokenPath(t *testing.T) {
	cfg := Defaults("linux", "")
	if got := cfg.AdminTokenPath(); got != "/config/admin-token" {
		t.Errorf("default: %q", got)
	}
	cfg.AdminTokenFile = "/run/secrets/fr-admin"
	if got := cfg.AdminTokenPath(); got != "/run/secrets/fr-admin" {
		t.Errorf("configured: %q", got)
	}
}

func TestDisplayName(t *testing.T) {
	cfg := Defaults("linux", "")
	if h, _ := os.Hostname(); cfg.DisplayName() != hostLabel(h) {
		t.Errorf("no name: %q on the host %q", cfg.DisplayName(), h)
	}
	for h, want := range map[string]string{"nas": "nas", "Mac-mini.local": "Mac-mini", "nas.lan.example": "nas", "": "Fibre Recorder", ".": "Fibre Recorder"} {
		if got := hostLabel(h); got != want {
			t.Errorf("host %q: %q, want %q", h, got, want)
		}
	}
	cfg.Name = "Recorder 2"
	if cfg.DisplayName() != "Recorder 2" {
		t.Errorf("configured name: %q", cfg.DisplayName())
	}
}
