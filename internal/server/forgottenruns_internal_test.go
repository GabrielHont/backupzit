package server

import (
	"context"
	"testing"
	"time"
)

func (s *Store) FailForgottenRunsForTest(ctx context.Context, agent int64, grace time.Duration) (int64, error) {
	return s.failForgottenRuns(ctx, agent, grace)
}

func TestIdleTracker(t *testing.T) {
	var tr idleTracker
	t0 := time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		after time.Duration
		busy  bool
		want  bool
	}{
		{0, false, false}, {time.Minute, false, false}, {2 * time.Minute, true, false}, // got a run
		{4 * time.Minute, false, false}, {6 * time.Minute, false, false}, {7 * time.Minute, false, true}, {8 * time.Minute, false, true},
	} {
		if got := tr.lost(7, c.busy, t0.Add(c.after)); got != c.want {
			t.Errorf("after %v: %v, want %v", c.after, got, c.want)
		}
	}
}

func (s *Store) ClaimRunForTest(ctx context.Context, agent int64, idle bool) (*Run, error) {
	return s.claimRunIdle(ctx, agent, false, idle)
}
