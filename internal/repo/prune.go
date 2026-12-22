package repo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// PruneOptions control how aggressively space is reclaimed.
type PruneOptions struct {
	// RepackUnusedRatio: packs whose unused share (by stored bytes) is at
	// least this are rewritten with only their used blobs. Packs that are
	// entirely unused are always deleted. Default 0.3.
	RepackUnusedRatio float64
	// Progress reports phases for logging.
	Progress func(msg string)
	// DryRun only counts what would be freed (Unirea fork).
	DryRun bool
	// NoRepack keeps packs that are partly used as they are: only packs no
	// backup uses are deleted (quicker, nothing is rewritten).
	NoRepack bool
	// MaxUnused: packs under RepackUnusedRatio are rewritten too, the most
	// wasteful first, until what is left unused is at most this share of the
	// data kept. Default 0.03 (Unirea fork).
	MaxUnused float64
	// MaxRepackBytes bounds the used data one run downloads and uploads
	// again; the rest waits for the next run. 0: no bound.
	MaxRepackBytes uint64
}

// PruneStats summarises a prune run.
type PruneStats struct {
	Snapshots      int    `json:"snapshots"`
	PacksTotal     int    `json:"packs_total"`
	PacksDeleted   int    `json:"packs_deleted"`
	PacksRepacked  int    `json:"packs_repacked"`
	BlobsRepacked  int    `json:"blobs_repacked"`
	BytesFreed     uint64 `json:"bytes_freed"`
	BytesRemaining uint64 `json:"bytes_remaining"`
	// Unindexed packs are in no index (a backup that stopped before writing
	// it); their size is in BytesFreed (Unirea fork).
	PacksUnindexed int    `json:"packs_unindexed,omitempty"`
	BytesUnindexed uint64 `json:"bytes_unindexed,omitempty"`
	// Partly used packs kept as they are, and their unused bytes.
	PacksPartlyUsed int    `json:"packs_partly_used,omitempty"`
	BytesUnusedKept uint64 `json:"bytes_unused_kept,omitempty"`
	// Damaged lists the packs that could not be rewritten because their data
	// reads back wrong. They are kept, but the index forgets their damaged
	// blobs, so the next backup that has the same data stores it again (and
	// with it repairs the older backups).
	Damaged []string `json:"damaged,omitempty"`
	// PacksMissing counts the packs the index lists but the storage lost.
	PacksMissing int `json:"packs_missing,omitempty"`
	// Unread counts the packs kept because the storage did not answer.
	Unread int `json:"unread,omitempty"`
}

// Each calls fn for every indexed blob.
func (x *Index) Each(fn func(h BlobHandle, l Location)) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	for h, l := range x.blobs {
		fn(h, l)
	}
}

// UsedBlobs returns every blob referenced by the repository's snapshots.
func (r *Repository) UsedBlobs(ctx context.Context) (map[BlobHandle]bool, int, error) {
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return nil, 0, err
	}
	used, err := r.BlobsOf(ctx, sns)
	return used, len(sns), err
}

// BlobsOf returns every blob referenced by the given snapshots.
func (r *Repository) BlobsOf(ctx context.Context, sns []*Snapshot) (map[BlobHandle]bool, error) {
	used := map[BlobHandle]bool{}
	var walk func(id ID) error
	walk = func(id ID) error {
		h := BlobHandle{Type: TreeBlob, ID: id}
		if used[h] {
			return nil
		}
		used[h] = true
		t, err := r.LoadTree(ctx, id)
		if err != nil {
			return err
		}
		for _, n := range t.Nodes {
			for _, c := range n.Content {
				used[BlobHandle{Type: DataBlob, ID: c}] = true
			}
			if n.Subtree != nil {
				if err := walk(*n.Subtree); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, sn := range sns {
		if err := walk(sn.Tree); err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", sn.ID.Short(), err)
		}
		if sys := sn.System; sys != nil {
			for _, d := range sys.Disks {
				if !d.Head.IsNull() {
					used[BlobHandle{Type: DataBlob, ID: d.Head}] = true
				}
				for _, p := range d.Partitions {
					for _, id := range p.Raw {
						if !id.IsNull() {
							used[BlobHandle{Type: DataBlob, ID: id}] = true
						}
					}
				}
			}
		}
		for _, img := range sn.Images {
			used[BlobHandle{Type: DataBlob, ID: img.Head}] = true
			for i := range img.Partitions {
				p := &img.Partitions[i]
				if !p.Included {
					continue
				}
				for _, m := range p.Maps {
					used[BlobHandle{Type: MapBlob, ID: m}] = true
				}
				ids, err := r.LoadBlockMap(ctx, p)
				if err != nil {
					return nil, fmt.Errorf("snapshot %s: %w", sn.ID.Short(), err)
				}
				for _, id := range ids {
					if !id.IsNull() {
						used[BlobHandle{Type: DataBlob, ID: id}] = true
					}
				}
			}
		}
	}
	return used, nil
}

// Prune deletes data no longer referenced by any snapshot. The caller must
// hold an exclusive lock. The order of operations keeps the repository
// consistent if prune is interrupted: new packs and the new index are
// written before old index files and packs are deleted.
func (r *Repository) Prune(ctx context.Context, opts PruneOptions) (*PruneStats, error) {
	if opts.RepackUnusedRatio <= 0 {
		opts.RepackUnusedRatio = 0.3
	}
	say := func(f string, a ...any) {
		if opts.Progress != nil {
			opts.Progress(fmt.Sprintf(f, a...))
		}
	}
	if opts.MaxUnused <= 0 {
		opts.MaxUnused = 0.03
	}
	st := &PruneStats{}

	// The index must be the one on the storage now: packs it does not know
	// are deleted below.
	if err := r.refreshIndex(ctx); err != nil {
		return nil, err
	}
	r.sent.Clear() // from here on it holds what this prune writes
	used, nsn, err := r.UsedBlobs(ctx)
	if err != nil {
		return nil, err
	}
	st.Snapshots = nsn
	oldIndexes, err := r.be.List(ctx, "index")
	if err != nil {
		return nil, err
	}
	sizes, err := r.packSizes(ctx)
	if err != nil {
		return nil, err
	}
	onDisk := make([]ID, 0, len(sizes))
	for p := range sizes {
		onDisk = append(onDisk, p)
	}
	st.PacksTotal = len(onDisk)

	// Packs that are gone do not count as holding anything; where another
	// pack has a copy, that one is used. The index is written again without
	// them, so everybody who opens the repository sees the same.
	st.PacksMissing = r.idx.forget(func(p ID, _ BlobType, _ int64) bool { _, ok := sizes[p]; return !ok })
	cut := map[string]bool{}
	r.idx.forget(func(p ID, t BlobType, end int64) bool {
		// Trees and block maps stay listed: see below.
		short := sizes[p] >= 0 && end > sizes[p] && t == DataBlob
		if short && !cut[p.String()] {
			cut[p.String()] = true
			st.Damaged = append(st.Damaged, p.String())
		}
		return short
	})
	rewrite := st.PacksMissing > 0 || len(st.Damaged) > 0
	if !opts.DryRun {
		better, err := r.preferHealthy(ctx, used, sizes)
		if err != nil {
			return nil, err
		}
		rewrite = rewrite || better
	}

	// Group indexed blobs by pack.
	type packInfo struct {
		blobs                 []PackedBlob
		dups                  []PackedBlob // copies another pack has too
		usedBytes, totalBytes uint64
	}
	packs := map[ID]*packInfo{}
	r.idx.Each(func(h BlobHandle, l Location) {
		pi := packs[l.Pack]
		if pi == nil {
			pi = &packInfo{}
			packs[l.Pack] = pi
		}
		pb := PackedBlob{Type: h.Type, ID: h.ID, Offset: l.Offset, Length: l.Length, Raw: l.Raw}
		pi.blobs = append(pi.blobs, pb)
		pi.totalBytes += uint64(l.Length)
		if used[h] {
			pi.usedBytes += uint64(l.Length)
		}
	})

	r.idx.eachDup(func(p ID, blobs []PackedBlob) {
		pi := packs[p]
		if pi == nil {
			pi = &packInfo{}
			packs[p] = pi
		}
		seen := map[BlobHandle]bool{} // a pack listed by two index files
		for _, b := range blobs {
			h := BlobHandle{Type: b.Type, ID: b.ID}
			if seen[h] {
				continue
			}
			seen[h] = true
			pi.dups = append(pi.dups, b)
			pi.totalBytes += uint64(b.Length)
		}
	})

	var deletePacks []ID
	var keep []indexPack
	var partly []ID
	keepPack := func(p ID, blobs []PackedBlob) {
		pi := packs[p]
		// The copies stay listed, so their space is still known next time.
		keep = append(keep, indexPack{ID: p, Blobs: slices.Concat(blobs, pi.dups)})
		st.BytesRemaining += pi.totalBytes
		if pi.usedBytes < pi.totalBytes {
			st.PacksPartlyUsed++
			st.BytesUnusedKept += pi.totalBytes - pi.usedBytes
		}
	}
	var usedTotal, unusedTotal uint64
	for _, p := range onDisk {
		pi := packs[p]
		switch {
		case pi == nil:
			deletePacks = append(deletePacks, p) // in no index
			st.PacksUnindexed++
			if n, err := r.be.Size(ctx, packName(p)); err == nil && n > 0 {
				st.BytesUnindexed += uint64(n)
				st.BytesFreed += uint64(n)
			}
		case pi.usedBytes == 0:
			deletePacks = append(deletePacks, p) // fully unused
			st.BytesFreed += pi.totalBytes
		case pi.usedBytes < pi.totalBytes:
			partly = append(partly, p)
			usedTotal += pi.usedBytes
			unusedTotal += pi.totalBytes - pi.usedBytes
		default:
			keepPack(p, pi.blobs)
			usedTotal += pi.usedBytes
		}
	}
	// Which partly used packs to rewrite, the most wasteful first.
	ratio := func(p ID) float64 {
		return float64(packs[p].totalBytes-packs[p].usedBytes) / float64(packs[p].totalBytes)
	}
	sort.Slice(partly, func(i, j int) bool { return ratio(partly[i]) > ratio(partly[j]) })
	var repack []ID
	var moving uint64
	allowed := uint64(opts.MaxUnused * float64(usedTotal))
	for _, p := range partly {
		pi := packs[p]
		wanted := ratio(p) >= opts.RepackUnusedRatio || unusedTotal > allowed
		if opts.NoRepack || !wanted || (opts.MaxRepackBytes > 0 && moving+pi.usedBytes > opts.MaxRepackBytes) {
			keepPack(p, pi.blobs)
			continue
		}
		repack = append(repack, p)
		moving += pi.usedBytes
		unusedTotal -= pi.totalBytes - pi.usedBytes
	}
	if opts.DryRun {
		for _, p := range repack {
			pi := packs[p]
			st.BytesFreed += pi.totalBytes - pi.usedBytes
			st.BytesRemaining += pi.usedBytes
		}
		st.PacksDeleted, st.PacksRepacked = len(deletePacks), len(repack)
		return st, nil
	}
	if len(deletePacks) == 0 && len(repack) == 0 && !rewrite {
		say("nothing to prune")
		return st, nil
	}

	// Copy used blobs out of packs that are mostly garbage. A pack that
	// cannot be read stays as it is: one damaged pack used to end every
	// prune of the repository, so nothing was freed any more (Unirea fork).
	say("repacking %d packs", len(repack))
	type goodBlob struct {
		b      PackedBlob
		stored []byte
	}
	failures := 0 // packs in a row the storage did not give
	for i, p := range repack {
		pi := packs[p]
		var good []goodBlob
		bad := map[BlobHandle]bool{}
		var readErr error
		for _, b := range pi.blobs {
			h := BlobHandle{Type: b.Type, ID: b.ID}
			if !used[h] {
				continue
			}
			if beyond(sizes[p], b) {
				bad[h] = true
				continue
			}
			stored, ok, err := r.loadStored(ctx, p, b)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				readErr = err
				break
			}
			if !ok {
				bad[h] = true
				continue
			}
			good = append(good, goodBlob{b, stored})
		}
		switch {
		case readErr != nil:
			say("pack %s kept: %v", p.Short(), readErr)
			st.Unread++
			keepPack(p, pi.blobs)
			if failures++; failures >= maxUnreadPacks {
				say("the storage does not answer, the other %d packs are kept", len(repack)-i-1)
				for _, q := range repack[i+1:] {
					keepPack(q, packs[q].blobs)
				}
			}
		case len(bad) > 0:
			failures = 0
			say("pack %s is damaged, kept", p.Short())
			if !cut[p.String()] {
				st.Damaged = append(st.Damaged, p.String())
			}
			var rest []PackedBlob
			for _, b := range pi.blobs {
				// Damaged trees and block maps stay listed: without them
				// no backup could be walked to find what is in use.
				if !bad[BlobHandle{Type: b.Type, ID: b.ID}] || b.Type != DataBlob {
					rest = append(rest, b)
				}
			}
			keepPack(p, rest)
		default:
			failures = 0
			for _, g := range good {
				if err := r.addStoredBlob(ctx, g.b.Type, g.b.ID, g.stored, g.b.Raw); err != nil {
					return nil, err
				}
				st.BlobsRepacked++
				st.BytesRemaining += uint64(g.b.Length)
			}
			st.BytesFreed += pi.totalBytes - pi.usedBytes
			st.PacksRepacked++
			deletePacks = append(deletePacks, p)
		}
		if failures >= maxUnreadPacks {
			break
		}
	}

	// Write the new index: kept packs plus the repacked ones (Flush writes
	// those), then drop the old index files and the obsolete packs.
	if err := r.Flush(ctx); err != nil {
		return nil, err
	}
	// Index files are named by their content, so a new file can have the
	// same name as an old one; those must not be deleted below.
	for start := 0; start < len(keep); start += indexFlushPacks * 8 {
		end := min(start+indexFlushPacks*8, len(keep))
		if _, err := r.saveIndexFile(ctx, keep[start:end]); err != nil {
			return nil, err
		}
	}
	// Nothing is deleted when others may have taken the lock for abandoned.
	if err := r.lockErr(); err != nil {
		return nil, err
	}
	for _, n := range oldIndexes {
		if _, ok := r.sent.Load(n); ok {
			continue
		}
		if err := r.be.Remove(ctx, n); err != nil && !strings.Contains(err.Error(), "not found") {
			return nil, fmt.Errorf("remove %s: %w", n, err)
		}
	}
	say("deleting %d packs", len(deletePacks))
	for _, p := range deletePacks {
		// Without encryption a pack is named by its content too: a prune
		// that was cut short and runs again can write the very same pack.
		if _, ok := r.sent.Load(packName(p)); ok {
			continue
		}
		if err := r.lockErr(); err != nil {
			return nil, err
		}
		if err := r.be.Remove(ctx, packName(p)); err != nil && !strings.Contains(err.Error(), "not found") {
			return nil, fmt.Errorf("remove pack %s: %w", p.Short(), err)
		}
		st.PacksDeleted++
	}
	st.PacksDeleted -= st.PacksRepacked // reported separately

	// Reload the in-memory index from what is now on disk.
	if err := r.loadIndex(ctx); err != nil {
		return nil, err
	}
	return st, nil
}

// beyond reports whether blob b lies past the end of its pack of size bytes
// (-1: unknown), which was cut short.
func beyond(size int64, b PackedBlob) bool {
	return size >= 0 && int64(b.Offset)+int64(b.Length) > size
}

// preferHealthy checks, for every blob in use that is stored more than once,
// the copy that is read; when it is damaged and another one is not, that one
// takes its place. The other copies are deleted by the prune, so this is the
// last moment they can help.
func (r *Repository) preferHealthy(ctx context.Context, used map[BlobHandle]bool, sizes map[ID]int64) (changed bool, err error) {
	type copyOf struct {
		pack ID
		b    PackedBlob
	}
	copies := map[BlobHandle][]copyOf{}
	r.idx.eachDup(func(p ID, blobs []PackedBlob) {
		for _, b := range blobs {
			if h := (BlobHandle{Type: b.Type, ID: b.ID}); used[h] {
				copies[h] = append(copies[h], copyOf{p, b})
			}
		}
	})
	healthy := func(p ID, b PackedBlob) (bool, error) {
		if beyond(sizes[p], b) {
			return false, nil
		}
		_, good, err := r.loadStored(ctx, p, b)
		return good, err
	}
	for h, list := range copies {
		l, ok := r.idx.Lookup(h)
		if !ok {
			continue
		}
		good, err := healthy(l.Pack, PackedBlob{Type: h.Type, ID: h.ID, Offset: l.Offset, Length: l.Length, Raw: l.Raw})
		if err != nil {
			return changed, fmt.Errorf("check %s blob %s: %w", h.Type, h.ID.Short(), err)
		}
		if good {
			continue
		}
		for _, c := range list {
			good, err := healthy(c.pack, c.b)
			if err != nil {
				return changed, fmt.Errorf("check %s blob %s: %w", h.Type, h.ID.Short(), err)
			}
			if good {
				r.idx.use(h, c.pack, c.b)
				changed = true
				break
			}
		}
	}
	return changed, nil
}

// maxUnreadPacks is how many packs in a row may fail to be read before a
// repack gives up on the rest.
const maxUnreadPacks = 5

// loadStored reads a blob as stored in its pack and checks it. ok is false
// when the data reads back wrong twice (damaged on the storage, not on the
// way); err is a read that failed.
func (r *Repository) loadStored(ctx context.Context, p ID, b PackedBlob) (stored []byte, ok bool, err error) {
	for range 2 {
		stored, err = loadRangeRetry(ctx, r.be, packName(p), int64(b.Offset), int(b.Length))
		if err != nil {
			return nil, false, err
		}
		if _, derr := r.decodeBlob(b.ID, b.Type, stored, b.Raw); derr == nil {
			return stored, true, nil
		}
	}
	return nil, false, nil
}

// addStoredBlob appends an already encoded blob to the current pack,
// bypassing deduplication against the index (used by repacking, where the
// blob is indexed in a pack that is about to be deleted).
func (r *Repository) addStoredBlob(ctx context.Context, t BlobType, id ID, stored []byte, raw uint32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := BlobHandle{Type: t, ID: id}
	if _, ok := r.pending[h]; ok {
		return nil
	}
	r.pack.add(t, id, stored, int(raw))
	r.pending[h] = struct{}{}
	if r.pack.size() >= r.cfg.PackSize {
		return r.flushPackLocked(ctx, true)
	}
	return nil
}

// repackReadTries: a repack reads thousands of ranges over hours, and one
// connection cut by the storage provider used to end it with "unexpected
// EOF" after hours of work (Unirea fork, 1 December 2026).
const repackReadTries = 5

var repackRetryWait = 2 * time.Second

func loadRangeRetry(ctx context.Context, be backend.Backend, name string, off int64, n int) ([]byte, error) {
	wait := repackRetryWait
	for try := 1; ; try++ {
		b, err := be.LoadRange(ctx, name, off, n)
		if err == nil || try == repackReadTries || errors.Is(err, backend.ErrNotFound) || ctx.Err() != nil {
			return b, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
}
