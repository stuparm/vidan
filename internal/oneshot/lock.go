package oneshot

import (
	"path/filepath"

	"github.com/stuparm/vidan/internal/session"
)

// newRun creates the run's directory under runs, exclusively (session.NewDir)
// and returns the run with its lock held.
func newRun(runs, id, localDir string) (Run, error) {
	name, dir, lock, err := session.NewDir(runs, id)
	if err != nil {
		return Run{}, err
	}
	r := Run{ID: name, Dir: dir, LocalDir: localDir, lock: lock}
	r.Context, r.Checkout, r.Tmp = filepath.Join(dir, "context"), filepath.Join(dir, "checkout"), filepath.Join(dir, "tmp")
	r.Zdot = filepath.Join(dir, "zdot")
	return r, nil
}
