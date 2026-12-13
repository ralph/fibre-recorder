package app

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("asked for %s", r.URL)
		}
		w.WriteHeader(status)
	})
	plain, secure := httptest.NewServer(h), httptest.NewTLSServer(h)
	defer plain.Close()
	defer secure.Close()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	check := func(srv *httptest.Server, sets ...string) error {
		_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
		return Healthcheck(t.Context(), Options{
			ConfigPath: filepath.Join(t.TempDir(), "none.toml"), GOOS: "linux",
			Environ: []string{"FIBRE_RECORDER_LISTEN=:" + port}, Sets: sets,
		})
	}
	for code, ok := range map[int]bool{200: true, 403: true, 404: false, 500: false} {
		status = code
		if err := check(plain); (err == nil) != ok {
			t.Errorf("%d: %v", code, err)
		}
	}
	status = http.StatusOK
	if err := check(secure, "tls.cert_file=c", "tls.key_file=k"); err != nil {
		t.Errorf("with TLS: %v", err)
	}
	_, port, _ := net.SplitHostPort(plain.Listener.Addr().String())
	if err := check(plain, "listen=0.0.0.0:"+port); err != nil {
		t.Error(err)
	}
	plain.Close()
	if err := check(plain); err == nil {
		t.Error("nobody is there, and it's healthy")
	}
}

func TestFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may write everywhere")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "a", "b")
	log := slog.New(slog.DiscardHandler)
	if err := folder("data", path, 0o700, log); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(path); err != nil || len(left) > 0 {
		t.Errorf("%v, %v", left, err)
	}
	if err := os.Chmod(path, 0o500); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, filepath.Join(path, "new")} {
		if err := folder("data", p, 0o700, log); err == nil || !strings.Contains(err.Error(), "user:") || !strings.Contains(err.Error(), p) {
			t.Errorf("%s: %v", p, err)
		}
	}
}

// A file of another user's in the right folder gets the same hint.
func TestForeignConfig(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may read everything")
	}
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, nil, 0o200); err != nil {
		t.Fatal(err)
	}
	if err := Serve(t.Context(), Options{ConfigPath: path, GOOS: "linux", Log: t.Output()}); err == nil || !strings.Contains(err.Error(), "user:") || !strings.Contains(err.Error(), path) {
		t.Error(err)
	}
}
