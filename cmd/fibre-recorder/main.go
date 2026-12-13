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
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"fibre-recorder/internal/app"
	"fibre-recorder/internal/backup"
	"fibre-recorder/internal/buildinfo"
	"fibre-recorder/internal/clock"
	"fibre-recorder/internal/config"
	"fibre-recorder/internal/store"
)

const usage = `Usage: fibre-recorder <command> [flags]

Commands:
  serve     run the recorder
  backup    write a database snapshot now
  version   print the version

Flags for serve and backup:
  --config PATH      config file (default: $FIBRE_RECORDER_CONFIG, or fibre-recorder.toml in the data folder)
  --set KEY=VALUE    override a setting, e.g. --set recording.max_concurrent=3 (repeatable)
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

type setList []string

func (s *setList) String() string     { return strings.Join(*s, ",") }
func (s *setList) Set(v string) error { *s = append(*s, v); return nil }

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
	case "serve", "backup":
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}

	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "config file")
	var sets setList
	fs.Var(&sets, "set", "KEY=VALUE override (repeatable)")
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
	if args[0] == "serve" {
		err = app.Serve(ctx, o)
	} else {
		err = runBackup(ctx, o, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, "fibre-recorder:", err)
		return 1
	}
	return 0
}

func runBackup(ctx context.Context, o app.Options, stdout io.Writer) error {
	cfg, _, err := app.LoadConfig(o)
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, filepath.Join(cfg.Paths.Data, app.DatabaseFile), app.BackupDir(cfg))
	if err != nil {
		return err
	}
	defer st.Close()
	path, err := backup.Once(ctx, clock.Real{}, st, app.BackupDir(cfg), cfg.Backup.Keep)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, path)
	return nil
}
