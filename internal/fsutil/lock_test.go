package fsutil

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	unlock, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(path); !errors.Is(err, ErrLocked) {
		t.Errorf("a second time: %v", err)
	}
	unlock()
	if unlock, err = Lock(path); err != nil {
		t.Fatalf("again: %v", err)
	}
	unlock()
}
