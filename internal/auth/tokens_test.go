package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAdminTokenCreatesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "admin-token")
	tok, created, err := LoadAdminToken(path, true)
	if err != nil || !created {
		t.Fatalf("first load: created %v, %v", created, err)
	}
	b, _ := os.ReadFile(path)
	text := strings.TrimSpace(string(b))
	if !strings.HasPrefix(text, adminPrefix) || len(text) != len(adminPrefix)+43 {
		t.Errorf("token %q: want fra_ plus 43 base64url characters", text)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", fi.Mode().Perm())
	}
	if !tok.Matches(text) || tok.Matches(text+"x") || tok.Matches("") {
		t.Error("Matches is wrong")
	}
	again, created, err := LoadAdminToken(path, true)
	if err != nil || created || !again.Matches(text) {
		t.Fatalf("second load must read the same token: created %v, %v", created, err)
	}
}

func TestLoadAdminTokenConfiguredFile(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := LoadAdminToken(filepath.Join(dir, "secret"), false); err == nil {
		t.Error("a missing configured file must be an error, not created")
	}
	short := filepath.Join(dir, "short")
	os.WriteFile(short, []byte("hunter2\n"), 0o600)
	if _, _, err := LoadAdminToken(short, false); err == nil || !strings.Contains(err.Error(), "at least 32") {
		t.Errorf("short token: %v", err)
	}
	good := filepath.Join(dir, "good")
	os.WriteFile(good, []byte("  an-operator-chosen-token-that-is-long-enough  \n"), 0o600)
	tok, _, err := LoadAdminToken(good, false)
	if err != nil || !tok.Matches("an-operator-chosen-token-that-is-long-enough") {
		t.Errorf("trimmed token: %v", err)
	}
}

func TestZeroAdminTokenMatchesNothing(t *testing.T) {
	if (AdminToken{}).Matches("") {
		t.Error("the zero AdminToken must match nothing")
	}
}

func TestLoadAdminTokenConcurrentFirstStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin-token")
	errs := make(chan error, 8)
	for range 8 {
		go func() { _, _, err := LoadAdminToken(path, true); errs <- err }()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Errorf("concurrent first start: %v", err)
		}
	}
}

func TestLoadAdminTokenMakesDefaultFilePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin-token")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 40)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadAdminToken(path, true); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", fi.Mode().Perm())
	}
	link := filepath.Join(t.TempDir(), "admin-token")
	os.Symlink(path, link)
	if _, _, err := LoadAdminToken(link, true); err == nil {
		t.Error("a symlink at the default path was accepted")
	}
}
