package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/store"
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
	waitForSnapshot(t, filepath.Join(data, "backups"))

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

// waitForSnapshot waits for the first daily snapshot to be published, then
// checks that it is a usable copy of the database.
func waitForSnapshot(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if names, _ := filepath.Glob(filepath.Join(dir, "fibre-recorder-*.db")); len(names) > 0 {
			st, err := store.OpenExisting(context.Background(), names[0])
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if id, err := st.ServerID(context.Background()); err != nil || id == "" {
				t.Fatalf("snapshot has no server id: %q, %v", id, err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no snapshot appeared in %s", dir)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestServeRejectsBadTLSBeforeListening(t *testing.T) {
	dir := t.TempDir()
	ready := false
	err := Serve(context.Background(), Options{
		ConfigPath: filepath.Join(dir, "fibre-recorder.toml"),
		Sets: []string{"listen=127.0.0.1:0", "paths.data=" + dir, "paths.recordings=" + filepath.Join(dir, "rec"),
			"tls.cert_file=" + filepath.Join(dir, "missing.crt"), "tls.key_file=" + filepath.Join(dir, "missing.key")},
		GOOS:  "linux",
		Log:   io.Discard,
		Ready: func(string) { ready = true },
	})
	if err == nil || ready {
		t.Fatalf("missing TLS files: err %v, ready %v; want an error before ready", err, ready)
	}
}

// firstCode runs firstPairingCode with the given exposure on a fresh
// database and returns the logged code ("" if none) and the device store.
func firstCode(t *testing.T, exposure string) (string, *auth.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "fr.db"), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	devices := auth.New(st.DB(), clock.Real{})
	cfg := config.Defaults("linux", "")
	cfg.Exposure = exposure
	return logCode(t, cfg, devices), devices
}

func logCode(t *testing.T, cfg config.Config, devices *auth.Store) string {
	t.Helper()
	var logs bytes.Buffer
	if err := firstPairingCode(context.Background(), cfg, devices, slog.New(slog.NewTextHandler(&logs, nil))); err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`code=(\d{6})`).FindStringSubmatch(logs.String()); m != nil {
		return m[1]
	}
	return ""
}

func TestFirstPairingCode(t *testing.T) {
	t.Run("internet: none", func(t *testing.T) {
		if code, _ := firstCode(t, "internet"); code != "" {
			t.Error("a code was logged in internet mode")
		}
	})
	t.Run("lan: one until a device is paired", func(t *testing.T) {
		code, devices := firstCode(t, "lan")
		if code == "" {
			t.Fatal("no code logged in LAN mode")
		}
		if _, _, err := devices.Pair(context.Background(), code, "first"); err != nil {
			t.Fatalf("the logged code doesn't pair: %v", err)
		}
		if logCode(t, config.Defaults("linux", ""), devices) != "" {
			t.Error("a code was logged although a device is paired")
		}
	})
}
