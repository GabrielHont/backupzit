//go:build windows

package imaging

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vss"
	"golang.org/x/sys/windows"
)

// BlockSize is the unit of image deduplication.
const BlockSize = 1 << 20

// BackupOptions configure an image backup.
type BackupOptions struct {
	Disk  int
	Disks []int
	// Partitions selects partition numbers to back up; nil means all.
	Partitions []int
	// VSS reads NTFS/ReFS volumes from shadow copies (recommended).
	VSS        bool
	VSSTimeout time.Duration
	Hostname   string
	Version    string
	Tags       []string
	// Progress is called with bytes processed and total bytes to process.
	Progress func(done, total uint64)
}

func included(sel []int, n int) bool {
	if sel == nil {
		return true
	}
	for _, s := range sel {
		if s == n {
			return true
		}
	}
	return false
}

// Backup images a disk (or, with Disk = AllDisks, every internal disk)
// into the repository and saves one snapshot. All volumes of all disks are
// read from one VSS snapshot set, so the disks are consistent with each
// other.
func Backup(ctx context.Context, r *repo.Repository, opts BackupOptions) (*repo.Snapshot, error) {
	all, dynVols, unread, err := listDisksAndVolumes()
	if err != nil {
		return nil, err
	}
	var disks []*Disk
	if len(opts.Disks) > 0 {
		disks, err = selectDisks(all, opts.Disks)
		if err != nil {
			return nil, err
		}
		if len(opts.Partitions) > 0 {
			return nil, errors.New("partitions can only be chosen for a single disk")
		}
	} else if opts.Disk == AllDisks {
		for i := range all {
			if InAllDisks(all[i]) {
				disks = append(disks, &all[i])
			}
		}
		if len(disks) == 0 {
			return nil, errors.New("no internal disk with a partition table found")
		}
		opts.Partitions = nil
	} else {
		var disk *Disk
		for i := range all {
			if all[i].Number == opts.Disk {
				disk = &all[i]
			}
		}
		if disk == nil {
			return nil, fmt.Errorf("disk %d not found", opts.Disk)
		}
		if disk.Style == StyleRaw {
			return nil, fmt.Errorf("disk %d has no partition table", opts.Disk)
		}
		for _, n := range opts.Partitions {
			found := false
			for _, p := range disk.Partitions {
				found = found || p.Number == n
			}
			if !found {
				return nil, fmt.Errorf("disk %d has no partition %d", opts.Disk, n)
			}
		}
		disks = []*Disk{disk}
	}
	if opts.Hostname == "" {
		opts.Hostname, _ = os.Hostname()
	}

	start := time.Now()
	before := r.Stats()
	var stats repo.SnapshotStats
	addErr := func(item string, err error) { stats.Errors = append(stats.Errors, fmt.Sprintf("%s: %v", item, err)) }

	// "All disks" with one that cannot be opened is not all of them: the
	// backup of the others goes on, but not as if it were complete.
	if opts.Disk == AllDisks && len(opts.Disks) == 0 {
		for n, err := range unread {
			addErr(physicalDrivePath(n), fmt.Errorf("the disk cannot be opened, not backed up: %w", err))
		}
	}

	// Volumes inside dynamic disk partitions (Unirea fork): each piece is
	// checked against its volume first, and only the partitions included are
	// mapped.
	dynVols = checkPlexes(dynVols, disks, addErr)
	layouts := planDynamic(disks, dynVols)
	for _, disk := range disks {
		for _, p := range disk.Partitions {
			if !included(opts.Partitions, p.Number) {
				delete(layouts, partKey{disk.Number, p.Number})
			}
		}
	}
	mapped := map[int]bool{}
	for _, l := range layouts {
		for _, sg := range l.segs {
			mapped[sg.vol] = true
		}
	}

	// Snapshot every included volume that VSS supports, of all disks at once.
	var snaps *vss.Set
	if opts.VSS {
		var vols []string
		for _, disk := range disks {
			for _, p := range disk.Partitions {
				if included(opts.Partitions, p.Number) && p.VolumeGUIDPath != "" && vssCapable(p.FileSystem) {
					vols = append(vols, p.VolumeGUIDPath)
				}
			}
		}
		seen := map[string]bool{}
		for _, v := range vols {
			seen[strings.ToLower(v)] = true
		}
		for vi := range mapped {
			// A dynamic volume that starts where its partition starts is
			// listed on the partition too: snapshot it once.
			if g := dynVols[vi].GUIDPath; vssCapable(dynVols[vi].FS) && !seen[strings.ToLower(g)] {
				seen[strings.ToLower(g)] = true
				vols = append(vols, g)
			}
		}
		timeout := opts.VSSTimeout
		if timeout <= 0 {
			timeout = 5 * time.Minute
		}
		snaps = vss.CreateVolumes(vols, timeout, func(item string, err error) {
			addErr(item, fmt.Errorf("VSS snapshot failed, reading live: %w", err))
		})
		defer snaps.Close()
	}

	// Open every partition first (Unirea fork): the progress total is then
	// what will really be read (used space), not the size of the disks.
	sources := map[[2]int]*partSource{}
	defer func() {
		for _, s := range sources {
			s.close()
		}
	}()
	volSources := map[int]*volSource{}
	defer func() {
		for _, v := range volSources {
			v.close()
		}
	}()
	for vi := range mapped {
		v := dynVols[vi]
		volSources[vi] = openVolume(v.GUIDPath, v.FS, volumeLabel(v), snaps, addErr)
	}
	readOwnPlex(layouts, func(vol int) bool { v := volSources[vol]; return v == nil || v.file == nil })
	var total, done uint64
	for _, disk := range disks {
		for _, p := range disk.Partitions {
			if included(opts.Partitions, p.Number) {
				k := partKey{disk.Number, p.Number}
				var s *partSource
				if l := layouts[k]; l != nil {
					s = dynamicSource(l, p, volSources)
				} else {
					s = openPartition(p, snaps, addErr)
				}
				sources[k] = s
				total += p.Length - s.skipped
			}
		}
	}
	// Only the read plexes of mirrors keep their block IDs until the end (a
	// 4 TB partition has 4 million of them).
	copied := map[partKey]bool{}
	for _, s := range sources {
		for _, ref := range s.reuse {
			copied[partKey{ref.disk, ref.part}] = true
		}
	}
	for k, s := range sources {
		s.keepIDs = copied[k]
		s.idsOf = func(k partKey) []repo.ID {
			if t := sources[k]; t != nil {
				return t.ids
			}
			return nil
		}
	}
	progress := func(n uint64) {
		done += n
		if opts.Progress != nil {
			opts.Progress(done, total)
		}
	}

	sn := &repo.Snapshot{
		Time:           start.UTC(),
		Hostname:       opts.Hostname,
		Tags:           append([]string{"image"}, opts.Tags...),
		ProgramVersion: opts.Version,
	}
	for _, disk := range disks {
		img, err := imageDisk(ctx, r, disk, opts.Partitions, sources, progress, addErr, &stats)
		if err != nil {
			return nil, err
		}
		sn.Paths = append(sn.Paths, physicalDrivePath(disk.Number))
		sn.Images = append(sn.Images, img)
	}

	// The snapshot has no file tree; store an empty one so all snapshots
	// share the same shape.
	treeID, err := r.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		return nil, err
	}
	if err := r.Flush(ctx); err != nil {
		return nil, err
	}
	for _, s := range sources {
		s.close() // before the shadow copies are deleted
	}
	for _, v := range volSources {
		v.close()
	}
	if err := snaps.Close(); err != nil {
		addErr("vss", fmt.Errorf("delete snapshot: %w", err))
	}
	after := r.Stats()
	stats.BytesAdded = after.RawBytes - before.RawBytes
	stats.BytesStored = after.StoredBytes - before.StoredBytes
	stats.Duration = time.Since(start)
	sn.Tree, sn.Stats = treeID, stats
	if snaps != nil {
		for _, img := range sn.Images {
			for _, p := range img.Partitions {
				if p.Source == "vss" {
					sn.VSSVolumes = append(sn.VSSVolumes, partitionLabel(p))
				}
			}
		}
	}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		return nil, fmt.Errorf("save snapshot: %w", err)
	}
	return sn, nil
}

// imageDisk stores the head (partition table, boot code) and the selected
// partitions of one disk.
func imageDisk(ctx context.Context, r *repo.Repository, disk *Disk, parts []int, sources map[[2]int]*partSource,
	progress func(uint64), addErr func(string, error), stats *repo.SnapshotStats) (repo.DiskImage, error) {

	img := repo.DiskImage{
		Number: disk.Number, Model: disk.Model, Size: disk.Size, SectorSize: disk.SectorSize,
		Style: disk.Style, GPTDiskID: disk.GPTDiskID, MBRSignature: disk.MBRSignature,
	}
	diskH, err := openDevice(physicalDrivePath(disk.Number), false)
	if err != nil {
		return img, fmt.Errorf("open disk %d: %w", disk.Number, err)
	}
	diskF := os.NewFile(uintptr(diskH), physicalDrivePath(disk.Number))
	defer diskF.Close()

	head := make([]byte, min(uint64(BlockSize), disk.Size))
	if _, err := diskF.ReadAt(head, 0); err != nil {
		return img, fmt.Errorf("disk %d: read disk head: %w", disk.Number, err)
	}
	if img.Head, _, err = r.SaveBlob(ctx, repo.DataBlob, head); err != nil {
		return img, err
	}
	for _, p := range disk.Partitions {
		pi := repo.PartitionImage{
			Number: p.Number, Offset: p.Offset, Length: p.Length,
			GPTType: p.GPTType, GPTID: p.GPTID, GPTAttributes: p.GPTAttributes, Name: p.Name,
			MBRType: p.MBRType, Bootable: p.Bootable,
			MountPoints: p.MountPoints, FileSystem: p.FileSystem, Label: p.Label,
		}
		if !included(parts, p.Number) {
			img.Partitions = append(img.Partitions, pi)
			continue
		}
		if err := imagePartition(ctx, r, diskF, p, sources[[2]int{disk.Number, p.Number}], &pi, progress, addErr); err != nil {
			return img, fmt.Errorf("disk %d partition %d: %w", disk.Number, p.Number, err)
		}
		stats.Files++
		stats.Bytes += pi.StoredBytes
		stats.BytesRead += pi.StoredBytes - sources[[2]int{disk.Number, p.Number}].reused
		img.Partitions = append(img.Partitions, pi)
	}
	return img, nil
}

func partitionLabel(p repo.PartitionImage) string {
	if len(p.MountPoints) > 0 {
		return strings.TrimRight(p.MountPoints[0], `\`)
	}
	return fmt.Sprintf("partition %d", p.Number)
}

func vssCapable(fs string) bool {
	return strings.EqualFold(fs, "NTFS") || strings.EqualFold(fs, "ReFS")
}

// partSource is where a partition is read from (Unirea fork: opened before
// imaging starts, so the progress total is known).
type partSource struct {
	vol     windows.Handle // the shadow copy, or 0 to read the live disk
	file    *os.File
	dev     string
	m       *clusterMap // nil: every block is read as is
	used    []bool
	skipped uint64 // bytes never read: free space, page and hibernation files

	// A dynamic disk partition (Unirea fork, dynamic.go): its volumes, and
	// the blocks that take the blob ID of the read plex of a mirror.
	dyn     *dynLayout
	vols    map[int]*volSource
	reuse   []reuseRun
	reused  uint64 // bytes of the copied blocks that carry data
	idsOf   func(partKey) []repo.ID
	ids     []repo.ID // the blocks stored, kept when another plex copies them
	keepIDs bool
}

// volSource is a volume of a dynamic disk partition: its shadow copy and
// cluster map. Without a shadow copy the plex itself is read from the disk,
// every block.
type volSource struct {
	vol  windows.Handle
	file *os.File
	dev  string
	m    *clusterMap
}

func (v *volSource) close() {
	if v.file != nil {
		_ = v.file.Close()
		v.file = nil
	}
}

func volumeLabel(v dynVolume) string {
	if len(v.Mounts) > 0 {
		return strings.TrimRight(v.Mounts[0], `\`)
	}
	return v.GUIDPath
}

func openVolume(guidPath, fs, label string, snaps *vss.Set, addErr func(string, error)) *volSource {
	v := &volSource{}
	dev, ok := snaps.Device(guidPath)
	if !ok {
		// No shadow copy: read the live volume, every block. Through the
		// volume a mirror still answers from the other disk when one cannot
		// read a sector.
		h, err := openDevice(strings.TrimSuffix(guidPath, `\`), false)
		if err != nil {
			addErr(label, fmt.Errorf("open volume, reading each disk on its own: %w", err))
			return v
		}
		_, _ = ioctl(h, fsctlAllowExtendedDasdIO, nil, 0)
		v.vol, v.file = h, os.NewFile(uintptr(h), "volume")
		return v
	}
	h, err := openDevice(dev, false)
	if err != nil {
		addErr(label, fmt.Errorf("open shadow copy, reading live: %w", err))
		return v
	}
	_, _ = ioctl(h, fsctlAllowExtendedDasdIO, nil, 0)
	v.vol, v.dev, v.file = h, dev, os.NewFile(uintptr(h), "volume")
	if !strings.EqualFold(fs, "NTFS") {
		return v
	}
	m, err := readClusterMap(h)
	if err != nil {
		addErr(label, fmt.Errorf("cluster bitmap unavailable, imaging all blocks: %w", err))
		return v
	}
	if _, err := freeSkippedFiles(dev, v.file, m); err != nil {
		addErr(label, fmt.Errorf("page or hibernation file kept in the image: %w", err))
	}
	v.m = m
	return v
}

// dynamicSource plans what is read of a dynamic disk partition.
func dynamicSource(l *dynLayout, p Partition, vols map[int]*volSource) *partSource {
	s := &partSource{dyn: l, vols: vols}
	s.used, s.reuse, s.skipped = l.blocks(p.Length, BlockSize, func(vol int, off, n uint64) bool {
		v := vols[vol]
		return v == nil || v.m == nil || v.m.anyInUse(off, n)
	})
	return s
}

// checkPlexes keeps the volumes of dynamic disk partitions whose every
// piece on the disks imaged starts with the volume's own first sector: proof
// that the piece maps onto the volume byte for byte. A volume that fails is
// left out, so its partition region is read as is.
func checkPlexes(vols []dynVolume, disks []*Disk, addErr func(string, error)) []dynVolume {
	var out []dynVolume
	for _, v := range vols {
		var pieces []diskExtent
		var sector uint64 = 512
		for _, e := range v.Extents {
			d := findDisk(disks, e.Disk)
			if d == nil {
				continue
			}
			for _, p := range d.Partitions {
				if isLDMData(p) && e.Offset >= p.Offset && e.Offset < p.End() {
					pieces = append(pieces, e)
					sector = max(sector, uint64(d.SectorSize))
				}
			}
		}
		if len(pieces) == 0 {
			continue
		}
		if err := samePlexes(v, pieces, sector); err != nil {
			addErr(volumeLabel(v), fmt.Errorf("dynamic volume read as is: %w", err))
			continue
		}
		out = append(out, v)
	}
	return out
}

func samePlexes(v dynVolume, pieces []diskExtent, sector uint64) error {
	h, err := openDevice(strings.TrimSuffix(v.GUIDPath, `\`), false)
	if err != nil {
		return fmt.Errorf("open volume: %w", err)
	}
	vf := os.NewFile(uintptr(h), "volume")
	defer vf.Close()
	want := make([]byte, sector)
	if _, err := vf.ReadAt(want, 0); err != nil {
		return fmt.Errorf("read volume: %w", err)
	}
	for _, e := range pieces {
		dh, err := openDevice(physicalDrivePath(e.Disk), false)
		if err != nil {
			return fmt.Errorf("open disk %d: %w", e.Disk, err)
		}
		df := os.NewFile(uintptr(dh), physicalDrivePath(e.Disk))
		got := make([]byte, sector)
		_, err = df.ReadAt(got, int64(e.Offset)) // #nosec G115 -- disk offsets, far below 2^63
		_ = df.Close()
		if err != nil {
			return fmt.Errorf("read disk %d: %w", e.Disk, err)
		}
		if !bytes.Equal(got, want) {
			return fmt.Errorf("disk %d at %d does not hold the volume", e.Disk, e.Offset)
		}
	}
	return nil
}

func (s *partSource) close() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}

func openPartition(p Partition, snaps *vss.Set, addErr func(string, error)) *partSource {
	label := partitionLabel(repo.PartitionImage{Number: p.Number, MountPoints: p.MountPoints})
	s := &partSource{}
	if dev, ok := snaps.Device(p.VolumeGUIDPath); ok {
		h, err := openDevice(dev, false)
		if err != nil {
			addErr(label, fmt.Errorf("open shadow copy, reading live: %w", err))
		} else {
			_, _ = ioctl(h, fsctlAllowExtendedDasdIO, nil, 0)
			s.vol, s.dev, s.file = h, dev, os.NewFile(uintptr(h), "volume")
		}
	}
	if s.vol == 0 || !strings.EqualFold(p.FileSystem, "NTFS") {
		return s
	}
	m, err := readClusterMap(s.vol)
	if err != nil {
		addErr(label, fmt.Errorf("cluster bitmap unavailable, imaging all blocks: %w", err))
		return s
	}
	if _, err := freeSkippedFiles(s.dev, s.file, m); err != nil {
		addErr(label, fmt.Errorf("page or hibernation file kept in the image: %w", err))
	}
	s.m = m
	s.used, s.skipped = m.usedBlocks(p.Length, BlockSize)
	return s
}

// imagePartition reads one partition block by block and stores it.
func imagePartition(ctx context.Context, r *repo.Repository, disk *os.File, p Partition, s *partSource,
	pi *repo.PartitionImage, progress func(uint64), addErr func(string, error)) error {

	pi.Included = true
	pi.BlockSize = BlockSize
	pi.Blocks = (p.Length + BlockSize - 1) / BlockSize

	// Read from the shadow copy, or else from the raw disk.
	var src io.ReaderAt = io.NewSectionReader(disk, int64(p.Offset), int64(p.Length)) // #nosec G115 -- disk offsets, far below 2^63
	pi.Source = "live"
	if s.vol != 0 {
		src, pi.Source = s.file, "vss"
	}
	if s.used != nil {
		pi.Method = "used-blocks"
	} else {
		pi.Method = "full"
	}
	if s.dyn != nil {
		src, pi.Source, pi.Method = s.dynamicReader(src)
	}

	sal := &salvager{
		read: func(buf []byte, off int64) error {
			_, err := src.ReadAt(buf, off)
			return err
		},
		isBad: badMedia,
	}
	// One reader front to back, several workers compressing and storing.
	ids, stored, err := saveBlocks(ctx, imageWorkers(), p.Length, BlockSize, s.used,
		func(buf []byte, off int64) error {
			if err := sal.readAt(buf, off); err != nil {
				return fmt.Errorf("read block %d at %d: %w", off/BlockSize, off, err)
			}
			if s.m != nil {
				s.m.zeroFree(buf, uint64(off)) // #nosec G115 -- offsets in a partition, never negative
			}
			if s.dyn != nil {
				s.dyn.zeroFree(buf, uint64(off), func(vol int, b []byte, volOff uint64) { // #nosec G115 -- offsets in a partition, never negative
					if v := s.vols[vol]; v != nil && v.m != nil {
						v.m.zeroFree(b, volOff)
					}
				})
			}
			return nil
		},
		func(ctx context.Context, data []byte) (repo.ID, error) {
			id, _, err := r.SaveBlob(ctx, repo.DataBlob, data)
			return id, err
		},
		progress)
	if err != nil {
		return err
	}
	if len(sal.bad) > 0 {
		var files []string
		if s.m != nil {
			files = filesAt(s.vol, sal.clusters(s.m.size))
		}
		addErr(partitionLabel(*pi), errors.New(sal.report(files)))
	}
	// The plexes of a mirror that are not read take the read plex's blocks.
	carried, err := copyPlexBlocks(ids, s.reuse, s.idsOf)
	if err != nil {
		return err
	}
	// A restore writes the copied blocks too: they count in its total.
	s.reused = carried * BlockSize
	stored += s.reused
	if s.keepIDs {
		s.ids = ids
	}
	pi.StoredBytes += stored
	pi.Maps, err = r.SaveBlockMap(ctx, ids)
	return err
}

type readerAtFunc func(buf []byte, off int64) (int, error)

func (f readerAtFunc) ReadAt(buf []byte, off int64) (int, error) { return f(buf, off) }

// dynamicReader reads a dynamic disk partition: volume bytes from each
// volume's shadow copy (or, without one, from the plex on the disk), the rest
// from the partition.
func (s *partSource) dynamicReader(part io.ReaderAt) (io.ReaderAt, string, string) {
	// "vss" only when every volume of the partition is read from its shadow
	// copy; "used-blocks" when a file system map left free clusters out.
	source, method := "vss", "full"
	starts := map[int]uint64{}
	for _, sg := range s.dyn.segs {
		starts[sg.vol] = sg.start
		v := s.vols[sg.vol]
		if v == nil || v.dev == "" {
			source = "live"
		}
		if v != nil && v.m != nil {
			method = "used-blocks"
		}
	}
	readPart := func(b []byte, off uint64) error {
		_, err := part.ReadAt(b, int64(off)) // #nosec G115 -- offsets in a partition, far below 2^63
		return err
	}
	return readerAtFunc(func(buf []byte, off int64) (int, error) {
		err := s.dyn.read(buf, uint64(off), func(vol int, b []byte, volOff uint64) error { // #nosec G115 -- offsets in a partition, never negative
			if v := s.vols[vol]; v != nil && v.file != nil {
				_, err := v.file.ReadAt(b, int64(volOff)) // #nosec G115 -- offsets in a volume, far below 2^63
				return err
			}
			return readPart(b, starts[vol]+volOff)
		}, readPart)
		if err != nil {
			return 0, err
		}
		return len(buf), nil
	}), source, method
}

// badMedia tells a sector the disk cannot read from other read errors.
func badMedia(err error) bool {
	for _, e := range []windows.Errno{windows.ERROR_CRC, windows.ERROR_SECTOR_NOT_FOUND, windows.ERROR_READ_FAULT,
		windows.ERROR_IO_DEVICE, windows.ERROR_DEVICE_HARDWARE_ERROR, windows.ERROR_SEEK, windows.ERROR_GEN_FAILURE} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// readClusterMap reads the cluster bitmap of an NTFS volume.
func readClusterMap(vol windows.Handle) (*clusterMap, error) {
	nv, err := ioctl(vol, fsctlGetNtfsVolumeData, nil, 512)
	if err != nil {
		return nil, fmt.Errorf("ntfs volume data: %w", err)
	}
	totalClusters := binary.LittleEndian.Uint64(nv[16:24])
	clusterSize := uint64(binary.LittleEndian.Uint32(nv[44:48]))
	if clusterSize == 0 || BlockSize%clusterSize != 0 {
		return nil, fmt.Errorf("unsupported cluster size %d", clusterSize)
	}
	m := newClusterMap(totalClusters, clusterSize)
	var lcn uint64
	for lcn < totalClusters {
		in := make([]byte, 8)
		binary.LittleEndian.PutUint64(in, lcn)
		out, err := ioctlPartial(vol, fsctlGetVolumeBitmap, in, 1<<20)
		if err != nil {
			return nil, fmt.Errorf("volume bitmap: %w", err)
		}
		if len(out) < 16 {
			return nil, errors.New("volume bitmap: short answer")
		}
		start := binary.LittleEndian.Uint64(out[0:8])
		count := binary.LittleEndian.Uint64(out[8:16])
		bits := out[16:]
		avail := min(count, uint64(len(bits))*8)
		for c := uint64(0); c < avail; c++ {
			if bits[c/8]&(1<<(c%8)) != 0 {
				m.set(start + c)
			}
		}
		if avail == 0 {
			break
		}
		lcn = start + avail
	}
	return m, nil
}

// ioctlPartial is like ioctl but returns partial output on ERROR_MORE_DATA,
// as FSCTL_GET_VOLUME_BITMAP delivers large bitmaps in pieces.
func ioctlPartial(h windows.Handle, code uint32, in []byte, outSize int) ([]byte, error) {
	out := make([]byte, outSize)
	var n uint32
	err := windows.DeviceIoControl(h, code, &in[0], uint32(len(in)), &out[0], uint32(outSize), &n, nil) // #nosec G115 -- length of a small buffer for a Windows API call
	if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) {
		return nil, err
	}
	return out[:n], nil
}
