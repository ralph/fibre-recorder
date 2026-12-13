package fsutil

import (
	"errors"
	"os"
	"syscall"
)

// ErrLocked means that another process has the lock.
var ErrLocked = errors.New("locked by another process")

// Lock takes the lock at path, a file that stays. The lock goes with unlock,
// or with the process. Some network file systems have no locks: then the
// error is another one than ErrLocked.
func Lock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = ErrLocked
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}
