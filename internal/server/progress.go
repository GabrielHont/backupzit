package server

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// liveProgress holds how far running runs are, as the agents report it
// with their polls (kept in memory only).
type liveProgress struct {
	mu sync.Mutex
	m  map[int64]progressEntry
}

type progressEntry struct {
	api.RunProgress
	agentID int64 // the agent that reported it
	at      time.Time
	// samples are the bytes done over the last rateWindow, oldest first, for
	// the speed (Unirea fork, 30 November 2026: the portal shows how far a
	// copy is and how long it has left).
	samples []progressSample
}

type progressSample struct {
	at   time.Time
	done uint64
}

// rateWindow is how far back the speed is measured: long enough to smooth
// the bursts of a backup (a pack uploaded, a snapshot taken), short enough
// to follow a change of pace. A sample is kept at most every sampleEvery,
// so an entry holds a few dozen at most, however often its agent reports.
const (
	rateWindow  = 3 * time.Minute
	sampleEvery = 5 * time.Second
	maxSamples  = int(rateWindow/sampleEvery) + 2
	// maxReports caps the runs one poll may report: an agent runs a few at
	// a time.
	maxReports = 64
)

// set records the progress an agent reported; entries of runs that stopped
// reporting are dropped after a while.
func (p *liveProgress) set(agentID int64, list []api.RunProgress, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[int64]progressEntry{}
	}
	// A run reported twice in one poll counts once, with its last report;
	// at most maxReports runs per poll.
	last := make(map[int64]int, len(list))
	for i, x := range list {
		last[x.RunID] = i
	}
	kept := 0
	for i, x := range list {
		if last[x.RunID] != i {
			continue
		}
		if kept++; kept > maxReports {
			break
		}
		var samples []progressSample
		// Keep the history only while the same agent goes forward; a restart
		// of the run (or another agent) starts it again.
		if old, ok := p.m[x.RunID]; ok && old.agentID == agentID && x.Done >= old.Done {
			samples = old.samples
			for len(samples) > 0 && now.Sub(samples[0].at) > rateWindow {
				samples = samples[1:]
			}
		}
		// Reports close together move the newest sample (time and count
		// together); the ones before it stay at least sampleEvery apart.
		if n := len(samples); n >= 2 && now.Sub(samples[n-2].at) < sampleEvery {
			samples = append(samples[:n-1:n-1], progressSample{now, x.Done})
		} else {
			if len(samples) >= maxSamples {
				samples = samples[len(samples)-maxSamples+1:]
			}
			// A new array once it would grow: the old one may still be shared.
			samples = append(samples[:len(samples):len(samples)], progressSample{now, x.Done})
		}
		p.m[x.RunID] = progressEntry{RunProgress: x, agentID: agentID, at: now, samples: samples}
	}
	for id, e := range p.m {
		if now.Sub(e.at) > 10*time.Minute {
			delete(p.m, id)
		}
	}
}

// get is the progress of the run; only its own agent can report it.
func (p *liveProgress) get(agentID, runID int64) (api.RunProgress, bool) {
	x, ok := p.snapshot(agentID, runID)
	return x.RunProgress, ok
}

// progressSnapshot is a run's progress, its speed and when it was
// reported, all from the same report.
type progressSnapshot struct {
	api.RunProgress
	at time.Time
	// rate is in bytes per second over the last rateWindow; known is false
	// while there is less than 20 seconds of it (a known rate can be 0:
	// nothing went forward).
	rate  uint64
	known bool
}

func (p *liveProgress) snapshot(agentID, runID int64) (progressSnapshot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, found := p.m[runID]
	if !found || e.agentID != agentID {
		return progressSnapshot{}, false
	}
	out := progressSnapshot{RunProgress: e.RunProgress, at: e.at}
	if len(e.samples) >= 2 {
		first, last := e.samples[0], e.samples[len(e.samples)-1]
		if span := last.at.Sub(first.at); span >= 20*time.Second && last.done >= first.done {
			out.rate, out.known = uint64(float64(last.done-first.done)/span.Seconds()), true
		}
	}
	return out, true
}

// apiRunProgress is how far a running run is, for the REST API (Unirea
// portal): bytes and files done, the total when known, the speed and an
// estimate of the time left.
type apiRunProgress struct {
	Done    uint64 `json:"done"`
	Total   uint64 `json:"total,omitempty"`
	Files   uint64 `json:"files,omitempty"`
	Percent int    `json:"percent"` // -1 if not known
	// Estimated: a file backup's percentage, from the job's previous backup.
	Estimated bool `json:"estimated,omitempty"`
	// BytesPerSec is missing while the speed is not known yet; 0 means
	// nothing went forward over the last minutes.
	BytesPerSec *uint64   `json:"bytes_per_sec,omitempty"`
	ETASeconds  int64     `json:"eta_s,omitempty"`
	ReportedAt  time.Time `json:"reported_at"`
}

// apiProgress is the progress of a running run, nil when its agent has not
// reported any.
func (s *Server) apiProgress(ctx context.Context, r Run) *apiRunProgress {
	if r.Status != "running" {
		return nil
	}
	x, ok := s.live.snapshot(r.AgentID, r.ID)
	if !ok || (x.Done == 0 && x.Total == 0 && x.Files == 0) {
		return nil
	}
	rate := x.rate
	p := &apiRunProgress{Done: x.Done, Total: x.Total, Files: x.Files, Percent: -1, ReportedAt: x.at.UTC()}
	if x.known {
		p.BytesPerSec = &rate
	}
	switch {
	case x.Total > 0:
		p.Percent = int(min(x.Done*100/x.Total, 100)) // #nosec G115 -- 0..100
		if rate > 0 && x.Total > x.Done {
			p.ETASeconds = int64((x.Total - x.Done) / rate) // #nosec G115 -- seconds, far below the limit
		}
	case x.Files > 0 && r.JobID != nil && (r.Kind == api.KindBackup || r.Kind == api.KindSystemBackup):
		files, bytes := s.store.lastBackupSize(ctx, *r.JobID, r.ID)
		if pc, ok := estimatePercent(x.Files, files, x.Scanned, bytes); ok {
			p.Percent, p.Estimated = pc, true
		}
	}
	return p
}

// runProgress is the progress of a running run for the pages.
type runProgress struct {
	// Percent is 0–100, or -1 when the size is not known yet.
	Percent int
	// Estimated marks a percentage estimated from the files and the size of
	// the job's previous backup (file backups do not know their size in
	// advance); none once both are exceeded.
	Estimated bool
	Done      string // bytes processed
	Total     string // "" if unknown
	Files     int
	FilesAll  uint64 // files of the previous backup, 0 if unknown
}

// withProgress adds the reported progress to the running runs.
func (s *Server) withProgress(ctx context.Context, runs []Run) []Run {
	for i := range runs {
		if runs[i].Status != "running" {
			continue
		}
		x, ok := s.live.get(runs[i].AgentID, runs[i].ID)
		if !ok || (x.Done == 0 && x.Total == 0 && x.Files == 0) {
			continue
		}
		p := &runProgress{Percent: -1, Done: humanBytes(x.Done), Files: int(x.Files)} // #nosec G115 -- sizes and counts for display and statistics, not negative
		switch {
		case x.Total > 0:
			p.Total = humanBytes(x.Total)
			p.Percent = int(min(x.Done*100/x.Total, 100))
		case x.Files > 0 && runs[i].JobID != nil && (runs[i].Kind == api.KindBackup || runs[i].Kind == api.KindSystemBackup):
			files, bytes := s.store.lastBackupSize(ctx, *runs[i].JobID, runs[i].ID)
			p.FilesAll = files
			if pc, ok := estimatePercent(x.Files, files, x.Scanned, bytes); ok {
				p.Percent, p.Estimated = pc, true
			}
		}
		runs[i].Progress = p
	}
	return runs
}

// estimatePercent estimates a file backup from the previous one: the share
// of its files and of its size processed so far, averaged (many small
// files and a few big ones both count). A measure already past the
// previous backup counts as done; when both are past it, there is no
// estimate (the data grew a lot).
func estimatePercent(files, prevFiles, scanned, prevBytes uint64) (int, bool) {
	var parts []float64
	past := 0
	add := func(done, prev uint64) {
		if prev == 0 || done == 0 {
			return
		}
		f := float64(done) / float64(prev)
		if f >= 1 {
			f, past = 1, past+1
		}
		parts = append(parts, f)
	}
	add(files, prevFiles)
	add(scanned, prevBytes)
	if len(parts) == 0 || past == len(parts) {
		return 0, false
	}
	sum := 0.0
	for _, f := range parts {
		sum += f
	}
	return min(int(sum*100/float64(len(parts))), 99), true
}

// lastBackupSize is the number of files and their size of the job's newest
// successful backup before run (0 if none).
func (s *Store) lastBackupSize(ctx context.Context, jobID, runID int64) (files, bytes uint64) {
	var stats json.RawMessage
	if s.db.QueryRow(ctx, `SELECT stats FROM runs WHERE job_id=$1 AND id<>$2 AND status IN ('success','warning') AND stats IS NOT NULL
		ORDER BY finished_at DESC LIMIT 1`, jobID, runID).Scan(&stats) != nil {
		return 0, 0
	}
	var st struct {
		Files uint64 `json:"files"`
		Bytes uint64 `json:"bytes"`
	}
	_ = json.Unmarshal(stats, &st)
	return st.Files, st.Bytes
}
