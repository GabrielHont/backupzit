package imaging

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/max-zit/backupzit/internal/repo"
)

// The volume of a dynamic disk partition (Unirea fork, 16 December 2026). An
// image keeps a dynamic disk's "LDM data" partition whole and does not record
// where its volume starts: on ContAssist's mirror, E: (3.54 TiB) leaves 97.7
// GiB of the partition free, and it does not start at the partition's start.
// The volume is found by its NTFS boot sector: one whose volume size is the
// size the computer reports for it (within 1 MiB), searched sector by sector from both ends
// of the room the volume leaves in the partition. Nothing else is taken for
// it, so a wrong guess fails to open instead of showing other data.

// sizeSlack is how far the size a boot sector describes may be from the size
// the computer reports: the last partial cluster and alignment.
const sizeSlack = 1 << 20

// hostedSearch is how far from each end of the room the boot sector is looked
// for, in bytes.
const hostedSearch = 4 << 30

// OpenHostedVolume opens the NTFS volume of size bytes that the dynamic disk
// partition ref of sn holds.
func OpenHostedVolume(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, ref int, size uint64) (*repo.PartitionImage, *Volume, error) {
	img, part := SplitPartRef(ref)
	if img < 0 || img >= len(sn.Images) {
		return nil, nil, fmt.Errorf("image has no disk %d", img)
	}
	var p *repo.PartitionImage
	for i := range sn.Images[img].Partitions {
		if sn.Images[img].Partitions[i].Number == part {
			p = &sn.Images[img].Partitions[i]
		}
	}
	if p == nil || !p.Included || p.FileSystem != "" || !IsLDMDataImage(p) {
		return nil, nil, fmt.Errorf("partition %d is not a dynamic disk partition of the image", part)
	}
	if size == 0 || size > p.Length {
		return p, nil, fmt.Errorf("dynamic disk partition %d cannot hold a volume of %d bytes", part, size)
	}
	pr, err := NewPartitionReader(ctx, r, p)
	if err != nil {
		return p, nil, err
	}
	base, err := findBootSector(pr, p.Length-size, size)
	if err != nil {
		pr.Close()
		return p, nil, fmt.Errorf("dynamic disk partition %d: %w", part, err)
	}
	v, err := OpenNTFS(io.NewSectionReader(pr, int64(base), int64(size))) // #nosec G115 -- within the partition
	if err != nil {
		pr.Close()
		return p, nil, fmt.Errorf("dynamic disk partition %d: %w", part, err)
	}
	v.pr, v.base = pr, int64(base) // #nosec G115 -- within the partition
	q := *p
	q.FileSystem = "NTFS"
	return &q, v, nil
}

// findBootSector returns the offset, at most room, of the NTFS boot sector
// of a volume of size bytes.
func findBootSector(rd io.ReaderAt, room, size uint64) (uint64, error) {
	const step = 1 << 20
	buf := make([]byte, step+512)
	look := func(start uint64) (uint64, bool, error) {
		n, err := rd.ReadAt(buf, int64(start)) // #nosec G115 -- within the partition
		if err != nil && err != io.EOF {
			return 0, false, err
		}
		for o := 0; o+512 <= n; o += 512 {
			at := start + uint64(o) // #nosec G115 -- small
			if at > room {
				break
			}
			if b := bootSize(buf[o : o+512]); b != 0 && max(b, size)-min(b, size) <= sizeSlack {
				return at, true, nil
			}
		}
		return 0, false, nil
	}
	top := room &^ (step - 1)
	for k := uint64(0); k*step < hostedSearch; k++ {
		for _, start := range []uint64{k * step, top - min(top, k*step)} {
			if at, ok, err := look(start); err != nil || ok {
				return at, err
			}
		}
		if k*step >= top {
			break
		}
	}
	return 0, fmt.Errorf("no NTFS boot sector of a %d-byte volume in its first and last %d GiB of room", size, hostedSearch>>30)
}

// bootSize returns the size of the volume an NTFS boot sector describes (its
// sectors plus the backup boot sector at the end), or 0 if sec is not one.
func bootSize(sec []byte) uint64 {
	if len(sec) < 512 || string(sec[3:11]) != "NTFS    " || sec[510] != 0x55 || sec[511] != 0xAA {
		return 0
	}
	bps := uint64(binary.LittleEndian.Uint16(sec[11:13]))
	if bps != 512 && bps != 1024 && bps != 2048 && bps != 4096 {
		return 0
	}
	sectors := binary.LittleEndian.Uint64(sec[40:48])
	if sectors == 0 || sectors > 1<<48 {
		return 0
	}
	return (sectors + 1) * bps
}
