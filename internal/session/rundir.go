package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// LockName is the file in a run's directory that its run holds a lock on.
const LockName = "lock"

// Lock is a held flock(2) on a run's lock file. The kernel releases it when
// the process dies, also on kill -9, so a run whose lock is free is dead.
type Lock struct {
	f    *os.File
	once sync.Once
}

// Release releases the lock. It is safe on nil and more than once.
func (l *Lock) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() { l.f.Close() })
}

// maxSuffix bounds the search for a free run directory name.
const maxSuffix = 100

// NewDir creates a run's directory under runs, exclusively: if a directory
// named id exists, the run is named id-2, id-3 and so on. It returns the
// run's name and directory with its lock held.
func NewDir(runs, id string) (name, dir string, lock *Lock, err error) {
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return "", "", nil, err
	}
	for n := 1; n <= maxSuffix; n++ {
		name := id
		if n > 1 {
			name = fmt.Sprintf("%s-%d", id, n)
		}
		dir := filepath.Join(runs, name)
		err := os.Mkdir(dir, 0o700)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", "", nil, err
		}
		lock, err := TakeLock(dir)
		if err != nil {
			return "", "", nil, err
		}
		return name, dir, lock, nil
	}
	return "", "", nil, fmt.Errorf("no free run directory for %s after %d tries", id, maxSuffix)
}

// TakeLock takes the lock of the run directory dir, without waiting.
func TakeLock(dir string) (*Lock, error) {
	f, err := os.OpenFile(filepath.Join(dir, LockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("locking run %s: %w", filepath.Base(dir), err)
	}
	return &Lock{f: f}, nil
}

// Live reports whether a run holds the lock of the run directory dir. A
// directory without a lock file is from a vidan that took no locks, and so
// not live.
func Live(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, LockName), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}
