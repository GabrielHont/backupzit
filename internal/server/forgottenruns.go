package server

import (
	"context"
	"sync"
	"time"
)

// Runs whose agent restarted (Unirea fork, 23 December 2026). FailStaleRuns
// only sees agents that are silent for ten minutes; a computer that restarts
// in the middle of a backup is back sooner, polls as an idle agent, and the
// run stayed "running" for ever: no alert, and every later backup of the job
// was skipped because "the previous run is still active".

// agentSilent is the message of runs failed for lack of their agent; the
// portal recognises its start.
const (
	agentSilent    = "agent stopped responding while the run was in progress"
	agentRestarted = agentSilent + ": it restarted"
)

// idleGrace is how long an agent must report no work before its runs count
// as lost. An agent that got a run polls as busy seconds later.
const idleGrace = 3 * time.Minute

// idleTracker remembers since when each agent reports no work.
type idleTracker struct {
	mu    sync.Mutex
	since map[int64]time.Time
}

// lost records a poll and reports whether the agent has had no work for
// idleGrace, without a break.
func (t *idleTracker) lost(agentID int64, busy bool, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if busy {
		delete(t.since, agentID)
		return false
	}
	if t.since == nil {
		t.since = map[int64]time.Time{}
	}
	at, ok := t.since[agentID]
	if !ok {
		t.since[agentID] = now
		return false
	}
	return now.Sub(at) >= idleGrace
}

// failForgottenRuns fails the runs an idle agent was given longer than grace
// ago.
func (s *Store) failForgottenRuns(ctx context.Context, agentID int64, grace time.Duration) (int64, error) {
	ct, err := s.db.Exec(ctx, `UPDATE runs SET finished_at=now(),
		status=CASE WHEN cancel_reason IS NOT NULL AND cancel_by<>'' THEN 'cancelled' ELSE 'failed' END,
		message=COALESCE(cancel_reason, $3)
		WHERE agent_id=$1 AND status='running' AND started_at < now() - make_interval(secs => $2)`,
		agentID, grace.Seconds(), agentRestarted)
	if err != nil {
		return 0, err
	}
	return ct.RowsAffected(), nil
}
