package oneshot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// lockName is the file in a run's directory that its run holds a lock on.
const lockName = "lock"

// runLock is a held flock(2) on a run's lock file. The kernel releases it
// when the process dies, also on kill -9, so a run whose lock is free is
// dead.
type runLock struct {
	f    *os.File
	once sync.Once
}

// release releases the lock. It is safe on nil and more than once.
func (l *runLock) release() {
	if l == nil {
		return
	}
	l.once.Do(func() { l.f.Close() })
}

// maxSuffix bounds the search for a free run directory name.
const maxSuffix = 100

// newRun creates the run's directory under runs, exclusively: if a
// directory named id exists, the run is named id-2, id-3 and so on. It
// returns the run with its lock held.
func newRun(runs, id, localDir string) (Run, error) {
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return Run{}, err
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
			return Run{}, err
		}
		lock, err := takeLock(dir)
		if err != nil {
			return Run{}, err
		}
		r := Run{ID: name, Dir: dir, LocalDir: localDir, lock: lock}
		r.Context, r.Checkout, r.Tmp = filepath.Join(dir, "context"), filepath.Join(dir, "checkout"), filepath.Join(dir, "tmp")
		r.Zdot = filepath.Join(dir, "zdot")
		return r, nil
	}
	return Run{}, fmt.Errorf("no free run directory for %s after %d tries", id, maxSuffix)
}

// takeLock takes the lock of the run directory dir, without waiting.
func takeLock(dir string) (*runLock, error) {
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("locking run %s: %w", filepath.Base(dir), err)
	}
	return &runLock{f: f}, nil
}

// live reports whether a run holds the lock of the run directory dir. A
// directory without a lock file is from a vidan that took no locks, and so
// not live.
func live(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR, 0)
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
