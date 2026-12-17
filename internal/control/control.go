// Package control is the running server's socket in the data folder: the
// way in for commands that run next to it, such as `fibre-recorder backup`
// (decision 45). The event log lives inside the server's process, so they
// can't read or write it themselves. Only the server's own user may use
// the socket; nothing on the network reaches it.
package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// ErrNoServer is what a command gets when no server answers on the socket.
var ErrNoServer = errors.New("no server is running")

// maxPath is the longest path a socket may have: 103 bytes on macOS, a bit
// more on Linux.
const maxPath = 103

// backupTimeout is how long a command waits for a snapshot: a second or two
// on a NAS for years of recordings.
const backupTimeout = 10 * time.Minute

// busyTimeout is how long the server may take to say whether it's busy.
const busyTimeout = 30 * time.Second

// Fits says why there can't be a socket at path, if there can't.
func Fits(path string) error {
	if len(path) > maxPath {
		return fmt.Errorf("the data folder's path is too long for the control socket: %s has %d bytes, at most %d", path, len(path), maxPath)
	}
	return nil
}

// Handlers are what the server does for the commands.
type Handlers struct {
	// Backup takes a snapshot of the database and the event log now, and
	// returns the database snapshot's path.
	Backup func(context.Context) (string, error)
	// Busy returns what a restart now would harm (decision 36).
	Busy func(context.Context) ([]Busy, error)
	// Pair makes a pairing code of the admin's, and says until when it's
	// good (decision 47).
	Pair func(context.Context) (string, time.Time, error)
}

type pairResponse struct {
	Code    string    `json:"code"`
	Expires time.Time `json:"expires"`
}

type backupResponse struct {
	Database string `json:"database"`
}

// Listen opens the socket at path, in place of one a server that is gone
// left. The caller holds the data folder's lock.
func Listen(path string) (net.Listener, error) {
	if err := Fits(path); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(path); err == nil && fi.Mode().Type() == fs.ModeSocket {
		os.Remove(path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("control socket: %w", err)
	}
	// Some file systems take no mode for a socket, such as Docker Desktop's
	// shared folders. There the data folder guards it, as it guards the
	// database and the admin token.
	os.Chmod(path, 0o600)
	return ln, nil
}

// Serve answers on ln until ctx ends, and then removes the socket.
func Serve(ctx context.Context, ln net.Listener, h Handlers, log *slog.Logger) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /backup", func(w http.ResponseWriter, r *http.Request) {
		path, err := h.Backup(r.Context())
		if err != nil {
			log.Error("backup: snapshot failed", "err", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		log.Info("backup: snapshot written", "file", filepath.Base(path))
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(backupResponse{path})
	})
	mux.HandleFunc("POST /pair", func(w http.ResponseWriter, r *http.Request) {
		code, expires, err := h.Pair(r.Context())
		if err != nil {
			log.Error("pair: no code", "err", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(pairResponse{code, expires})
	})
	mux.HandleFunc("GET /busy", func(w http.ResponseWriter, r *http.Request) {
		busy, err := h.Busy(r.Context())
		if err != nil {
			log.Error("busy: the recordings can't be read", "err", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(busyResponse{Recordings: busy})
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	// A snapshot that is being taken ends before the database and the
	// event log close.
	shutdown := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(shutdown)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if srv.Shutdown(ctx) != nil {
			srv.Close()
		}
	})
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("control socket", "err", err)
	}
	// Serve returns as soon as the socket closes; Shutdown, once the
	// requests have ended.
	if !stop() {
		<-shutdown
	}
}

// Busy is a recording that a restart now would harm.
type Busy struct {
	Title   string    `json:"title"`
	Channel string    `json:"channel"`
	Status  string    `json:"status"` // scheduled, recording, finalizing
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
}

type busyResponse struct {
	Recordings []Busy `json:"recordings"`
}

// AskBusy asks the server on the socket at path what a restart now would
// harm. Without a server it returns ErrNoServer.
func AskBusy(ctx context.Context, path string) ([]Busy, error) {
	ctx, cancel := context.WithTimeout(ctx, busyTimeout)
	defer cancel()
	var b busyResponse
	if err := call(ctx, path, http.MethodGet, "/busy", &b); err != nil {
		return nil, err
	}
	return b.Recordings, nil
}

// Pair asks the server on the socket at path for a pairing code. Without a
// server it returns ErrNoServer.
func Pair(ctx context.Context, path string) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, busyTimeout)
	defer cancel()
	var p pairResponse
	if err := call(ctx, path, http.MethodPost, "/pair", &p); err != nil {
		return "", time.Time{}, err
	}
	if p.Code == "" {
		return "", time.Time{}, errors.New("the server's answer has no code")
	}
	return p.Code, p.Expires, nil
}

// Backup asks the server on the socket at path for a snapshot, and returns
// the database snapshot's path. Without a server it returns ErrNoServer.
func Backup(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, backupTimeout)
	defer cancel()
	var b backupResponse
	if err := call(ctx, path, http.MethodPost, "/backup", &b); err != nil {
		return "", err
	}
	if b.Database == "" {
		return "", errors.New("the server's answer has no snapshot")
	}
	return b.Database, nil
}

// call sends a request to the server on the socket at path, and reads its
// answer into v. Without a server it returns ErrNoServer.
func call(ctx context.Context, path, method, route string, v any) error {
	// Also a path too long for a socket (Fits): then the server has none
	// either.
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return ErrNoServer
	}
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", path)
		},
	}}
	req, err := http.NewRequestWithContext(ctx, method, "http://fibre-recorder"+route, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) { // gone meanwhile, or left by one that is
		return ErrNoServer
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the server: %s", strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("the server's answer: %q", body)
	}
	return nil
}
