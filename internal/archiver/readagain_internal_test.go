package archiver

import (
	"fmt"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Whatever the interval between backups, no file goes unread for longer than
// readAgainDays plus one interval, and most are not read each time.
func TestReadAgainInTime(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, every := range []int{1, 7, 10, 40} {
		for f := range 50 {
			p := fmt.Sprintf(`C:\\date\\conturi%d.xls`, f)
			last, prev, reads, runs := start, start, 0, 0
			for now := start.AddDate(0, 0, every); now.Before(start.AddDate(1, 0, 0)); now = now.AddDate(0, 0, every) {
				a := &Archiver{opts: Options{Parent: &repo.Snapshot{Time: prev}}}
				runs++
				if a.readAgain(p, now) {
					last = now
					reads++
				}
				if days := int(now.Sub(last).Hours() / 24); days >= readAgainDays+every {
					t.Fatalf("every %d days: %s not read for %d days", every, p, days)
				}
				prev = now
			}
			if every == 1 && reads > 14 {
				t.Fatalf("read %d times in %d daily backups", reads, runs)
			}
		}
	}
}
