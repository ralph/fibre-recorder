// Package config loads Fibre Recorder's settings: built-in defaults, then the
// TOML file, then FIBRE_RECORDER_* environment variables, then --set flags.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fibre-recorder/internal/weburl"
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
	AdminTokenFile string    `toml:"admin_token_file"`
	Paths          Paths     `toml:"paths"`
	Recording      Recording `toml:"recording"`
	Sources        Sources   `toml:"sources"`
	Refresh        Refresh   `toml:"refresh"`
	TLS            TLS       `toml:"tls"`
	Transcode      Transcode `toml:"transcode"`
	Backup         Backup    `toml:"backup"`
	Storage        Storage   `toml:"storage"`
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
	// Separate is whether everybody has only their own recordings.
	Separate bool `toml:"separate"`
}

type Sources struct {
	AllowPrivate bool `toml:"allow_private"`
	MaxHeight    int  `toml:"max_height"`
}

// DatabaseFile is the database's name inside the data folder.
const DatabaseFile = "fibre-recorder.db"

// DatabasePath is the database file.
func (c Config) DatabasePath() string { return filepath.Join(c.Paths.Data, DatabaseFile) }

// AdminTokenPath is the admin token's file: admin_token_file, or
// "admin-token" in the data folder.
func (c Config) AdminTokenPath() string {
	if c.AdminTokenFile != "" {
		return c.AdminTokenFile
	}
	return filepath.Join(c.Paths.Data, "admin-token")
}

// DisplayName is the name clients show (in /info and Bonjour): name, else
// the host name without its domain, else "Fibre Recorder".
func (c Config) DisplayName() string {
	if c.Name != "" {
		return c.Name
	}
	h, _ := os.Hostname()
	return hostLabel(h)
}

// hostLabel is a host name without its domain: macOS adds .local, some
// networks their own.
func hostLabel(h string) string {
	if h, _, _ = strings.Cut(h, "."); h != "" {
		return h
	}
	return "Fibre Recorder"
}

// BackupDir is where snapshots of the database and the event log go.
func (c Config) BackupDir() string { return filepath.Join(c.Paths.Data, "backups") }

// SocketPath is the running server's control socket (decision 45).
func (c Config) SocketPath() string { return filepath.Join(c.Paths.Data, "fibre-recorder.sock") }

// LockPath is the lock a server holds on its data folder.
func (c Config) LockPath() string { return filepath.Join(c.Paths.Data, "server.lock") }

type Refresh struct {
	Playlists Duration `toml:"playlists"`
	Guide     Duration `toml:"guide"`
	GuideMin  Duration `toml:"guide_min"`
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

type Storage struct {
	// Sync is how often events are synced to disk (decision 44f).
	Sync Sync `toml:"sync"`
}

// EventsDir is the event log's folder.
func (c Config) EventsDir() string { return filepath.Join(c.Paths.Data, "events") }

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
		Sources:   Sources{AllowPrivate: true, MaxHeight: 1080},
		Refresh:   Refresh{Playlists: Duration{24 * time.Hour}, Guide: Duration{6 * time.Hour}, GuideMin: Duration{15 * time.Minute}},
		Transcode: Transcode{Video: "off"},
		Backup:    Backup{Keep: 7},
		Storage:   Storage{Sync: Sync{0}}, // always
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
		if weburl.Abs(c.PublicURL, nil, 2048) == "" {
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
	if c.Sources.MaxHeight < 0 {
		bad("sources.max_height can't be negative (0 means no limit)")
	}
	if c.Refresh.Playlists.Duration < time.Minute || c.Refresh.Guide.Duration < time.Minute || c.Refresh.GuideMin.Duration < time.Minute {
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
