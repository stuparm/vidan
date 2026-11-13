package poller

import (
	"context"
	"errors"
	"testing"
)

func TestRecordViewer(t *testing.T) {
	ctx := context.Background()
	gh := &fakeGitHub{}
	p, j := newPoller(t, gh)

	if _, ok, err := LoadViewer(ctx, j); ok || err != nil {
		t.Fatalf("LoadViewer before any record = ok %v, err %v; want none", ok, err)
	}
	gh.viewerErr = errors.New("offline")
	if _, err := p.RecordViewer(ctx); err == nil {
		t.Error("a failed read is not reported")
	}
	gh.viewerErr = nil
	if _, err := p.RecordViewer(ctx); err != nil {
		t.Fatal(err)
	}
	v, ok, err := LoadViewer(ctx, j)
	if err != nil || !ok || v.Login != "alice" || v.NodeID != "U_alice" {
		t.Errorf("LoadViewer = %+v, %v, %v; want alice", v, ok, err)
	}
}
