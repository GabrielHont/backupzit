package repo_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// saveTestSnapshot stores each block of data as a one block disk image.
func saveTestSnapshot(t *testing.T, r *repo.Repository, blocks ...[]byte) *repo.Snapshot {
	t.Helper()
	ctx := context.Background()
	var images []repo.DiskImage
	for _, data := range blocks {
		id, _, err := r.SaveBlob(ctx, repo.DataBlob, data)
		if err != nil {
			t.Fatal(err)
		}
		images = append(images, repo.DiskImage{Head: id})
	}
	tree, err := r.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sn := &repo.Snapshot{Tree: tree, Images: images}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		t.Fatal(err)
	}
	return sn
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func openAgain(t *testing.T, dir string) *repo.Repository {
	t.Helper()
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(context.Background(), be, repo.Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func newDirRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(context.Background(), be, repo.Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	return dir
}

// A repository opened before another backup finished must not treat that
// backup's packs as garbage.
func TestPruneKeepsBackupMadeAfterOpen(t *testing.T) {
	ctx := context.Background()
	dir := newDirRepo(t)
	saveTestSnapshot(t, openAgain(t, dir), randomBytes(t, 1000)) // same (empty) tree as below
	pruner := openAgain(t, dir)                                  // opened first, then waits for its lock
	data := randomBytes(t, 100_000)
	saveTestSnapshot(t, openAgain(t, dir), data)

	lock, err := pruner.Lock(ctx, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pruner.Prune(ctx, repo.PruneOptions{}); err != nil {
		t.Logf("prune: %v", err)
	}
	_ = lock.Unlock()
	got, err := openAgain(t, dir).LoadBlob(ctx, repo.DataBlob, repo.Hash(data))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the new backup lost its data: %v", err)
	}
}

// A backup that waited for a prune must not reuse blobs the prune deleted.
func TestBackupAfterPruneStoresDeletedBlobAgain(t *testing.T) {
	ctx := context.Background()
	dir := newDirRepo(t)
	data := randomBytes(t, 100_000)
	first := openAgain(t, dir)
	sn := saveTestSnapshot(t, first, data)

	waiting := openAgain(t, dir) // has data in its index
	if err := first.RemoveSnapshot(ctx, sn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Prune(ctx, repo.PruneOptions{}); err != nil {
		t.Fatal(err)
	}
	lock, err := waiting.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	saveTestSnapshot(t, waiting, data)
	_ = lock.Unlock()
	if _, err := openAgain(t, dir).LoadBlob(ctx, repo.DataBlob, repo.Hash(data)); err != nil {
		t.Fatalf("the backup made after the prune cannot be restored: %v", err)
	}
}

// packOf returns the file of the only pack holding the blob.
func packOf(t *testing.T, dir string, r *repo.Repository, id repo.ID) string {
	t.Helper()
	l, ok := r.Index().Lookup(repo.BlobHandle{Type: repo.DataBlob, ID: id})
	if !ok {
		t.Fatal("blob not indexed")
	}
	p := l.Pack.String()
	return filepath.Join(dir, "data", p[:2], p)
}

// One damaged pack must not stop the space of the others from being freed,
// and the next backup of the same data must repair the older ones.
func TestPruneGoesOnPastDamagedPack(t *testing.T) {
	ctx := context.Background()
	dir := newDirRepo(t)
	r := openAgain(t, dir)
	kept, other := randomBytes(t, 100_000), randomBytes(t, 100_000)
	// Each pack holds a blob in use and a larger one that is not.
	for _, b := range [][]byte{kept, other} {
		if _, _, err := r.SaveBlob(ctx, repo.DataBlob, randomBytes(t, 200_000)); err != nil {
			t.Fatal(err)
		}
		saveTestSnapshot(t, r, b)
	}
	file := packOf(t, dir, r, repo.Hash(kept))
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	b[250_000] ^= 1 // inside the blob in use
	_ = os.Chmod(file, 0o600)
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := r.Prune(ctx, repo.PruneOptions{})
	if err != nil {
		t.Fatalf("prune stopped at the damaged pack: %v", err)
	}
	if len(st.Damaged) != 1 || st.PacksRepacked != 1 {
		t.Fatalf("damaged %d, rewritten %d", len(st.Damaged), st.PacksRepacked)
	}
	again := openAgain(t, dir)
	if _, err := again.LoadBlob(ctx, repo.DataBlob, repo.Hash(other)); err != nil {
		t.Fatalf("the healthy pack lost data: %v", err)
	}
	// The data is still on the computer: the next backup stores it again.
	saveTestSnapshot(t, again, kept)
	if got, err := openAgain(t, dir).LoadBlob(ctx, repo.DataBlob, repo.Hash(kept)); err != nil || !bytes.Equal(got, kept) {
		t.Fatalf("the damaged data was not stored again: %v", err)
	}
}

// Two backups at the same time store the same data twice: the second copy is
// waste and must be freed.
func TestPruneFreesSecondCopies(t *testing.T) {
	ctx := context.Background()
	dir := newDirRepo(t)
	a, b := openAgain(t, dir), openAgain(t, dir)
	same, own := randomBytes(t, 300_000), randomBytes(t, 300_000)
	saveTestSnapshot(t, a, same)
	if _, _, err := b.SaveBlob(ctx, repo.DataBlob, same); err != nil {
		t.Fatal(err)
	}
	saveTestSnapshot(t, b, own)
	st, err := a.Prune(ctx, repo.PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st.BytesFreed < 300_000 {
		t.Fatalf("freed %d bytes", st.BytesFreed)
	}
	r := openAgain(t, dir)
	for _, d := range [][]byte{same, own} {
		if _, err := r.LoadBlob(ctx, repo.DataBlob, repo.Hash(d)); err != nil {
			t.Fatal(err)
		}
	}
	if st, err = r.Prune(ctx, repo.PruneOptions{DryRun: true}); err != nil || st.BytesFreed != 0 {
		t.Fatalf("still %d bytes to free, %v", st.BytesFreed, err)
	}
}

func damage(t *testing.T, file string, at int) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	b[at] ^= 1
	_ = os.Chmod(file, 0o600)
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// When one of two copies is damaged, prune must keep the healthy one,
// whichever the index reads.
func TestPruneKeepsTheHealthyCopy(t *testing.T) {
	ctx := context.Background()
	for first := range 2 {
		dir := newDirRepo(t)
		same := randomBytes(t, 300_000)
		var files []string
		a, b := openAgain(t, dir), openAgain(t, dir)
		for i, r := range []*repo.Repository{a, b} {
			if _, _, err := r.SaveBlob(ctx, repo.DataBlob, same); err != nil {
				t.Fatal(err)
			}
			saveTestSnapshot(t, r, append([]byte{byte(i)}, same...)) // another blob
			files = append(files, packOf(t, dir, r, repo.Hash(same)))
		}
		sn := saveTestSnapshot(t, openAgain(t, dir), same)
		_ = sn
		damage(t, files[first], 1000)
		r := openAgain(t, dir)
		if _, err := r.Prune(ctx, repo.PruneOptions{}); err != nil {
			t.Fatal(err)
		}
		if got, err := openAgain(t, dir).LoadBlob(ctx, repo.DataBlob, repo.Hash(same)); err != nil || !bytes.Equal(got, same) {
			t.Fatalf("copy %d damaged: the healthy one is gone: %v", first, err)
		}
	}
}

// Data of a pack the storage lost must be stored again, not counted as there.
func TestBackupAfterLostPack(t *testing.T) {
	ctx := context.Background()
	dir := newDirRepo(t)
	data := randomBytes(t, 100_000)
	r := openAgain(t, dir)
	saveTestSnapshot(t, r, data)
	if err := os.Remove(packOf(t, dir, r, repo.Hash(data))); err != nil {
		t.Fatal(err)
	}
	next := openAgain(t, dir)
	if n, err := next.ForgetMissingPacks(ctx); err != nil || n != 1 {
		t.Fatalf("%d packs missing, %v", n, err)
	}
	saveTestSnapshot(t, next, data)
	after := openAgain(t, dir) // as a restore opens it, knowing nothing of the loss
	if _, err := after.LoadBlob(ctx, repo.DataBlob, repo.Hash(data)); err != nil {
		t.Fatal(err)
	}
}

// What a failed run uploaded is listed when it ends, so the next run reuses it.
func TestFailedRunLeavesNoUnknownPacks(t *testing.T) {
	ctx := context.Background()
	dir := newDirRepo(t)
	r := openAgain(t, dir)
	lock, err := r.Lock(ctx, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	for range 40 { // two full packs and a part, never flushed
		if _, _, err := r.SaveBlob(ctx, repo.DataBlob, randomBytes(t, 1<<20)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; r.Stats().PacksUploaded < 2; i++ {
		if i > 500 {
			t.Fatal("uploads did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	next := openAgain(t, dir)
	packs, err := next.ListPacks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if known := len(next.Index().Packs()); known != len(packs) || known != 2 {
		t.Fatalf("%d packs stored, %d known", len(packs), known)
	}
}

// A pack cut short holds less than the index says: what is missing from it is
// stored again and read from there, and prune stops listing it.
func TestBackupAfterTruncatedPack(t *testing.T) {
	ctx := context.Background()
	dir := newDirRepo(t)
	first, second := randomBytes(t, 100_000), randomBytes(t, 100_000)
	r := openAgain(t, dir)
	saveTestSnapshot(t, r, first, second)
	file := packOf(t, dir, r, repo.Hash(second))
	_ = os.Chmod(file, 0o600)
	if err := os.Truncate(file, 150_000); err != nil {
		t.Fatal(err)
	}
	next := openAgain(t, dir)
	if n, err := next.ForgetMissingPacks(ctx); err != nil || n != 1 {
		t.Fatalf("%d packs short, %v", n, err)
	}
	saveTestSnapshot(t, next, first, second)
	for range 2 {
		r := openAgain(t, dir)
		for _, d := range [][]byte{first, second} {
			if got, err := r.LoadBlob(ctx, repo.DataBlob, repo.Hash(d)); err != nil || !bytes.Equal(got, d) {
				t.Fatal("not readable after the new backup: ", err)
			}
		}
		st, err := r.Prune(ctx, repo.PruneOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("damaged %d, missing %d", len(st.Damaged), st.PacksMissing)
	}
	st, err := openAgain(t, dir).Prune(ctx, repo.PruneOptions{})
	if err != nil || len(st.Damaged) != 0 {
		t.Fatalf("the damage is reported again: %v, %v", st, err)
	}
}

// partList is storage that leaves the data packs out of a listing.
type partList struct{ backend.Backend }

func (b partList) List(ctx context.Context, dir string) ([]string, error) {
	if dir == "data" {
		return nil, nil
	}
	return b.Backend.List(ctx, dir)
}

// A listing cut short must not make every backup count as lost.
func TestPartListingChangesNothing(t *testing.T) {
	ctx := context.Background()
	dir := newDirRepo(t)
	data := randomBytes(t, 100_000)
	saveTestSnapshot(t, openAgain(t, dir), data)
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, partList{be}, repo.Password("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Prune(ctx, repo.PruneOptions{}); err == nil {
		t.Fatal("prune went on with half a listing")
	}
	if _, err := r.ForgetMissingPacks(ctx); err == nil {
		t.Fatal("a backup went on with half a listing")
	}
	if _, err := openAgain(t, dir).LoadBlob(ctx, repo.DataBlob, repo.Hash(data)); err != nil {
		t.Fatal(err)
	}
}
