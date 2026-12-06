package imaging

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"io"
	"math/rand"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// slowStore answers every ranged read after a delay, like S3 far away, counts how many run at
// once, and fails the reads it is told to fail once.
type slowStore struct {
	backend.Backend
	delay   time.Duration
	now     atomic.Int32
	most    atomic.Int32
	calls   atomic.Int32
	mu      sync.Mutex
	failOne map[int64]bool // offsets in a pack that fail on their first read
}

func (s *slowStore) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	s.calls.Add(1)
	cur := s.now.Add(1)
	defer s.now.Add(-1)
	for {
		m := s.most.Load()
		if cur <= m || s.most.CompareAndSwap(m, cur) {
			break
		}
	}
	time.Sleep(s.delay)
	s.mu.Lock()
	fail := s.failOne[off]
	delete(s.failOne, off)
	s.mu.Unlock()
	if fail {
		return nil, errors.New("connection reset")
	}
	return s.Backend.LoadRange(ctx, name, off, n)
}

// Unirea fork: a forward read loads the next blocks in parallel; jumps and failed loads still read
// the right bytes.
func TestPartitionReaderReadAhead(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	const bs = 4096
	const blocks = 48
	want := make([]byte, blocks*bs)
	rand.New(rand.NewSource(5)).Read(want)
	ids := make([]repo.ID, blocks)
	for i := range blocks {
		if i == 20 { // unused
			clear(want[i*bs : (i+1)*bs])
			continue
		}
		if ids[i], _, err = r.SaveBlob(ctx, repo.DataBlob, want[i*bs:(i+1)*bs]); err != nil {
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
	p := &repo.PartitionImage{Number: 1, Length: blocks * bs, Included: true, BlockSize: bs, Blocks: blocks, Maps: maps}
	pr, err := NewPartitionReader(ctx, r2, p)
	if err != nil {
		t.Fatal(err)
	}
	pr.SetReadAhead(8)
	// One block's first read fails: the read-ahead drops it and the forward read loads it again.
	loc, _ := r2.Index().Lookup(repo.BlobHandle{Type: repo.DataBlob, ID: ids[12]})
	slow.mu.Lock()
	slow.failOne[int64(loc.Offset)] = true
	slow.mu.Unlock()

	slow.most.Store(0)
	start := time.Now()
	// Forward, as a download reads. If the failing block was not loaded ahead, the read that needs
	// it gets the error; read again, it loads (a failure is never kept).
	got := make([]byte, 0, blocks*bs)
	buf := make([]byte, bs)
	failures := 0
	for off := int64(0); off < blocks*bs; {
		n, err := pr.ReadAt(buf, off)
		if err != nil && err != io.EOF {
			if failures++; failures > 1 {
				t.Fatal(err)
			}
			continue
		}
		got = append(got, buf[:n]...)
		off += int64(n)
	}
	took := time.Since(start)
	if !bytes.Equal(got, want) {
		t.Fatal("forward read differs")
	}
	// One by one it would take blocks × delay (~0.9 s); in parallel a fraction of it.
	if slow.most.Load() < 4 || took > blocks*20*time.Millisecond/2 {
		t.Errorf("forward read: at most %d loads at once, %s", slow.most.Load(), took)
	}

	// Jumps around still read exactly, with the read-ahead on.
	rng := rand.New(rand.NewSource(11))
	for range 200 {
		off := rng.Int63n(blocks * bs)
		buf := make([]byte, rng.Intn(3*bs)+1)
		n, err := pr.ReadAt(buf, off)
		if (err != nil && err != io.EOF) || !bytes.Equal(buf[:n], want[off:off+int64(n)]) {
			t.Fatalf("ReadAt(%d, %d): %d %v", len(buf), off, n, err)
		}
	}

	// Without read-ahead (the default for other readers), one load at a time.
	pr2, err := NewPartitionReader(ctx, r2, p)
	if err != nil {
		t.Fatal(err)
	}
	slow.most.Store(0)
	if got, err := io.ReadAll(io.NewSectionReader(pr2, 0, 8*bs)); err != nil || !bytes.Equal(got, want[:8*bs]) {
		t.Fatalf("plain read: %v", err)
	}
	if slow.most.Load() != 1 {
		t.Errorf("plain read: %d loads at once", slow.most.Load())
	}

	// Close waits for the loads still running and starts no more, so the repository can close.
	pr3, err := NewPartitionReader(ctx, r2, p)
	if err != nil {
		t.Fatal(err)
	}
	pr3.SetReadAhead(8)
	_, _ = pr3.ReadAt(buf, 0)
	_, _ = pr3.ReadAt(buf, bs) // forward: the read-ahead starts
	pr3.Close()
	pr.Close()
	pr2.Close()
	pr3.mu.Lock()
	running := len(pr3.loading)
	pr3.mu.Unlock()
	if running != 0 {
		t.Errorf("%d loads still running after Close", running)
	}
	calls := slow.calls.Load()
	_, _ = pr3.ReadAt(buf, 2*bs)
	_, _ = pr3.ReadAt(buf, 3*bs)
	if extra := slow.calls.Load() - calls; extra > 2 {
		t.Errorf("read-ahead after Close: %d loads for 2 reads", extra)
	}
	if err := r2.Close(); err != nil {
		t.Fatal(err)
	}
}

// The read-ahead of one reader stays within its window, and all readers together within the
// shared slots.
func TestReadAheadBounded(t *testing.T) {
	pr := &PartitionReader{ids: make([]repo.ID, 1000), cache: map[uint64]*list.Element{}, lru: list.New(), max: 64, loading: map[uint64]*pendingBlock{}}
	pr.SetReadAhead(16)
	pr.mu.Lock()
	for i := range 100 {
		pr.ahead0 = 16 // a window already running
		if pr.fetch(uint64(i), true) != nil {
			t.Fatal("read-ahead past the window")
		}
	}
	pr.ahead0 = 0
	pr.mu.Unlock()
	full := len(aheadSlots)
	for range cap(aheadSlots) - full {
		aheadSlots <- struct{}{}
	}
	pr.mu.Lock()
	if pr.fetch(5, true) != nil {
		t.Error("read-ahead with no shared slot free")
	}
	pr.mu.Unlock()
	for range cap(aheadSlots) - full {
		<-aheadSlots
	}
}
