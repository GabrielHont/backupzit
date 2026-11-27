package imaging

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// TestSaveBlocks: blocks are read in order, used ones stored in parallel at
// their place, skipped ones left null, progress adds up to the length.
func TestSaveBlocks(t *testing.T) {
	const bs = 64
	length := uint64(10*bs + 17) // last block is short
	disk := make([]byte, length)
	for i := range disk {
		disk[i] = byte(i * 7)
	}
	used := []bool{true, false, true, true, false, true, true, true, false, true, true}
	var lastOff int64 = -1
	read := func(buf []byte, off int64) error {
		if off <= lastOff {
			return fmt.Errorf("read out of order: %d after %d", off, lastOff)
		}
		lastOff = off
		copy(buf, disk[off:])
		return nil
	}
	var running, most atomic.Int32
	save := func(_ context.Context, data []byte) (repo.ID, error) {
		n := running.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		running.Add(-1)
		return repo.Hash(data), nil
	}
	var progress uint64
	ids, stored, err := saveBlocks(context.Background(), 4, length, bs, used, read, save, func(n uint64) { progress += n })
	if err != nil {
		t.Fatal(err)
	}
	if progress != length {
		t.Errorf("progress %d, want %d", progress, length)
	}
	var want uint64
	for i, u := range used {
		end := min(uint64(i+1)*bs, length)
		block := disk[uint64(i)*bs : end]
		if !u {
			if !ids[i].IsNull() {
				t.Errorf("skipped block %d stored", i)
			}
			continue
		}
		want += uint64(len(block))
		if ids[i] != repo.Hash(block) {
			t.Errorf("block %d: wrong data stored", i)
		}
	}
	if stored != want {
		t.Errorf("stored %d, want %d", stored, want)
	}
	if most.Load() < 2 {
		t.Errorf("blocks were not stored in parallel (at most %d at once)", most.Load())
	}

	// All blocks, no bitmap.
	ids, stored, err = saveBlocks(context.Background(), 3, length, bs, nil, func(buf []byte, off int64) error {
		copy(buf, disk[off:])
		return nil
	}, save, nil)
	if err != nil || stored != length || len(ids) != 11 || ids[1].IsNull() {
		t.Fatalf("all blocks: stored %d of %d, %d ids, %v", stored, length, len(ids), err)
	}
}

func TestSaveBlocksErrors(t *testing.T) {
	const bs = 16
	length := uint64(200 * bs)
	ok := func(buf []byte, off int64) error { return nil }
	boom := errors.New("storage refused")
	var saved atomic.Int32
	_, _, err := saveBlocks(context.Background(), 4, length, bs, nil, ok, func(_ context.Context, data []byte) (repo.ID, error) {
		if saved.Add(1) == 5 {
			return repo.ID{}, boom
		}
		return repo.Hash(data), nil
	}, nil)
	if !errors.Is(err, boom) {
		t.Fatalf("save error: got %v", err)
	}
	if saved.Load() > 5+2*4+4 {
		t.Errorf("went on after the error: %d blocks saved", saved.Load())
	}

	badRead := errors.New("bad sector")
	_, _, err = saveBlocks(context.Background(), 4, length, bs, nil, func(buf []byte, off int64) error {
		if off == 7*bs {
			return badRead
		}
		return nil
	}, func(_ context.Context, data []byte) (repo.ID, error) { return repo.Hash(data), nil }, nil)
	if !errors.Is(err, badRead) {
		t.Fatalf("read error: got %v", err)
	}

	// Stopped from outside: an error, never a partial list of blocks.
	ctx, cancel := context.WithCancel(context.Background())
	ids, _, err := saveBlocks(ctx, 2, length, bs, nil, func(buf []byte, off int64) error {
		if off == 3*bs {
			cancel()
		}
		return nil
	}, func(_ context.Context, data []byte) (repo.ID, error) { return repo.Hash(data), nil }, nil)
	if !errors.Is(err, context.Canceled) || ids != nil {
		t.Fatalf("cancelled: got %v with %d ids", err, len(ids))
	}
}
