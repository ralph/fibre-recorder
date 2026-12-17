package config

import (
	"fmt"
	"math"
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

// Sync is how often written data are synced to disk: a duration, or
// "always" (0).
type Sync struct{ time.Duration }

// UnmarshalText parses "always" or a positive Go duration.
func (s *Sync) UnmarshalText(b []byte) error {
	if strings.TrimSpace(string(b)) == "always" {
		s.Duration = 0
		return nil
	}
	var d Duration
	// 0 would mean "always" without saying so; less than a second would
	// keep the disks busy.
	if err := d.UnmarshalText(b); err != nil || d.Duration < time.Second {
		return fmt.Errorf(`invalid sync %q: use "always" or a value of at least 1s, like 2m`, b)
	}
	s.Duration = d.Duration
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
			if err != nil || n < 0 || ByteSize(n) > math.MaxInt64/u.mult {
				break
			}
			*s = ByteSize(n) * u.mult
			return nil
		}
	}
	return fmt.Errorf("invalid size %q: use a value like 500MB or 2GB", b)
}
