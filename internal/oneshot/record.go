package oneshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/stuparm/vidan/internal/journal"
	"github.com/stuparm/vidan/internal/reviewer"
	"github.com/stuparm/vidan/internal/reviews"
)

// Record writes a reviewed run to the journal as one batch (see
// reviews.Events), with the SHA-256 of every file in the run's directory
// except the checkout and the reviewer's temporary files. It writes even when
// ctx has ended, so that a review stopped from the terminal is recorded too.
// model is the configured model; versions are vidan's and the CLI's.
func Record(ctx context.Context, j *journal.Journal, run Run, report reviewer.Report, model string, versions map[string]string) error {
	ctx = context.WithoutCancel(ctx)
	files, err := hashFiles(run)
	if err != nil {
		return fmt.Errorf("hashing the run's files: %w", err)
	}
	evs, err := reviews.Events(reviews.Record{
		Report: report, Model: model, Versions: versions, Files: files,
		FinishedAt: time.Now().UTC().Truncate(time.Second),
	})
	if err != nil {
		return err
	}
	if _, err := j.Write(ctx, journal.Batch{Events: evs}); err != nil {
		return fmt.Errorf("recording run %s: %w", run.ID, err)
	}
	return nil
}

// hashFiles maps the regular files of the run's directory, relative to it,
// to their SHA-256, leaving out the checkout, the temporary directory and
// the skills copy (the set's hash covers it).
func hashFiles(run Run) (map[string]string, error) {
	files := map[string]string{}
	err := filepath.WalkDir(run.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (path == run.Checkout || path == run.Tmp || path == run.Skills || path == run.Zdot) {
			return filepath.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(run.Dir, path)
		if err != nil {
			return err
		}
		sum, err := hashFile(path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = sum
		return nil
	})
	return files, err
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
