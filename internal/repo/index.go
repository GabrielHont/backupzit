package repo

import (
	"encoding/json"
	"sync"
)

// Location says where a blob is stored.
type Location struct {
	Pack   ID
	Offset uint32
	Length uint32
	Raw    uint32
}

// indexFile is the on-disk format of index/<id>.
type indexFile struct {
	Packs []indexPack `json:"packs"`
}

type indexPack struct {
	ID    ID           `json:"id"`
	Blobs []PackedBlob `json:"blobs"`
}

// Index maps blobs to their location. It is safe for concurrent use.
type Index struct {
	mu    sync.RWMutex
	blobs map[BlobHandle]Location
	packs map[ID]struct{}
	// dups are copies of blobs found in another pack first (two backups at
	// the same time store the same data): never read, but they take space,
	// so prune has to count them as unused (Unirea fork).
	dups map[ID][]PackedBlob
}

func newIndex() *Index {
	return &Index{blobs: map[BlobHandle]Location{}, packs: map[ID]struct{}{}, dups: map[ID][]PackedBlob{}}
}

// replace takes over the contents of y, which is not used any more.
func (x *Index) replace(y *Index) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.blobs, x.packs, x.dups = y.blobs, y.packs, y.dups
}

func (x *Index) addPack(pack ID, blobs []PackedBlob) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.packs[pack] = struct{}{}
	for _, b := range blobs {
		h := BlobHandle{Type: b.Type, ID: b.ID}
		if l, ok := x.blobs[h]; ok {
			if l.Pack != pack { // a copy in another pack; the first one wins
				x.dups[pack] = append(x.dups[pack], b)
			}
			continue
		}
		x.blobs[h] = Location{Pack: pack, Offset: b.Offset, Length: b.Length, Raw: b.Raw}
	}
}

// forget drops the copies of blobs for which bad says so, given their pack and
// where they end in it, using the copies other packs have, and returns how
// many packs lost something.
func (x *Index) forget(bad func(p ID, t BlobType, end int64) bool) int {
	x.mu.Lock()
	defer x.mu.Unlock()
	hit := map[ID]struct{}{}
	for p := range x.packs {
		if bad(p, DataBlob, 0) { // the whole pack
			hit[p] = struct{}{}
			delete(x.packs, p)
			delete(x.dups, p)
		}
	}
	lost := map[BlobHandle]struct{}{}
	for h, l := range x.blobs {
		if bad(l.Pack, h.Type, int64(l.Offset)+int64(l.Length)) {
			hit[l.Pack] = struct{}{}
			lost[h] = struct{}{}
			delete(x.blobs, h)
		}
	}
	if len(hit) == 0 && len(x.dups) == 0 {
		return 0
	}
	for p, dups := range x.dups {
		var left []PackedBlob
		for _, b := range dups {
			if bad(p, b.Type, int64(b.Offset)+int64(b.Length)) {
				hit[p] = struct{}{}
				continue
			}
			h := BlobHandle{Type: b.Type, ID: b.ID}
			if _, ok := lost[h]; !ok {
				left = append(left, b)
				continue
			}
			delete(lost, h)
			x.blobs[h] = Location{Pack: p, Offset: b.Offset, Length: b.Length, Raw: b.Raw}
		}
		x.dups[p] = left
	}
	return len(hit)
}

// use makes the copy in pack q the one that is read. The damaged one used
// until now is no longer listed.
func (x *Index) use(h BlobHandle, q ID, b PackedBlob) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.blobs[h] = Location{Pack: q, Offset: b.Offset, Length: b.Length, Raw: b.Raw}
	left := x.dups[q][:0:0]
	for _, d := range x.dups[q] {
		if d.Type != b.Type || d.ID != b.ID {
			left = append(left, d)
		}
	}
	x.dups[q] = left
}

// copies returns the other places blob h is stored in.
func (x *Index) copies(h BlobHandle) []Location {
	x.mu.RLock()
	defer x.mu.RUnlock()
	var out []Location
	for p, dups := range x.dups {
		for _, b := range dups {
			if b.Type == h.Type && b.ID == h.ID {
				out = append(out, Location{Pack: p, Offset: b.Offset, Length: b.Length, Raw: b.Raw})
			}
		}
	}
	return out
}

// eachDup calls fn for the copies that are never read, pack by pack.
func (x *Index) eachDup(fn func(pack ID, blobs []PackedBlob)) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	for p, b := range x.dups {
		fn(p, b)
	}
}

// Lookup returns the location of a blob.
func (x *Index) Lookup(h BlobHandle) (Location, bool) {
	x.mu.RLock()
	defer x.mu.RUnlock()
	l, ok := x.blobs[h]
	return l, ok
}

// Has reports whether a blob is indexed.
func (x *Index) Has(h BlobHandle) bool {
	_, ok := x.Lookup(h)
	return ok
}

// Len returns the number of indexed blobs.
func (x *Index) Len() int {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return len(x.blobs)
}

// StoredBytes is the size of the indexed data as stored (compressed and
// encrypted), i.e. roughly the space the repository takes on the storage.
func (x *Index) StoredBytes() uint64 {
	x.mu.RLock()
	defer x.mu.RUnlock()
	var n uint64
	for _, l := range x.blobs {
		n += uint64(l.Length)
	}
	return n
}

// Packs returns the set of packs referenced by the index.
func (x *Index) Packs() map[ID]struct{} {
	x.mu.RLock()
	defer x.mu.RUnlock()
	out := make(map[ID]struct{}, len(x.packs))
	for k := range x.packs {
		out[k] = struct{}{}
	}
	return out
}

func encodeIndexFile(packs []indexPack) ([]byte, error) {
	return json.Marshal(indexFile{Packs: packs})
}

func decodeIndexFile(b []byte) (indexFile, error) {
	var f indexFile
	err := json.Unmarshal(b, &f)
	return f, err
}
