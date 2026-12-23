package repo

import (
	"fmt"
	"slices"
)

// Unusual tells why a backup looks like the work of ransomware or of a mass
// deletion, compared with older backups of the same job (newest first; empty:
// nothing unusual). files: the backup counts files (not disk images). The
// console asks after every backup and then pauses the job's retention; the
// agent asks before it removes old backups (Unirea fork), because the
// console's answer comes only after they are gone.
func Unusual(files bool, cur SnapshotStats, hist []SnapshotStats) []string {
	if len(hist) == 0 {
		return nil
	}
	var reasons []string
	const mb = 1 << 20
	if files {
		changed := cur.FilesNew + cur.FilesChanged
		ratio := float64(changed) / float64(max(cur.Files, 1))
		var base []float64
		for _, h := range hist {
			base = append(base, float64(h.FilesNew+h.FilesChanged)/float64(max(h.Files, 1)))
		}
		if b := median(base); changed >= 100 && ratio >= 0.3 && ratio >= 5*b {
			reasons = append(reasons, fmt.Sprintf("%d files (%.0f %%) changed or new — usually %.1f %%", changed, 100*ratio, 100*b))
		}
		if prev := hist[0].Files; prev >= 100 && cur.Files < prev && float64(prev-cur.Files)/float64(prev) >= 0.3 {
			reasons = append(reasons, fmt.Sprintf("the number of files dropped from %d to %d", prev, cur.Files))
		}
	}
	if cur.BytesAdded >= 50*mb {
		var comp []float64
		for _, h := range hist {
			if h.BytesAdded >= 10*mb {
				comp = append(comp, float64(h.BytesStored)/float64(h.BytesAdded))
			}
		}
		c := float64(cur.BytesStored) / float64(cur.BytesAdded)
		if b := median(comp); len(comp) >= 2 && b <= 0.85 && c >= 0.97 {
			reasons = append(reasons, fmt.Sprintf("new data does not compress (%.0f %% vs. usually %.0f %%) — typical for encrypted files", 100*c, 100*b))
		}
	}
	var added []float64
	for _, h := range hist {
		added = append(added, float64(h.BytesAdded))
	}
	if b := median(added); cur.BytesAdded >= 1<<30 && float64(cur.BytesAdded) >= 10*b {
		reasons = append(reasons, fmt.Sprintf("%.1f GiB of new data — usually %.1f GiB", float64(cur.BytesAdded)/(1<<30), b/(1<<30)))
	}
	return reasons
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Sorted(slices.Values(v))
	return s[len(s)/2]
}
