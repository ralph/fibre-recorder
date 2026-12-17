// Command fibre-recorder is the Fibre Recorder server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"fibre-recorder/internal/app"
	"fibre-recorder/internal/auth"
	"fibre-recorder/internal/buildinfo"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/scheduler"
	"fibre-recorder/internal/store"
)

const usage = `Usage: fibre-recorder <command> [flags]

Commands:
  serve         run the recorder
  backup        write a snapshot of the database and the event log now
  restore NAME  put a snapshot from backup in place (the server must be stopped)
  pair          print a pairing code for a new client (the server can be running)
  healthcheck   ask the running server whether it answers (exit code 0 or 1)
  busy          print what an update now would interrupt, or "idle"
  version       print the version

Flags for all but version:
  --config PATH      config file (default: $FIBRE_RECORDER_CONFIG, or fibre-recorder.toml in the data folder)
  --set KEY=VALUE    override a setting, e.g. --set recording.max_concurrent=3 (repeatable)
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

func run(ctx context.Context, args, environ []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, buildinfo.String())
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case "serve", "backup", "restore", "pair", "healthcheck", "busy":
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}

	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "config file")
	var sets []string
	fs.Func("set", "KEY=VALUE override (repeatable)", func(v string) error { sets = append(sets, v); return nil })
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	home, _ := os.UserHomeDir()
	if *cfgPath == "" {
		*cfgPath = config.DefaultPath(runtime.GOOS, home, environ)
	}
	o := app.Options{ConfigPath: *cfgPath, Sets: sets, Environ: environ, GOOS: runtime.GOOS, Home: home, Log: stderr}

	var err error
	switch args[0] {
	case "serve":
		err = app.Serve(ctx, o)
	case "backup":
		err = runBackup(ctx, o, stdout)
	case "restore":
		if fs.NArg() != 1 {
			fmt.Fprint(stderr, "usage: fibre-recorder restore [flags] SNAPSHOT (a file in the backups folder)\n")
			return 2
		}
		err = app.Restore(ctx, o, fs.Arg(0), stdout)
	case "pair":
		err = runPair(ctx, o, stdout)
	case "healthcheck":
		err = app.Healthcheck(ctx, o)
	case "busy":
		err = runBusy(ctx, o, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, "fibre-recorder:", err)
		return 1
	}
	return 0
}

// openExisting opens the database read-only, for commands that may run
// alongside the server.
func openExisting(ctx context.Context, o app.Options) (config.Config, *store.Store, error) {
	cfg, err := app.LoadConfig(o)
	if err != nil {
		return cfg, nil, err
	}
	st, err := store.OpenExisting(ctx, cfg.DatabasePath())
	return cfg, st, err
}

func runBackup(ctx context.Context, o app.Options, stdout io.Writer) error {
	path, err := app.Backup(ctx, o)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, path)
	return nil
}

// runPair writes a pairing code into the database, where the running server
// finds it (spec §8.1): no network path to the server is needed.
func runPair(ctx context.Context, o app.Options, stdout io.Writer) error {
	cfg, err := app.LoadConfig(o)
	if err != nil {
		return err
	}
	st, err := store.OpenCurrent(ctx, cfg.DatabasePath())
	if err != nil {
		return err
	}
	defer st.Close()
	code, expires, err := auth.New(st.DB(), clock.Real{}).NewPairingCode(ctx, "")
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Pairing code: %s\nEnter it in Fibre Tuner before %s. It works once.\n",
		code, expires.Local().Format("15:04 MST"))
	return nil
}

// runBusy tells update.sh whether to wait (decision 36): it prints what an
// update now would harm, or "idle". Like pair, it reads the database, so it
// needs neither the port nor a token.
func runBusy(ctx context.Context, o app.Options, stdout io.Writer) error {
	_, st, err := openExisting(ctx, o)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now()
	busy, err := scheduler.Busy(ctx, st.DB(), now)
	if err != nil {
		return err
	}
	if len(busy) == 0 {
		fmt.Fprintln(stdout, "idle")
	}
	for _, r := range busy {
		what := "is being finished"
		switch {
		case r.Status() == scheduler.StatusRecording:
			what = "records until " + r.EffectiveEnd.Local().Format("15:04")
		case r.EffectiveStart.After(now):
			what = "starts at " + r.EffectiveStart.Local().Format("15:04")
		case r.Status() == scheduler.StatusScheduled:
			what = "waits for room to record"
		}
		fmt.Fprintf(stdout, "%q (%s) %s\n", r.Title, r.ChannelName, what)
	}
	return nil
}
