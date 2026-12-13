// Package fsutil holds small file helpers shared by several packages.
package fsutil

import (
	"os"
	"path/filepath"
)

// WriteNew writes data to a new file at path (mode 0600), creating the
// folder if needed. It writes a temporary file and links it into place, so a
// failed write never leaves a half file and an existing file is never
// replaced: then the error wraps fs.ErrExist.
func WriteNew(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}
