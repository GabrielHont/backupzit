package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// lockWait bounds how long a run waits for a conflicting repository lock
// (e.g. a prune started by the same agent on another job).
const lockWait = 30 * time.Minute

func jobTag(id int64) string { return fmt.Sprintf("job:%d", id) }

func hasTag(sn *repo.Snapshot, tag string) bool {
	for _, t := range sn.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// maxRepackBytes bounds how much data one run rewrites to free the unused
// parts of packs: it is downloaded and uploaded again over the firm's line.
const maxRepackBytes = 20 << 30

// cleanEvery is how often a repository is searched for data no backup uses
// when retention has nothing to remove (Unirea fork): what stopped backups
// left behind used to stay until the first old backup expired.
const cleanEvery = 24 * time.Hour

// cleanDue reports whether a search is due for the repository at url.
func (a *Agent) cleanDue(url string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Since(a.cleaned[url]) >= cleanEvery
}

func (a *Agent) cleanDone(url string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cleaned == nil {
		a.cleaned = map[string]time.Time{}
	}
	a.cleaned[url] = time.Now()
}

// applyRetention removes snapshots of the run's job that the policy no
// longer keeps and frees the data no backup uses. It returns the removed
// snapshot IDs, a summary for the run message and problems with stored data
// the firm must hear about. Failures here do not fail the backup that just
// succeeded; they are reported as text.
func (a *Agent) applyRetention(ctx context.Context, r *repo.Repository, run api.Run) (forgotten []string, msg string, damage []string) {
	var remove []*repo.Snapshot
	held := ""
	if run.Retention != nil && !run.Retention.Empty() && run.JobID != 0 {
		sns, err := r.ListSnapshots(ctx)
		if err != nil {
			return nil, "retention skipped: " + err.Error(), nil
		}
		var mine []*repo.Snapshot
		for _, sn := range sns {
			if hasTag(sn, jobTag(run.JobID)) {
				mine = append(mine, sn)
			}
		}
		// Never remove a backup a VM currently runs from (instant recovery).
		keep := map[string]bool{}
		for _, id := range run.KeepSnapshots {
			keep[id] = true
		}
		for _, sn := range retentionRemove(mine, *run.Retention) {
			if !keep[sn.ID.String()] {
				remove = append(remove, sn)
			}
		}
		if why := unusual(mine); len(remove) > 0 && why != "" {
			// The last good backup may be among them: they stay at least
			// until the next backup. The console pauses retention itself if
			// it finds this backup suspicious too.
			remove, held = nil, "old backups kept, this backup is unusual: "+why
			a.log.Warn("old backups kept: this backup is unusual", "run", run.ID, "why", why)
		}
	}
	if len(remove) == 0 && !a.cleanDue(run.Repository.URL) {
		return nil, held, nil
	}
	wait := lockWait
	if len(remove) == 0 {
		wait = time.Minute // not urgent: tomorrow's backup tries again
	}
	lock, err := r.Lock(ctx, true, wait)
	if err != nil {
		if len(remove) == 0 {
			a.log.Info("search for unused data put off", "run", run.ID, "err", err)
			return nil, held, nil
		}
		return nil, "retention skipped: " + err.Error(), nil
	}
	defer lock.Unlock()
	for _, sn := range remove {
		if err := r.RemoveSnapshot(ctx, sn.ID); err != nil {
			return forgotten, "retention stopped: " + err.Error(), nil
		}
		forgotten = append(forgotten, sn.ID.String())
	}
	st, err := r.Prune(ctx, repo.PruneOptions{MaxRepackBytes: maxRepackBytes,
		Progress: func(m string) { a.log.Info("prune", "run", run.ID, "msg", m) }})
	removed := count(len(forgotten), "old backup", "old backups")
	if err != nil {
		if len(forgotten) == 0 {
			return nil, held, []string{fmt.Sprintf("freeing unused space failed: %v", err)}
		}
		return forgotten, "removed " + removed, []string{fmt.Sprintf("freeing space failed: %v", err)}
	}
	if st.Unread == 0 {
		a.cleanDone(run.Repository.URL)
	}
	if st.PacksMissing > 0 {
		damage = append(damage, fmt.Sprintf("%s missing from the backup storage: older backups may not restore completely",
			count(st.PacksMissing, "data pack is", "data packs are")))
	}
	if n := len(st.Damaged); n > 0 {
		damage = append(damage, fmt.Sprintf("%s on the backup storage damaged: older backups may not restore completely; the damaged data is stored again by the next backup that still has it",
			count(n, "data pack is", "data packs are")))
	}
	switch {
	case len(forgotten) > 0:
		msg = fmt.Sprintf("removed %s, freed %s", removed, humanSize(st.BytesFreed))
	case st.BytesFreed > 0:
		msg = "freed " + humanSize(st.BytesFreed) + " no backup used"
	}
	if held != "" {
		msg = strings.TrimSuffix(held+"; "+msg, "; ")
	}
	return forgotten, msg, damage
}

// unusual compares the newest backup of a job with the ones before it.
func unusual(mine []*repo.Snapshot) string {
	s := slices.Clone(mine)
	slices.SortFunc(s, func(a, b *repo.Snapshot) int { return b.Time.Compare(a.Time) })
	if len(s) < 2 {
		return ""
	}
	var hist []repo.SnapshotStats
	for _, sn := range s[1:min(len(s), 11)] {
		hist = append(hist, sn.Stats)
	}
	return strings.Join(repo.Unusual(len(s[0].Images) == 0, s[0].Stats, hist), "; ")
}

func humanSize(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// withRetention runs retention after a successful backup and merges its
// outcome into the result.
func (a *Agent) withRetention(ctx context.Context, r *repo.Repository, run api.Run, res api.RunResult) api.RunResult {
	if res.Status == api.StatusFailed {
		return res
	}
	if err := a.keepImmutable(ctx, r, res.SnapshotID); err != nil {
		a.log.Warn("extend immutability", "run", run.ID, "err", err)
		res.Status = api.StatusWarning
		res.Message = strings.TrimSpace(res.Message + " Could not extend immutability of reused data: " + err.Error())
	}
	forgotten, msg, damage := a.applyRetention(ctx, r, run)
	res.Forgotten = forgotten
	if n := r.Stats().WrongInMemory; n > 0 {
		damage = append(damage, fmt.Sprintf("this computer changed data in its memory %s while it was being stored; it was stored again correctly, but the memory (RAM) is probably faulty and must be tested",
			count(n, "time", "times")))
	}
	if len(damage) > 0 {
		res.Status = api.StatusWarning
		res.Errors = append(res.Errors, damage...)
	}
	if msg != "" {
		if res.Message != "" {
			res.Message += ". "
		}
		res.Message += msg
	}
	// Storage usage for the console's charts and forecast.
	res.RepoBytes = r.Index().StoredBytes()
	if u, ok := backend.UsageOf(ctx, r.Backend()); ok {
		res.StorageTotal, res.StorageFree = u.Total, u.Free
	}
	return res
}

// keepImmutable extends the object lock of all data the new snapshot
// reuses (no-op on storage without object lock).
func (a *Agent) keepImmutable(ctx context.Context, r *repo.Repository, snapshotID string) error {
	if snapshotID == "" {
		return nil
	}
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	sn, err := r.LoadSnapshot(ctx, snapshotID)
	if err != nil {
		return err
	}
	n, err := r.KeepImmutable(ctx, sn)
	if n > 0 {
		a.log.Info("extended immutability", "snapshot", sn.ID.Short(), "objects", n)
	}
	return err
}

// retentionRemove selects the snapshots a policy removes (see
// repo.RetentionRemove).
func retentionRemove(sns []*repo.Snapshot, p repo.RetentionPolicy) []*repo.Snapshot {
	return repo.RetentionRemove(sns, p)
}
