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
	if _, err := os.Stat(path); err == nil {
		return false, nil
	}
	// Write a temporary file and link it into place, so a failed write never
	// leaves a half file behind and an existing file is never replaced.
	f, err := os.CreateTemp(filepath.Dir(path), ".fibre-recorder-*.toml")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(DefaultFile(d)); err != nil {
		f.Close()
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := os.Chmod(f.Name(), 0o600); err != nil {
		return false, err
	}
	if err := os.Link(f.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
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
