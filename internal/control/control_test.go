package control

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fibre-recorder/internal/testutil/shortdir"
)

func socketPath(t *testing.T) string {
	return filepath.Join(shortdir.New(t), "fibre-recorder.sock")
}

func serve(t *testing.T, path string, h Handlers) {
	t.Helper()
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Serve(ctx, ln, h, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func TestBackupAsksTheServer(t *testing.T) {
	path := socketPath(t)
	serve(t, path, Handlers{Backup: func(context.Context) (string, error) {
		return "/config/backups/fibre-recorder-20261217T030000Z.db", nil
	}})
	got, err := Backup(t.Context(), path)
	if err != nil || got != "/config/backups/fibre-recorder-20261217T030000Z.db" {
		t.Fatalf("%q, %v", got, err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket %v, %v: only the server's user may use it", fi.Mode(), err)
	}
}

func TestBackupSaysWhatFailed(t *testing.T) {
	path := socketPath(t)
	serve(t, path, Handlers{Backup: func(context.Context) (string, error) { return "", errors.New("disk full") }})
	if _, err := Backup(t.Context(), path); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("%v", err)
	}
}

func TestBackupWithoutAServer(t *testing.T) {
	path := socketPath(t)
	if _, err := Backup(t.Context(), path); !errors.Is(err, ErrNoServer) {
		t.Fatalf("no socket: %v", err)
	}
	// A server that is gone leaves its socket.
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	ln.(interface{ SetUnlinkOnClose(bool) }).SetUnlinkOnClose(false)
	ln.Close()
	if _, err := Backup(t.Context(), path); !errors.Is(err, ErrNoServer) {
		t.Fatalf("stale socket: %v", err)
	}
	// The next server takes its place.
	serve(t, path, Handlers{Backup: func(context.Context) (string, error) { return "x.db", nil }})
	if got, err := Backup(t.Context(), path); err != nil || got != "x.db" {
		t.Fatalf("%q, %v", got, err)
	}
}

func TestServeRemovesTheSocket(t *testing.T) {
	path := socketPath(t)
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	Serve(ctx, ln, Handlers{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket left: %v", err)
	}
}

func TestAPathTooLongForASocket(t *testing.T) {
	path := filepath.Join(shortdir.New(t), strings.Repeat("x", 100), "fibre-recorder.sock")
	if _, err := Listen(path); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("listen: %v", err)
	}
	if _, err := Backup(t.Context(), path); !errors.Is(err, ErrNoServer) {
		t.Fatalf("backup: %v", err)
	}
}
