package repo_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// slowBackend makes pack uploads take a while and counts how many run at
// once; failAfter > 0 makes that pack upload and all later ones fail.
type slowBackend struct {
	backend.Backend
	delay     time.Duration
	running   atomic.Int32
	most      atomic.Int32
	packs     atomic.Int32
	failAfter int32
}

var errUpload = errors.New("storage unreachable")

func (b *slowBackend) Save(ctx context.Context, name string, data []byte) error {
	if !strings.HasPrefix(name, "data/") {
		return b.Backend.Save(ctx, name, data)
	}
	n := b.running.Add(1)
	defer b.running.Add(-1)
	for {
		m := b.most.Load()
		if n <= m || b.most.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(b.delay)
	if p := b.packs.Add(1); b.failAfter > 0 && p >= b.failAfter {
		return errUpload
	}
	return b.Backend.Save(ctx, name, data)
}

func slowRepo(t *testing.T, failAfter int32) (*repo.Repository, *slowBackend) {
	t.Helper()
	ctx := context.Background()
	local, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Init(ctx, local, repo.Password("secret")); err != nil {
		t.Fatal(err)
	}
	be := &slowBackend{Backend: local, delay: 300 * time.Millisecond, failAfter: failAfter}
	r, err := repo.Open(ctx, be, repo.Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	return r, be
}

// TestConcurrentUploads: blobs saved from several goroutines while packs
// upload in the background are all readable after Flush, also from a
// reopened repository; uploads overlap; duplicates are stored once.
func TestConcurrentUploads(t *testing.T) {
	ctx := context.Background()
	r, be := slowRepo(t, 0)
	const blobs = 80
	data := make([][]byte, blobs)
	for i := range data {
		data[i] = make([]byte, 1<<20)
		_, _ = rand.Read(data[i][:3<<18]) // a quarter zeros: compressible
	}
	ids := make([]repo.ID, blobs)
	var wg sync.WaitGroup
	errs := make(chan error, 2*blobs)
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := w; i < blobs; i += 4 {
				id, _, err := r.SaveBlob(ctx, repo.DataBlob, data[i])
				ids[i] = id
				errs <- err
				// Every blob a second time, from another goroutine's turn.
				_, _, err = r.SaveBlob(ctx, repo.DataBlob, data[(i+1)%blobs])
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if st := r.Stats(); st.NewBlobs != blobs || st.DupBlobs != blobs {
		t.Errorf("new %d dup %d, want %d each", st.NewBlobs, st.DupBlobs, blobs)
	}
	if be.most.Load() < 2 {
		t.Errorf("packs uploaded one at a time (at most %d at once)", be.most.Load())
	}
	if be.most.Load() > 4 {
		t.Errorf("%d uploads at once, more than the limit", be.most.Load())
	}
	check := func(r *repo.Repository) {
		for i, id := range ids {
			got, err := r.LoadBlob(ctx, repo.DataBlob, id)
			if err != nil || !bytes.Equal(got, data[i]) {
				t.Fatalf("blob %d: %v", i, err)
			}
		}
	}
	check(r)
	again, err := repo.Open(ctx, be, repo.Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	check(again)
}

// TestUploadFailure: a failed background upload fails the next writes and
// Flush, so no snapshot is saved over missing data.
func TestUploadFailure(t *testing.T) {
	ctx := context.Background()
	r, _ := slowRepo(t, 2)
	var err error
	block := make([]byte, 1<<20)
	for i := 0; i < 200 && err == nil; i++ {
		_, _ = rand.Read(block) // incompressible: a pack every 16 blocks
		_, _, err = r.SaveBlob(ctx, repo.DataBlob, block)
	}
	if err == nil {
		err = r.Flush(ctx)
	}
	if !errors.Is(err, errUpload) {
		t.Fatalf("got %v, want the upload error", err)
	}
	if err := r.Flush(ctx); !errors.Is(err, errUpload) {
		t.Fatalf("Flush after a failed upload: %v", err)
	}
}

// gateBackend holds each pack upload until release lets it through.
type gateBackend struct {
	backend.Backend
	gate    chan struct{}
	all     chan struct{} // closed: every upload goes through
	once    sync.Once
	started atomic.Int32
}

func newGate(t *testing.T) (*gateBackend, backend.Backend) {
	t.Helper()
	local, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Init(context.Background(), local); err != nil {
		t.Fatal(err)
	}
	return &gateBackend{Backend: local, gate: make(chan struct{}), all: make(chan struct{})}, local
}

// release lets one held upload through, if one is waiting.
func (b *gateBackend) release() {
	select {
	case b.gate <- struct{}{}:
	case <-time.After(20 * time.Millisecond):
	}
}

func (b *gateBackend) releaseAll() { b.once.Do(func() { close(b.all) }) }

func (b *gateBackend) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, "data/") {
		b.started.Add(1)
		select {
		case <-b.gate:
		case <-b.all:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.Backend.Save(ctx, name, data)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func randomBlock() []byte {
	b := make([]byte, 1<<20)
	_, _ = rand.Read(b)
	return b
}

// TestFlushWithBusyUploads: with every upload busy and a full pack waiting,
// Flush gives up when its context ends without harming the repository; a
// Flush that succeeds while saves still run has stored every blob whose
// save returned before Flush began, as a reopened repository shows.
func TestFlushWithBusyUploads(t *testing.T) {
	ctx := context.Background()
	be, local := newGate(t)
	r, err := repo.Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	type saved struct {
		id   repo.ID
		data []byte
		at   time.Time
	}
	var mu sync.Mutex
	var list []saved
	stopSaving := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stopSaving:
					return
				default:
				}
				b := randomBlock()
				id, _, err := r.SaveBlob(ctx, repo.DataBlob, b)
				if err != nil {
					t.Errorf("saver %d block %d: %v", w, i, err)
					return
				}
				mu.Lock()
				list = append(list, saved{id, b, time.Now()})
				mu.Unlock()
			}
		}()
	}
	// Four uploads held, the fifth pack full: the savers wait.
	waitFor(t, "4 uploads", func() bool { return be.started.Load() == 4 })
	waitFor(t, "a full fifth pack", func() bool { mu.Lock(); defer mu.Unlock(); return len(list) >= 4*16+12 })
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	err = r.Flush(short)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Flush with every upload busy: %v, want its deadline", err)
	}
	// Uploads go through one at a time while saves go on; Flush meanwhile.
	flushed := make(chan struct{})
	at := time.Now()
	go func() {
		if err := r.Flush(ctx); err != nil {
			t.Errorf("Flush: %v", err)
		}
		close(flushed)
	}()
	for done := false; !done; {
		be.release()
		select {
		case <-flushed:
			done = true
		default:
		}
	}
	close(stopSaving)
	be.releaseAll()
	wg.Wait()
	again, err := repo.Open(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, s := range list {
		if s.at.After(at) {
			continue
		}
		got, err := again.LoadBlob(ctx, repo.DataBlob, s.id)
		if err != nil || !bytes.Equal(got, s.data) {
			t.Fatalf("blob saved before a successful Flush is missing: %v", err)
		}
		checked++
	}
	if checked < 4*16+12 {
		t.Errorf("only %d blobs checked", checked)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
}

// TestUploadOutlivesSaveContext: the context of the save that filled a pack
// ends (a partition is done) while the pack uploads; the upload still goes
// through and Flush succeeds.
func TestUploadOutlivesSaveContext(t *testing.T) {
	ctx := context.Background()
	be, local := newGate(t)
	r, err := repo.Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	part, endPart := context.WithCancel(ctx)
	var ids []repo.ID
	var datas [][]byte
	for range 17 { // the 16th or 17th block closes the first pack
		b := randomBlock()
		id, _, err := r.SaveBlob(part, repo.DataBlob, b)
		if err != nil {
			t.Fatal(err)
		}
		ids, datas = append(ids, id), append(datas, b)
	}
	waitFor(t, "the upload", func() bool { return be.started.Load() == 1 })
	endPart()
	time.Sleep(50 * time.Millisecond)
	be.releaseAll()
	if err := r.Flush(ctx); err != nil {
		t.Fatalf("Flush after the save context ended: %v", err)
	}
	again, err := repo.Open(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if got, err := again.LoadBlob(ctx, repo.DataBlob, id); err != nil || !bytes.Equal(got, datas[i]) {
			t.Fatalf("blob %d: %v", i, err)
		}
	}
}

// TestCloseStopsUploads: Close of a repository whose run failed before Flush
// cancels the uploads still held and returns.
func TestCloseStopsUploads(t *testing.T) {
	ctx := context.Background()
	be, _ := newGate(t)
	r, err := repo.Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	for range 40 {
		if _, _, err := r.SaveBlob(ctx, repo.DataBlob, randomBlock()); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "uploads", func() bool { return be.started.Load() >= 2 })
	closed := make(chan struct{})
	go func() { _ = r.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits forever on held uploads")
	}
}

// stuckBackend: pack uploads ignore cancellation and end only when the
// backend closes, like SFTP and SMB.
type stuckBackend struct {
	backend.Backend
	closed  chan struct{}
	once    sync.Once
	started atomic.Int32
}

func (b *stuckBackend) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, "data/") {
		b.started.Add(1)
		<-b.closed
		return errors.New("connection closed")
	}
	return b.Backend.Save(ctx, name, data)
}

func (b *stuckBackend) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// TestCloseStuckUploads: Close ends uploads that ignore cancellation by
// closing the backend; afterwards no upload starts.
func TestCloseStuckUploads(t *testing.T) {
	ctx := context.Background()
	_, local := newGate(t)
	be := &stuckBackend{Backend: local, closed: make(chan struct{})}
	r, err := repo.Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if _, _, err := r.SaveBlob(ctx, repo.DataBlob, randomBlock()); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "an upload", func() bool { return be.started.Load() >= 1 })
	closed := make(chan struct{})
	go func() { _ = r.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits on uploads that ignore cancellation")
	}
	n := be.started.Load()
	var saveErr error
	for range 40 {
		if _, _, saveErr = r.SaveBlob(ctx, repo.DataBlob, randomBlock()); saveErr != nil {
			break
		}
	}
	if saveErr == nil {
		t.Error("saves after Close fill packs without an error")
	}
	if be.started.Load() != n {
		t.Error("an upload started after Close")
	}
}

// TestFlushDuringSaves: saves going on all the time never keep Flush from
// returning.
func TestFlushDuringSaves(t *testing.T) {
	ctx := context.Background()
	be, _ := newGate(t)
	be.releaseAll()
	r, err := repo.Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, _, err := r.SaveBlob(ctx, repo.DataBlob, randomBlock()); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for i := range 5 {
		time.Sleep(30 * time.Millisecond)
		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := r.Flush(short)
		cancel()
		if err != nil {
			t.Fatalf("Flush %d during saves: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}
