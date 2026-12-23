package agent

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestUnusual(t *testing.T) {
	at := func(day int, st repo.SnapshotStats) *repo.Snapshot {
		return &repo.Snapshot{Time: time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC), Stats: st}
	}
	first := at(1, repo.SnapshotStats{Files: 1000, FilesNew: 1000})
	usual := at(2, repo.SnapshotStats{Files: 1003, FilesNew: 3, FilesChanged: 10, FilesSkipped: 990})
	deleted := at(3, repo.SnapshotStats{Files: 100, FilesSkipped: 100})
	encrypted := at(3, repo.SnapshotStats{Files: 1003, FilesChanged: 1003})
	for name, c := range map[string]struct {
		mine []*repo.Snapshot
		want bool
	}{
		"only backup":           {[]*repo.Snapshot{first}, false},
		"second backup":         {[]*repo.Snapshot{first, usual}, false},
		"most files gone":       {[]*repo.Snapshot{usual, deleted}, true},
		"every file changed":    {[]*repo.Snapshot{encrypted, first, usual}, false}, // the first backup is as large
		"changed after a usual": {[]*repo.Snapshot{usual, encrypted}, true},
		"the one after it":      {[]*repo.Snapshot{usual, deleted, at(4, repo.SnapshotStats{Files: 100, FilesSkipped: 100})}, false},
	} {
		if got := unusual(c.mine); (got != "") != c.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}
