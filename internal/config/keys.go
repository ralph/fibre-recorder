package config

import (
	"encoding"
	"fmt"
	"os"
	"reflect"
	"slices"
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

// retired are sections that a release once wrote into the file and that
// mean nothing now. They're read and ignored: rc.13's default file has a
// [storage] section for its event log (decision 49).
var retired = []string{"storage"}

// isRetired reports whether a setting, or its section, is retired. TOML
// matched sections without regard to case, so this does too.
func isRetired(key string) bool {
	section, _, _ := strings.Cut(key, ".")
	return slices.ContainsFunc(retired, func(r string) bool { return strings.EqualFold(r, section) })
}

// Load starts from defaults and applies the file (if file is not empty), the
// environment (KEY=VALUE pairs as from os.Environ) and sets ("key=value"), in
// that order, then validates the result.
func Load(defaults Config, file string, environ, sets []string) (Config, error) {
	cfg := defaults
	cfg.TrustedProxies = append([]string{}, defaults.TrustedProxies...)
	if file != "" {
		// A FIFO or device would block the open (and with it a reload).
		if fi, err := os.Stat(file); err == nil && !fi.Mode().IsRegular() {
			return Config{}, fmt.Errorf("config file %s: not a regular file", file)
		}
		md, err := toml.DecodeFile(file, &cfg)
		if err != nil {
			return Config{}, fmt.Errorf("config file %s: %w", file, err)
		}
		var keys []string
		for _, k := range md.Undecoded() {
			if !isRetired(k[0]) {
				keys = append(keys, k.String())
			}
		}
		if len(keys) > 0 {
			slices.Sort(keys)
			return Config{}, fmt.Errorf("config file %s: unknown settings: %s", file, strings.Join(keys, ", "))
		}
	}
	all := fields(&cfg)
	byEnv := make(map[string]field, len(all))
	byKey := make(map[string]field, len(all))
	for _, f := range all {
		byEnv[EnvName(f.key)] = f
		byKey[f.key] = f
	}
	for _, kv := range environ {
		name, raw, _ := strings.Cut(kv, "=")
		if f, ok := byEnv[name]; ok {
			if err := setValue(f.v, raw); err != nil {
				return Config{}, fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	for _, s := range sets {
		key, raw, ok := strings.Cut(s, "=")
		key = strings.TrimSpace(key)
		if !ok {
			return Config{}, fmt.Errorf("--set %q: use key=value", s)
		}
		f, known := byKey[key]
		if !known && isRetired(key) {
			continue
		}
		if !known {
			return Config{}, fmt.Errorf("--set %s: unknown setting", key)
		}
		if err := setValue(f.v, raw); err != nil {
			return Config{}, fmt.Errorf("--set %s: %w", key, err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
