package imaging

import (
	"encoding/binary"
	"fmt"
	"strings"
	"unicode/utf16"
)

// Unreadable sectors (Unirea fork, 30 November 2026). A sector the disk can
// no longer read used to stop the whole image backup, hours into it, so a
// failing disk, the one that most needs a copy, never got one. Now a block
// that fails with a media error is read again piece by piece; the pieces
// that still fail are stored as zeros and listed in the run's warnings, and
// the copy goes on. Only past badLimit of them does it stop: a disk in that
// state needs a person, not a nightly run that takes days.

const (
	salvagePiece = 4096
	badLimit     = 16384 // pieces, 64 MiB
)

// salvager reads blocks for one partition. It is used by the single reader of
// saveBlocks only, so it needs no lock.
type salvager struct {
	read  func(buf []byte, off int64) error
	isBad func(error) bool // a media error (bad sector), not a broken handle
	bad   []badRange       // merged, in order
	count int              // unreadable pieces
	first error
}

type badRange struct{ off, n uint64 }

func (s *salvager) readAt(buf []byte, off int64) error {
	err := s.read(buf, off)
	if err == nil || !s.isBad(err) {
		return err
	}
	for i := 0; i < len(buf); i += salvagePiece {
		piece := buf[i:min(i+salvagePiece, len(buf))]
		perr := s.read(piece, off+int64(i))
		if perr == nil {
			continue
		}
		if !s.isBad(perr) {
			return perr
		}
		if s.first == nil {
			s.first = perr
		}
		clear(piece)
		s.count++
		at := uint64(off) + uint64(i) // #nosec G115 -- offsets in a partition, never negative
		if k := len(s.bad) - 1; k >= 0 && s.bad[k].off+s.bad[k].n == at {
			s.bad[k].n += uint64(len(piece))
		} else {
			s.bad = append(s.bad, badRange{at, uint64(len(piece))})
		}
		if s.count > badLimit {
			return fmt.Errorf("more than %d MiB of the disk cannot be read (%w); the disk is failing and must be replaced",
				badLimit*salvagePiece>>20, perr)
		}
	}
	return nil
}

// badClusterNames caps how many damaged clusters are looked up by name.
const badClusterNames = 64

// clusters lists the clusters of the unreadable areas (every one, not only
// the first of each area: neighbours can belong to different files), at
// most badClusterNames of them.
func (s *salvager) clusters(size uint64) []uint64 {
	var out []uint64
	for _, r := range s.bad {
		for c := r.off / size; c <= (r.off+r.n-1)/size; c++ {
			if len(out) == badClusterNames {
				return out
			}
			if len(out) == 0 || out[len(out)-1] != c {
				out = append(out, c)
			}
		}
	}
	return out
}

func (s *salvager) badBytes() uint64 {
	var n uint64
	for _, r := range s.bad {
		n += r.n
	}
	return n
}

// report describes the unreadable areas for the run's warnings, with the
// files they belong to when known.
func (s *salvager) report(files []string) string {
	if len(s.bad) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s unreadable (bad sectors), stored as zeros, in %d places", sizeText(s.badBytes()), len(s.bad))
	for i, r := range s.bad {
		if i == 5 {
			fmt.Fprintf(&b, " and %d more", len(s.bad)-5)
			break
		}
		sep := ", "
		if i == 0 {
			sep = ": "
		}
		fmt.Fprintf(&b, "%sat byte %d (%s)", sep, r.off, sizeText(r.n))
	}
	if len(files) > 0 {
		b.WriteString("; damaged files: " + strings.Join(files, ", "))
	}
	if s.first != nil {
		fmt.Fprintf(&b, "; first error: %v. The disk should be checked", s.first)
	}
	return b.String()
}

func sizeText(n uint64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

// parseStreamEntries reads LOOKUP_STREAM_FROM_CLUSTER_OUTPUT: a header
// (offset of the first entry, number of entries) and entries chained by
// OffsetToNext, each with a file name from byte 24, ending with a zero.
func parseStreamEntries(out []byte) []string {
	if len(out) < 12 {
		return nil
	}
	seen := map[string]bool{}
	var names []string
	off := int(binary.LittleEndian.Uint32(out[0:4]))
	matches := binary.LittleEndian.Uint32(out[4:8])
	for i := uint32(0); i < matches && off > 0 && off+24 <= len(out); i++ {
		e := out[off:]
		next := int(binary.LittleEndian.Uint32(e[0:4]))
		end := len(e)
		if next > 0 && next < end {
			end = next
		}
		var u []uint16
		for j := 24; j+1 < end; j += 2 {
			c := binary.LittleEndian.Uint16(e[j:])
			if c == 0 {
				break
			}
			u = append(u, c)
		}
		name := strings.TrimSuffix(string(utf16.Decode(u)), ":$DATA")
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
		if next == 0 {
			break
		}
		off += next
	}
	return names
}
