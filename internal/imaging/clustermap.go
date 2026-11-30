package imaging

// clusterMap is the NTFS cluster bitmap of a volume (Unirea fork, 30
// November 2026): one bit per cluster, set when the cluster is in use.
// Clusters past the end of the map (NTFS keeps its backup boot sector there)
// count as used.
type clusterMap struct {
	bits     []byte
	clusters uint64 // clusters in the map
	size     uint64 // bytes per cluster
	// zeroed clusters are in use but stored as zeros (the head of the
	// hibernation file: see blank).
	zeroed []extent
}

type extent struct{ lcn, n uint64 }

func newClusterMap(clusters, size uint64) *clusterMap {
	return &clusterMap{bits: make([]byte, (clusters+7)/8), clusters: clusters, size: size}
}

func (m *clusterMap) inUse(c uint64) bool {
	return c >= m.clusters || m.bits[c/8]&(1<<(c%8)) != 0
}

func (m *clusterMap) set(c uint64) {
	if c < m.clusters {
		m.bits[c/8] |= 1 << (c % 8)
	}
}

// free marks n clusters from c as not in use, so they are neither read nor
// stored (the contents of the page file, for example).
func (m *clusterMap) free(c, n uint64) {
	for end := min(c+n, m.clusters); c < end; c++ {
		m.bits[c/8] &^= 1 << (c % 8)
	}
}

// blank keeps n clusters from c in use but stores them as zeros. A block
// left out of the image is not written at restore, so what the disk had
// there stays; for the head of the hibernation file that could be a stale
// hibernated Windows, which must never be resumed onto the restored disk.
func (m *clusterMap) blank(c, n uint64) {
	for i := c; i < min(c+n, m.clusters); i++ {
		m.set(i)
	}
	m.zeroed = append(m.zeroed, extent{c, n})
}

// usedBlocks says which blocks of a partition of length bytes hold a cluster
// in use, and how many bytes the others (never read) add up to.
func (m *clusterMap) usedBlocks(length, blockSize uint64) ([]bool, uint64) {
	blocks := (length + blockSize - 1) / blockSize
	used := make([]bool, blocks)
	perBlock := blockSize / m.size
	var skipped uint64
	for b := range blocks {
		first := b * perBlock
		for c := first; c < first+perBlock; c++ {
			if c >= m.clusters {
				used[b] = true
				break
			}
			if c%8 == 0 && c+8 <= first+perBlock && c+8 <= m.clusters && m.bits[c/8] == 0 {
				c += 7 // a whole free byte
				continue
			}
			if m.inUse(c) {
				used[b] = true
				break
			}
		}
		if !used[b] {
			skipped += min(blockSize, length-b*blockSize)
		}
	}
	return used, skipped
}

// zeroFree clears the bytes of free clusters in buf, read at offset off of
// the volume. What is left in free space (deleted files) is never needed for
// a restore; zeros compress to nothing and keep the blocks the same from one
// copy to the next.
func (m *clusterMap) zeroFree(buf []byte, off uint64) {
	for i := uint64(0); i < uint64(len(buf)); {
		c := (off + i) / m.size
		end := min((c+1)*m.size-off, uint64(len(buf)))
		if !m.inUse(c) {
			clear(buf[i:end])
		}
		i = end
	}
	last := off + uint64(len(buf))
	for _, z := range m.zeroed {
		from, to := max(z.lcn*m.size, off), min((z.lcn+z.n)*m.size, last)
		if from < to {
			clear(buf[from-off : to-off])
		}
	}
}
