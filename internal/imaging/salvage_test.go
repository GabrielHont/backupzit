package imaging

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"unicode/utf16"
)

var errBad = errors.New("data error (cyclic redundancy check)")

func TestSalvage(t *testing.T) {
	disk := bytes.Repeat([]byte{7}, 1<<20)
	bad := map[int64]bool{5 * salvagePiece: true, 6 * salvagePiece: true, 100 * salvagePiece: true}
	reads := 0
	s := &salvager{
		read: func(buf []byte, off int64) error {
			reads++
			for o := off; o < off+int64(len(buf)); o += salvagePiece {
				if bad[o/salvagePiece*salvagePiece] {
					return errBad
				}
			}
			copy(buf, disk[off:])
			return nil
		},
		isBad: func(err error) bool { return errors.Is(err, errBad) },
	}
	buf := make([]byte, 1<<20)
	if err := s.readAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if reads != 1+256 {
		t.Errorf("%d reads, want one and then 256 pieces", reads)
	}
	for i := 0; i < len(buf); i += salvagePiece {
		want := byte(7)
		if bad[int64(i)] {
			want = 0
		}
		if buf[i] != want || buf[i+salvagePiece-1] != want {
			t.Fatalf("piece at %d: %d, want %d", i, buf[i], want)
		}
	}
	if len(s.bad) != 2 || s.bad[0] != (badRange{5 * salvagePiece, 2 * salvagePiece}) || s.count != 3 {
		t.Fatalf("bad ranges %v, count %d", s.bad, s.count)
	}
	r := s.report([]string{`\Users\ana\Documente\factura.pdf`})
	for _, w := range []string{"12 KiB unreadable", "in 2 places", "at byte 20480 (8 KiB)", "factura.pdf", "cyclic redundancy"} {
		if !strings.Contains(r, w) {
			t.Errorf("report %q lacks %q", r, w)
		}
	}

	// Other errors still stop the copy.
	other := errors.New("the handle is invalid")
	s2 := &salvager{read: func([]byte, int64) error { return other }, isBad: s.isBad}
	if err := s2.readAt(buf, 0); !errors.Is(err, other) {
		t.Fatalf("got %v", err)
	}

	// A disk that cannot be read at all stops past the limit.
	s3 := &salvager{read: func([]byte, int64) error { return errBad }, isBad: s.isBad}
	var err error
	for off := int64(0); err == nil; off += 1 << 20 {
		err = s3.readAt(buf, off)
	}
	if !errors.Is(err, errBad) || s3.count != badLimit+1 || !strings.Contains(err.Error(), "failing") {
		t.Fatalf("got %v after %d pieces", err, s3.count)
	}
}

func TestParseStreamEntries(t *testing.T) {
	entry := func(name string, last bool) []byte {
		u := utf16.Encode([]rune(name + "\x00"))
		e := make([]byte, 24+2*len(u))
		for i, c := range u {
			binary.LittleEndian.PutUint16(e[24+2*i:], c)
		}
		if !last {
			binary.LittleEndian.PutUint32(e[0:4], uint32(len(e)))
		}
		return e
	}
	out := make([]byte, 16)
	binary.LittleEndian.PutUint32(out[0:4], 16)
	binary.LittleEndian.PutUint32(out[4:8], 3)
	out = append(out, entry(`\Users\ana\Desktop\bilanț.xlsx`, false)...)
	out = append(out, entry(`\Users\ana\Desktop\bilanț.xlsx:$DATA`, false)...)
	out = append(out, entry(`\$Mft`, true)...)
	got := parseStreamEntries(out)
	if len(got) != 2 || got[0] != `\Users\ana\Desktop\bilanț.xlsx` || got[1] != `\$Mft` {
		t.Fatalf("got %q", got)
	}
	if parseStreamEntries(out[:5]) != nil || parseStreamEntries(append(out[:16:16], 1, 2)) != nil {
		t.Fatal("short answers must give nothing")
	}
}

// Every cluster of an unreadable area is looked up, not only the first: two
// neighbouring clusters can belong to different files.
func TestSalvageClusters(t *testing.T) {
	s := &salvager{bad: []badRange{{8192, 3 * 4096}, {20480, 512}}}
	got := s.clusters(4096)
	want := []uint64{2, 3, 4, 5}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	many := &salvager{bad: []badRange{{0, 1 << 20}}}
	if n := len(many.clusters(4096)); n != badClusterNames {
		t.Fatalf("%d clusters, want the cap %d", n, badClusterNames)
	}
}
