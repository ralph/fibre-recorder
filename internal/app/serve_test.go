package app

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fibre-recorder/internal/config"
)

func TestServeStartsAndStops(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "config")
	addrc := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		errc <- Serve(ctx, Options{
			ConfigPath: filepath.Join(data, "fibre-recorder.toml"),
			Sets:       []string{"listen=127.0.0.1:0", "paths.data=" + data, "paths.recordings=" + filepath.Join(dir, "recordings")},
			GOOS:       "linux",
			Log:        io.Discard,
			Ready:      func(a string) { addrc <- a },
		})
	}()

	var addr string
	select {
	case addr = <-addrc:
	case err := <-errc:
		t.Fatalf("Serve returned early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("server didn't start")
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := client.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
	for _, f := range []string{"fibre-recorder.toml", config.DatabaseFile} {
		if _, err := os.Stat(filepath.Join(data, f)); err != nil {
			t.Errorf("%s not created: %v", f, err)
		}
	}
	waitForFile(t, filepath.Join(data, "backups"))

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("server didn't stop")
	}
}

func TestServeRejectsBadConfig(t *testing.T) {
	dir := t.TempDir()
	err := Serve(context.Background(), Options{
		ConfigPath: filepath.Join(dir, "fibre-recorder.toml"),
		Sets:       []string{"exposure=internet", "paths.data=" + dir},
		GOOS:       "linux",
		Log:        io.Discard,
	})
	if err == nil {
		t.Fatal("want error for internet exposure without TLS")
	}
}

// waitForFile waits until dir holds at least one file (the first daily snapshot).
func waitForFile(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if entries, _ := os.ReadDir(dir); len(entries) > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing appeared in %s", dir)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
