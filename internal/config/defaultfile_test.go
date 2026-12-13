package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

var commentedSetting = regexp.MustCompile(`(?m)^# ([a-z_]+ = .*)$`)

// uncommented is the default file with every "# key = value" line turned into
// a setting, as a user would.
func uncommented(d Config) string {
	return commentedSetting.ReplaceAllString(DefaultFile(d), "$1")
}

func TestDefaultFileListsEveryDefault(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		want := Defaults(goos, "/Users/test")
		text := uncommented(want)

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
	// The folder may be read-only, e.g. /etc for a systemd service.
	if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Dir(path), 0o700)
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

// The guide's tables have every setting, its variable and its default.
func TestGuide(t *testing.T) {
	b, err := os.ReadFile("../../docs/guide/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Defaults("linux", "")
	var values map[string]any
	if _, err := toml.Decode(uncommented(cfg), &values); err != nil {
		t.Fatal(err)
	}
	for _, f := range fields(&cfg) {
		v := any(values)
		for _, k := range strings.Split(f.key, ".") {
			v = v.(map[string]any)[k]
		}
		def := fmt.Sprint(v)
		if s, ok := v.(string); ok {
			def = strconv.Quote(s)
		}
		if row := fmt.Sprintf("\n| `%s` | `%s` | `%s` |", f.key, EnvName(f.key), def); !strings.Contains(string(b), row) {
			t.Errorf("no row %s", row)
		}
	}
	if rows := strings.Count(string(b), "| `FIBRE_RECORDER_"); rows != len(fields(&cfg)) {
		t.Errorf("%d rows for %d settings", rows, len(fields(&cfg)))
	}
}
