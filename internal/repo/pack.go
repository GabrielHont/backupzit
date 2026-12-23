package repo

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
)

// Pack file layout:
//
//	blob_0 | blob_1 | ... | blob_n | header (JSON) | header length (uint32 LE)
//
// Each blob is stored either raw or zstd-compressed. The header lists every
// blob with its offset, so a pack can be fully understood without the index;
// the index is only an accelerator and can be rebuilt from pack headers.
// The pack's name is the SHA-256 of its whole content.

// PackedBlob describes one blob inside a pack.
type PackedBlob struct {
	Type   BlobType `json:"t"`
	ID     ID       `json:"id"`
	Offset uint32   `json:"o"`
	Length uint32   `json:"l"`           // stored length
	Raw    uint32   `json:"u,omitempty"` // uncompressed length; 0 = stored raw
}

const packTrailerLen = 4

// maxPackHeader bounds header reads from corrupt/hostile packs.
const maxPackHeader = 64 << 20

// maxBlobRaw bounds the decompressed size of one blob. Data blobs are at
// most 8 MiB (chunker) and disk blocks 1 MiB; trees of very large folders
// and block maps are the biggest blobs.
const maxBlobRaw = 1 << 30

type packBuilder struct {
	buf   []byte
	blobs []PackedBlob
	sums  []uint32 // of each blob as it was checked, see finish
}

func (p *packBuilder) add(t BlobType, id ID, stored []byte, rawLen int) {
	p.blobs = append(p.blobs, PackedBlob{
		Type:   t,
		ID:     id,
		Offset: uint32(len(p.buf)),  // #nosec G115 -- a pack holds a few hundred MiB at most, far below 4 GiB
		Length: uint32(len(stored)), // #nosec G115 -- a pack holds a few hundred MiB at most, far below 4 GiB
		Raw:    uint32(rawLen),      // #nosec G115 -- a pack holds a few hundred MiB at most, far below 4 GiB
	})
	p.sums = append(p.sums, crc32.Checksum(stored, castagnoli))
	p.buf = append(p.buf, stored...)
}

func (p *packBuilder) size() int { return len(p.buf) }

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// finish appends the (sealed) header and returns the complete pack and its
// ID. The blobs waited in memory until the pack was full: one that changed
// there would get a valid pack ID, so they are checked first (Unirea fork).
func (p *packBuilder) finish(seal func([]byte) []byte) ([]byte, ID, []PackedBlob, error) {
	for i, b := range p.blobs {
		if crc32.Checksum(p.buf[b.Offset:b.Offset+b.Length], castagnoli) != p.sums[i] {
			return nil, ID{}, nil, ErrMemory
		}
	}
	hdr, err := json.Marshal(p.blobs)
	if err != nil {
		return nil, ID{}, nil, err
	}
	hdr = seal(hdr)
	out := append(p.buf, hdr...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(hdr))) // #nosec G115 -- a pack holds a few hundred MiB at most, far below 4 GiB
	return out, Hash(out), p.blobs, nil
}

func parsePackHeader(hdr []byte) ([]PackedBlob, error) {
	var blobs []PackedBlob
	if err := json.Unmarshal(hdr, &blobs); err != nil {
		return nil, fmt.Errorf("pack header: %w", err)
	}
	return blobs, nil
}

func packName(id ID) string {
	s := id.String()
	return "data/" + s[:2] + "/" + s
}
