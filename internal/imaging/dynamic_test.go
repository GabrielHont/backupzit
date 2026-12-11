package imaging

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

const testBS = 1 << 20

// ldmDisk is a dynamic GPT disk like the ones of a Windows software mirror:
// LDM metadata, Microsoft reserved, then the LDM data partition.
func ldmDisk(n int, dataOff, dataLen uint64) *Disk {
	return &Disk{Number: n, Style: StyleGPT, Partitions: []Partition{
		{Number: 1, Offset: 17408, Length: 1 << 20, GPTType: GPTTypeLDMMetadata},
		{Number: 2, Offset: 1065984, Length: 133169152, GPTType: GPTTypeMSR},
		{Number: 3, Offset: dataOff, Length: dataLen, GPTType: GPTTypeLDMData},
	}}
}

func systemDisk0() *Disk {
	return &Disk{Number: 0, Style: StyleGPT, Partitions: []Partition{
		{Number: 1, Offset: 1 << 20, Length: 100 << 20, GPTType: GPTTypeEFI},
		{Number: 3, Offset: 120 << 20, Length: 1 << 30, GPTType: GPTTypeBasicData},
	}}
}

const (
	dataOff = 134235136 // where Windows put the LDM data partitions on the client's disks
	dataLen = 64 << 20
	volLen  = 60 << 20
)

func mirrorVol(off1, off2 uint64) dynVolume {
	return dynVolume{GUIDPath: `\\?\Volume{d}\`, FS: "NTFS", Length: volLen, Extents: []diskExtent{
		{Disk: 2, Offset: off2, Length: volLen}, // Windows may list the plexes in any order
		{Disk: 1, Offset: off1, Length: volLen},
	}}
}

func usedFirst(limit uint64) func(int, uint64, uint64) bool {
	return func(_ int, off, n uint64) bool { return off < limit }
}

func TestDynamicMirrorReadsOnePlexOnlyWhereUsed(t *testing.T) {
	d0, d1, d2 := systemDisk0(), ldmDisk(1, dataOff, dataLen), ldmDisk(2, dataOff, dataLen)
	volAt := uint64(dataOff + 2<<20) // the volume starts 2 MiB into the partition
	plan := planDynamic([]*Disk{d0, d1, d2}, []dynVolume{mirrorVol(volAt, volAt)})
	if len(plan) != 2 || plan[partKey{0, 3}] != nil {
		t.Fatalf("plan = %v, want the two LDM data partitions", plan)
	}
	first, second := plan[partKey{1, 3}], plan[partKey{2, 3}]
	if first.segs[0].copyOf != nil {
		t.Fatal("the plex on the disk imaged first must be read")
	}
	if c := second.segs[0].copyOf; c == nil || c.disk != 1 || c.part != 3 || c.start != 2<<20 {
		t.Fatalf("second plex copies %+v, want disk 1 partition 3 at 2 MiB", c)
	}

	// 5 MiB of the volume in use: blocks 2..6 of the partition hold it.
	used, reuse, skipped := first.blocks(dataLen, testBS, usedFirst(5<<20))
	var read []int
	for i, u := range used {
		if u {
			read = append(read, i)
		}
	}
	// Blocks 0-1 are outside the volume (read as is), 2-6 hold used clusters,
	// 62-63 are past the end of the volume (read as is).
	want := []int{0, 1, 2, 3, 4, 5, 6, 62, 63}
	if !equalInts(read, want) || len(reuse) != 0 {
		t.Fatalf("first plex reads blocks %v (reuse %d), want %v", read, len(reuse), want)
	}
	if skipped != uint64(64-len(want))*testBS {
		t.Fatalf("skipped %d", skipped)
	}

	used2, reuse2, skipped2 := second.blocks(dataLen, testBS, usedFirst(5<<20))
	read = nil
	for i, u := range used2 {
		if u {
			read = append(read, i)
		}
	}
	if !equalInts(read, []int{0, 1, 62, 63}) {
		t.Fatalf("second plex reads %v, want only the bytes outside the volume", read)
	}
	if len(reuse2) != 1 || reuse2[0] != (reuseRun{first: 2, n: 60, disk: 1, part: 3, src: 2}) {
		t.Fatalf("second plex reuses %+v, want blocks 2-61 from the same blocks of disk 1", reuse2)
	}
	if skipped2 != 60*testBS {
		t.Fatalf("second plex skipped %d bytes", skipped2)
	}
}

func TestDynamicMirrorOutOfLineIsReadUsedOnly(t *testing.T) {
	d1, d2 := ldmDisk(1, dataOff, dataLen), ldmDisk(2, dataOff, dataLen)
	// The second plex starts 4 KiB further: its blocks do not line up.
	plan := planDynamic([]*Disk{d1, d2}, []dynVolume{mirrorVol(dataOff, dataOff+4096)})
	used, reuse, _ := plan[partKey{2, 3}].blocks(dataLen, testBS, usedFirst(3<<20))
	if len(reuse) != 0 {
		t.Fatalf("reused %d blocks of an out-of-line plex", len(reuse))
	}
	n := 0
	for _, u := range used {
		if u {
			n++
		}
	}
	// Blocks 0-3 hold the 3 used MiB (shifted by 4 KiB), the last 4 are outside the volume.
	if n != 8 {
		t.Fatalf("read %d blocks, want 8", n)
	}
}

func TestDynamicOnlySecondDiskImagedReadsIt(t *testing.T) {
	d2 := ldmDisk(2, dataOff, dataLen)
	plan := planDynamic([]*Disk{d2}, []dynVolume{mirrorVol(dataOff, dataOff)})
	if l := plan[partKey{2, 3}]; l == nil || l.segs[0].copyOf != nil {
		t.Fatal("with only the second disk imaged, its plex must be read")
	}
}

func TestDynamicLayoutsWeDoNotReadStayWhole(t *testing.T) {
	d1, d2 := ldmDisk(1, dataOff, dataLen), ldmDisk(2, dataOff, dataLen)
	half := uint64(volLen / 2)
	cases := map[string][]dynVolume{
		"spanned or striped": {{FS: "NTFS", Length: volLen, Extents: []diskExtent{
			{Disk: 1, Offset: dataOff, Length: half}, {Disk: 2, Offset: dataOff, Length: half}}}},
		"plex in two pieces": {{FS: "NTFS", Length: volLen, Extents: []diskExtent{
			{Disk: 1, Offset: dataOff, Length: half}, {Disk: 1, Offset: dataOff + half, Length: half},
			{Disk: 2, Offset: dataOff, Length: volLen}}}},
		"past the partition": {{FS: "NTFS", Length: volLen, Extents: []diskExtent{
			{Disk: 1, Offset: dataOff + dataLen - half, Length: volLen}}}},
		"unknown length": {{FS: "NTFS", Extents: []diskExtent{{Disk: 1, Offset: dataOff, Length: volLen}}}},
		"overlapping volumes": {
			{FS: "NTFS", Length: half, Extents: []diskExtent{{Disk: 1, Offset: dataOff, Length: half}}},
			{FS: "NTFS", Length: half, Extents: []diskExtent{{Disk: 1, Offset: dataOff + half/2, Length: half}}}},
	}
	for name, vols := range cases {
		if l := planDynamic([]*Disk{d1, d2}, vols)[partKey{1, 3}]; l != nil {
			t.Errorf("%s: disk 1 got a layout %+v, want the whole partition read", name, l.segs)
		}
	}
	// A basic data partition is never mapped, even if a volume claims it.
	d0 := systemDisk0()
	vols := []dynVolume{{FS: "NTFS", Length: 1 << 20, Extents: []diskExtent{{Disk: 0, Offset: 120 << 20, Length: 1 << 20}}}}
	if len(planDynamic([]*Disk{d0}, vols)) != 0 {
		t.Error("a basic partition was mapped")
	}
}

func TestDynamicSimpleVolumesAndMBR(t *testing.T) {
	mbr := &Disk{Number: 3, Style: StyleMBR, Partitions: []Partition{{Number: 1, Offset: 1 << 20, Length: 32 << 20, MBRType: mbrTypeLDM}}}
	vols := []dynVolume{
		{FS: "NTFS", Length: 8 << 20, Extents: []diskExtent{{Disk: 3, Offset: 1 << 20, Length: 8 << 20}}},
		{FS: "NTFS", Length: 4 << 20, Extents: []diskExtent{{Disk: 3, Offset: 20 << 20, Length: 4 << 20}}},
	}
	l := planDynamic([]*Disk{mbr}, vols)[partKey{3, 1}]
	if l == nil || len(l.segs) != 2 || l.segs[0].copyOf != nil || l.segs[1].copyOf != nil {
		t.Fatalf("layout %+v", l)
	}
	used, reuse, _ := l.blocks(32<<20, testBS, func(int, uint64, uint64) bool { return false })
	n := 0
	for _, u := range used {
		if u {
			n++
		}
	}
	// Nothing in use in either volume: only the 20 MiB outside them is read.
	if n != 32-8-4 || len(reuse) != 0 {
		t.Fatalf("read %d blocks", n)
	}
}

func TestDynamicReadAndZeroFree(t *testing.T) {
	l := &dynLayout{segs: []dynSeg{{start: 3000, length: 5000, vol: 0}, {start: 9000, length: 1000, vol: 1}}}
	part := bytes.Repeat([]byte{'p'}, 12000)
	vol0 := make([]byte, 5000)
	for i := range vol0 {
		vol0[i] = byte(i % 251)
	}
	vol1 := bytes.Repeat([]byte{'v'}, 1000)
	vols := [][]byte{vol0, vol1}
	buf := make([]byte, 8000)
	err := l.read(buf, 2000,
		func(v int, b []byte, off uint64) error { copy(b, vols[v][off:]); return nil },
		func(b []byte, off uint64) error { copy(b, part[off:]); return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := append(append(append(append([]byte{}, part[2000:3000]...), vol0...), part[8000:9000]...), vol1...)
	if !bytes.Equal(buf, want) {
		t.Fatal("pieces read from the wrong place")
	}
	failing := errors.New("boom")
	if err := l.read(buf, 2000, func(int, []byte, uint64) error { return failing },
		func([]byte, uint64) error { return nil }); !errors.Is(err, failing) {
		t.Fatalf("error %v", err)
	}

	// Free clusters are cleared with the volume's own offsets.
	m := newClusterMap(5, 1000) // volume 0: clusters of 1000 bytes, only cluster 1 in use
	m.set(1)
	l.zeroFree(buf, 2000, func(v int, b []byte, off uint64) {
		if v == 0 {
			m.zeroFree(b, off)
		}
	})
	if !bytes.Equal(buf[:1000], part[2000:3000]) {
		t.Fatal("bytes outside the volumes were changed")
	}
	if !bytes.Equal(buf[2000:3000], vol0[1000:2000]) || bytes.Count(buf[1000:2000], []byte{0}) != 1000 ||
		bytes.Count(buf[3000:6000], []byte{0}) != 3000 {
		t.Fatal("free clusters not cleared at the volume's offsets")
	}
}

func TestClusterMapAnyInUse(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	m := newClusterMap(5000, 4096)
	for range 300 {
		m.set(uint64(rng.Intn(5000)))
	}
	for range 2000 {
		off := uint64(rng.Intn(5100 * 4096))
		n := uint64(rng.Intn(64*4096) + 1)
		want := false
		for c := off / 4096; c <= (off+n-1)/4096; c++ {
			want = want || m.inUse(c)
		}
		if got := m.anyInUse(off, n); got != want {
			t.Fatalf("anyInUse(%d, %d) = %v, want %v", off, n, got, want)
		}
	}
	if m.anyInUse(0, 0) {
		t.Fatal("an empty range is never in use")
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestDynamicCopyPlexBlocks(t *testing.T) {
	d1, d2 := ldmDisk(1, dataOff, dataLen), ldmDisk(2, dataOff, dataLen)
	plan := planDynamic([]*Disk{d1, d2}, []dynVolume{mirrorVol(dataOff, dataOff)})
	_, reuse, _ := plan[partKey{2, 3}].blocks(dataLen, testBS, usedFirst(4<<20))
	first := make([]repo.ID, 64)
	for i := range 4 {
		first[i][0] = byte(i + 1) // the read plex stored blocks 0-3; the rest of the volume is free
	}
	second := make([]repo.ID, 64)
	second[63][0] = 99 // read on its own: past the end of the volume
	idsOf := func(k partKey) []repo.ID {
		if k == (partKey{1, 3}) {
			return first
		}
		return nil
	}
	carried, err := copyPlexBlocks(second, reuse, idsOf)
	if err != nil {
		t.Fatal(err)
	}
	if carried != 4 {
		t.Fatalf("%d copied blocks carry data, want 4", carried)
	}
	for i := range 60 {
		if second[i] != first[i] {
			t.Fatalf("block %d: %v, want the read plex's %v", i, second[i][0], first[i][0])
		}
	}
	if second[63][0] != 99 {
		t.Fatal("a block read on its own was overwritten")
	}
	if _, err := copyPlexBlocks(second, reuse, func(partKey) []repo.ID { return nil }); err == nil {
		t.Fatal("a missing read plex must fail the copy, not leave blocks out")
	}
}

func TestDynamicPlexesWithoutVolumeReadOnTheirOwn(t *testing.T) {
	d1, d2 := ldmDisk(1, dataOff, dataLen), ldmDisk(2, dataOff, dataLen)
	plan := planDynamic([]*Disk{d1, d2}, []dynVolume{mirrorVol(dataOff, dataOff)})
	readOwnPlex(plan, func(int) bool { return true })
	used, reuse, _ := plan[partKey{2, 3}].blocks(dataLen, testBS, func(int, uint64, uint64) bool { return true })
	n := 0
	for _, u := range used {
		if u {
			n++
		}
	}
	if len(reuse) != 0 || n != 64 {
		t.Fatalf("second plex reuses %d runs and reads %d blocks, want none and all 64", len(reuse), n)
	}
}

func TestDynamicVolumesInTheDiskList(t *testing.T) {
	d1 := ldmDisk(1, dataOff, dataLen)
	mirror := mirrorVol(dataOff, dataOff)
	mirror.Mounts, mirror.Label = []string{`D:\`}, "Date"
	striped := dynVolume{FS: "NTFS", Length: 8 << 20, Mounts: []string{`E:\`}, Extents: []diskExtent{
		{Disk: 3, Offset: 0, Length: 4 << 20}, {Disk: 1, Offset: dataOff + volLen, Length: 4 << 20}}}
	other := dynVolume{FS: "NTFS", Length: 1 << 20, Extents: []diskExtent{{Disk: 5, Offset: 0, Length: 1 << 20}}}
	got := hostedVolumes(1, d1.Partitions[2], []dynVolume{mirror, striped, other})
	if len(got) != 2 {
		t.Fatalf("volumes %+v", got)
	}
	if v := got[0]; v.Layout != "mirror" || !equalInts(v.Disks, []int{1, 2}) || v.Label != "Date" || v.Size != volLen {
		t.Fatalf("mirror shown as %+v", v)
	}
	if v := got[1]; v.Layout != "multi-disk" || !equalInts(v.Disks, []int{1, 3}) {
		t.Fatalf("striped volume shown as %+v", v)
	}
	extended := dynVolume{FS: "NTFS", Length: 6 << 20, Extents: []diskExtent{
		{Disk: 1, Offset: dataOff, Length: 2 << 20}, {Disk: 1, Offset: dataOff + 10<<20, Length: 4 << 20}}}
	if v := hostedVolumes(1, d1.Partitions[2], []dynVolume{extended}); len(v) != 1 || v[0].Layout != "simple" {
		t.Fatalf("a volume in two pieces on one disk shown as %+v", v)
	}
	if hostedVolumes(1, d1.Partitions[0], []dynVolume{mirror}) != nil {
		t.Fatal("only LDM data partitions hold volumes")
	}
}
