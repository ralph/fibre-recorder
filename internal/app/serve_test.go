package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/backup"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/events"
	"fibre-recorder/internal/store"
	"fibre-recorder/internal/testutil/shortdir"
	"fibre-recorder/internal/testutil/streams"
)

func TestServeStartsAndStops(t *testing.T) {
	streams.NeedFFmpeg(t)
	dir := shortdir.New(t) // the control socket's path has to fit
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
	for _, f := range []string{"fibre-recorder.toml", config.DatabaseFile, "events"} {
		if _, err := os.Stat(filepath.Join(data, f)); err != nil {
			t.Errorf("%s not created: %v", f, err)
		}
	}
	waitForSnapshot(t, filepath.Join(data, "backups"))

	// `fibre-recorder backup` asks the server for a snapshot of both, and
	// `fibre-recorder busy` what it does, and `fibre-recorder pair` for a code.
	cmd := Options{
		ConfigPath: filepath.Join(data, "fibre-recorder.toml"),
		Sets:       []string{"paths.data=" + data, "paths.recordings=" + filepath.Join(dir, "recordings")},
		GOOS:       "linux",
	}
	if busy, err := Busy(t.Context(), cmd); err != nil || len(busy) != 0 {
		t.Errorf("busy: %v, %v", busy, err)
	}
	if code, expires, err := Pair(t.Context(), cmd); err != nil || len(code) != 6 || !expires.After(time.Now()) {
		t.Errorf("pair: %q, %v, %v", code, expires, err)
	}
	path, err := Backup(t.Context(), cmd)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	for _, f := range []string{path, backup.EventsPath(path)} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("backup: %v", err)
		}
	}

	// Two of them would record into the same files.
	err = Serve(t.Context(), Options{
		ConfigPath: filepath.Join(data, "fibre-recorder.toml"),
		Sets:       []string{"listen=127.0.0.1:0", "paths.data=" + data, "paths.recordings=" + filepath.Join(dir, "recordings")},
		GOOS:       "linux",
		Log:        io.Discard,
		Ready:      func(string) { t.Error("there are two servers"); cancel() },
	})
	if err == nil || !strings.Contains(err.Error(), "another server") {
		t.Errorf("a second server: %v", err)
	}

	// It doesn't wait for a client that takes forever.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "POST /api/v1/pair HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("server didn't stop")
	}
	if _, err := os.Lstat(filepath.Join(data, "fibre-recorder.sock")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket stayed: %v", err)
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

func TestServeNeedsFFmpeg(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	err := Serve(context.Background(), Options{
		ConfigPath: filepath.Join(dir, "fibre-recorder.toml"),
		Sets:       []string{"listen=127.0.0.1:0", "paths.data=" + dir, "paths.recordings=" + filepath.Join(dir, "rec")},
		GOOS:       "linux",
		Log:        io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "recording needs ffmpeg") {
		t.Errorf("err %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, config.DatabaseFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("it has made a database")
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
			if _, err := os.Stat(backup.EventsPath(names[0])); err != nil {
				t.Fatalf("the daily snapshot has no event log: %v", err)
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
	ev, err := events.Open(t.Context(), events.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ev.Close)
	stream := events.NewWriter(ev)
	devices := auth.New(stream, clock.Real{})
	if err := stream.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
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
	t.Run("internet: none, and earlier codes are void", func(t *testing.T) {
		code, devices := firstCode(t, "lan")
		cfg := config.Defaults("linux", "")
		cfg.Exposure = "internet"
		if logCode(t, cfg, devices) != "" {
			t.Error("a code was logged in internet mode")
		}
		if _, _, err := devices.Pair(context.Background(), code, "first", "Ada"); !errors.Is(err, auth.ErrInvalidCode) {
			t.Errorf("the LAN code still pairs in internet mode: %v", err)
		}
	})
	t.Run("lan: one until a device is paired", func(t *testing.T) {
		code, devices := firstCode(t, "lan")
		if code == "" {
			t.Fatal("no code logged in LAN mode")
		}
		if _, _, err := devices.Pair(context.Background(), code, "first", "Ada"); err != nil {
			t.Fatalf("the logged code doesn't pair: %v", err)
		}
		if logCode(t, config.Defaults("linux", ""), devices) != "" {
			t.Error("a code was logged although a device is paired")
		}
	})
}

func TestReloadRefusesAnUnsafeMix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fibre-recorder.toml")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	o := Options{ConfigPath: path, GOOS: "linux", Home: dir}
	write("exposure = \"internet\"\ntrusted_proxies = [\"192.168.1.2/32\"]\n")
	cfg, err := config.Load(config.Defaults(o.GOOS, o.Home), path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var current atomic.Pointer[config.Config]
	current.Store(&cfg)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))

	// Built-in TLS waits for a restart; dropping the proxies now would leave
	// the running server on plain HTTP without a proxy in front.
	write("exposure = \"internet\"\n[tls]\ncert_file = \"/c.pem\"\nkey_file = \"/k.pem\"\n")
	reload(o, &current, log)
	if got := current.Load(); len(got.TrustedProxies) == 0 {
		t.Errorf("reload dropped trusted_proxies while tls waits for a restart; log: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "reload refused") {
		t.Errorf("no refusal logged: %s", logs.String())
	}
}
