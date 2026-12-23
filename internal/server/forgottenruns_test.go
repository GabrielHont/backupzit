package server_test

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// An agent that restarted no longer knows its run: the run fails and the job
// can run again. One that was only silent may still deliver its result.
func TestForgottenRuns(t *testing.T) {
	e := setup(t)
	var agent int64
	row := func(dst any, q string, args ...any) {
		t.Helper()
		if err := e.pool.QueryRow(e.ctx, q, args...).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	row(&agent, `INSERT INTO agents(uuid, hostname, repo_dir, secret_hash, last_seen_at) VALUES(gen_random_uuid(),'pc','pc','x',now()) RETURNING id`)
	add := func(age time.Duration) (id int64) {
		row(&id, `INSERT INTO runs(agent_id, kind, status, repo_url, started_at) VALUES($1,'image-backup','running','file:///x',now()-make_interval(secs => $2)) RETURNING id`, agent, age.Seconds())
		return id
	}
	status := func(id int64) (st string) {
		row(&st, `SELECT status FROM runs WHERE id=$1`, id)
		return st
	}
	old, fresh := add(time.Hour), add(time.Minute)
	n, err := e.store.FailForgottenRunsForTest(e.ctx, agent, 3*time.Minute)
	if err != nil || n != 1 || status(old) != "failed" || status(fresh) != "running" {
		t.Fatalf("%d failed, %v: old %s, fresh %s", n, err, status(old), status(fresh))
	}
	res := api.RunResult{Status: api.StatusSuccess, SnapshotID: "abc"}
	if err := e.store.FinishRun(e.ctx, agent, old, res); err == nil {
		t.Fatal("a run whose agent restarted was finished")
	}
	// Silent for a while, then it delivers the result.
	if _, err := e.pool.Exec(e.ctx, `UPDATE agents SET last_seen_at=now()-interval '1 hour' WHERE id=$1`, agent); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.FailStaleRuns(e.ctx, 10*time.Minute); err != nil || status(fresh) != "failed" {
		t.Fatal(status(fresh), err)
	}
	if err := e.store.FinishRun(e.ctx, agent, fresh, res); err != nil || status(fresh) != "success" {
		t.Fatal(status(fresh), err)
	}
	if err := e.store.FinishRun(e.ctx, agent, fresh, res); err == nil {
		t.Fatal("finished twice")
	}
	// A restore reported lost stays lost.
	var restore int64
	row(&restore, `INSERT INTO runs(agent_id, kind, status, repo_url, started_at) VALUES($1,'image-restore','running','file:///x',now()) RETURNING id`, agent)
	if _, err := e.store.FailStaleRuns(e.ctx, 10*time.Minute); err != nil || status(restore) != "failed" {
		t.Fatal(status(restore), err)
	}
	if err := e.store.FinishRun(e.ctx, agent, restore, res); err == nil {
		t.Fatal("a late restore was accepted")
	}
}

// While an agent replaces itself no other run starts: the installer would
// stop it half way.
func TestNoRunDuringUpdate(t *testing.T) {
	e := setup(t)
	var agent, update int64
	if err := e.pool.QueryRow(e.ctx, `INSERT INTO agents(uuid, hostname, repo_dir, secret_hash, last_seen_at) VALUES(gen_random_uuid(),'pc','pc','x',now()) RETURNING id`).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(e.ctx, `INSERT INTO runs(agent_id, kind, status, repo_url, started_at) VALUES($1,'agent-update','running','',now()) RETURNING id`, agent).Scan(&update); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO runs(agent_id, kind, status, repo_url) VALUES($1,'image-backup','queued','file:///x')`, agent); err != nil {
		t.Fatal(err)
	}
	if r, err := e.store.ClaimRunForTest(e.ctx, agent, false); err != nil || r != nil {
		t.Fatalf("run %v given out during the update, %v", r, err)
	}
	if err := e.store.FinishRun(e.ctx, agent, update, api.RunResult{Status: api.StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if r, err := e.store.ClaimRunForTest(e.ctx, agent, true); err != nil || r == nil {
		t.Fatalf("no run after the update: %v", err)
	}
}
