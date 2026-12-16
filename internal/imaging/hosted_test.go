package imaging

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// bootAt writes an NTFS boot sector for a volume of size bytes at off.
func bootAt(disk []byte, off int, size uint64) {
	sec := disk[off : off+512]
	copy(sec[3:11], "NTFS    ")
	binary.LittleEndian.PutUint16(sec[11:13], 512)
	binary.LittleEndian.PutUint64(sec[40:48], size/512-1)
	sec[510], sec[511] = 0x55, 0xAA
}

func TestFindBootSectorBySize(t *testing.T) {
	const mib = 1 << 20
	const size = 20 * mib
	part := make([]byte, 40*mib)
	room := uint64(len(part)) - size
	// A boot sector of another size near the start is not the volume.
	bootAt(part, 0, 7*mib)
	// The volume, not on a MiB boundary, near the end of the room.
	want := 18*mib + 3*512
	bootAt(part, want, size)
	got, err := findBootSector(bytes.NewReader(part), room, size)
	if err != nil || got != uint64(want) {
		t.Fatalf("found %d, %v; want %d", got, err, want)
	}
	// Nothing of that size: an error, never a guess.
	if _, err := findBootSector(bytes.NewReader(part), room, 30*mib); err == nil {
		t.Fatal("found a volume of a size no boot sector has")
	}
	// A boot sector past the room (the volume would not fit) is not taken.
	other := make([]byte, 40*mib)
	bootAt(other, 25*mib, size)
	if _, err := findBootSector(bytes.NewReader(other), room, size); err == nil {
		t.Fatal("took a boot sector where the volume does not fit")
	}
}
