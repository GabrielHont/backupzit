package repo

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
)

// A repository kept open for browsing reads what a backup stored after it was
// opened, also when several requests ask at once.
func TestReadsBackupMadeAfterOpen(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	w, err := Init(ctx, be, Password("proba"))
	if err != nil {
		t.Fatal(err)
	}
	console, err := Open(ctx, be, Password("proba"))
	if err != nil {
		t.Fatal(err)
	}
	console.FollowNewBackups()
	data := bytes.Repeat([]byte("copia de azi "), 5000)
	id, _, err := w.SaveBlob(ctx, MapBlob, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := console.LoadBlob(ctx, MapBlob, id); err != nil || !bytes.Equal(got, data) {
				t.Errorf("read %d bytes: %v", len(got), err)
			}
		}()
	}
	wg.Wait()
	if _, err := console.LoadBlob(ctx, MapBlob, ID{1}); err == nil {
		t.Error("a blob that does not exist was read")
	}
}
