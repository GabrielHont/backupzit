package imaging

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// ntfsImageWithScatteredFile makes an NTFS volume whose a.bin lies in two pieces: written small,
// then rewritten larger after b.bin took the space behind it.
func ntfsImageWithScatteredFile(t *testing.T) (img []byte, a []byte) {
	t.Helper()
	mkntfs, err1 := exec.LookPath("mkntfs")
	ntfscp, err2 := exec.LookPath("ntfscp")
	if err1 != nil || err2 != nil {
		t.Skip("mkntfs and ntfscp (ntfs-3g) are not installed")
	}
	dir := t.TempDir()
	vol := filepath.Join(dir, "v.ntfs")
	if err := os.WriteFile(vol, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(vol, 16<<20); err != nil {
		t.Fatal(err)
	}
	run := func(name string, args ...string) {
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil { // #nosec G204 -- test tools
			t.Fatalf("%s %v: %v %s", name, args, err, out)
		}
	}
	run(mkntfs, "-F", "-Q", "-q", "-c", "4096", vol)
	write := func(name string, n int, seed byte) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i*7) ^ seed ^ byte(i>>11)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
		return b
	}
	write("a1", 64<<10, 1)
	write("b", 1<<20, 2)
	a = write("a2", 3<<20, 3)
	run(ntfscp, vol, filepath.Join(dir, "a1"), "a.bin")
	run(ntfscp, vol, filepath.Join(dir, "b"), "b.bin")
	run(ntfscp, "-f", vol, filepath.Join(dir, "a2"), "a.bin")
	img, err := os.ReadFile(vol) // #nosec G304 -- the test's own image
	if err != nil {
		t.Fatal(err)
	}
	return img, a
}

// Unirea fork: a file in several pieces is read ahead by its own pieces, many blocks at once, and
// reads back exactly.
func TestReadEntryAheadScattered(t *testing.T) {
	img, want := ntfsImageWithScatteredFile(t)
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	const bs = 64 << 10
	blocks := (len(img) + bs - 1) / bs
	ids := make([]repo.ID, blocks)
	for i := range blocks {
		chunk := img[i*bs : min((i+1)*bs, len(img))]
		if bytes.Count(chunk, []byte{0}) == len(chunk) {
			continue // unused: reads as zeros
		}
		if ids[i], _, err = r.SaveBlob(ctx, repo.DataBlob, chunk); err != nil {
			t.Fatal(err)
		}
	}
	maps, err := r.SaveBlockMap(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	r.Close()

	slow := &slowStore{Backend: be, delay: 20 * time.Millisecond, failOne: map[int64]bool{}}
	r2, err := repo.Open(ctx, slow)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	p := &repo.PartitionImage{Number: 1, Length: uint64(len(img)), Included: true, FileSystem: "NTFS", BlockSize: bs, Blocks: uint64(blocks), Maps: maps}
	pr, err := NewPartitionReader(ctx, r2, p)
	if err != nil {
		t.Fatal(err)
	}
	v, err := OpenNTFS(pr)
	if err != nil {
		t.Fatal(err)
	}
	v.pr = pr
	defer v.Close()
	v.SetReadAhead(16)

	e, err := v.Stat(`\a.bin`)
	if err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	mft, _ := v.ctx.GetMFT(e.MFT)
	runs := fileRuns(v.ctx, mft)
	v.mu.Unlock()
	if len(runs) < 2 || runs[0].file != 0 || runs[1].file != runs[0].length || runs[1].disk == runs[0].disk+runs[0].length {
		t.Fatalf("a.bin is not in pieces: %+v", runs)
	}

	slow.most.Store(0)
	calls := slow.calls.Load()
	start := time.Now()
	rd, err := v.ReadEntry(e)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rd.(*aheadFile); !ok {
		t.Fatalf("reader %T without read-ahead", rd)
	}
	got, err := io.ReadAll(rd)
	took := time.Since(start)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("a.bin read back %d bytes, %v", len(got), err)
	}
	loads := slow.calls.Load() - calls
	// 3 MiB = 48 blocks of 64 KiB: one by one they would take ~1 s.
	if slow.most.Load() < 6 || took > time.Duration(loads)*20*time.Millisecond/3 {
		t.Errorf("scattered file: at most %d loads at once, %d loads in %s", slow.most.Load(), loads, took)
	}

	// Without read-ahead, the same bytes, by the plain reader.
	pr.SetReadAhead(0)
	rd2, err := v.ReadEntry(e)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rd2.(*aheadFile); ok {
		t.Error("read-ahead off, but the file reader still reads ahead")
	}
	if got, err := io.ReadAll(rd2); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("plain read: %d %v", len(got), err)
	}
}

// The window counts different blocks: a file in many small pieces, each in another block, never
// has more blocks loading than the window; pieces sharing a block count once; holes and the part
// before pos are skipped.
func TestAheadFileWindowByBlocks(t *testing.T) {
	pr := &PartitionReader{p: &repo.PartitionImage{BlockSize: 1 << 20}, ahead: 16}
	visited := func(f *aheadFile) []uint64 {
		var out []uint64
		f.next(func(b uint64) bool { out = append(out, b); return true })
		return out
	}
	var runs []diskRun
	for i := int64(0); i < 1000; i++ {
		runs = append(runs, diskRun{file: i * 4096, disk: (i * 3) << 20, length: 4096}) // a block each
	}
	f := &aheadFile{pr: pr, runs: runs, size: 1000 * 4096}
	if got := visited(f); len(got) != 16 || got[0] != 0 || got[1] != 3 || got[15] != 45 {
		t.Errorf("scattered pieces: %v", got)
	}
	f.pos = 10*4096 + 100 // in the 11th piece
	if got := visited(f); len(got) != 16 || got[0] != 30 {
		t.Errorf("from the middle: %v", got)
	}
	f.runs, f.pos = nil, 0
	for i := int64(0); i < 1000; i++ {
		f.runs = append(f.runs, diskRun{file: i * 4096, disk: i * 8192, length: 4096}) // 128 pieces per block
	}
	if got := visited(f); len(got) != 8 {
		t.Errorf("1000 pieces in 8 blocks: %v", got)
	}
	f.runs = []diskRun{{0, -1, 5 << 20}, {5 << 20, 7 << 20, 2 << 20}}
	f.size = 7 << 20
	if got := visited(f); len(got) != 2 || got[0] != 7 || got[1] != 8 {
		t.Errorf("after a hole: %v", got)
	}
	// Pieces alternating between two places (2 MiB each: blocks 100–101 and 105–106) count as four.
	f.runs, f.size = nil, 1000*4096
	for i := int64(0); i < 1000; i++ {
		f.runs = append(f.runs, diskRun{file: i * 4096, disk: (100+5*(i%2))<<20 + (i/2)*4096, length: 4096})
	}
	if got := visited(f); len(got) != 4 || got[0] != 100 || got[1] != 105 {
		t.Errorf("alternating pieces: %v", got)
	}
	// Stops when told there is no room.
	n := 0
	f.next(func(uint64) bool { n++; return false })
	if n != 1 {
		t.Errorf("visited %d after a refusal", n)
	}
}
