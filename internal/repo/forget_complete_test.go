package repo_test

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestRetentionKeepsTheLastCompleteBackup(t *testing.T) {
	now := time.Now()
	mk := func(daysAgo int, errs ...string) *repo.Snapshot {
		return &repo.Snapshot{Time: now.AddDate(0, 0, -daysAgo), Stats: repo.SnapshotStats{Errors: errs}}
	}
	good, older := mk(4), mk(5)
	bad := []*repo.Snapshot{mk(1, "bad sector"), mk(2, "bad sector"), mk(3, "bad sector")}
	all := append(append([]*repo.Snapshot{}, bad...), good, older)
	remove := repo.RetentionRemove(all, repo.RetentionPolicy{KeepLast: 3})
	if len(remove) != 1 || remove[0] != older {
		t.Fatalf("removed %d, want only the older complete backup", len(remove))
	}
	// Once a complete one is kept, nothing extra stays.
	remove = repo.RetentionRemove(append([]*repo.Snapshot{mk(0)}, all...), repo.RetentionPolicy{KeepLast: 3})
	if len(remove) != 3 {
		t.Fatalf("removed %d, want 3", len(remove))
	}
}
