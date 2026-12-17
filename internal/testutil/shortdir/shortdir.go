// Package shortdir makes temporary folders with short paths, for tests with
// a Unix socket: its path may have at most 103 bytes, and t.TempDir's are
// longer on macOS.
package shortdir

import (
	"os"
	"testing"
)

// New makes a folder that goes when the test ends.
func New(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "fr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}
