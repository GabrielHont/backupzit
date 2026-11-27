package imaging

import (
	"context"
	"runtime"
	"sync"

	"github.com/max-zit/backupzit/internal/repo"
)

// imageWorkers is how many blocks of a partition are compressed, encrypted
// and stored at once (Unirea fork, 27 November 2026). One block at a time
// used one processor and stopped reading while it worked; the partition is
// still read front to back by a single reader, which suits disks best.
func imageWorkers() int { return min(4, max(2, runtime.GOMAXPROCS(0))) }

// saveBlocks reads the blocks of a partition of length bytes in order with
// read and stores the used ones (all of them when used is nil) with n
// workers. It returns each block's blob ID (null for skipped blocks) and the
// bytes of the stored blocks. progress gets every block's length once: at
// once for skipped blocks, after storing for the others; it is never called
// concurrently. About 2n blocks are held in memory. The first error stops
// everything and is returned.
func saveBlocks(ctx context.Context, n int, length, blockSize uint64, used []bool,
	read func(buf []byte, off int64) error,
	save func(ctx context.Context, data []byte) (repo.ID, error),
	progress func(uint64)) ([]repo.ID, uint64, error) {

	blocks := (length + blockSize - 1) / blockSize
	ids := make([]repo.ID, blocks)
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu     sync.Mutex
		stored uint64
		first  error
	)
	fail := func(err error) {
		mu.Lock()
		if first == nil {
			first = err
		}
		mu.Unlock()
		cancel()
	}
	done := func(size uint64, ok bool) {
		mu.Lock()
		defer mu.Unlock()
		if ok {
			stored += size
		}
		if progress != nil {
			progress(size)
		}
	}

	type job struct {
		i   uint64
		buf []byte
	}
	free := make(chan []byte, 2*n)
	for range 2 * n {
		free <- make([]byte, blockSize)
	}
	jobs := make(chan job)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				id, err := save(ctx, j.buf)
				if err != nil {
					fail(err)
				} else {
					ids[j.i] = id
					done(uint64(len(j.buf)), true)
				}
				free <- j.buf[:cap(j.buf)]
			}
		}()
	}

reading:
	for i := uint64(0); i < blocks; i++ {
		if ctx.Err() != nil {
			break
		}
		size := min(blockSize, length-i*blockSize)
		if used != nil && !used[i] {
			done(size, false)
			continue
		}
		var buf []byte
		select {
		case buf = <-free:
		case <-ctx.Done():
			break reading
		}
		buf = buf[:size]
		if err := read(buf, int64(i*blockSize)); err != nil { // #nosec G115 -- offsets in a partition, far below 2^63
			fail(err)
			break
		}
		select {
		case jobs <- job{i, buf}:
		case <-ctx.Done():
			break reading
		}
	}
	close(jobs)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if first != nil {
		return nil, 0, first
	}
	// Stopped from outside (the run was cancelled).
	if err := parent.Err(); err != nil {
		return nil, 0, err
	}
	return ids, stored, nil
}
