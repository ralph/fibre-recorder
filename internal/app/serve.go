// Package app wires the server together.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"fibre-recorder/internal/api"
	"fibre-recorder/internal/backup"
	"fibre-recorder/internal/buildinfo"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/logging"
	"fibre-recorder/internal/store"
)

// DatabaseFile is the database's name inside the data folder.
const DatabaseFile = "fibre-recorder.db"

// Options are the inputs from the command line and the process environment.
type Options struct {
	ConfigPath string
	Sets       []string
	Environ    []string
	GOOS, Home string
	Log        io.Writer
	// Ready, if set, is called with the listening address once the server accepts connections.
	Ready func(addr string)
}

// LoadConfig writes the default file if none exists, then loads the settings.
func LoadConfig(o Options) (config.Config, bool, error) {
	defaults := config.Defaults(o.GOOS, o.Home)
	wrote, err := config.WriteDefault(o.ConfigPath, defaults)
	if err != nil {
		return config.Config{}, false, fmt.Errorf("writing default config: %w", err)
	}
	cfg, err := config.Load(defaults, o.ConfigPath, o.Environ, o.Sets)
	return cfg, wrote, err
}

// BackupDir is where snapshots go.
func BackupDir(cfg config.Config) string { return filepath.Join(cfg.Paths.Data, "backups") }

// Serve runs the server until ctx ends, then shuts down gracefully.
func Serve(ctx context.Context, o Options) error {
	cfg, wrote, err := LoadConfig(o)
	if err != nil {
		return err
	}
	log := logging.New(o.Log, slog.LevelInfo)
	if wrote {
		log.Info("wrote default config file", "path", o.ConfigPath)
	}

	st, err := store.Open(ctx, filepath.Join(cfg.Paths.Data, DatabaseFile), BackupDir(cfg))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := os.MkdirAll(cfg.Paths.Recordings, 0o755); err != nil {
		return fmt.Errorf("recordings folder: %w", err)
	}

	var current atomic.Pointer[config.Config]
	current.Store(&cfg)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go backup.Run(ctx, clock.Real{}, st, BackupDir(cfg), cfg.Backup.Keep, log)

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           api.NewHandler(api.Health{DB: st, MediaRoot: cfg.Paths.Recordings}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		if cfg.TLS.CertFile != "" {
			errc <- srv.ServeTLS(ln, cfg.TLS.CertFile, cfg.TLS.KeyFile)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	log.Info("listening", "addr", ln.Addr().String(), "version", buildinfo.Version, "exposure", cfg.Exposure)
	if o.Ready != nil {
		o.Ready(ln.Addr().String())
	}

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	for {
		select {
		case <-ctx.Done():
			shutdownCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			log.Info("shutting down")
			return srv.Shutdown(shutdownCtx)
		case err := <-errc:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case <-hup:
			reload(o, &current, log)
		}
	}
}

// reload re-reads the config. Settings that need a restart are reported, and
// the running server keeps their old values.
func reload(o Options, current *atomic.Pointer[config.Config], log *slog.Logger) {
	next, _, err := LoadConfig(o)
	if err != nil {
		log.Error("config reload failed; keeping the current settings", "err", err)
		return
	}
	old := current.Load()
	if next.Listen != old.Listen || next.Paths != old.Paths || next.Exposure != old.Exposure || next.TLS != old.TLS {
		log.Warn("listen, paths, exposure and tls change only after a restart")
		next.Listen, next.Paths, next.Exposure, next.TLS = old.Listen, old.Paths, old.Exposure, old.TLS
	}
	current.Store(&next)
	log.Info("config reloaded")
}
