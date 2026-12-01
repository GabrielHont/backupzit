package repo

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// slowIndexes serves unencrypted index files; the first listed one comes
// last, and it counts how many loads ran ahead of the first.
type slowIndexes struct {
	backend.Backend
	names         []string
	files         map[string][]byte
	slow          string
	started, peak atomic.Int64
	firstDone     atomic.Bool
}

func (b *slowIndexes) List(context.Context, string) ([]string, error) { return b.names, nil }

func (b *slowIndexes) Load(_ context.Context, n string) ([]byte, error) {
	if !b.firstDone.Load() {
		if k := b.started.Add(1); k > b.peak.Load() {
			b.peak.Store(k)
		}
	}
	if n == b.slow {
		time.Sleep(300 * time.Millisecond)
		b.firstDone.Store(true)
	}
	return b.files[n], nil
}

// TestIndexOrderKept: the same blob in two index files keeps the location
// of the file listed first, even when that file is loaded last, and only a
// bounded number of files is loaded ahead of it.
func TestIndexOrderKept(t *testing.T) {
	blob := ID{1}
	be := &slowIndexes{files: map[string][]byte{}}
	for i := range 3 * indexWindow {
		n := fmt.Sprintf("index/%03d", i)
		b, err := encodeIndexFile([]indexPack{{ID: ID{byte(i + 2)}, Blobs: []PackedBlob{{Type: DataBlob, ID: blob, Offset: uint32(i), Length: 1}}}})
		if err != nil {
			t.Fatal(err)
		}
		be.names = append(be.names, n)
		be.files[n] = b
	}
	be.slow = be.names[0]
	r := &Repository{be: be, idx: newIndex()}
	if err := r.loadIndex(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, ok := r.idx.Lookup(BlobHandle{Type: DataBlob, ID: blob})
	if !ok || l.Pack != (ID{2}) || l.Offset != 0 {
		t.Fatalf("blob at %+v, want the first listed file's pack", l)
	}
	if got := len(r.idx.Packs()); got != 3*indexWindow {
		t.Fatalf("%d packs indexed, want %d", got, 3*indexWindow)
	}
	if p := be.peak.Load(); p > indexWindow {
		t.Fatalf("%d files loaded while the first was still loading, the window is %d", p, indexWindow)
	}
}
