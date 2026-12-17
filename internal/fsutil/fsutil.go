// Package fsutil holds small file helpers shared by several packages.
package fsutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// WriteNew writes data to a new file at path (mode 0600), creating the
// folder if needed. It links a finished file into place, so a failed write
// never leaves a half file and an existing file is never replaced: then the
// error wraps fs.ErrExist.
func WriteNew(path string, data []byte) error {
	if _, err := os.Lstat(path); err == nil { // also if the folder is read-only
		return &fs.PathError{Op: "create", Path: path, Err: fs.ErrExist}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return write(path, data, 0o600, true, os.Link)
}

// Replace writes data to path in one step: readers see the old file or the
// new one. After a power cut it may be neither: for files that can be made
// again.
func Replace(path string, data []byte, mode os.FileMode) error {
	return write(path, data, mode, false, os.Rename)
}

// ReplaceDurably is like Replace, but the old file goes only once the new one
// is on the disk. That can take a while on a busy disk.
func ReplaceDurably(path string, data []byte, mode os.FileMode) error {
	return write(path, data, mode, true, os.Rename)
}

// MoveDurably moves a finished file to another place in the same file system
// once it's on the disk.
func MoveDurably(from, to string, mode os.FileMode) error {
	f, err := os.OpenFile(from, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	SyncFolder(filepath.Dir(to))
	return nil
}

// write writes a temporary file and has place move it to path.
func write(path string, data []byte, mode os.FileMode, sync bool, place func(from, to string) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	err = errors.Join(err, f.Chmod(mode))
	if sync {
		err = errors.Join(err, f.Sync())
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := place(f.Name(), path); err != nil {
		return err
	}
	if sync {
		SyncFolder(filepath.Dir(path))
	}
	return nil
}

// SyncFolder brings new names to the disk. Not every file system can do that
// for a folder, and the files are there either way.
func SyncFolder(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

// SyncTree brings every file and folder under dir to the disk.
func SyncTree(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		err = f.Sync()
		if d.IsDir() {
			err = nil // not every file system syncs a folder
		}
		return errors.Join(err, f.Close())
	})
}
