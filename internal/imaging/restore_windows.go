//go:build windows

package imaging

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/max-zit/backupzit/internal/repo"
	"golang.org/x/sys/windows"
)

// RestoreOptions configure an image restore.
type RestoreOptions struct {
	// TargetDisk is the disk number to overwrite. All data on it is lost.
	TargetDisk int
	// Image selects the disk image within the snapshot (default 0).
	Image int
	// Progress is called with bytes written and total bytes to write.
	Progress func(done, total uint64)
	// KeepOffline leaves the target disk offline afterwards. Use it when
	// the source disk is attached to the same machine: Windows would
	// otherwise assign new disk and partition IDs to resolve the duplicate
	// and the restored system would no longer boot.
	KeepOffline bool
	// Expect, when set, names the disk that may be overwritten: the restore
	// stops before any write unless the target disk matches it (Unirea fork:
	// disk numbers can change between Windows and the recovery environment).
	Expect *DiskIdentity
}

// RestoreStats summarises an image restore.
type RestoreStats struct {
	// Written: the disk was changed (Unirea fork); false means a failure
	// left it as it was.
	Written      bool `json:"written"`
	Partitions   int
	BytesWritten uint64
	Duration     time.Duration
}

// Restore writes a disk image to a physical disk: it recreates the
// partition table with the original disk and partition identifiers (so
// boot configuration keeps working) and writes every stored block.
func Restore(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, opts RestoreOptions) (_ *RestoreStats, rerr error) {
	if opts.Image < 0 || opts.Image >= len(sn.Images) {
		return nil, fmt.Errorf("snapshot %s has no disk image %d", sn.ID.Short(), opts.Image)
	}
	img := &sn.Images[opts.Image]
	start := time.Now()

	disks, err := ListDisks()
	if err != nil {
		return nil, err
	}
	var target *Disk
	for i := range disks {
		if disks[i].Number == opts.TargetDisk {
			target = &disks[i]
		}
	}
	if target == nil {
		return nil, fmt.Errorf("target disk %d not found", opts.TargetDisk)
	}
	if target.System {
		return nil, fmt.Errorf("disk %d holds the running Windows installation and cannot be overwritten", opts.TargetDisk)
	}
	var needed uint64
	for _, p := range img.Partitions {
		needed = max(needed, p.Offset+p.Length)
	}
	if img.Style == StyleGPT {
		// The copy of the partition table at the end of the disk. An MBR disk
		// has none: a partition may end where the disk ends, and asking for
		// more refused the very disk the image came from (Unirea fork).
		needed += 33 * uint64(img.SectorSize)
	}
	if target.Size < needed {
		return nil, fmt.Errorf("target disk %d is too small: %d bytes, image needs %d", opts.TargetDisk, target.Size, needed)
	}
	if target.SectorSize != img.SectorSize {
		return nil, fmt.Errorf("target disk has %d byte sectors, image was taken from %d byte sectors", target.SectorSize, img.SectorSize)
	}
	if opts.Expect != nil && !opts.Expect.Matches(*target) {
		return nil, fmt.Errorf("disk %d is not the disk chosen for this restore; nothing was written", opts.TargetDisk)
	}
	// Before the first write: every block map loads and every block is in the
	// index, so a missing or unreadable copy cannot leave a half-written disk.
	maps, err := preflight(ctx, r, img)
	if err != nil {
		return nil, fmt.Errorf("the copy cannot be restored, nothing was written: %w", err)
	}

	// Unirea fork: every partition of the target disk is taken out of use
	// for the whole restore: locked (or dismounted by force when something
	// keeps it open, as the recovery environment does with the EFI
	// partition) and set offline so nothing mounts it again. Windows refuses
	// raw writes inside a mounted volume. The partitions are reached by
	// number, because the EFI partition often has no volume name.
	var volumes []windows.Handle
	written := false
	defer func() {
		for _, h := range volumes {
			if rerr == nil || !written {
				_, _ = ioctl(h, ioctlVolumeOnline, nil, 0)
			}
			_ = windows.CloseHandle(h)
		}
	}()
	for _, p := range target.Partitions {
		h, err := takeVolume(ctx, target.Number, p)
		if err != nil {
			return nil, fmt.Errorf("partition %d of disk %d is in use (%w); nothing was written", p.Number, opts.TargetDisk, err)
		}
		if h != 0 {
			volumes = append(volumes, h)
		}
	}

	dh, err := openDevice(physicalDrivePath(target.Number), true)
	if err != nil {
		return nil, fmt.Errorf("open target disk: %w", err)
	}
	// f owns the handle (os.File closes it, also when collected).
	f := os.NewFile(uintptr(dh), physicalDrivePath(target.Number))
	defer f.Close()

	// Take the disk offline while writing so Windows does not mount the
	// new, still empty partitions (raw writes to mounted volumes fail).
	if err := setDiskOffline(dh, true); err != nil {
		return nil, fmt.Errorf("take target disk offline: %w", err)
	}
	defer func() {
		// A disk left half written stays offline: nothing mounts and writes
		// to it through the old partition table (Unirea fork).
		if !opts.KeepOffline && (rerr == nil || !written) {
			_ = setDiskOffline(dh, false)
		}
		_, _ = ioctl(dh, ioctlDiskUpdateProperties, nil, 0)
	}()

	// From here on the disk is changed (Unirea fork: reported to the console).
	// The partitions' contents are written first, inside the old volumes
	// that are locked above, and the new partition table last: a new table
	// makes Windows create (and mount) new volumes that are not locked.
	st := &RestoreStats{Written: true}
	written = true

	var total, done uint64
	for _, p := range img.Partitions {
		if p.Included {
			total += p.StoredBytes
		}
	}
	for i := range img.Partitions {
		p := &img.Partitions[i]
		if !p.Included {
			continue
		}
		load := func(ctx context.Context, id repo.ID) ([]byte, error) { return r.LoadBlob(ctx, repo.DataBlob, id) }
		err := fetchOrdered(ctx, restoreReaders, maps[i], load, func(b int, data []byte) error {
			off := int64(p.Offset) + int64(b)*int64(p.BlockSize) // #nosec G115 -- offsets on a disk, far below 2^63
			if _, err := f.WriteAt(data, off); err != nil {
				// A volume dismounted by force (not locked) mounts again when
				// something opens it; dismount the disk's volumes and retry.
				for _, h := range volumes {
					_, _ = ioctl(h, fsctlDismountVolume, nil, 0)
				}
				if _, err2 := f.WriteAt(data, off); err2 != nil {
					return fmt.Errorf("partition %d block %d (offset %d, %d bytes): write: %w (again: %v)", p.Number, b, off, len(data), err, err2)
				}
			}
			st.BytesWritten += uint64(len(data))
			done += uint64(len(data))
			if opts.Progress != nil {
				opts.Progress(done, total)
			}
			return nil
		})
		if err != nil {
			return st, fmt.Errorf("partition %d: %w", p.Number, err)
		}
		st.Partitions++
	}
	if err := windows.FlushFileBuffers(dh); err != nil {
		return st, fmt.Errorf("flush: %w", err)
	}
	if err := writeLayout(dh, img, target.Size); err != nil {
		return st, fmt.Errorf("write partition table: %w", err)
	}
	if img.Style == StyleMBR {
		if err := restoreMBRBootCode(ctx, r, f, img); err != nil {
			return st, err
		}
	}
	if err := windows.FlushFileBuffers(dh); err != nil {
		return st, fmt.Errorf("flush: %w", err)
	}
	st.Duration = time.Since(start)
	return st, nil
}

// preflight loads the block maps of the included partitions, checks that
// every block they name is stored (index entry, pack present and long
// enough), reads the MBR head when the disk needs it and one data block, so
// that missing storage, keys or network show before anything is written.
func preflight(ctx context.Context, r *repo.Repository, img *repo.DiskImage) (map[int][]repo.ID, error) {
	maps := map[int][]repo.ID{}
	var all []repo.ID
	for i := range img.Partitions {
		p := &img.Partitions[i]
		if !p.Included {
			continue
		}
		ids, err := r.LoadBlockMap(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("partition %d: %w", p.Number, err)
		}
		maps[i] = ids
		all = append(all, ids...)
	}
	if err := r.CheckStored(ctx, repo.DataBlob, all); err != nil {
		return nil, err
	}
	if img.Style == StyleMBR {
		if _, err := r.LoadBlob(ctx, repo.DataBlob, img.Head); err != nil {
			return nil, fmt.Errorf("disk head: %w", err)
		}
	}
	for _, id := range all {
		if !id.IsNull() {
			if _, err := r.LoadBlob(ctx, repo.DataBlob, id); err != nil {
				return nil, fmt.Errorf("reading the copy: %w", err)
			}
			break
		}
	}
	return maps, nil
}

// takeVolume takes the volume of one partition out of use for the restore:
// lock and dismount, waiting a little for whoever has it open (indexing,
// antivirus); if it stays open (the recovery environment keeps the EFI
// partition's start settings loaded) it is dismounted by force, which Windows
// allows without the lock. Then it is set offline so it does not mount again.
// A partition without a volume (the reserved MSR) returns 0.
func takeVolume(ctx context.Context, disk int, p Partition) (windows.Handle, error) {
	paths := []string{fmt.Sprintf(`\\?\GLOBALROOT\Device\Harddisk%d\Partition%d`, disk, p.Number)}
	if p.VolumeGUIDPath != "" {
		paths = append(paths, strings.TrimSuffix(p.VolumeGUIDPath, `\`))
	}
	var h windows.Handle
	var err error
	for _, path := range paths {
		if h, err = openDevice(path, true); err == nil {
			break
		}
	}
	if err != nil {
		if p.VolumeGUIDPath == "" {
			return 0, nil // no volume on this partition
		}
		return 0, fmt.Errorf("open: %w", err)
	}
	locked := false
	for i := range 5 {
		if _, err = ioctl(h, fsctlLockVolume, nil, 0); err == nil {
			locked = true
			break
		}
		if i < 4 {
			select {
			case <-ctx.Done():
				_ = windows.CloseHandle(h)
				return 0, ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
	}
	if _, derr := ioctl(h, fsctlDismountVolume, nil, 0); derr != nil && !locked {
		_ = windows.CloseHandle(h)
		return 0, fmt.Errorf("lock: %v; dismount: %w", err, derr)
	}
	// Offline keeps it from mounting again; a volume without a file system
	// may refuse, which is harmless.
	_, _ = ioctl(h, ioctlVolumeOffline, nil, 0)
	return h, nil
}

func setDiskOffline(h windows.Handle, offline bool) error {
	// SET_DISK_ATTRIBUTES: Version, Persist, Reserved1[3], Attributes, AttributesMask, Reserved2[4]
	in := make([]byte, 40)
	binary.LittleEndian.PutUint32(in[0:4], 40)
	var attrs uint64
	if offline {
		attrs = diskAttributeOffline
	}
	binary.LittleEndian.PutUint64(in[8:16], attrs)
	binary.LittleEndian.PutUint64(in[16:24], diskAttributeOffline)
	_, err := ioctl(h, ioctlDiskSetDiskAttributes, in, 0)
	return err
}

// writeLayout creates a partition table identical to the image's.
func writeLayout(h windows.Handle, img *repo.DiskImage, diskSize uint64) error {
	// CREATE_DISK: PartitionStyle, then MBR {Signature} or GPT {DiskId, MaxPartitionCount}.
	create := make([]byte, 24)
	switch img.Style {
	case StyleGPT:
		binary.LittleEndian.PutUint32(create[0:4], partitionStyleGPT)
		id, err := guidBytes(img.GPTDiskID)
		if err != nil {
			return err
		}
		copy(create[4:20], id[:])
		binary.LittleEndian.PutUint32(create[20:24], 128)
	case StyleMBR:
		binary.LittleEndian.PutUint32(create[0:4], partitionStyleMBR)
		binary.LittleEndian.PutUint32(create[4:8], img.MBRSignature)
	default:
		return fmt.Errorf("unsupported partition style %q", img.Style)
	}
	if _, err := ioctl(h, ioctlDiskCreateDisk, create, 0); err != nil {
		return fmt.Errorf("create disk: %w", err)
	}

	parts := img.Partitions
	count := len(parts)
	if img.Style == StyleMBR {
		count = (count + 3) / 4 * 4 // MBR layouts come in groups of four
		if count == 0 {
			count = 4
		}
	}
	lay := make([]byte, 48+144*count)
	sector := uint64(img.SectorSize)
	binary.LittleEndian.PutUint32(lay[4:8], uint32(count))
	if img.Style == StyleGPT {
		binary.LittleEndian.PutUint32(lay[0:4], partitionStyleGPT)
		id, _ := guidBytes(img.GPTDiskID)
		copy(lay[8:24], id[:])
		first := 34 * sector
		binary.LittleEndian.PutUint64(lay[24:32], first)
		binary.LittleEndian.PutUint64(lay[32:40], diskSize-first-33*sector)
		binary.LittleEndian.PutUint32(lay[40:44], 128)
	} else {
		binary.LittleEndian.PutUint32(lay[0:4], partitionStyleMBR)
		binary.LittleEndian.PutUint32(lay[8:12], img.MBRSignature)
	}
	for i, p := range parts {
		e := lay[48+i*144 : 48+(i+1)*144]
		if img.Style == StyleGPT {
			binary.LittleEndian.PutUint32(e[0:4], partitionStyleGPT)
		} else {
			binary.LittleEndian.PutUint32(e[0:4], partitionStyleMBR)
		}
		binary.LittleEndian.PutUint64(e[8:16], p.Offset)
		binary.LittleEndian.PutUint64(e[16:24], p.Length)
		binary.LittleEndian.PutUint32(e[24:28], uint32(p.Number)) // #nosec G115 -- length of a small buffer for a Windows API call
		e[28] = 1                                                 // RewritePartition
		u := e[32:]
		if img.Style == StyleGPT {
			t, err := guidBytes(p.GPTType)
			if err != nil {
				return fmt.Errorf("partition %d type: %w", p.Number, err)
			}
			id, err := guidBytes(p.GPTID)
			if err != nil {
				return fmt.Errorf("partition %d id: %w", p.Number, err)
			}
			copy(u[0:16], t[:])
			copy(u[16:32], id[:])
			binary.LittleEndian.PutUint64(u[32:40], p.GPTAttributes)
			name := utf16.Encode([]rune(p.Name))
			for j := 0; j < len(name) && j < 35; j++ {
				binary.LittleEndian.PutUint16(u[40+2*j:], name[j])
			}
		} else {
			u[0] = p.MBRType
			if p.Bootable {
				u[1] = 1
			}
			u[2] = 1                                                       // RecognizedPartition
			binary.LittleEndian.PutUint32(u[4:8], uint32(p.Offset/sector)) // #nosec G115 -- length of a small buffer for a Windows API call
		}
	}
	if _, err := ioctl(h, ioctlDiskSetDriveLayoutEx, lay, 0); err != nil {
		return fmt.Errorf("set layout: %w", err)
	}
	if _, err := ioctl(h, ioctlDiskUpdateProperties, nil, 0); err != nil && !errors.Is(err, windows.ERROR_NOT_READY) {
		return fmt.Errorf("update properties: %w", err)
	}
	return nil
}

// restoreMBRBootCode writes the original boot code (first 440 bytes of
// sector 0) while keeping the partition table Windows just wrote.
func restoreMBRBootCode(ctx context.Context, r *repo.Repository, f *os.File, img *repo.DiskImage) error {
	head, err := r.LoadBlob(ctx, repo.DataBlob, img.Head)
	if err != nil {
		return fmt.Errorf("disk head: %w", err)
	}
	sec := make([]byte, img.SectorSize)
	if _, err := f.ReadAt(sec, 0); err != nil {
		return fmt.Errorf("read sector 0: %w", err)
	}
	copy(sec[:440], head[:440])
	if _, err := f.WriteAt(sec, 0); err != nil {
		return fmt.Errorf("write boot code: %w", err)
	}
	return nil
}
