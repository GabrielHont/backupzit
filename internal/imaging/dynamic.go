package imaging

import (
	"fmt"
	"sort"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// Dynamic disks (Unirea fork, 11 December 2026). Windows keeps the volumes of
// a dynamic disk inside one "LDM data" partition, so no volume starts where a
// partition starts and the partition used to be imaged byte for byte: a
// software mirror (RAID 1) of two 4 TB disks meant reading 8 TB, free space
// included. Here the volumes inside such a partition are mapped onto it:
//   - a simple volume, or one plex of a mirror, is read from the volume (its
//     shadow copy), only where its file system has clusters in use;
//   - the other plexes of a mirror are not read at all: their blocks take the
//     blob IDs already stored for the first plex, so a restore still writes
//     the same data to every disk of the mirror;
//   - whatever no known volume covers is read as before.
// Any layout we cannot be sure of (spanned, striped or RAID-5 volumes, a
// mirror whose plex has several pieces, overlapping pieces) leaves the whole
// partition to the old byte-for-byte read.

// GPT and MBR partition types that hold dynamic volumes.
const (
	GPTTypeLDMData     = "AF9B60A0-1431-4F62-BC68-3311714A69AD"
	GPTTypeLDMMetadata = "5808C8AA-7E8F-42E0-85D2-E1E90434CFB3"
	mbrTypeLDM         = 0x42
)

// IsLDMDataImage tells an imaged partition that holds dynamic volumes.
func IsLDMDataImage(p *repo.PartitionImage) bool {
	return strings.EqualFold(p.GPTType, GPTTypeLDMData) || (p.GPTType == "" && p.MBRType == mbrTypeLDM)
}

// isLDMData tells a partition that holds dynamic volumes.
func isLDMData(p Partition) bool {
	return strings.EqualFold(p.GPTType, GPTTypeLDMData) || (p.GPTType == "" && p.MBRType == mbrTypeLDM)
}

// diskExtent is one piece of a volume on a disk, as Windows reports it.
type diskExtent struct {
	Disk   int
	Offset uint64
	Length uint64
}

// dynVolume is a volume that lives inside a dynamic disk partition.
type dynVolume struct {
	GUIDPath string
	Mounts   []string
	FS       string
	Label    string
	Length   uint64 // bytes the volume holds; 0 if unknown
	Extents  []diskExtent
}

// supported tells a simple volume (one piece) or a mirror (one piece on each
// of two or more disks, each piece holding the whole volume). Spanned,
// striped and RAID-5 volumes have pieces smaller than the volume.
func (v dynVolume) supported() bool {
	if len(v.Extents) == 0 || v.Length == 0 {
		return false
	}
	seen := map[int]bool{}
	for _, e := range v.Extents {
		if seen[e.Disk] || e.Length < v.Length || e.Length != v.Extents[0].Length {
			return false
		}
		seen[e.Disk] = true
	}
	return true
}

func (v dynVolume) mirror() bool { return len(v.Extents) > 1 }

// dynSeg is the part of a partition a volume piece occupies.
type dynSeg struct {
	start  uint64 // in the partition
	length uint64 // the volume's length (a piece may be longer than the volume)
	vol    int    // index in the volume list
	// For a mirror plex other than the one that is read: where the read plex
	// sits (disk, partition, start in that partition).
	copyOf *plexRef
}

type plexRef struct {
	disk, part int
	start      uint64
}

// dynLayout is how the volumes sit in one dynamic disk partition, sorted by
// start and never overlapping.
type dynLayout struct {
	segs []dynSeg
}

type partKey = [2]int

// planDynamic maps the volumes onto the LDM data partitions of the disks
// being imaged. A partition missing from the result is imaged as before.
// For a mirror the plex read is the one on the first imaged disk; the
// others copy its blocks. disks must be in the order they are imaged.
func planDynamic(disks []*Disk, vols []dynVolume) map[partKey]*dynLayout {
	bad := map[partKey]bool{}
	layouts := map[partKey]*dynLayout{}
	for vi, v := range vols {
		for _, e := range v.Extents {
			d := findDisk(disks, e.Disk)
			if d == nil {
				continue
			}
			for _, p := range d.Partitions {
				if !isLDMData(p) || e.Offset+e.Length <= p.Offset || e.Offset >= p.End() {
					continue
				}
				k := partKey{d.Number, p.Number}
				if e.Offset < p.Offset || e.Offset+e.Length > p.End() || !v.supported() {
					bad[k] = true // a piece we cannot place, or a layout we do not read
					continue
				}
				if layouts[k] == nil {
					layouts[k] = &dynLayout{}
				}
				layouts[k].segs = append(layouts[k].segs, dynSeg{start: e.Offset - p.Offset, length: v.Length, vol: vi})
			}
		}
	}
	for k, l := range layouts {
		sort.Slice(l.segs, func(i, j int) bool { return l.segs[i].start < l.segs[j].start })
		for i := 1; i < len(l.segs); i++ {
			if l.segs[i].start < l.segs[i-1].start+l.segs[i-1].length {
				bad[k] = true // overlapping pieces: not a layout we understand
			}
		}
	}
	for k := range bad {
		delete(layouts, k)
	}
	// The plex of each volume that is read: the one on the disk imaged first,
	// among the partitions kept. Partitions are visited in imaging order.
	read := map[int]plexRef{}
	for _, d := range disks {
		for _, p := range d.Partitions {
			l := layouts[partKey{d.Number, p.Number}]
			if l == nil {
				continue
			}
			for i := range l.segs {
				s := &l.segs[i]
				if r, ok := read[s.vol]; ok {
					s.copyOf = &plexRef{disk: r.disk, part: r.part, start: r.start}
				} else {
					read[s.vol] = plexRef{disk: d.Number, part: p.Number, start: s.start}
				}
			}
		}
	}
	return layouts
}

func findDisk(disks []*Disk, n int) *Disk {
	for _, d := range disks {
		if d.Number == n {
			return d
		}
	}
	return nil
}

// piece is a run of bytes of a partition: inside a volume (vol >= 0, at
// volume offset volOff) or outside every known volume (vol = -1).
type piece struct {
	partOff, volOff, n uint64
	vol                int
	seg                *dynSeg
}

// pieces splits [off, off+n) of the partition by volume.
func (l *dynLayout) pieces(off, n uint64) []piece {
	var out []piece
	end := off + n
	for off < end {
		var hit *dynSeg
		next := end
		for i := range l.segs {
			s := &l.segs[i]
			if off >= s.start && off < s.start+s.length {
				hit = s
				break
			}
			if s.start > off && s.start < next {
				next = s.start
			}
		}
		if hit != nil {
			stop := min(end, hit.start+hit.length)
			out = append(out, piece{partOff: off, volOff: off - hit.start, n: stop - off, vol: hit.vol, seg: hit})
			off = stop
			continue
		}
		out = append(out, piece{partOff: off, n: next - off, vol: -1})
		off = next
	}
	return out
}

// reuseRun is a run of n blocks from first that take the blob IDs of the
// blocks from src of partition part of disk (the read plex of a mirror).
// Runs, not one entry per block: a 4 TB mirror has 4 million blocks.
type reuseRun struct {
	first, n   uint64
	disk, part int
	src        uint64
}

// blocks says, for a partition of length bytes in blocks of bs: which
// blocks must be read, which take the blob ID of a block of the read plex,
// and how many bytes are never read. inUse reports whether a volume has a
// cluster in use in [off, off+n) (true when unknown).
func (l *dynLayout) blocks(length, bs uint64, inUse func(vol int, off, n uint64) bool) (used []bool, reuse []reuseRun, skipped uint64) {
	count := (length + bs - 1) / bs
	used = make([]bool, count)
	for b := range count {
		off := b * bs
		size := min(bs, length-off)
		ps := l.pieces(off, size)
		// A block wholly inside one mirror plex that is not read, lined up
		// with the blocks of the read plex, takes the read plex's block.
		if len(ps) == 1 && ps[0].seg != nil && ps[0].seg.copyOf != nil && size == bs {
			src := ps[0].seg.copyOf.start + ps[0].volOff
			if src%bs == 0 {
				c := ps[0].seg.copyOf
				if k := len(reuse) - 1; k >= 0 && reuse[k].first+reuse[k].n == b && reuse[k].disk == c.disk &&
					reuse[k].part == c.part && reuse[k].src+reuse[k].n == src/bs {
					reuse[k].n++
				} else {
					reuse = append(reuse, reuseRun{first: b, n: 1, disk: c.disk, part: c.part, src: src / bs})
				}
				skipped += size
				continue
			}
		}
		for _, p := range ps {
			if p.vol < 0 || inUse(p.vol, p.volOff, p.n) {
				used[b] = true
				break
			}
		}
		if !used[b] {
			skipped += size
		}
	}
	return used, reuse, skipped
}

// read fills buf with the partition bytes at off: volume bytes from readVol,
// the rest from readPart (the partition itself).
func (l *dynLayout) read(buf []byte, off uint64,
	readVol func(vol int, buf []byte, volOff uint64) error,
	readPart func(buf []byte, off uint64) error) error {
	for _, p := range l.pieces(off, uint64(len(buf))) {
		b := buf[p.partOff-off : p.partOff-off+p.n]
		var err error
		if p.vol >= 0 {
			err = readVol(p.vol, b, p.volOff)
		} else {
			err = readPart(b, p.partOff)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// zeroFree clears free clusters in buf (partition bytes at off) with each
// volume's own map; bytes outside every volume stay as read.
func (l *dynLayout) zeroFree(buf []byte, off uint64, zero func(vol int, buf []byte, volOff uint64)) {
	for _, p := range l.pieces(off, uint64(len(buf))) {
		if p.vol >= 0 {
			zero(p.vol, buf[p.partOff-off:p.partOff-off+p.n], p.volOff)
		}
	}
}

// anyInUse reports whether a cluster in [off, off+n) of the volume is in use.
func (m *clusterMap) anyInUse(off, n uint64) bool {
	if n == 0 {
		return false
	}
	for c, last := off/m.size, (off+n-1)/m.size; c <= last; c++ {
		if c%8 == 0 && c+8 <= last+1 && c+8 <= m.clusters && m.bits[c/8] == 0 {
			c += 7 // a whole free byte
			continue
		}
		if m.inUse(c) {
			return true
		}
	}
	return false
}

// copyPlexBlocks gives the blocks of a plex that is not read the blob IDs of
// the read plex's blocks (idsOf returns them, nil if it was not imaged). It
// returns how many of them carry data.
func copyPlexBlocks(ids []repo.ID, reuse []reuseRun, idsOf func(partKey) []repo.ID) (uint64, error) {
	var carried uint64
	var null repo.ID
	for _, r := range reuse {
		from := idsOf(partKey{r.disk, r.part})
		if r.first+r.n > uint64(len(ids)) || r.src+r.n > uint64(len(from)) {
			return 0, fmt.Errorf("mirror copy of disk %d partition %d is missing", r.disk, r.part)
		}
		for i := range r.n {
			ids[r.first+i] = from[r.src+i]
			if ids[r.first+i] != null {
				carried++
			}
		}
	}
	return carried, nil
}

// readOwnPlex makes every plex of the volumes in noVolume read on its own:
// without a volume to read through, a plex read from the disk has no mirror
// behind it, and a sector it cannot read must not reach the other plexes.
func readOwnPlex(layouts map[partKey]*dynLayout, noVolume func(vol int) bool) {
	for _, l := range layouts {
		for i := range l.segs {
			if noVolume(l.segs[i].vol) {
				l.segs[i].copyOf = nil
			}
		}
	}
}

// hostedVolumes lists the volumes with a piece inside partition p of disk n.
func hostedVolumes(n int, p Partition, vols []dynVolume) []HostedVolume {
	if !isLDMData(p) {
		return nil
	}
	var out []HostedVolume
	for _, v := range vols {
		inside := false
		var disks []int
		for _, e := range v.Extents {
			if e.Disk == n && e.Offset < p.End() && e.Offset+e.Length > p.Offset {
				inside = true
			}
			if !containsInt(disks, e.Disk) {
				disks = append(disks, e.Disk)
			}
		}
		if !inside {
			continue
		}
		sort.Ints(disks)
		// A volume on one disk is simple, even in several pieces. "mirror" only
		// for the mirrors imaged once; any other volume on several disks
		// (spanned, striped, RAID-5, a mirror whose plexes have several pieces)
		// is "multi-disk".
		layout := "multi-disk"
		switch {
		case len(disks) == 1:
			layout = "simple"
		case v.supported() && v.mirror():
			layout = "mirror"
		}
		out = append(out, HostedVolume{MountPoints: v.Mounts, FileSystem: v.FS, Label: v.Label, Size: v.Length,
			Layout: layout, Disks: disks})
	}
	return out
}

func containsInt(xs []int, x int) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
