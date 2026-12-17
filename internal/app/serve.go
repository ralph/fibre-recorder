// Package app wires the server together.
package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fibre-recorder/internal/api"
	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/backup"
	"fibre-recorder/internal/buildinfo"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/control"
	"fibre-recorder/internal/discovery"
	"fibre-recorder/internal/egress"
	"fibre-recorder/internal/events"
	"fibre-recorder/internal/ffmpeg"
	"fibre-recorder/internal/finalize"
	"fibre-recorder/internal/fsutil"
	"fibre-recorder/internal/library"
	"fibre-recorder/internal/logging"
	"fibre-recorder/internal/playback"
	"fibre-recorder/internal/scheduler"
	"fibre-recorder/internal/store"
)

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

// LoadConfig loads the settings: defaults, the config file (a missing file
// means none), the environment and --set flags.
func LoadConfig(o Options) (config.Config, error) {
	file := o.ConfigPath
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
		file = ""
	}
	return config.Load(config.Defaults(o.GOOS, o.Home), file, o.Environ, o.Sets)
}

// Serve runs the server until ctx ends, then shuts down gracefully. On the
// first start it writes the commented default config file.
func Serve(ctx context.Context, o Options) error {
	// Catch SIGHUP from the start: its default action would end the process
	// during a long migration.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	wrote, err := config.WriteDefault(o.ConfigPath, config.Defaults(o.GOOS, o.Home))
	if err != nil {
		return fmt.Errorf("writing default config: %w", hint(err))
	}
	cfg, err := LoadConfig(o)
	if err != nil {
		return hint(err)
	}
	log := logging.New(o.Log, slog.LevelInfo)
	if wrote {
		log.Info("wrote default config file", "path", o.ConfigPath)
	}

	tools, err := ffmpeg.Find(clock.Real{})
	if err != nil {
		return fmt.Errorf("recording needs ffmpeg and ffprobe: %w", err)
	}

	// Two servers would record the same into the same files.
	if err := folder("data", cfg.Paths.Data, 0o700, log); err != nil {
		return err
	}
	if err := folder("recordings", cfg.Paths.Recordings, 0o755, log); err != nil {
		return err
	}
	unlock, err := fsutil.Lock(cfg.LockPath())
	switch {
	case errors.Is(err, fsutil.ErrLocked):
		return fmt.Errorf("another server is running with the data folder %s", cfg.Paths.Data)
	case err != nil:
		log.Warn("the data folder can't be locked: make sure that only one server uses it", "err", err)
	default:
		defer unlock()
	}

	st, err := store.Open(ctx, cfg.DatabasePath(), cfg.BackupDir())
	if err != nil {
		return hint(err)
	}
	defer st.Close()

	// The event log (decision 44). Its folder is made here, so that a wrong
	// owner gets the hint.
	if err := os.MkdirAll(cfg.EventsDir(), 0o700); err != nil {
		return fmt.Errorf("events folder: %w", hint(err))
	}
	evlog, err := events.Open(ctx, events.Options{Dir: cfg.EventsDir(), Sync: cfg.Storage.Sync.Duration, Log: log})
	if err != nil {
		return hint(err)
	}
	defer evlog.Close()

	serverID, err := st.ServerID(ctx)
	if err != nil {
		return err
	}
	admin, created, err := auth.LoadAdminToken(cfg.AdminTokenPath(), cfg.AdminTokenFile == "")
	if err != nil {
		return hint(err)
	}
	if created {
		log.Info("generated the admin token", "file", cfg.AdminTokenPath())
	}
	// The stream's one writer (decision 47): the people and the recordings
	// are read from it when it starts, below.
	stream := events.NewWriter(evlog)
	devices := auth.New(stream, clock.Real{})

	var current atomic.Pointer[config.Config]
	current.Store(&cfg)

	ctx, cancel := context.WithCancel(ctx)
	snapshots := &backup.Both{DB: st, Events: evlog}
	var snapshotters sync.WaitGroup
	snapshotters.Go(func() {
		backup.Run(ctx, clock.Real{}, snapshots, cfg.BackupDir(), func() int { return current.Load().Backup.Keep }, log)
	})
	// Runs before the deferred Closes: no snapshot may outlive the database
	// or the event log.
	defer func() { cancel(); snapshotters.Wait() }()
	// Commands next to the server, such as `fibre-recorder backup`, come in
	// here. Without the socket, they don't reach the server, but it runs.
	// busy waits for the recordings, which are read from the stream first.
	var recordings atomic.Pointer[scheduler.Scheduler]
	if ln, err := control.Listen(cfg.SocketPath()); err != nil {
		log.Warn("commands such as backup can't reach the server", "err", err)
	} else {
		snapshotters.Go(func() {
			control.Serve(ctx, ln, control.Handlers{
				Backup: func(ctx context.Context) (string, error) {
					return backup.Once(ctx, clock.Real{}, snapshots, cfg.BackupDir(), current.Load().Backup.Keep)
				},
				Pair: func(context.Context) (string, time.Time, error) {
					return devices.NewPairingCode("")
				},
				Busy: func(ctx context.Context) ([]control.Busy, error) {
					rec := recordings.Load()
					if rec == nil {
						return nil, errors.New("the server is starting; ask again in a minute")
					}
					busy, err := rec.Busy(ctx)
					out := make([]control.Busy, len(busy))
					for i, r := range busy {
						out[i] = control.Busy{Title: r.Title, Channel: r.ChannelName, Status: string(r.Status()), Start: r.EffectiveStart, End: r.EffectiveEnd}
					}
					return out, err
				},
			}, log)
		})
	}

	// One egress client for every fetch: it holds the connection pools.
	fetcher := egress.New(egress.Options{
		AllowPrivate: func() bool { return current.Load().Sources.AllowPrivate },
		UserAgent:    "fibre-recorder/" + buildinfo.Version,
	})
	// ffmpeg reaches the sources through it, under the same policy.
	proxy, err := fetcher.Proxy()
	if err != nil {
		return fmt.Errorf("egress proxy: %w", err)
	}
	defer proxy.Close()
	lib := library.New(st.DB(), clock.Real{}, fetcher, current.Load, log)
	libDone := make(chan struct{})
	go func() { defer close(libDone); lib.Run(ctx) }()
	defer func() { cancel(); <-libDone }()

	sessions := playback.New(func() string { return current.Load().Paths.Recordings }, clock.Real{})
	rec := scheduler.New(scheduler.Options{
		DB:      st.DB(),
		Stream:  stream,
		People:  devices,
		Clock:   clock.Real{},
		Log:     log,
		Config:  current.Load,
		Library: lib,
		Fetch:   fetcher,
		Proxy:   proxy,
		Runner:  tools,
		Free:    fsutil.Free,
		Finalize: finalize.New(finalize.Options{
			Tools: tools, Clock: clock.Real{}, Log: log, Free: fsutil.Free,
			Reserve: func() int64 { return int64(current.Load().Recording.DiskReserve) },
		}),
		Viewers: sessions,
	})
	// The projections follow the stream until the scheduler has stopped:
	// what its jobs write last, as they stop, has to reach them, too.
	following, stopFollowing := context.WithCancel(context.WithoutCancel(ctx))
	defer stopFollowing()
	if err := stream.Start(following); err != nil {
		return fmt.Errorf("the people and recordings can't be read: %w", err)
	}
	rec.StartFeed() // for the event channel: what changes from now on (decision 48)
	if err := firstPairingCode(cfg, devices, log); err != nil {
		return err
	}
	lib.Recordings = rec
	recordings.Store(rec)
	recDone := make(chan struct{})
	go func() { defer close(recDone); rec.Run(ctx) }()
	defer func() { cancel(); <-recDone }()

	srv := &http.Server{
		Handler: api.NewHandler(api.Deps{
			DB:         st,
			Events:     evlog,
			Auth:       devices,
			Library:    lib,
			Recordings: rec,
			Playback:   sessions,
			Admin:      admin,
			Limiter:    auth.NewLimiter(clock.Real{}),
			Clock:      clock.Real{},
			Config:     current.Load,
			ServerID:   serverID,
			Log:        log,
			Done:       ctx.Done(), // Shutdown waits for handlers, and an event channel would keep going
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if cfg.TLS.CertFile != "" { // load before listening, so a bad key never looks ready
		cert, err := tls.LoadX509KeyPair(cfg.TLS.CertFile, cfg.TLS.KeyFile)
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	errc := make(chan error, 1)
	go func() {
		if srv.TLSConfig != nil {
			errc <- srv.ServeTLS(ln, "", "")
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	// On the internet the server is reached by its public name only, for which
	// its certificate or its proxy is made (decision 31).
	if cfg.Exposure == "lan" {
		s := discovery.Service{
			ID:     serverID,
			Name:   func() string { return current.Load().DisplayName() },
			Listen: ln.Addr().(*net.TCPAddr).AddrPort(),
			TLS:    cfg.TLS.CertFile != "",
		}
		done := make(chan struct{})
		go func() { defer close(done); discovery.Run(ctx, s, clock.Real{}, log) }()
		defer func() { cancel(); <-done }()
	}
	log.Info("listening", "addr", ln.Addr().String(), "version", buildinfo.Version, "exposure", cfg.Exposure)
	if o.Ready != nil {
		o.Ready(ln.Addr().String())
	}

	for {
		select {
		case <-ctx.Done():
			shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			log.Info("shutting down")
			err := srv.Shutdown(shutdownCtx)
			if errors.Is(err, context.DeadlineExceeded) {
				return srv.Close() // somebody is still loading a video
			}
			return err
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

// folder makes a folder if needed and tries to write there. Otherwise only
// the first recording would show that it's the wrong user's. Other trouble,
// like a full disk, doesn't stop the server: recordings can still be deleted.
func folder(name, path string, mode fs.FileMode, log *slog.Logger) error {
	if err := os.MkdirAll(path, mode); err != nil {
		return fmt.Errorf("%s folder: %w", name, hint(err))
	}
	f, err := os.CreateTemp(path, ".write-test.*.tmp")
	if err == nil {
		f.Close()
		err = os.Remove(f.Name())
	}
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%s folder: %w", name, hint(err))
	}
	if err != nil {
		log.Warn("nothing can be written to the "+name+" folder", "err", err)
	}
	return nil
}

// hint adds what to do if a folder or a file in it belongs to somebody else,
// which is what goes wrong most with a container.
func hint(err error) error {
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	return fmt.Errorf("%w (the server runs as user %d:%d: give that user the folder and what is in it, or run the server as its owner, in Docker with \"user:\" in compose.yaml)",
		err, os.Getuid(), os.Getgid())
}

// firstPairingCode logs a pairing code while no device is paired, so the
// first client can pair from the container log (spec §8.1). LAN mode only:
// on the internet, codes exist only on demand (decision 8).
// Codes live in memory, so none from an earlier start is left (decision 47d).
func firstPairingCode(cfg config.Config, devices *auth.Store, log *slog.Logger) error {
	if cfg.Exposure != "lan" || devices.HasDevices() {
		return nil
	}
	code, expires, err := devices.NewPairingCode("")
	if err != nil {
		return err
	}
	log.Info("no device is paired yet: enter this pairing code in Fibre Tuner",
		"code", code, "valid_until", expires.Local().Format("15:04 MST"),
		"later", "restart, or run: fibre-recorder pair")
	return nil
}

// reload re-reads the config. Settings that need a restart are reported, and
// the running server keeps their old values.
func reload(o Options, current *atomic.Pointer[config.Config], log *slog.Logger) {
	// Unlike LoadConfig, a missing file is an error here, not "use defaults".
	next, err := config.Load(config.Defaults(o.GOOS, o.Home), o.ConfigPath, o.Environ, o.Sets)
	if err != nil {
		log.Error("config reload failed; keeping the current settings", "err", err)
		return
	}
	old := current.Load()
	if next.Listen != old.Listen || next.Paths != old.Paths || next.Exposure != old.Exposure || next.TLS != old.TLS || next.AdminTokenFile != old.AdminTokenFile || next.Storage != old.Storage {
		log.Warn("listen, paths, exposure, tls, admin_token_file and storage change only after a restart")
		next.Listen, next.Paths, next.Exposure, next.TLS, next.AdminTokenFile, next.Storage = old.Listen, old.Paths, old.Exposure, old.TLS, old.AdminTokenFile, old.Storage
		// The mix must hold up too: dropping trusted_proxies while tls waits
		// for a restart would leave an internet server on plain HTTP.
		if err := next.Validate(); err != nil {
			log.Error("config reload refused until restart; keeping the current settings", "err", err)
			return
		}
	}
	current.Store(&next)
	log.Info("config reloaded")
}
