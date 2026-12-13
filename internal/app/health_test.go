package app

import (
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
	plain.Close()
	if err := check(plain); err == nil {
		t.Error("nobody is there, and it's healthy")
	}
}

func TestLocalAddr(t *testing.T) {
	for listen, want := range map[string]string{
		":8080": "127.0.0.1:8080", "0.0.0.0:1": "127.0.0.1:1", "[::]:1": "127.0.0.1:1",
		"192.168.1.5:1": "192.168.1.5:1", "[::1]:1": "[::1]:1", "localhost:1": "localhost:1", "8080": "",
	} {
		if got, err := localAddr(listen); got != want || (err != nil) != (want == "") {
			t.Errorf("%s: %q, %v", listen, got, err)
		}
	}
}

func TestFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may write everywhere")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "a", "b")
	if err := folder("data", path, 0o700); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(path); err != nil || len(left) > 0 {
		t.Errorf("%v, %v", left, err)
	}
	if err := os.Chmod(path, 0o500); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, filepath.Join(path, "new")} {
		if err := folder("data", p, 0o700); err == nil || !strings.Contains(err.Error(), "user:") || !strings.Contains(err.Error(), p) {
			t.Errorf("%s: %v", p, err)
		}
	}
}
