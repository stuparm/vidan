package poller

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/stuparm/vidan/internal/github"
	"github.com/stuparm/vidan/internal/journal"
)

// viewerKey is the journal cursor that holds the account vidan watches GitHub
// as. Readers such as the review queue take "@me" from it, so that it is the
// account whose searches filled the journal, not whatever token the reader
// happens to find.
const viewerKey = "viewer"

// RecordViewer reads the account the token belongs to and keeps it in the
// journal.
func (p *Poller) RecordViewer(ctx context.Context) (github.Viewer, error) {
	v, err := p.gh.Viewer(ctx)
	if err != nil {
		return github.Viewer{}, fmt.Errorf("viewer: %w", err)
	}
	value, err := json.Marshal(v)
	if err != nil {
		return github.Viewer{}, fmt.Errorf("viewer: %w", err)
	}
	_, err = p.journal.Write(ctx, journal.Batch{Cursors: []journal.Cursor{{Key: viewerKey, Value: string(value)}}})
	return v, err
}

// LoadViewer returns the account the daemon last recorded, and whether there
// is one.
func LoadViewer(ctx context.Context, j *journal.Journal) (github.Viewer, bool, error) {
	value, ok, err := j.Cursor(ctx, viewerKey)
	if err != nil || !ok {
		return github.Viewer{}, false, err
	}
	var v github.Viewer
	if err := json.Unmarshal([]byte(value), &v); err != nil {
		return github.Viewer{}, false, fmt.Errorf("viewer: %w", err)
	}
	return v, true, nil
}
