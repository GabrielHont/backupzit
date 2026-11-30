package imaging

import (
	"bytes"
	"testing"
)

func TestClusterMap(t *testing.T) {
	const cs, bs = 4096, 8 * 4096 // 8 clusters per block
	// 5 blocks of map and half a block past it (the backup boot sector).
	m := newClusterMap(40, cs)
	length := uint64(40*cs + bs/2)
	m.set(3)  // block 0
	m.set(17) // block 2
	for c := uint64(24); c < 32; c++ {
		m.set(c) // block 3, all of it: the page file
	}
	m.free(24, 8)
	m.set(33)      // block 4
	m.blank(34, 2) // block 4 too: in use, stored as zeros
	used, skipped := m.usedBlocks(length, bs)
	want := []bool{true, false, true, false, true, true}
	for i := range want {
		if used[i] != want[i] {
			t.Fatalf("used %v, want %v", used, want)
		}
	}
	if skipped != 2*bs {
		t.Errorf("skipped %d, want %d", skipped, 2*bs)
	}

	// In block 4 only cluster 33 keeps its data; 34 and 35 are zeroed (blank),
	// the free ones too.
	buf := bytes.Repeat([]byte{0xAB}, bs)
	m.zeroFree(buf, 4*bs)
	for c := range 8 {
		part := buf[c*cs : (c+1)*cs]
		keep := c == 1 // cluster 33
		if keep != (part[0] == 0xAB) || !bytes.Equal(part, bytes.Repeat(part[:1], cs)) {
			t.Fatalf("cluster %d of block 4: keep=%v, got %x", 32+c, keep, part[0])
		}
	}
	// Past the map nothing is zeroed.
	tail := bytes.Repeat([]byte{0xCD}, bs/2)
	m.zeroFree(tail, 40*cs)
	if !bytes.Equal(tail, bytes.Repeat([]byte{0xCD}, bs/2)) {
		t.Fatal("backup boot sector zeroed")
	}
	// A read that starts in the middle of a cluster.
	mid := bytes.Repeat([]byte{0xEE}, cs)
	m.zeroFree(mid, 3*cs+cs/2) // half of cluster 3 (used), half of 4 (free)
	if mid[0] != 0xEE || mid[cs-1] != 0 {
		t.Fatalf("mid-cluster read: %x .. %x", mid[0], mid[cs-1])
	}
}

// A map with a free byte at its very end: the clusters past the map still
// count as used.
func TestClusterMapEnd(t *testing.T) {
	m := newClusterMap(12, 4096)
	used, skipped := m.usedBlocks(16*4096, 16*4096)
	if !used[0] || skipped != 0 {
		t.Fatalf("used %v skipped %d", used, skipped)
	}
}
