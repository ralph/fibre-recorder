# F1 Foundation implementation plan

**Status: done** ([#1](https://github.com/ralph/fibre-recorder/pull/1)). The merged code is the reference now: the reviews changed it after this plan (live `backup.keep` on reload, `Config.DatabasePath`/`BackupDir`, `/readyz` via access(2) instead of writing a file, snapshots published with a link from a private temp file, read-only `backup`, migrations that write nothing before the pre-migration snapshot, TLS key pair loaded before listening, `toolchain go1.27.5`).

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A runnable `fibre-recorder` binary with `serve`, `backup` and `version`, layered configuration (TOML file, environment, `--set`), a commented default config file, secret-safe logging, a test clock, a migrated SQLite store with daily snapshots, `/healthz` and `/readyz`, and CI.

**Architecture:** One Go module (`fibre-recorder`), packages under `internal/`. `config` is pure (inputs in, `Config` out) so it's fully table-tested; `store` embeds its SQL migrations; `backup` waits through `clock.Clock` so tests drive it with a fake clock; `app.Serve` wires everything and is tested end to end on a random port. Later features add tables (new migration files), routes (in `api.NewHandler`) and settings (fields in `config.Config`, lines in `default.toml.tmpl`).

**Tech Stack:** Go 1.27, `github.com/BurntSushi/toml` v1.6.0, `modernc.org/sqlite` v1.64.0 (pure Go: no C toolchain, so GoReleaser can cross-compile for Linux and macOS), `github.com/google/uuid` v1.6.0 (UUIDv7). Standard `testing` only.

**Spec:** [`../specs/2026-12-13-fibre-recorder-design.md`](../specs/2026-12-13-fibre-recorder-design.md) §3, §9, §10.1 (backups), §11 (CI). Roadmap: [`2026-12-13-roadmap.md`](2026-12-13-roadmap.md). Every code block in this plan was compiled and its tests run (`go test -race ./...`, `go vet`, staticcheck, govulncheck clean) on 13 December 2026 before the plan was written.

> **Changes after the Codex concept review (2026-12-13), made in the F1 pull request on top of the tasks below:** all pending migrations run in **one** transaction (a failed upgrade leaves the database exactly as it was, so `TestMigrationSnapshotAndRollback` expects `[1]`, not `[1 2]`); a database with a schema version the binary doesn't know is refused with a clear error; `fibre-recorder backup` opens an existing database without migrating it and fails if there is none; new setting `refresh.guide_min` (15m, spec §6.5).

## Global Constraints

- Nothing private in the repository (decision 0): test URLs use `example.invalid`; no real addresses, names or credentials.
- Module path `fibre-recorder` until the public owner is decided (spec §16).
- Config precedence: built-in defaults < config file < `FIBRE_RECORDER_*` environment < `--set` flags (decision 15).
- Config file name `fibre-recorder.toml`; default location `/config` on Linux/Docker, `~/Library/Application Support/Fibre Recorder` on macOS; recordings `/recordings` or `~/Movies/Fibre Recorder` (spec §9, §10).
- Unknown config keys are an error at start (spec §9).
- Database file `fibre-recorder.db` in the data folder, mode 0600; WAL; snapshots in `<data>/backups`, 7 kept by default (decision 17).
- Logs never contain tokens or playlist, guide or stream URLs (spec §8.3).
- Default listen address `:8080` (spec §10.1).
- Standard `testing` only; `go test -race ./...` passes before every commit.

## Branch and pull request

- [ ] Before Task 1: `git checkout -b feature/f1-foundation` from an up-to-date `main`.
- [ ] After Task 1: `git push -u origin feature/f1-foundation`, then open a **draft** pull request titled "F1: Foundation" whose body links this plan and ends with the Claude Code attribution line.
- [ ] After Task 9: follow the roadmap's workflow (`/simplify`, ready, `/code-review medium --fix`, Codex review, squash merge).

## File map

| File | Responsibility |
|---|---|
| `go.mod`, `go.sum` | Module and pinned dependencies |
| `.gitignore` | Build output, local dev data, spike output |
| `.github/workflows/ci.yml` | gofmt, vet, staticcheck, race tests, govulncheck |
| `internal/buildinfo/buildinfo.go` | Version and commit, set by `-ldflags` at release |
| `internal/config/types.go` | `Duration`, `ByteSize` text types |
| `internal/config/config.go` | `Config` struct, `Defaults`, `Validate` |
| `internal/config/keys.go` | Key walking, env names, `Load` |
| `internal/config/default.toml.tmpl`, `defaultfile.go` | The commented default file, `WriteDefault`, `DefaultPath` |
| `internal/logging/logging.go` | Logger, `Secret`, `RedactURL` |
| `internal/clock/clock.go` | `Clock`, `Real`, `Fake` |
| `internal/store/store.go`, `migrate.go`, `migrations/001_init.sql` | Open, pragmas, migrations, server id, `Snapshot` |
| `internal/backup/backup.go` | Snapshot naming, rotation, daily loop |
| `internal/api/health.go` | `NewHandler`, `/healthz`, `/readyz` |
| `internal/app/serve.go` | `LoadConfig`, `Serve`, SIGHUP reload |
| `cmd/fibre-recorder/main.go` | Command line |

---

### Task 1: Module, build info and CI

**Files:**
- Create: `go.mod`, `.gitignore`, `internal/buildinfo/buildinfo.go`, `.github/workflows/ci.yml`

**Interfaces:**
- Produces: `buildinfo.Version`, `buildinfo.Commit` (string vars), `buildinfo.String() string`.

- [ ] **Step 1: Create the module**

Run: `go mod init fibre-recorder && go mod edit -go=1.27`

- [ ] **Step 2: Write the files**

`.gitignore`:

```text
/fibre-recorder
/dist/
/.dev/
spike/out/
```
`internal/buildinfo/buildinfo.go`:

```go
// Package buildinfo holds the version and commit, set at build time with
// -ldflags "-X fibre-recorder/internal/buildinfo.Version=... -X fibre-recorder/internal/buildinfo.Commit=...".
package buildinfo

var (
	Version = "dev"
	Commit  = "none"
)

// String is the one-line version shown by `fibre-recorder version`.
func String() string {
	return "fibre-recorder " + Version + " (" + Commit + ")"
}
```
The action SHAs below were current on 13 December 2026. If newer releases exist, re-pin with `gh api repos/actions/checkout/commits/<tag> --jq .sha` (same for `actions/setup-go`).

`.github/workflows/ci.yml`:

```yaml
name: ci

on:
  pull_request:
  push:
    branches: [main]

permissions:
  contents: read

jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7.1.0
        with:
          go-version-file: go.mod
      - name: gofmt
        run: |
          unformatted=$(gofmt -l .)
          if [ -n "$unformatted" ]; then echo "$unformatted"; exit 1; fi
      - run: go vet ./...
      - run: go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
      - run: go test -race ./...
      - run: go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
```

- [ ] **Step 3: Check it builds**

Run: `go build ./... && go vet ./...`
Expected: no output.

- [ ] **Step 4: Commit and push**

```bash
git add go.mod .gitignore internal/buildinfo .github/workflows/ci.yml
git commit -m "F1: module, build info and CI"
git push -u origin feature/f1-foundation
```

Then open the draft pull request (see "Branch and pull request").

### Task 2: Config value types

**Files:**
- Create: `internal/config/types.go`
- Test: `internal/config/types_test.go`

**Interfaces:**
- Produces: `type Duration struct{ time.Duration }` with `UnmarshalText`; `type ByteSize int64` with `UnmarshalText`; constants `KB`, `MB`, `GB`, `TB` (decimal).

- [ ] **Step 1: Write the failing test**

`internal/config/types_test.go`:

```go
package config

import (
	"testing"
	"time"
)

func TestDurationUnmarshal(t *testing.T) {
	var d Duration
	if err := d.UnmarshalText([]byte("10m")); err != nil || d.Duration != 10*time.Minute {
		t.Fatalf("got %v, %v", d.Duration, err)
	}
	if err := d.UnmarshalText([]byte("ten")); err == nil {
		t.Fatal("want error for \"ten\"")
	}
}

func TestByteSizeUnmarshal(t *testing.T) {
	cases := map[string]ByteSize{"2GB": 2 * GB, "500mb": 500 * MB, " 1 TB ": TB, "7B": 7, "3KB": 3 * KB}
	for in, want := range cases {
		var s ByteSize
		if err := s.UnmarshalText([]byte(in)); err != nil || s != want {
			t.Errorf("%q: got %d, %v; want %d", in, s, err, want)
		}
	}
	for _, in := range []string{"2", "GB", "-1GB", "1.5GB", "2GiB"} {
		var s ByteSize
		if err := s.UnmarshalText([]byte(in)); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}
```

- [ ] **Step 2: Run it to see it fail**

Run: `go test ./internal/config/`
Expected: FAIL, `undefined: Duration` / `undefined: ByteSize`.

- [ ] **Step 3: Implement**

`internal/config/types.go`:

```go
package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Duration is a time.Duration written as text in the config ("2m", "6h").
type Duration struct{ time.Duration }

// UnmarshalText parses a Go duration string.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(strings.TrimSpace(string(b)))
	if err != nil {
		return fmt.Errorf("invalid duration %q: use a value like 90s, 10m or 6h", b)
	}
	d.Duration = v
	return nil
}

// ByteSize is a size in bytes written with a decimal unit ("500MB", "2GB").
type ByteSize int64

// Decimal size units.
const (
	KB ByteSize = 1000
	MB          = 1000 * KB
	GB          = 1000 * MB
	TB          = 1000 * GB
)

var sizeUnits = []struct {
	suffix string
	mult   ByteSize
}{{"TB", TB}, {"GB", GB}, {"MB", MB}, {"KB", KB}, {"B", 1}}

// UnmarshalText parses a whole number followed by B, KB, MB, GB or TB.
func (s *ByteSize) UnmarshalText(b []byte) error {
	str := strings.ToUpper(strings.TrimSpace(string(b)))
	for _, u := range sizeUnits {
		if num, ok := strings.CutSuffix(str, u.suffix); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(num), 10, 64)
			if err != nil || n < 0 {
				break
			}
			*s = ByteSize(n) * u.mult
			return nil
		}
	}
	return fmt.Errorf("invalid size %q: use a value like 500MB or 2GB", b)
}
```

- [ ] **Step 4: Run it to see it pass**

Run: `go test ./internal/config/`
Expected: `ok`.

- [ ] **Step 5: Commit**

```bash
git add internal/config/types.go internal/config/types_test.go
git commit -m "F1: config duration and size types"
```

### Task 3: Config struct, defaults, validation and loading

**Files:**
- Create: `internal/config/config.go`, `internal/config/keys.go`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Consumes: `Duration`, `ByteSize`, `GB` (Task 2).
- Produces: `config.FileName = "fibre-recorder.toml"`; `type Config` with nested `Paths`, `Recording`, `Sources`, `Refresh`, `TLS`, `Transcode`, `Backup` (fields and toml keys exactly as below; later features add fields); `Defaults(goos, home string) Config`; `(Config) Validate() error`; `Load(defaults Config, file string, environ, sets []string) (Config, error)`; `EnvPrefix = "FIBRE_RECORDER_"`; `EnvName(key string) string`; unexported `fields(*Config) []field` (used by Task 4's test).

- [ ] **Step 1: Add the TOML library**

Run: `go get github.com/BurntSushi/toml@v1.6.0`

- [ ] **Step 2: Write the failing test**

`internal/config/config_test.go`:

```go
package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultsAreValid(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		if err := Defaults(goos, "/Users/test").Validate(); err != nil {
			t.Errorf("%s: %v", goos, err)
		}
	}
	if got := Defaults("darwin", "/Users/test").Paths.Recordings; got != "/Users/test/Movies/Fibre Recorder" {
		t.Errorf("darwin recordings = %q", got)
	}
}

func TestLoadPrecedence(t *testing.T) {
	file := writeFile(t, "[recording]\nmax_concurrent = 3\npadding_after = \"15m\"\n")
	env := []string{"FIBRE_RECORDER_RECORDING_MAX_CONCURRENT=4", "PATH=/bin"}
	cfg, err := Load(Defaults("linux", ""), file, env, []string{"recording.padding_before=1m"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Recording.MaxConcurrent != 4 {
		t.Errorf("env should beat file: max_concurrent = %d", cfg.Recording.MaxConcurrent)
	}
	if cfg.Recording.PaddingAfter.Duration != 15*time.Minute {
		t.Errorf("file should beat default: padding_after = %v", cfg.Recording.PaddingAfter)
	}
	if cfg.Recording.PaddingBefore.Duration != time.Minute {
		t.Errorf("--set should apply: padding_before = %v", cfg.Recording.PaddingBefore)
	}
	if cfg.Listen != ":8080" {
		t.Errorf("untouched default changed: listen = %q", cfg.Listen)
	}

	cfg, err = Load(Defaults("linux", ""), file, env, []string{"recording.max_concurrent=5"})
	if err != nil || cfg.Recording.MaxConcurrent != 5 {
		t.Errorf("--set should beat env: %d, %v", cfg.Recording.MaxConcurrent, err)
	}
}

func TestLoadTypes(t *testing.T) {
	env := []string{
		"FIBRE_RECORDER_SOURCES_ALLOW_PRIVATE=false",
		"FIBRE_RECORDER_TRUSTED_PROXIES=10.0.0.0/8, 192.168.1.2/32",
		"FIBRE_RECORDER_RECORDING_DISK_RESERVE=5GB",
		"FIBRE_RECORDER_EXPOSURE=internet",
	}
	cfg, err := Load(Defaults("linux", ""), "", env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sources.AllowPrivate || cfg.Recording.DiskReserve != 5*GB || len(cfg.TrustedProxies) != 2 || cfg.TrustedProxies[1] != "192.168.1.2/32" {
		t.Errorf("got %+v", cfg)
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	file := writeFile(t, "listen = \":9000\"\n[recording]\nmax_concurent = 3\n")
	_, err := Load(Defaults("linux", ""), file, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "recording.max_concurent") {
		t.Fatalf("want unknown-key error naming the key, got %v", err)
	}
	if _, err := Load(Defaults("linux", ""), "", nil, []string{"nope=1"}); err == nil {
		t.Fatal("want error for unknown --set key")
	}
}

func TestLoadReportsBadValues(t *testing.T) {
	_, err := Load(Defaults("linux", ""), "", []string{"FIBRE_RECORDER_RECORDING_MAX_CONCURRENT=two"}, nil)
	if err == nil || !strings.Contains(err.Error(), "FIBRE_RECORDER_RECORDING_MAX_CONCURRENT") {
		t.Fatalf("want error naming the variable, got %v", err)
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name string
		set  []string
		want string // substring of the error; "" means valid
	}{
		{"internet without TLS", []string{"exposure=internet"}, "needs tls.cert_file"},
		{"internet with proxy", []string{"exposure=internet", "trusted_proxies=192.168.1.2/32"}, ""},
		{"internet with cert", []string{"exposure=internet", "tls.cert_file=/c.pem", "tls.key_file=/k.pem"}, ""},
		{"cert without key", []string{"tls.cert_file=/c.pem"}, "both cert_file and key_file"},
		{"bad exposure", []string{"exposure=wan"}, `"wan"`},
		{"bad proxy", []string{"trusted_proxies=proxy.local"}, "proxy.local"},
		{"bad public url", []string{"public_url=tv.example.invalid"}, "public_url"},
		{"good public url", []string{"public_url=https://tv.example.invalid"}, ""},
		{"zero concurrency", []string{"recording.max_concurrent=0"}, "at least 1"},
		{"negative padding", []string{"recording.padding_after=-1m"}, "negative"},
		{"record now too long", []string{"recording.now_without_guide=13h"}, "at most max_duration"},
		{"transcode", []string{"transcode.video=h264"}, "only \"off\""},
		{"tiny refresh", []string{"refresh.guide=10s"}, "at least 1m"},
	}
	for _, c := range cases {
		_, err := Load(Defaults("linux", ""), "", nil, c.set)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want error containing %q, got %v", c.name, c.want, err)
		}
	}
}
```

- [ ] **Step 3: Run it to see it fail**

Run: `go test ./internal/config/`
Expected: FAIL, `undefined: Load`, `undefined: Defaults`, `undefined: FileName`.

- [ ] **Step 4: Implement the struct, defaults and validation**

`internal/config/config.go`:

```go
// Package config loads Fibre Recorder's settings: built-in defaults, then the
// TOML file, then FIBRE_RECORDER_* environment variables, then --set flags.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"time"
)

// FileName is the config file's name inside the data folder.
const FileName = "fibre-recorder.toml"

// Config is every operator setting. The toml tags are the keys in the file.
type Config struct {
	Listen         string    `toml:"listen"`
	Name           string    `toml:"name"`
	Exposure       string    `toml:"exposure"`
	PublicURL      string    `toml:"public_url"`
	TrustedProxies []string  `toml:"trusted_proxies"`
	Paths          Paths     `toml:"paths"`
	Recording      Recording `toml:"recording"`
	Sources        Sources   `toml:"sources"`
	Refresh        Refresh   `toml:"refresh"`
	TLS            TLS       `toml:"tls"`
	Transcode      Transcode `toml:"transcode"`
	Backup         Backup    `toml:"backup"`
}

type Paths struct {
	Data       string `toml:"data"`
	Recordings string `toml:"recordings"`
}

type Recording struct {
	MaxConcurrent   int      `toml:"max_concurrent"`
	PaddingBefore   Duration `toml:"padding_before"`
	PaddingAfter    Duration `toml:"padding_after"`
	MaxDuration     Duration `toml:"max_duration"`
	NowWithoutGuide Duration `toml:"now_without_guide"`
	GapTolerance    Duration `toml:"gap_tolerance"`
	DiskReserve     ByteSize `toml:"disk_reserve"`
}

type Sources struct {
	AllowPrivate bool `toml:"allow_private"`
}

type Refresh struct {
	Playlists Duration `toml:"playlists"`
	Guide     Duration `toml:"guide"`
}

type TLS struct {
	CertFile string `toml:"cert_file"`
	KeyFile  string `toml:"key_file"`
}

type Transcode struct {
	Video string `toml:"video"`
}

type Backup struct {
	Keep int `toml:"keep"`
}

// Defaults returns the built-in settings. goos picks the platform's folders:
// /config and /recordings (the Docker volumes) everywhere except macOS, where
// they live in the user's home folder.
func Defaults(goos, home string) Config {
	data, recordings := "/config", "/recordings"
	if goos == "darwin" {
		data = filepath.Join(home, "Library", "Application Support", "Fibre Recorder")
		recordings = filepath.Join(home, "Movies", "Fibre Recorder")
	}
	return Config{
		Listen:         ":8080",
		Exposure:       "lan",
		TrustedProxies: []string{},
		Paths:          Paths{Data: data, Recordings: recordings},
		Recording: Recording{
			MaxConcurrent:   2,
			PaddingBefore:   Duration{2 * time.Minute},
			PaddingAfter:    Duration{10 * time.Minute},
			MaxDuration:     Duration{12 * time.Hour},
			NowWithoutGuide: Duration{time.Hour},
			GapTolerance:    Duration{10 * time.Second},
			DiskReserve:     2 * GB,
		},
		Sources:   Sources{AllowPrivate: true},
		Refresh:   Refresh{Playlists: Duration{24 * time.Hour}, Guide: Duration{6 * time.Hour}},
		Transcode: Transcode{Video: "off"},
		Backup:    Backup{Keep: 7},
	}
}

// Validate reports every invalid setting at once.
func (c Config) Validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if (c.TLS.CertFile == "") != (c.TLS.KeyFile == "") {
		bad("tls: set both cert_file and key_file, or neither")
	}
	switch c.Exposure {
	case "lan":
	case "internet":
		if c.TLS.CertFile == "" && len(c.TrustedProxies) == 0 {
			bad(`exposure = "internet" needs tls.cert_file and tls.key_file, or trusted_proxies for a reverse proxy that provides HTTPS`)
		}
	default:
		bad(`exposure: %q is not "lan" or "internet"`, c.Exposure)
	}
	for _, p := range c.TrustedProxies {
		if _, err := netip.ParsePrefix(p); err != nil {
			bad("trusted_proxies: %q is not a network like 192.168.1.2/32", p)
		}
	}
	if c.PublicURL != "" {
		u, err := url.Parse(c.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			bad("public_url: %q is not an http or https address", c.PublicURL)
		}
	}
	if c.Paths.Data == "" || c.Paths.Recordings == "" {
		bad("paths: data and recordings must be set")
	}
	r := c.Recording
	if r.MaxConcurrent < 1 {
		bad("recording.max_concurrent must be at least 1")
	}
	if r.PaddingBefore.Duration < 0 || r.PaddingAfter.Duration < 0 || r.GapTolerance.Duration < 0 || r.DiskReserve < 0 {
		bad("recording: padding, gap_tolerance and disk_reserve can't be negative")
	}
	if r.MaxDuration.Duration <= 0 {
		bad("recording.max_duration must be positive")
	}
	if r.NowWithoutGuide.Duration <= 0 || r.NowWithoutGuide.Duration > r.MaxDuration.Duration {
		bad("recording.now_without_guide must be positive and at most max_duration")
	}
	if c.Refresh.Playlists.Duration < time.Minute || c.Refresh.Guide.Duration < time.Minute {
		bad("refresh: intervals must be at least 1m")
	}
	if c.Transcode.Video != "off" {
		bad(`transcode.video: only "off" is supported in this version`)
	}
	if c.Backup.Keep < 0 {
		bad("backup.keep can't be negative")
	}
	return errors.Join(errs...)
}
```

- [ ] **Step 5: Implement keys, environment, `--set` and `Load`**

Environment values and `--set` values are raw strings (not TOML literals): `--set paths.data=/srv/fr`, `FIBRE_RECORDER_TRUSTED_PROXIES=10.0.0.0/8,192.168.1.2/32`. Lists are comma-separated.

`internal/config/keys.go`:

```go
package config

import (
	"encoding"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// EnvPrefix starts every environment variable name.
const EnvPrefix = "FIBRE_RECORDER_"

type field struct {
	key string // dotted, as in the file: "recording.max_concurrent"
	v   reflect.Value
}

// fields lists every setting of cfg as a settable value, in struct order.
func fields(cfg *Config) []field {
	var out []field
	var walk func(prefix string, v reflect.Value)
	walk = func(prefix string, v reflect.Value) {
		t := v.Type()
		for i := range t.NumField() {
			tag := t.Field(i).Tag.Get("toml")
			key := tag
			if prefix != "" {
				key = prefix + "." + tag
			}
			fv := v.Field(i)
			if _, leaf := fv.Addr().Interface().(encoding.TextUnmarshaler); fv.Kind() == reflect.Struct && !leaf {
				walk(key, fv)
				continue
			}
			out = append(out, field{key, fv})
		}
	}
	walk("", reflect.ValueOf(cfg).Elem())
	return out
}

// EnvName is the environment variable for a dotted key.
func EnvName(key string) string {
	return EnvPrefix + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

// setValue parses raw into v. Lists are comma-separated.
func setValue(v reflect.Value, raw string) error {
	if u, ok := v.Addr().Interface().(encoding.TextUnmarshaler); ok {
		return u.UnmarshalText([]byte(raw))
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(raw)
	case reflect.Int:
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("%q is not a whole number", raw)
		}
		v.SetInt(int64(n))
	case reflect.Bool:
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("%q is not true or false", raw)
		}
		v.SetBool(b)
	case reflect.Slice:
		parts := []string{}
		for p := range strings.SplitSeq(raw, ",") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
		v.Set(reflect.ValueOf(parts))
	default:
		return fmt.Errorf("unsupported setting type %s", v.Type())
	}
	return nil
}

// Load starts from defaults and applies the file (if file is not empty), the
// environment (KEY=VALUE pairs as from os.Environ) and sets ("key=value"), in
// that order, then validates the result.
func Load(defaults Config, file string, environ, sets []string) (Config, error) {
	cfg := defaults
	cfg.TrustedProxies = append([]string{}, defaults.TrustedProxies...)
	if file != "" {
		md, err := toml.DecodeFile(file, &cfg)
		if err != nil {
			return Config{}, fmt.Errorf("config file %s: %w", file, err)
		}
		if und := md.Undecoded(); len(und) > 0 {
			keys := make([]string, len(und))
			for i, k := range und {
				keys[i] = k.String()
			}
			sort.Strings(keys)
			return Config{}, fmt.Errorf("config file %s: unknown settings: %s", file, strings.Join(keys, ", "))
		}
	}
	env := map[string]string{}
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	all := fields(&cfg)
	for _, f := range all {
		if raw, ok := env[EnvName(f.key)]; ok {
			if err := setValue(f.v, raw); err != nil {
				return Config{}, fmt.Errorf("%s: %w", EnvName(f.key), err)
			}
		}
	}
	for _, s := range sets {
		key, raw, ok := strings.Cut(s, "=")
		key = strings.TrimSpace(key)
		if !ok {
			return Config{}, fmt.Errorf("--set %q: use key=value", s)
		}
		found := false
		for _, f := range all {
			if f.key == key {
				if err := setValue(f.v, raw); err != nil {
					return Config{}, fmt.Errorf("--set %s: %w", key, err)
				}
				found = true
				break
			}
		}
		if !found {
			return Config{}, fmt.Errorf("--set %s: unknown setting", key)
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
```

- [ ] **Step 6: Run it to see it pass**

Run: `go mod tidy && go test ./internal/config/`
Expected: `ok`.

- [ ] **Step 7: Commit**

```bash
git add go.mod go.sum internal/config/config.go internal/config/keys.go internal/config/config_test.go
git commit -m "F1: config loading with file, environment and --set"
```

### Task 4: The commented default config file

The recorder writes this file on first start so people see every option without reading docs. A test uncomments every `# key = value` line and checks that the result lists every setting and equals `Defaults()`, so the file can't drift from the code. **When a later feature adds a setting, it adds the line here too, or this test fails.**

**Files:**
- Create: `internal/config/default.toml.tmpl`, `internal/config/defaultfile.go`
- Test: `internal/config/defaultfile_test.go`

**Interfaces:**
- Consumes: `Config`, `Defaults`, `Load`, `fields`, `EnvName`, `EnvPrefix`, `FileName` (Task 3).
- Produces: `DefaultFile(Config) string`; `WriteDefault(path string, d Config) (wrote bool, err error)` (never overwrites; mode 0600); `DefaultPath(goos, home string, environ []string) string` (`$FIBRE_RECORDER_CONFIG`, else `$FIBRE_RECORDER_PATHS_DATA/fibre-recorder.toml`, else the platform default).

- [ ] **Step 1: Write the failing test**

`internal/config/defaultfile_test.go`:

```go
package config

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// uncomment turns "# key = value" lines into settings, as a user would.
var commentedSetting = regexp.MustCompile(`(?m)^# ([a-z_]+ = .*)$`)

func TestDefaultFileListsEveryDefault(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		want := Defaults(goos, "/Users/test")
		text := commentedSetting.ReplaceAllString(DefaultFile(want), "$1")

		var got Config
		md, err := toml.Decode(text, &got)
		if err != nil {
			t.Fatalf("%s: uncommented default file doesn't parse: %v\n%s", goos, err, text)
		}
		if und := md.Undecoded(); len(und) > 0 {
			t.Errorf("%s: default file has unknown keys %v", goos, und)
		}
		for _, f := range fields(&want) {
			if !md.IsDefined(strings.Split(f.key, ".")...) {
				t.Errorf("%s: default file doesn't list %s", goos, f.key)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: default file values differ from Defaults()\n got %+v\nwant %+v", goos, got, want)
		}
	}
}

func TestDefaultFileAsWrittenChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", FileName)
	wrote, err := WriteDefault(path, Defaults("linux", ""))
	if err != nil || !wrote {
		t.Fatalf("WriteDefault: %v, %v", wrote, err)
	}
	cfg, err := Load(Defaults("linux", ""), path, nil, nil)
	if err != nil || !reflect.DeepEqual(cfg, Defaults("linux", "")) {
		t.Fatalf("loading the fresh file should give the defaults: %v", err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestWriteDefaultKeepsExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte("listen = \":9000\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wrote, err := WriteDefault(path, Defaults("linux", ""))
	if err != nil || wrote {
		t.Fatalf("WriteDefault overwrote or failed: %v, %v", wrote, err)
	}
	if b, _ := os.ReadFile(path); string(b) != "listen = \":9000\"\n" {
		t.Errorf("file changed: %q", b)
	}
}

func TestDefaultPath(t *testing.T) {
	cases := []struct {
		goos    string
		environ []string
		want    string
	}{
		{"linux", nil, "/config/fibre-recorder.toml"},
		{"darwin", nil, "/Users/test/Library/Application Support/Fibre Recorder/fibre-recorder.toml"},
		{"linux", []string{"FIBRE_RECORDER_PATHS_DATA=/var/lib/fibre-recorder"}, "/var/lib/fibre-recorder/fibre-recorder.toml"},
		{"linux", []string{"FIBRE_RECORDER_PATHS_DATA=/x", "FIBRE_RECORDER_CONFIG=/etc/fr.toml"}, "/etc/fr.toml"},
	}
	for _, c := range cases {
		if got := DefaultPath(c.goos, "/Users/test", c.environ); got != c.want {
			t.Errorf("%s %v: got %q, want %q", c.goos, c.environ, got, c.want)
		}
	}
}
```

- [ ] **Step 2: Run it to see it fail**

Run: `go test ./internal/config/`
Expected: FAIL, `undefined: DefaultFile`, `undefined: WriteDefault`, `undefined: DefaultPath`.

- [ ] **Step 3: Write the template**

`internal/config/default.toml.tmpl`:

```toml
# Fibre Recorder configuration.
# Every option is listed with its default value. Remove the leading "# " to change one.
# Each option can also be set with an environment variable: FIBRE_RECORDER_ plus the
# key in capitals, sections joined with "_" (e.g. FIBRE_RECORDER_RECORDING_MAX_CONCURRENT=3).

# listen = ":8080"
# name = ""                      # shown to clients; empty means the host name
# exposure = "lan"               # "lan", or "internet" (needs [tls] or trusted_proxies)
# public_url = ""                # e.g. "https://tv.example.invalid", reported to clients
# trusted_proxies = []           # reverse proxies allowed to forward client addresses, e.g. ["192.168.1.2/32"]

[paths]
# data = {{printf "%q" .Paths.Data}}
# recordings = {{printf "%q" .Paths.Recordings}}

[recording]
# max_concurrent = 2
# padding_before = "2m"
# padding_after = "10m"
# max_duration = "12h"
# now_without_guide = "1h"       # "record now" length when the guide has nothing on air
# gap_tolerance = "10s"          # more missing time than this makes a recording "partial"
# disk_reserve = "2GB"           # recording stops when less space than this is left

[sources]
# allow_private = true           # record from LAN sources (TVHeadend, SAT>IP, ...)

[refresh]
# playlists = "24h"
# guide = "6h"

[tls]
# cert_file = ""
# key_file = ""

[transcode]
# video = "off"                  # video conversion comes in a later version

[backup]
# keep = 7                       # daily database snapshots in <data>/backups; 0 turns them off
```

- [ ] **Step 4: Implement**

`internal/config/defaultfile.go`:

```go
package config

import (
	_ "embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

//go:embed default.toml.tmpl
var defaultTemplate string

// DefaultFile renders the commented config file for the given defaults.
func DefaultFile(d Config) string {
	var b strings.Builder
	if err := template.Must(template.New("config").Parse(defaultTemplate)).Execute(&b, d); err != nil {
		panic(err) // the template is embedded and covered by tests
	}
	return b.String()
}

// WriteDefault writes the commented config file to path unless a file is
// already there. It reports whether it wrote one.
func WriteDefault(path string, d Config) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := f.WriteString(DefaultFile(d)); err != nil {
		f.Close()
		return false, err
	}
	return true, f.Close()
}

// DefaultPath is where the config file lives when --config is not given:
// $FIBRE_RECORDER_CONFIG, else the data folder from $FIBRE_RECORDER_PATHS_DATA,
// else the platform's default data folder.
func DefaultPath(goos, home string, environ []string) string {
	var cfgEnv, dataEnv string
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case EnvPrefix + "CONFIG":
			cfgEnv = v
		case EnvName("paths.data"):
			dataEnv = v
		}
	}
	switch {
	case cfgEnv != "":
		return cfgEnv
	case dataEnv != "":
		return filepath.Join(dataEnv, FileName)
	default:
		return filepath.Join(Defaults(goos, home).Paths.Data, FileName)
	}
}
```

- [ ] **Step 5: Run it to see it pass**

Run: `go test ./internal/config/`
Expected: `ok`.

- [ ] **Step 6: Commit**

```bash
git add internal/config/default.toml.tmpl internal/config/defaultfile.go internal/config/defaultfile_test.go
git commit -m "F1: commented default config file"
```

### Task 5: Logging and clock

**Files:**
- Create: `internal/logging/logging.go`, `internal/clock/clock.go`
- Test: `internal/logging/logging_test.go`, `internal/clock/clock_test.go`

**Interfaces:**
- Produces: `logging.New(w io.Writer, level slog.Level) *slog.Logger`; `type logging.Secret string` (prints `•••` in logs and `fmt`); `logging.RedactURL(raw string) string` (keeps scheme and host); `type clock.Clock interface { Now() time.Time; After(time.Duration) <-chan time.Time }`; `clock.Real{}`; `clock.NewFake(time.Time) *clock.Fake` with `Advance(time.Duration)` and `Waiters() int`.

- [ ] **Step 1: Write the failing tests**

`internal/logging/logging_test.go`:

```go
package logging

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretNeverPrints(t *testing.T) {
	var buf bytes.Buffer
	New(&buf, slog.LevelInfo).Info("paired", "token", Secret("s3cret-token"))
	out := buf.String() + fmt.Sprintf("%v %s", Secret("s3cret-token"), Secret("s3cret-token"))
	if strings.Contains(out, "s3cret") {
		t.Fatalf("secret leaked: %s", out)
	}
}

func TestRedactURL(t *testing.T) {
	cases := map[string]string{
		"http://user:pw@iptv.example.invalid:8080/get.php?username=u&password=p": "http://iptv.example.invalid:8080/•••",
		"https://example.invalid/list.m3u":                                       "https://example.invalid/•••",
		"not a url":                                                              "•••",
		"":                                                                       "•••",
	}
	for in, want := range cases {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", in, got, want)
		}
	}
}
```
`internal/clock/clock_test.go`:

```go
package clock

import (
	"testing"
	"time"
)

func TestFakeAfter(t *testing.T) {
	start := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	c := NewFake(start)
	ch := c.After(time.Minute)
	if c.Waiters() != 1 {
		t.Fatalf("waiters = %d, want 1", c.Waiters())
	}
	c.Advance(59 * time.Second)
	select {
	case <-ch:
		t.Fatal("fired early")
	default:
	}
	c.Advance(time.Second)
	select {
	case got := <-ch:
		if !got.Equal(start.Add(time.Minute)) {
			t.Errorf("fired with %v", got)
		}
	default:
		t.Fatal("didn't fire")
	}
	if c.Waiters() != 0 {
		t.Errorf("waiters = %d after firing", c.Waiters())
	}
	select {
	case <-c.After(0):
	default:
		t.Error("After(0) should fire at once")
	}
}
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/logging/ ./internal/clock/`
Expected: FAIL, `undefined: New`, `undefined: Secret`, `undefined: RedactURL`, `undefined: NewFake`.

- [ ] **Step 3: Implement**

`internal/logging/logging.go`:

```go
// Package logging builds the server's logger and keeps secrets out of logs.
package logging

import (
	"io"
	"log/slog"
	"net/url"
)

// New returns a text logger writing to w.
func New(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
}

// Secret is a string that never prints: in logs, %v and %s it shows "•••".
// Use it for tokens, session ids and pairing codes.
type Secret string

func (Secret) LogValue() slog.Value { return slog.StringValue("•••") }
func (Secret) String() string       { return "•••" }

// RedactURL keeps only the scheme and host of a URL, so playlist, guide and
// stream addresses (which can carry credentials in the path or query) can be
// logged safely. Anything unparsable becomes "•••".
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "•••"
	}
	return u.Scheme + "://" + u.Host + "/•••"
}
```
`internal/clock/clock.go`:

```go
// Package clock lets code wait on time in a way tests can control.
package clock

import (
	"sync"
	"time"
)

// Clock is the time source for everything that waits or schedules.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// Real is the system clock.
type Real struct{}

func (Real) Now() time.Time                         { return time.Now() }
func (Real) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Fake is a manual clock for tests. Time moves only with Advance.
type Fake struct {
	mu      sync.Mutex
	now     time.Time
	waiters []waiter
}

type waiter struct {
	at time.Time
	ch chan time.Time
}

// NewFake returns a fake clock set to now.
func NewFake(now time.Time) *Fake { return &Fake{now: now} }

func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// After fires once the fake time reaches now+d. A d of zero or less fires at once.
func (f *Fake) After(d time.Duration) <-chan time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- f.now
		return ch
	}
	f.waiters = append(f.waiters, waiter{f.now.Add(d), ch})
	return ch
}

// Advance moves time forward and fires every waiter that is due.
func (f *Fake) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	kept := f.waiters[:0]
	for _, w := range f.waiters {
		if w.at.After(f.now) {
			kept = append(kept, w)
		} else {
			w.ch <- f.now
		}
	}
	f.waiters = kept
}

// Waiters is the number of pending After calls, so tests can wait until the
// code under test is blocked before advancing.
func (f *Fake) Waiters() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.waiters)
}
```

- [ ] **Step 4: Run them to see them pass**

Run: `go test -race ./internal/logging/ ./internal/clock/`
Expected: `ok` twice.

- [ ] **Step 5: Commit**

```bash
git add internal/logging internal/clock
git commit -m "F1: logging with redaction, and a test clock"
```

### Task 6: SQLite store with migrations

**Files:**
- Create: `internal/store/store.go`, `internal/store/migrate.go`, `internal/store/migrations/001_init.sql`
- Test: `internal/store/store_test.go`

**Interfaces:**
- Produces: `store.Open(ctx, path, backupDir string) (*Store, error)`; `(*Store).Close() error`; `(*Store).DB() *sql.DB`; `(*Store).Ping(ctx) error`; `(*Store).ServerID(ctx) (string, error)`; `(*Store).Snapshot(ctx, dest string) error` (dest must not exist; safe while running). Migration files are `internal/store/migrations/NNN_name.sql`, applied in order, each in a transaction; before migrating an existing database a `pre-migration-NNN-<time>.db` snapshot goes to `backupDir`. **Later features add tables only as new migration files; never edit an applied one.**

Pragmas: `busy_timeout(5000)`, `journal_mode(WAL)`, `foreign_keys(1)`, `synchronous(NORMAL)`, and `_txlock=immediate` so write transactions take the lock up front instead of failing with `SQLITE_BUSY` mid-transaction.

- [ ] **Step 1: Add the libraries**

Run: `go get modernc.org/sqlite@v1.64.0 github.com/google/uuid@v1.6.0`

- [ ] **Step 2: Write the failing test**

`internal/store/store_test.go`:

```go
package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestOpenCreatesDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data", "fibre-recorder.db")
	s, err := Open(t.Context(), path, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := s.DB().QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", mode, err)
	}
	id, err := s.ServerID(t.Context())
	if err != nil || len(id) != 36 {
		t.Fatalf("server id %q, %v", id, err)
	}
	s.Close()
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("database mode = %v, want 0600", fi.Mode().Perm())
	}

	s, err = Open(t.Context(), path, filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if again, _ := s.ServerID(t.Context()); again != id {
		t.Errorf("server id changed on reopen: %q → %q", id, again)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "backups")); len(entries) != 0 {
		t.Errorf("no migration pending, but %d snapshot(s) written", len(entries))
	}
}

func TestOpenRelativePath(t *testing.T) {
	t.Chdir(t.TempDir())
	s, err := Open(t.Context(), filepath.Join(".dev", "config", "fibre-recorder.db"), filepath.Join(".dev", "config", "backups"))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(filepath.Join(".dev", "config", "fibre-recorder.db")); err != nil {
		t.Error(err)
	}
}

func TestMigrationSnapshotAndRollback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fr.db")
	backups := filepath.Join(dir, "backups")
	v1 := fstest.MapFS{"001_init.sql": {Data: []byte(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`)}}
	s, err := open(ctx, path, backups, v1)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	broken := fstest.MapFS{
		"001_init.sql":  v1["001_init.sql"],
		"002_good.sql":  {Data: []byte(`CREATE TABLE a (x INTEGER);`)},
		"003_wrong.sql": {Data: []byte(`CREATE TABLE b (x INTEGER); NOT SQL;`)},
	}
	_, err = open(ctx, path, backups, broken)
	if err == nil || !strings.Contains(err.Error(), "003_wrong") {
		t.Fatalf("want error naming 003_wrong, got %v", err)
	}
	entries, _ := os.ReadDir(backups)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "pre-migration-002-") {
		t.Fatalf("want one pre-migration-002 snapshot, got %v", entries)
	}

	s, err = open(ctx, path, backups, v1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var versions []int
	rows, _ := s.DB().Query(`SELECT version FROM schema_migrations ORDER BY version`)
	for rows.Next() {
		var v int
		rows.Scan(&v)
		versions = append(versions, v)
	}
	rows.Close()
	if len(versions) != 2 || versions[1] != 2 {
		t.Errorf("applied versions = %v, want [1 2] (002 kept, 003 rolled back)", versions)
	}
	var n int
	s.DB().QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'b'`).Scan(&n)
	if n != 0 {
		t.Error("table b from the failed migration exists")
	}
}

func TestBadMigrationName(t *testing.T) {
	_, err := open(context.Background(), filepath.Join(t.TempDir(), "x.db"), t.TempDir(),
		fstest.MapFS{"init.sql": {Data: []byte(`SELECT 1;`)}})
	if err == nil || !strings.Contains(err.Error(), "NNN_name.sql") {
		t.Fatalf("got %v", err)
	}
}

func TestSnapshot(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(t.Context(), filepath.Join(dir, "fr.db"), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dest := filepath.Join(dir, "backups", "copy.db")
	if err := s.Snapshot(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(t.Context(), dest); err == nil {
		t.Error("second snapshot to the same name should fail")
	}
	copyStore, err := Open(t.Context(), dest, filepath.Join(dir, "other"))
	if err != nil {
		t.Fatal(err)
	}
	defer copyStore.Close()
	a, _ := s.ServerID(t.Context())
	b, _ := copyStore.ServerID(t.Context())
	if a != b {
		t.Errorf("snapshot server id %q, want %q", b, a)
	}
}
```

- [ ] **Step 3: Run it to see it fail**

Run: `go test ./internal/store/`
Expected: FAIL, `undefined: Open`, `undefined: open`. The tests include a relative database path (`TestOpenRelativePath`): the driver takes a `file:` URI, where a relative path would read as a host name.

- [ ] **Step 4: Implement**

`internal/store/migrations/001_init.sql`:

```sql
-- Server-wide values such as the stable server id.
CREATE TABLE meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT;
```
`internal/store/store.go`:

```go
// Package store owns the SQLite database: opening, migrations and snapshots.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

//go:embed migrations/*.sql
var migrations embed.FS

// Store is the open database.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) the database at path and applies pending
// migrations. Before migrating an existing database it writes a snapshot to
// backupDir.
func Open(ctx context.Context, path, backupDir string) (*Store, error) {
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return nil, err
	}
	return open(ctx, path, backupDir, sub)
}

func open(ctx context.Context, path, backupDir string, fsys fs.FS) (*Store, error) {
	// The driver takes a file: URI, where a relative path would read as a host name.
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	_, statErr := os.Stat(path)
	existed := statErr == nil

	dsn := (&url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate",
	}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrate(ctx, fsys, existed, backupDir); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES ('server_id', ?) ON CONFLICT (key) DO NOTHING`,
		uuid.Must(uuid.NewV7()).String()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DB is the handle for packages that own their own tables.
func (s *Store) DB() *sql.DB { return s.db }

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// ServerID is this installation's stable id, made on first start.
func (s *Store) ServerID(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'server_id'`).Scan(&id)
	return id, err
}

// Snapshot writes a consistent copy of the live database to dest, which must
// not exist. It is safe while the server runs.
func (s *Store) Snapshot(ctx context.Context, dest string) error {
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf("snapshot: %s already exists", dest)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	tmp := dest + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}
```
`internal/store/migrate.go`:

```go
package store

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type migration struct {
	version int
	name    string
	sql     string
}

// loadMigrations reads NNN_name.sql files, sorted by version.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		num, rest, ok := strings.Cut(strings.TrimSuffix(e.Name(), ".sql"), "_")
		v, err := strconv.Atoi(num)
		if !ok || err != nil || !strings.HasSuffix(e.Name(), ".sql") {
			return nil, fmt.Errorf("migration %q: name must be NNN_name.sql", e.Name())
		}
		body, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, migration{v, rest, string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i := 1; i < len(out); i++ {
		if out[i].version == out[i-1].version {
			return nil, fmt.Errorf("two migrations with version %d", out[i].version)
		}
	}
	return out, nil
}

func (s *Store) migrate(ctx context.Context, fsys fs.FS, existed bool, backupDir string) error {
	all, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL) STRICT`); err != nil {
		return err
	}
	applied := map[int]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	var pending []migration
	for _, m := range all {
		if !applied[m.version] {
			pending = append(pending, m)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	if existed && len(applied) > 0 {
		name := fmt.Sprintf("pre-migration-%03d-%s.db", pending[0].version, time.Now().UTC().Format("20060102T150405Z"))
		if err := s.Snapshot(ctx, filepath.Join(backupDir, name)); err != nil {
			return fmt.Errorf("snapshot before migration: %w", err)
		}
	}
	for _, m := range pending {
		if err := s.apply(ctx, m); err != nil {
			return fmt.Errorf("migration %03d_%s: %w", m.version, m.name, err)
		}
	}
	return nil
}

func (s *Store) apply(ctx context.Context, m migration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		m.version, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	return tx.Commit()
}
```

- [ ] **Step 5: Run it to see it pass**

Run: `go mod tidy && go test -race ./internal/store/`
Expected: `ok`.

- [ ] **Step 6: Commit**

```bash
git add go.mod go.sum internal/store
git commit -m "F1: SQLite store with migrations and snapshots"
```

### Task 7: Daily snapshots

**Files:**
- Create: `internal/backup/backup.go`
- Test: `internal/backup/backup_test.go`

**Interfaces:**
- Consumes: `clock.Clock`, `clock.NewFake` (Task 5). `*store.Store` satisfies `backup.Snapshotter` (Task 6).
- Produces: `backup.Snapshotter` interface `{ Snapshot(ctx, dest string) error }`; `backup.Name(time.Time) string` (`fibre-recorder-20261213T030000Z.db`); `backup.Newest(dir) (time.Time, bool, error)`; `backup.Rotate(dir string, keep int) error` (touches only daily snapshots, never `pre-migration-*`); `backup.NextDue(newest time.Time, have bool, now time.Time) time.Duration`; `backup.Once(ctx, clk, s, dir, keep) (string, error)`; `backup.Run(ctx, clk, s, dir, keep, log)` (returns at once when `keep == 0`; retries an hour after a failure).

- [ ] **Step 1: Write the failing test**

`internal/backup/backup_test.go`:

```go
package backup

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fibre-recorder/internal/clock"
)

var t0 = time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)

type fileSnapshotter struct{ made chan string }

func (f fileSnapshotter) Snapshot(_ context.Context, dest string) error {
	if err := os.WriteFile(dest, []byte("db"), 0o600); err != nil {
		return err
	}
	f.made <- filepath.Base(dest)
	return nil
}

func touch(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRotateKeepsNewestAndIgnoresOtherFiles(t *testing.T) {
	dir := t.TempDir()
	for i := range 5 {
		touch(t, dir, Name(t0.Add(time.Duration(i)*Interval)))
	}
	touch(t, dir, "pre-migration-002-20261201T000000Z.db")
	if err := Rotate(dir, 2); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := []string{Name(t0.Add(3 * Interval)), Name(t0.Add(4 * Interval)), "pre-migration-002-20261201T000000Z.db"}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestNextDue(t *testing.T) {
	if d := NextDue(time.Time{}, false, t0); d != 0 {
		t.Errorf("no snapshot yet: %v, want 0", d)
	}
	if d := NextDue(t0, true, t0.Add(20*time.Hour)); d != 4*time.Hour {
		t.Errorf("got %v, want 4h", d)
	}
	if d := NextDue(t0, true, t0.Add(30*time.Hour)); d != 0 {
		t.Errorf("overdue: got %v, want 0", d)
	}
}

func TestRunSnapshotsDaily(t *testing.T) {
	dir := t.TempDir()
	clk := clock.NewFake(t0)
	snap := fileSnapshotter{made: make(chan string, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Run(ctx, clk, snap, dir, 7, slog.New(slog.NewTextHandler(io.Discard, nil)))
		close(done)
	}()

	if got := <-snap.made; got != Name(t0) {
		t.Fatalf("first snapshot %q, want %q", got, Name(t0))
	}
	waitForWaiter(t, clk)
	clk.Advance(Interval - time.Second)
	select {
	case got := <-snap.made:
		t.Fatalf("snapshot %q before a day passed", got)
	case <-time.After(50 * time.Millisecond):
	}
	clk.Advance(time.Second)
	if got := <-snap.made; got != Name(t0.Add(Interval)) {
		t.Fatalf("second snapshot %q", got)
	}
	cancel()
	<-done
}

func TestRunOffWhenKeepIsZero(t *testing.T) {
	snap := fileSnapshotter{made: make(chan string, 1)}
	Run(context.Background(), clock.NewFake(t0), snap, t.TempDir(), 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if len(snap.made) != 0 {
		t.Error("snapshot taken with keep = 0")
	}
}

func waitForWaiter(t *testing.T, clk *clock.Fake) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for clk.Waiters() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Run never waited on the clock")
		}
		time.Sleep(time.Millisecond)
	}
}
```

- [ ] **Step 2: Run it to see it fail**

Run: `go test ./internal/backup/`
Expected: FAIL, `undefined: Name`, `undefined: Rotate`, `undefined: Run`.

- [ ] **Step 3: Implement**

`internal/backup/backup.go`:

```go
// Package backup makes daily database snapshots and keeps the newest few.
package backup

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"fibre-recorder/internal/clock"
)

const (
	prefix = "fibre-recorder-"
	suffix = ".db"
	layout = "20060102T150405Z"
	// Interval between daily snapshots.
	Interval = 24 * time.Hour
	// retryAfter is the wait after a failed snapshot.
	retryAfter = time.Hour
)

// Snapshotter writes a consistent copy of the database to dest.
type Snapshotter interface {
	Snapshot(ctx context.Context, dest string) error
}

// Name is the file name of a daily snapshot taken at t.
func Name(t time.Time) string { return prefix + t.UTC().Format(layout) + suffix }

func parse(name string) (time.Time, bool) {
	stamp, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return time.Time{}, false
	}
	stamp, ok = strings.CutSuffix(stamp, suffix)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(layout, stamp)
	return t, err == nil
}

// snapshots lists the daily snapshots in dir, oldest first. Other files
// (such as pre-migration snapshots) are ignored.
func snapshots(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if _, ok := parse(e.Name()); ok && e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names) // the time stamp sorts chronologically
	return names, nil
}

// Newest returns the time of the newest daily snapshot, if any.
func Newest(dir string) (time.Time, bool, error) {
	names, err := snapshots(dir)
	if err != nil || len(names) == 0 {
		return time.Time{}, false, err
	}
	t, _ := parse(names[len(names)-1])
	return t, true, nil
}

// Rotate deletes the oldest daily snapshots so that keep remain.
func Rotate(dir string, keep int) error {
	names, err := snapshots(dir)
	if err != nil {
		return err
	}
	for len(names) > keep {
		if err := os.Remove(filepath.Join(dir, names[0])); err != nil {
			return err
		}
		names = names[1:]
	}
	return nil
}

// NextDue is how long to wait before the next daily snapshot.
func NextDue(newest time.Time, have bool, now time.Time) time.Duration {
	if !have {
		return 0
	}
	return max(newest.Add(Interval).Sub(now), 0)
}

// Once takes a snapshot now and, if keep > 0, rotates. It returns the path.
func Once(ctx context.Context, clk clock.Clock, s Snapshotter, dir string, keep int) (string, error) {
	dest := filepath.Join(dir, Name(clk.Now()))
	if err := s.Snapshot(ctx, dest); err != nil {
		return "", err
	}
	if keep > 0 {
		if err := Rotate(dir, keep); err != nil {
			return dest, err
		}
	}
	return dest, nil
}

// Run takes a snapshot whenever the newest one is a day old, until ctx ends.
// keep = 0 turns daily snapshots off.
func Run(ctx context.Context, clk clock.Clock, s Snapshotter, dir string, keep int, log *slog.Logger) {
	if keep == 0 {
		return
	}
	for {
		newest, have, err := Newest(dir)
		if err != nil {
			log.Error("backup: reading snapshots", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-clk.After(NextDue(newest, have, clk.Now())):
		}
		path, err := Once(ctx, clk, s, dir, keep)
		if err != nil {
			log.Error("backup: snapshot failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-clk.After(retryAfter):
			}
			continue
		}
		log.Info("backup: snapshot written", "file", filepath.Base(path))
	}
}
```

- [ ] **Step 4: Run it to see it pass**

Run: `go test -race ./internal/backup/`
Expected: `ok`.

- [ ] **Step 5: Commit**

```bash
git add internal/backup
git commit -m "F1: daily database snapshots with rotation"
```

### Task 8: Health endpoints

**Files:**
- Create: `internal/api/health.go`
- Test: `internal/api/health_test.go`

**Interfaces:**
- Produces: `api.Pinger` interface `{ Ping(ctx) error }`; `api.Health{DB Pinger; MediaRoot string}`; `api.NewHandler(Health) http.Handler` with `GET /healthz` (always 200) and `GET /readyz` (200, or 503 naming the failing check without paths or error text). F2 extends `NewHandler` with the API routes.

- [ ] **Step 1: Write the failing test**

`internal/api/health_test.go`:

```go
package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

type fakeDB struct{ err error }

func (f fakeDB) Ping(context.Context) error { return f.err }

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestHealthz(t *testing.T) {
	code, body := get(t, NewHandler(Health{DB: fakeDB{}, MediaRoot: t.TempDir()}), "/healthz")
	if code != http.StatusOK || !strings.Contains(body, `"ok"`) {
		t.Errorf("got %d %s", code, body)
	}
}

func TestReadyz(t *testing.T) {
	code, body := get(t, NewHandler(Health{DB: fakeDB{}, MediaRoot: t.TempDir()}), "/readyz")
	if code != http.StatusOK {
		t.Errorf("healthy: got %d %s", code, body)
	}

	missing := filepath.Join(t.TempDir(), "secret-folder-name", "x")
	code, body = get(t, NewHandler(Health{DB: fakeDB{errors.New("disk I/O error at /config/fibre-recorder.db")}, MediaRoot: missing}), "/readyz")
	if code != http.StatusServiceUnavailable {
		t.Errorf("unhealthy: got %d", code)
	}
	for _, want := range []string{`"database":"unavailable"`, `"recordings":"not writable"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body %s lacks %s", body, want)
		}
	}
	for _, leak := range []string{"secret-folder-name", "/config", "disk I/O"} {
		if strings.Contains(body, leak) {
			t.Errorf("body leaks %q: %s", leak, body)
		}
	}
}
```

- [ ] **Step 2: Run it to see it fail**

Run: `go test ./internal/api/`
Expected: FAIL, `undefined: NewHandler`.

- [ ] **Step 3: Implement**

`internal/api/health.go`:

```go
// Package api holds the HTTP handlers.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"time"
)

// Pinger is anything that can say it's reachable (the store).
type Pinger interface {
	Ping(ctx context.Context) error
}

// Health is what /readyz checks.
type Health struct {
	DB        Pinger
	MediaRoot string
}

// NewHandler returns the server's routes. Later features add theirs here.
func NewHandler(h Health) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", h.ready)
	return mux
}

// ready reports whether the database answers and the recordings folder is
// writable. It names failing checks but never paths or error details.
func (h Health) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	checks := map[string]string{"database": "ok", "recordings": "ok"}
	status := http.StatusOK
	if err := h.DB.Ping(ctx); err != nil {
		checks["database"], status = "unavailable", http.StatusServiceUnavailable
	}
	if f, err := os.CreateTemp(h.MediaRoot, ".ready-*"); err != nil {
		checks["recordings"], status = "not writable", http.StatusServiceUnavailable
	} else {
		f.Close()
		os.Remove(f.Name())
	}
	body := map[string]any{"status": "ok", "checks": checks}
	if status != http.StatusOK {
		body["status"] = "unavailable"
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
```

- [ ] **Step 4: Run it to see it pass**

Run: `go test ./internal/api/`
Expected: `ok`.

- [ ] **Step 5: Commit**

```bash
git add internal/api
git commit -m "F1: /healthz and /readyz"
```

### Task 9: `serve`, `backup` and the command line

**Files:**
- Create: `internal/app/serve.go`, `cmd/fibre-recorder/main.go`
- Test: `internal/app/serve_test.go`, `cmd/fibre-recorder/main_test.go`
- Modify: `README.md` (development section)

**Interfaces:**
- Consumes: everything above.
- Produces: `app.DatabaseFile = "fibre-recorder.db"`; `app.Options{ConfigPath string; Sets, Environ []string; GOOS, Home string; Log io.Writer; Ready func(addr string)}`; `app.LoadConfig(Options) (config.Config, bool, error)` (writes the default file first); `app.BackupDir(config.Config) string`; `app.Serve(ctx, Options) error` (graceful shutdown on ctx end, `SIGHUP` reloads settings and keeps `listen`, `paths`, `exposure` and `tls` until restart). The binary: `fibre-recorder serve|backup|version [--config PATH] [--set KEY=VALUE]...`; SIGINT and SIGTERM stop it gracefully.

- [ ] **Step 1: Write the failing tests**

The serve test's HTTP client disables keep-alive: an idle keep-alive connection makes `http.Server.Shutdown` wait several seconds.

`internal/app/serve_test.go`:

```go
package app

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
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
	for _, f := range []string{"fibre-recorder.toml", DatabaseFile} {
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
```
`cmd/fibre-recorder/main_test.go`:

```go
package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(context.Background(), args, nil, &out, &errb)
	return code, out.String(), errb.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := runCmd(t, "version")
	if code != 0 || !strings.HasPrefix(out, "fibre-recorder dev") {
		t.Errorf("got %d %q", code, out)
	}
}

func TestUnknownCommand(t *testing.T) {
	if code, _, errOut := runCmd(t, "frobnicate"); code != 2 || !strings.Contains(errOut, "Usage") {
		t.Errorf("got %d %q", code, errOut)
	}
	if code, _, _ := runCmd(t); code != 2 {
		t.Errorf("no args: got %d", code)
	}
}

func TestBackupCommand(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "fibre-recorder.toml")
	code, out, errOut := runCmd(t, "backup", "--config", cfg, "--set", "paths.data="+dir, "--set", "paths.recordings="+filepath.Join(dir, "rec"))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	path := strings.TrimSpace(out)
	if filepath.Dir(path) != filepath.Join(dir, "backups") {
		t.Errorf("snapshot at %q", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error(err)
	}
}
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/app/ ./cmd/fibre-recorder/`
Expected: FAIL, `undefined: Serve`, `undefined: run`.

- [ ] **Step 3: Implement**

`internal/app/serve.go`:

```go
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
```
`cmd/fibre-recorder/main.go`:

```go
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
```

- [ ] **Step 4: Run everything**

Run: `gofmt -l . && go vet ./... && go test -race ./... && go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./... && go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...`
Expected: no gofmt output, every package `ok`, staticcheck silent, `No vulnerabilities found.`

- [ ] **Step 5: Try it by hand.** Use a built binary: `go run` doesn't pass signals on to the program it starts.

```bash
go build -o .dev/fibre-recorder ./cmd/fibre-recorder
.dev/fibre-recorder serve --config .dev/config/fibre-recorder.toml --set paths.data=.dev/config --set paths.recordings=.dev/recordings &
sleep 2
curl -s localhost:8080/healthz; echo
curl -s localhost:8080/readyz; echo
kill -HUP %1; sleep 1          # log: msg="config reloaded"
kill %1; sleep 1               # log: msg="shutting down"
ls .dev/config .dev/config/backups
```

Expected: `{"status":"ok"}`, then `{"checks":{"database":"ok","recordings":"ok"},"status":"ok"}`; the log shows `wrote default config file`, `listening`, `backup: snapshot written`, `config reloaded`, `shutting down`; `.dev/config` holds `fibre-recorder.toml` (every option commented), `fibre-recorder.db` and `backups/fibre-recorder-<time>.db`. (This check found that relative data paths broke the SQLite URI; `TestOpenRelativePath` now covers it.)

- [ ] **Step 6: Add a development section to `README.md`** (after the links):

````markdown
## Development

Needs Go 1.27. ffmpeg is not needed yet.

```bash
go test -race ./...
go run ./cmd/fibre-recorder serve --config .dev/config/fibre-recorder.toml --set paths.data=.dev/config --set paths.recordings=.dev/recordings
```

The first start writes `.dev/config/fibre-recorder.toml` with every setting and its default. `.dev/` is git-ignored.
````

- [ ] **Step 7: Commit and push**

```bash
git add internal/app cmd README.md
git commit -m "F1: serve and backup commands"
git push
```

## After the tasks

- [ ] CI is green on the pull request.
- [ ] `/simplify`, mark ready, `/code-review medium --fix`, Codex review, squash merge (roadmap workflow).
- [ ] In `docs/plans/2026-12-13-roadmap.md`, mark F1 done with the pull request link.
